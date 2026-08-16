package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed templates/* static/*
var webAssets embed.FS

const localHubPreviewTokenHeader = "X-CodexFlow-Local-Preview-Token"

type Server struct {
	store                   *Store
	manager                 *JobManager
	mux                     *http.ServeMux
	auth                    *serverBasicAuth
	customers               *CustomerRepository
	workerCustomers         *CustomerRepository
	registrationLimiter     *customerRegistrationLimiter
	apiLimiter              *customerAPILimiter
	hubStatusLimiter        *customerAPILimiter
	mailer                  *SMTPMailer
	workerContext           context.Context
	cancelWorkers           context.CancelFunc
	workerWait              sync.WaitGroup
	closeOnce               sync.Once
	localHubPreview         *LocalHubPreviewSnapshot
	localHubPreviewToken    string
	arrivalMailMu           sync.Mutex
	arrivalMailBackoffUntil time.Time
	arrivalMailBackoffLevel int
	supplyDemandCache       adminSupplyDemandCache
}

type requestConfigPatch struct {
	WorkspaceID      *string `json:"workspace_id"`
	Concurrency      *int    `json:"concurrency"`
	Mode             *string `json:"mode"`
	ExportFormat     *string `json:"export_format"`
	AutoExtract      *bool   `json:"auto_extract"`
	UseStored        *bool   `json:"use_stored"`
	UseProxies       *bool   `json:"use_stored_proxies"`
	AssignmentOffset *int    `json:"assignment_offset"`
	Country          *string `json:"country"`
	MaxSIDAttempts   *int    `json:"max_sid_attempts"`
	UpdatedAt        *string `json:"updated_at"`
}

func NewServer(store *Store, supplyDatabases ...*SupplyPostgres) (*Server, error) {
	return newServer(store, nil, supplyDatabases...)
}

// NewLocalHubPreviewServer builds the intentionally narrow, read-only server
// used by the local Hub snapshot viewer. It does not initialize a database or
// any background worker.
func NewLocalHubPreviewServer(snapshot LocalHubPreviewSnapshot) (*Server, error) {
	token, err := newLocalHubPreviewToken()
	if err != nil {
		return nil, err
	}
	server, err := newServer(nil, &snapshot)
	if err != nil {
		return nil, err
	}
	server.localHubPreviewToken = token
	return server, nil
}

func newLocalHubPreviewToken() (string, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("generate local Hub preview token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func localHubPreviewTokenMatches(expected, actual string) bool {
	if expected == "" || actual == "" {
		return false
	}
	expectedDigest := sha256.Sum256([]byte(expected))
	actualDigest := sha256.Sum256([]byte(actual))
	return subtle.ConstantTimeCompare(expectedDigest[:], actualDigest[:]) == 1
}

func newServer(store *Store, localHubPreview *LocalHubPreviewSnapshot, supplyDatabases ...*SupplyPostgres) (*Server, error) {
	auth, err := loadServerBasicAuth()
	if err != nil {
		return nil, err
	}
	var customerDatabase *SupplyPostgres
	if len(supplyDatabases) > 0 {
		customerDatabase = supplyDatabases[0]
	}
	customers := NewCustomerRepository(customerDatabase)
	if customers != nil {
		customers.WithStore(store)
		if artifactStore, storeErr := NewR2ArtifactStoreFromEnvironment(context.Background()); storeErr == nil {
			if artifactKey, keyErr := ArtifactEncryptionKeyFromEnvironment(); keyErr == nil {
				customers.WithArtifactStore(artifactStore, artifactKey)
			}
		}
	}
	if auth != nil {
		auth.withCustomers(customers)
		if customers != nil {
			auth.bootstrapOperator(context.Background(), customers)
		}
	}
	workerContext, cancelWorkers := context.WithCancel(context.Background())
	workerCustomers := (*CustomerRepository)(nil)
	if customers != nil {
		workerCustomers = customers.ForWorker()
	}
	server := &Server{
		store: store, manager: NewJobManager(store), mux: http.NewServeMux(), auth: auth, customers: customers,
		workerCustomers:     workerCustomers,
		localHubPreview:     localHubPreview,
		registrationLimiter: newCustomerRegistrationLimiter(), apiLimiter: newCustomerAPILimiter(), hubStatusLimiter: newCustomerAPILimiter(), mailer: NewSMTPMailerFromEnv(),
		workerContext: workerContext, cancelWorkers: cancelWorkers,
	}
	staticFS, err := fs.Sub(webAssets, "static")
	if err != nil {
		return nil, err
	}
	admin := http.NewServeMux()
	admin.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	admin.HandleFunc("GET /customers/", server.adminCustomersIndex)
	admin.HandleFunc("GET /operations/", server.adminIndex)
	admin.HandleFunc("GET /", server.adminCustomersIndex)
	admin.HandleFunc("GET /api/overview", server.overview)
	admin.HandleFunc("GET /api/me", server.adminMe)
	admin.HandleFunc("GET /api/accounts", server.accounts)
	admin.HandleFunc("POST /api/accounts/import", server.importAccounts)
	admin.HandleFunc("DELETE /api/accounts", server.deleteAccounts)
	admin.HandleFunc("GET /api/accounts/{id}", server.accountDetail)
	admin.HandleFunc("DELETE /api/accounts/{id}", server.deleteAccount)
	admin.HandleFunc("POST /api/accounts/sub2-export", server.exportSelectedSub2)
	admin.HandleFunc("POST /api/accounts/sub2-export-zip", server.exportSelectedSub2ZIP)
	admin.HandleFunc("GET /api/proxies", server.proxies)
	admin.HandleFunc("POST /api/proxies", server.importProxies)
	admin.HandleFunc("DELETE /api/proxies/{id}", server.deleteProxy)
	admin.HandleFunc("GET /api/seeds", server.seeds)
	admin.HandleFunc("POST /api/seeds", server.importSeeds)
	admin.HandleFunc("DELETE /api/seeds/{id}", server.deleteSeed)
	admin.HandleFunc("POST /api/seeds/{id}/probe", server.probeSeed)
	admin.HandleFunc("GET /api/request-config", server.getRequestConfig)
	admin.HandleFunc("POST /api/request-config", server.saveRequestConfig)
	admin.HandleFunc("POST /api/request-config/reshuffle", server.reshuffleRequestConfig)
	admin.HandleFunc("POST /api/mail-credentials/import", server.importMailCredentials)
	admin.HandleFunc("GET /api/parents", server.parents)
	admin.HandleFunc("POST /api/parents", server.createParents)
	admin.HandleFunc("DELETE /api/parents/{id}", server.deleteParent)
	admin.HandleFunc("POST /api/parents/{id}/enable-auto-auth", server.enableParentAutoAuth)
	admin.HandleFunc("POST /api/parents/{id}/set-default-chatgpt-seat", server.setParentDefaultChatGPTSeat)
	admin.HandleFunc("POST /api/parents/{id}/change-chatgpt-seats", server.changeParentChatGPTSeats)
	admin.HandleFunc("POST /api/jobs/join", server.createJoin)
	admin.HandleFunc("POST /api/jobs/team-auth", server.createTeamAuth)
	admin.HandleFunc("GET /api/jobs/{id}", server.jobDetail)
	admin.HandleFunc("GET /api/jobs/{id}/results", server.jobResults)
	admin.HandleFunc("GET /api/jobs/{id}/sub2", server.downloadTeamSub2)
	admin.HandleFunc("POST /api/jobs/{id}/cancel", server.cancelJob)
	admin.HandleFunc("POST /api/customers", server.adminCreateCustomer)
	admin.HandleFunc("GET /api/products", server.adminListProducts)
	admin.HandleFunc("POST /api/products", server.adminUpsertProduct)
	admin.HandleFunc("PATCH /api/products/{code}/price", server.adminUpdateProductPrice)
	admin.HandleFunc("POST /api/wallets/topup", server.adminTopupWallet)
	admin.HandleFunc("POST /api/wallets/topup/direct", server.adminDirectTopupWallet)
	admin.HandleFunc("POST /api/wallets/topup/request", server.adminRequestTopup)
	admin.HandleFunc("GET /api/finance/approvals", server.adminListFinanceApprovals)
	admin.HandleFunc("POST /api/finance/approvals/{id}/decide", server.adminDecideFinanceApproval)
	admin.HandleFunc("GET /api/redeem-codes", server.adminListRedeemCodes)
	admin.HandleFunc("POST /api/redeem-codes", server.adminCreateRedeemCodes)
	admin.HandleFunc("GET /api/audit", server.adminListAudit)
	admin.HandleFunc("POST /api/operators", server.adminUpsertOperator)
	admin.HandleFunc("GET /api/operators", server.adminListOperators)
	admin.HandleFunc("GET /api/admin-keys", server.adminListAPIKeys)
	admin.HandleFunc("POST /api/admin-keys", server.adminCreateAPIKey)
	admin.HandleFunc("DELETE /api/admin-keys/{id}", server.adminRevokeAPIKey)
	admin.HandleFunc("POST /api/outbox/process", server.adminProcessOutbox)
	admin.HandleFunc("GET /api/runtime/status", server.adminRuntimeStatus)
	admin.HandleFunc("POST /api/auto-replenish/evaluate", server.adminEvaluateAutoReplenish)
	admin.HandleFunc("POST /api/inventory/seed", server.adminSeedInventory)
	admin.HandleFunc("POST /api/supply/uploads", server.adminCreateSupplyUpload)
	admin.HandleFunc("GET /api/supply/uploads", server.adminListSupplyUploads)
	admin.HandleFunc("GET /api/supply/uploads/{id}", server.adminGetSupplyUpload)
	admin.HandleFunc("GET /api/supply/uploads/{id}/items", server.adminListSupplyUploadItems)
	admin.HandleFunc("GET /api/supply/operators/stats", server.adminListSupplyOperatorStats)
	admin.HandleFunc("GET /api/supply/accounts/health", server.adminListSupplyAccountHealth)
	admin.HandleFunc("POST /api/supply/accounts/scan", server.adminScanSupplyAccounts)
	admin.HandleFunc("PUT /api/supply/accounts/{id}/credentials", server.adminUpdateSupplyAccountCredentials)
	admin.HandleFunc("POST /api/supply/accounts/propagate", server.adminPropagateSupplyAccountCredentials)
	admin.HandleFunc("GET /api/supply/accounts/exists", server.adminSupplyAccountExists)
	admin.HandleFunc("POST /api/supply/accounts/exists", server.adminSupplyAccountExists)
	admin.HandleFunc("GET /api/supply/demand", server.adminSupplyDemand)
	admin.HandleFunc("GET /api/supply/ingress-waves", server.adminListIngressWaves)
	registerAgentRoutes(server, server.mux, admin)
	server.mux.Handle("/admin/", http.StripPrefix("/admin", admin))
	server.mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
	})
	server.mux.HandleFunc("GET /api/public/status", server.publicStatus)
	server.mux.HandleFunc("POST /api/customer/login", server.customerLogin)
	server.mux.HandleFunc("POST /api/customer/register", server.customerRegister)
	server.mux.HandleFunc("POST /api/customer/auth/send-verify-code", server.customerSendVerifyCode)
	server.mux.HandleFunc("POST /api/customer/auth/reset-password", server.customerResetPassword)
	server.mux.HandleFunc("GET /api/customer/inventory", server.customerInventory)
	server.mux.HandleFunc("GET /api/customer/inventory/shelves", server.customerInventoryShelves)
	server.mux.HandleFunc("POST /api/customer/pickup/orders", server.customerCreatePickupOrder)
	server.mux.HandleFunc("GET /api/customer/pickup/orders/{id}", server.customerPickupOrder)
	server.mux.HandleFunc("POST /api/customer/pickup/orders/{id}/take", server.customerTakePickupOrder)
	server.mux.HandleFunc("POST /api/customer/pickup/orders/{id}/cancel", server.customerCancelPickupOrder)
	server.mux.HandleFunc("GET /api/customer/pickup/orders/{id}/download", server.customerDownloadPickupOrder)
	server.mux.HandleFunc("POST /api/customer/pickup/orders/{id}/push", server.customerPushPickupOrder)
	server.mux.HandleFunc("POST /api/customer/pickup/orders/{id}/aftercare/refresh", server.customerRefreshPickupOrderAftercare)
	server.mux.HandleFunc("GET /api/customer/recoveries", server.customerListCredentialRecoveries)
	server.mux.HandleFunc("POST /api/customer/recoveries/{id}/claim", server.customerClaimCredentialRecovery)
	server.mux.HandleFunc("GET /api/customer/orders", server.customerListOrders)
	server.mux.HandleFunc("GET /api/customer/orders/history", server.customerListOrderHistory)
	server.mux.HandleFunc("GET /api/customer/orders/attention", server.customerListAttentionOrders)
	server.mux.HandleFunc("GET /api/customer/orders/statuses", server.customerPickupOrderStatuses)
	server.mux.HandleFunc("GET /api/customer/ledger", server.customerListLedger)
	server.mux.HandleFunc("POST /api/customer/logout", server.customerLogout)
	server.mux.HandleFunc("GET /api/customer/me", server.customerMe)
	server.mux.HandleFunc("GET /api/customer/local-hub-preview", server.customerLocalHubPreview)
	server.mux.HandleFunc("GET /api/customer/dashboard", server.customerDashboard)
	server.mux.HandleFunc("GET /api/customer/products", server.customerProducts)
	server.mux.HandleFunc("GET /api/customer/balance", server.customerBalance)
	server.mux.HandleFunc("POST /api/customer/redeem", server.customerRedeemCode)
	server.mux.HandleFunc("GET /api/customer/settings", server.customerGetSettings)
	server.mux.HandleFunc("POST /api/customer/settings/evaluate", server.customerEvaluateSettings)
	server.mux.HandleFunc("PUT /api/customer/settings", server.customerPutSettings)
	server.mux.HandleFunc("GET /api/customer/auto-replenish/runs", server.customerListAutoReplenishRuns)
	server.mux.HandleFunc("GET /api/customer/hubs", server.customerListHubs)
	server.mux.HandleFunc("PUT /api/customer/hubs", server.customerUpsertHub)
	server.mux.HandleFunc("DELETE /api/customer/hubs/{id}", server.customerDeleteHub)
	server.mux.HandleFunc("PATCH /api/customer/hubs/{id}/selection", server.customerSetHubSelection)
	server.mux.HandleFunc("POST /api/customer/hubs/{id}/validate", server.customerValidateHub)
	server.mux.HandleFunc("GET /api/customer/hubs/{id}/groups", server.customerHubGroups)
	server.mux.HandleFunc("GET /api/customer/hubs/{id}/proxies", server.customerHubProxies)
	server.mux.HandleFunc("GET /api/customer/hub-status", server.customerHubStatus)
	server.mux.HandleFunc("POST /api/customer/hubs/{id}/status/refresh", server.customerRefreshHubStatus)
	server.mux.HandleFunc("GET /api/customer/api-credentials", server.customerListAPICredentials)
	server.mux.HandleFunc("POST /api/customer/api-credentials", server.customerCreateAPICredential)
	server.mux.HandleFunc("DELETE /api/customer/api-credentials/{id}", server.customerRevokeAPICredential)
	server.mux.HandleFunc("POST /api/supplier/v1/uploads", server.supplierCreateSupplyUpload)
	server.mux.HandleFunc("GET /api/supplier/v1/uploads", server.supplierListSupplyUploads)
	server.mux.HandleFunc("GET /api/supplier/v1/uploads/{id}", server.supplierGetSupplyUpload)
	server.mux.HandleFunc("GET /api/supplier/v1/uploads/{id}/items", server.supplierListSupplyUploadItems)
	server.mux.HandleFunc("GET /api/supplier/v1/stats", server.supplierSupplyStats)
	server.mux.HandleFunc("GET /{$}", server.customerIndex)
	if customerDatabase != nil && localHubPreview == nil {
		server.startWorker(server.runCommerceOutboxWorker)
		server.startWorker(server.runShadowAutoReplenishWorker)
		server.startWorker(server.runPickupFulfillmentWorker)
		server.startWorker(server.runArrivalMailWorker)
		if deliveryWarrantyEnabled() {
			server.startWorker(server.runDeliveryWarrantyWorker)
		}
		if retail401RecoveryEnabled() {
			server.startWorker(server.runRetail401RecoveryWorker)
		}
		server.startWorker(server.runCredentialRepushWorker)
		server.startWorker(server.runPickupPushWorker)
		server.startWorker(server.runHubWorkspaceProbeWorker)
		server.startWorker(server.runCustomerHubStatusWorker)
		server.startWorker(func() {
			ingest := workerCustomers
			if ingest == nil {
				ingest = customers
			}
			ingest.RunSupplyIngestWorkers(workerContext)
			<-workerContext.Done()
		})
	}
	return server, nil
}

func (s *Server) workers() *CustomerRepository {
	if s == nil {
		return nil
	}
	if s.workerCustomers != nil {
		return s.workerCustomers
	}
	return s.customers
}

func (s *Server) startWorker(worker func()) {
	s.workerWait.Add(1)
	go func() {
		defer s.workerWait.Done()
		worker()
	}()
}

// Close stops all background workers and waits until they can no longer touch
// the repository. Callers should close the server before resetting or closing
// its PostgreSQL database.
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.cancelWorkers != nil {
			s.cancelWorkers()
		}
		s.workerWait.Wait()
	})
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/api/customer/") {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Vary", "Cookie, Authorization, X-Customer-Token")
		}
		if strings.HasPrefix(r.URL.Path, "/admin/api/") {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Vary", "Authorization, X-Admin-Token")
		}
		if s.localHubPreview != nil {
			if !localHubPreviewRequestAllowed(r) {
				http.NotFound(w, r)
				return
			}
			if unsafeMethod(r.Method) {
				writeError(w, errors.New("本机 Hub 预览为只读模式"), http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Path != "/" && r.URL.Path != "/api/customer/local-hub-preview" {
				http.NotFound(w, r)
				return
			}
		}
		if unsafeMethod(r.Method) && !sameOriginWrite(r) && customerAPITokenFromRequest(r) == "" && adminAPITokenFromRequest(r) == "" {
			writeError(w, errors.New("跨站写请求被拒绝"), http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/admin/api/") {
			if token := adminAPITokenFromRequest(r); token != "" {
				if s.customers == nil {
					w.Header().Set("WWW-Authenticate", `Bearer realm="admin-api"`)
					http.Error(w, "authentication required", http.StatusUnauthorized)
					return
				}
				actor, err := s.customers.ResolveAdminAPIToken(r.Context(), token, time.Now())
				if err != nil || actor.Scope != adminCredentialScopeAdmin {
					w.Header().Set("WWW-Authenticate", `Bearer realm="admin-api"`)
					http.Error(w, "authentication required", http.StatusUnauthorized)
					return
				}
			} else if !s.auth.authorizeAdminAPI(r) {
				w.Header().Set("WWW-Authenticate", `Basic realm="Codex Flow", charset="UTF-8"`)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
		}
		if isAdminRoute(r.URL.Path) && !strings.HasPrefix(r.URL.Path, "/admin/api/") && !s.auth.authorize(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="Codex Flow", charset="UTF-8"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if shouldRateLimitCustomerPath(r.URL.Path) && r.URL.Path != "/api/customer/register" {
			principal := s.optionalCustomerPrincipal(r)
			if ok, retry := s.apiLimiter.allow(customerAPILimitKey(r, principal), time.Now()); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
				writeError(w, errors.New("请求过于频繁，请稍后再试"), http.StatusTooManyRequests)
				return
			}
		}
		s.mux.ServeHTTP(w, r)
	})
}

func unsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

func sameOriginWrite(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return r.Header.Get("Sec-Fetch-Site") != "cross-site"
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host == r.Host && (parsed.Scheme == "https" || parsed.Scheme == "http")
}

func isAdminRoute(path string) bool {
	return path == "/admin" || strings.HasPrefix(path, "/admin/")
}

func (s *Server) customerIndex(w http.ResponseWriter, _ *http.Request) {
	if s != nil && s.localHubPreview != nil {
		data, err := webAssets.ReadFile("templates/customer.html")
		if err != nil {
			http.Error(w, "customer preview template unavailable", http.StatusInternalServerError)
			return
		}
		data = injectLocalHubPreviewBootstrap(data, s.localHubPreviewToken)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
		return
	}
	s.writeTemplate(w, "templates/customer.html")
}

func injectLocalHubPreviewBootstrap(data []byte, token string) []byte {
	const marker = "<script>"
	const bootstrapTemplate = `<script>(function(){
const nativeFetch=window.fetch.bind(window);
const localPreviewToken=__LOCAL_PREVIEW_TOKEN__;
const localPreviewPromise=nativeFetch('/api/customer/local-hub-preview',{credentials:'omit',headers:{'X-CodexFlow-Local-Preview-Token':localPreviewToken}}).then(function(response){if(!response.ok)throw new Error('local preview snapshot unavailable');return response.json()});
window.fetch=function(input,init){
  const raw=typeof input==='string'?input:(input&&input.url)||'';
  const url=new URL(raw,window.location.href);
  if(!url.pathname.startsWith('/api/customer/')||url.pathname==='/api/customer/local-hub-preview')return nativeFetch(input,init);
  const method=String((init&&init.method)||(input&&typeof input==='object'&&input.method)||'GET').toUpperCase();
  if(method!=='GET'&&method!=='HEAD'&&method!=='OPTIONS'){
    return Promise.resolve(new Response(JSON.stringify({error:'本机 Hub 预览为只读模式'}),{status:405,headers:{'Content-Type':'application/json','Cache-Control':'no-store'}}));
  }
  return localPreviewPromise.then(function(payload){
    let body={};
    if(url.pathname==='/api/customer/dashboard'){
      const defaults={enabled:false,execution_mode:'preview',hub_id:'',target_hub_ids:[],product_code:'',low_watermark:1,target_watermark:4,replenish_limit:10,replenish_minimum:1,replenish_on_eta:true,forecast_lead_minutes:30,projected_interruption_enabled:false,interruption_lead_minutes:10,replenish_on_schedule:false,schedule_interval_minutes:50,schedule_quantity:1};
      const dashboard=payload.dashboard||{};
      body={customer:dashboard.customer||{role:'customer_owner'},wallet:dashboard.wallet||{currency:'CNY',balance_fen:0,held_fen:0,available_fen:0},products:Array.isArray(dashboard.products)?dashboard.products:[],orders:Array.isArray(dashboard.orders)?dashboard.orders:[],ledger:Array.isArray(dashboard.ledger)?dashboard.ledger:[],auto_replenish:Object.assign(defaults, dashboard.auto_replenish||{})};
    }else if(url.pathname==='/api/customer/hubs'){
      const selected=payload.hub_status&&payload.hub_status.selected_hub_id;
      body={hubs:(Array.isArray(payload.hubs)?payload.hubs:[]).map(function(item){return Object.assign({},item,{live_push_enabled:item.hub_id===selected})}),live_push_allowed:false};
    }else if(url.pathname==='/api/customer/hub-status'){
      body=payload.hub_status||{hubs:[],live_read_enabled:false};
    }else if(url.pathname==='/api/customer/api-credentials'){
      body={credentials:[]};
    }else if(url.pathname==='/api/customer/auto-replenish/runs'){
      body={runs:[]};
    }else if(url.pathname==='/api/customer/settings'){
      body=(payload.dashboard&&payload.dashboard.auto_replenish)||{};
    }
    return new Response(JSON.stringify(body),{status:200,headers:{'Content-Type':'application/json'}});
  });
};
window.setInterval(function(){
  document.querySelectorAll('#hub-list input,#hub-add,#hub-select-all,#hub-clear-selection,#refresh-hub-status,.buy-code-action,.redeem-action').forEach(function(node){node.disabled=true;node.hidden=true});
},250);
})();</script>`
	tokenJSON, _ := json.Marshal(token)
	bootstrap := strings.Replace(bootstrapTemplate, "__LOCAL_PREVIEW_TOKEN__", string(tokenJSON), 1)
	return bytes.Replace(data, []byte(marker), []byte(bootstrap+marker), 1)
}

func (s *Server) customerLocalHubPreview(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.localHubPreview == nil || !localHubPreviewRequestAllowed(r) ||
		!localHubPreviewTokenMatches(s.localHubPreviewToken, r.Header.Get(localHubPreviewTokenHeader)) {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, newLocalHubPreviewPayloadV2(*s.localHubPreview), http.StatusOK)
}

func (s *Server) adminIndex(w http.ResponseWriter, _ *http.Request) {
	s.writeTemplate(w, "templates/index.html")
}

func (s *Server) adminDashboardIndex(w http.ResponseWriter, _ *http.Request) {
	s.writeTemplate(w, "templates/admin_dashboard.html")
}

func (s *Server) adminCustomersIndex(w http.ResponseWriter, _ *http.Request) {
	s.writeTemplate(w, "templates/admin_customers.html")
}

func (s *Server) writeTemplate(w http.ResponseWriter, filename string) {
	data, err := webAssets.ReadFile(filename)
	if err != nil {
		http.Error(w, "页面资源不可用", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}

func (s *Server) publicStatus(w http.ResponseWriter, _ *http.Request) {
	payload := map[string]any{
		"status":                      "online",
		"message":                     "公开交付入口在线；加密存储链路已完成验证。",
		"register_email_otp_required": customerRegisterEmailOTPRequired(),
	}
	writeJSON(w, payload, http.StatusOK)
}

func (s *Server) adminRuntimeStatus(w http.ResponseWriter, r *http.Request) {
	payload := map[string]any{
		"status":              "online",
		"worker_breaker_open": workerBreakerOpenNames(),
	}
	unavailable := make([]string, 0, 3)
	if s == nil || s.customers == nil || s.customers.database == nil || s.customers.database.Worker() == nil {
		payload["status"] = "degraded"
		payload["metrics_unavailable"] = []string{"runtime_database"}
		writeJSON(w, payload, http.StatusOK)
		return
	}
	for key, value := range s.customers.database.PoolMetrics() {
		payload[key] = value
	}
	queryCtx, cancel := context.WithTimeout(r.Context(), 750*time.Millisecond)
	defer cancel()
	if held, err := countHeldWorkspaceLeases(queryCtx, s.customers.database.Worker()); err == nil {
		payload["workspace_leases_held"] = held
	} else {
		unavailable = append(unavailable, "workspace_leases_held")
	}
	var running int
	if err := s.customers.database.Worker().QueryRow(queryCtx, `
		SELECT count(*)::int FROM customer_pickup_push_jobs WHERE state='running'`).Scan(&running); err == nil {
		payload["push_jobs_running"] = running
	} else {
		unavailable = append(unavailable, "push_jobs_running")
	}
	if len(unavailable) > 0 {
		payload["status"] = "degraded"
		payload["metrics_unavailable"] = unavailable
	}
	writeJSON(w, payload, http.StatusOK)
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	summary, err := s.store.Summary(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	jobs, err := s.store.ListJobs(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"summary": summary, "jobs": jobs}, http.StatusOK)
}

func (s *Server) accounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.store.ListAccountDetails(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, accounts, http.StatusOK)
}

func (s *Server) importAccounts(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	rawTokens, err := readAccountImportTokens(r)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	parsed, err := ParseAccessTokens(rawTokens)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	type importedAccount struct {
		ID          int64  `json:"id"`
		Email       string `json:"email"`
		WorkspaceID string `json:"workspace_id"`
	}
	accounts := make([]importedAccount, 0, len(parsed))
	ids := make([]int64, 0, len(parsed))
	for _, item := range parsed {
		id, err := s.store.UpsertAccount(r.Context(), item.Email, item.WorkspaceID, item.Token)
		if err != nil {
			writeError(w, err, http.StatusInternalServerError)
			return
		}
		ids = append(ids, id)
		accounts = append(accounts, importedAccount{ID: id, Email: item.Email, WorkspaceID: item.WorkspaceID})
	}
	writeJSON(w, map[string]any{"saved": len(accounts), "ids": ids, "accounts": accounts}, http.StatusCreated)
}

func readAccountImportTokens(r *http.Request) (string, error) {
	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(contentType, "application/json") {
		var payload struct {
			AccessTokens any `json:"access_tokens"`
			Tokens       any `json:"tokens"`
		}
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&payload); err != nil {
			return "", fmt.Errorf("decode account import JSON: %w", err)
		}
		value := payload.AccessTokens
		if value == nil {
			value = payload.Tokens
		}
		switch tokens := value.(type) {
		case string:
			if strings.TrimSpace(tokens) == "" {
				return "", errors.New("access_tokens is required")
			}
			return tokens, nil
		case []any:
			lines := make([]string, 0, len(tokens))
			for index, token := range tokens {
				text, ok := token.(string)
				if !ok || strings.TrimSpace(text) == "" {
					return "", fmt.Errorf("access_tokens[%d] must be a non-empty string", index)
				}
				lines = append(lines, text)
			}
			if len(lines) == 0 {
				return "", errors.New("access_tokens is required")
			}
			return strings.Join(lines, "\n"), nil
		default:
			return "", errors.New("access_tokens must be a string or string array")
		}
	}

	if err := r.ParseMultipartForm(8 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return "", errors.New("account import form is too large or invalid")
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	content := strings.TrimSpace(r.FormValue("access_tokens"))
	file, _, fileErr := r.FormFile("token_file")
	if fileErr == nil {
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 8<<20))
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		content = strings.TrimSpace(string(data))
	} else if !errors.Is(fileErr, http.ErrMissingFile) {
		return "", fmt.Errorf("read token file: %w", fileErr)
	}
	if content == "" {
		return "", errors.New("access_tokens or token_file is required")
	}
	return content, nil
}

func (s *Server) accountDetail(w http.ResponseWriter, r *http.Request) {
	accountID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || accountID <= 0 {
		writeError(w, errors.New("账号 ID 无效"), http.StatusBadRequest)
		return
	}
	profile, err := s.store.GetAccountProfile(r.Context(), accountID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("账号不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, profile, http.StatusOK)
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request) {
	accountID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || accountID <= 0 {
		writeError(w, errors.New("账号 ID 无效"), http.StatusBadRequest)
		return
	}
	if err := s.store.DeleteAccount(r.Context(), accountID); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, errors.New("账号不存在"), http.StatusNotFound)
		} else {
			writeError(w, err, http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, map[string]any{"deleted": 1, "ids": []int64{accountID}}, http.StatusOK)
}

func (s *Server) deleteAccounts(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	accountIDs, err := parseAccountIDs(r.FormValue("account_ids"))
	if err != nil || len(accountIDs) == 0 {
		writeError(w, errors.New("请至少勾选一个账号"), http.StatusBadRequest)
		return
	}
	deleted, err := s.store.DeleteAccounts(r.Context(), accountIDs)
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"deleted": deleted, "requested": len(accountIDs)}, http.StatusOK)
}

func (s *Server) exportSelectedSub2(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	accountIDs, err := parseAccountIDs(r.FormValue("account_ids"))
	if err != nil || len(accountIDs) == 0 {
		writeError(w, errors.New("请至少勾选一个账号"), http.StatusBadRequest)
		return
	}
	accounts, missing, err := s.store.AuthorizedSub2AccountsByIDs(r.Context(), accountIDs)
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	if len(accounts) == 0 {
		writeError(w, errors.New("勾选账号中没有已授权的 sub2 数据"), http.StatusConflict)
		return
	}
	document := Sub2Document{
		Accounts:   accounts,
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Proxies:    []any{},
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="accountflow-redeem-sub2-selected-%s.json"`, time.Now().Format("20060102-150405")))
	w.Header().Set("X-Exported-Count", strconv.Itoa(len(accounts)))
	w.Header().Set("X-Skipped-Count", strconv.Itoa(len(missing)))
	w.WriteHeader(http.StatusOK)
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(document)
}

func (s *Server) exportSelectedSub2ZIP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	accountIDs, err := parseAccountIDs(r.FormValue("account_ids"))
	if err != nil || len(accountIDs) == 0 {
		writeError(w, errors.New("请至少勾选一个账号"), http.StatusBadRequest)
		return
	}
	accounts, missing, err := s.store.AuthorizedSub2AccountsByIDs(r.Context(), accountIDs)
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	if len(accounts) == 0 {
		writeError(w, errors.New("勾选账号中没有已授权的 sub2 数据"), http.StatusConflict)
		return
	}
	document := Sub2Document{Accounts: accounts, ExportedAt: time.Now().UTC().Format(time.RFC3339), Proxies: []any{}}
	payload, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		writeError(w, fmt.Errorf("编码 sub2 导出失败: %w", err), http.StatusInternalServerError)
		return
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	entry, err := writer.Create("sub2.json")
	if err == nil {
		_, err = entry.Write(payload)
	}
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		writeError(w, fmt.Errorf("创建 ZIP 导出失败: %w", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="accountflow-redeem-sub2-%s.zip"`, time.Now().Format("20060102-150405")))
	w.Header().Set("X-Exported-Count", strconv.Itoa(len(accounts)))
	w.Header().Set("X-Skipped-Count", strconv.Itoa(len(missing)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(archive.Bytes())
}

func (s *Server) importMailCredentials(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	content := strings.TrimSpace(r.FormValue("mail_credentials_text"))
	source := "textarea"
	if content == "" {
		path := strings.TrimSpace(r.FormValue("mail_credentials_path"))
		if path == "" {
			writeError(w, errors.New("请粘贴邮箱令牌内容或填写文件路径"), http.StatusBadRequest)
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			writeError(w, fmt.Errorf("读取邮箱令牌文件失败: %w", err), http.StatusBadRequest)
			return
		}
		content = string(data)
		source = path
	}
	credentials, err := ParseMailCredentials(content)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	for _, credential := range credentials {
		if err := s.store.UpsertMailCredential(r.Context(), credential); err != nil {
			writeError(w, err, http.StatusInternalServerError)
			return
		}
	}

	accounts, err := s.store.ListAccountDetails(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	matched := 0
	for _, account := range accounts {
		if account.MailMatched {
			matched++
		}
	}
	writeJSON(w, map[string]any{
		"source":   source,
		"imported": len(credentials),
		"matched":  matched,
	}, http.StatusAccepted)
}

func (s *Server) parents(w http.ResponseWriter, r *http.Request) {
	parents, err := s.store.ListParentAccounts(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, parents, http.StatusOK)
}

func (s *Server) createParents(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	content := strings.TrimSpace(r.FormValue("parent_sessions"))
	source := "textarea"
	file, header, fileErr := r.FormFile("session_file")
	if fileErr == nil {
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 8<<20))
		if err != nil {
			writeError(w, fmt.Errorf("读取母号会话文件失败: %w", err), http.StatusBadRequest)
			return
		}
		content = strings.TrimSpace(string(data))
		source = header.Filename
	} else if !errors.Is(fileErr, http.ErrMissingFile) {
		writeError(w, fmt.Errorf("读取母号会话文件失败: %w", fileErr), http.StatusBadRequest)
		return
	}
	if content == "" {
		content = strings.TrimSpace(r.FormValue("access_tokens"))
	}
	if content == "" {
		writeError(w, errors.New("请选择母号会话 JSON 文件或粘贴会话 JSON"), http.StatusBadRequest)
		return
	}
	parsed, err := ParseParentSessions(content)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	ids := make([]int64, 0, len(parsed))
	for _, item := range parsed {
		id, err := s.store.UpsertParentSession(r.Context(), item.Email, item.Token, item.WorkspaceID)
		if err != nil {
			writeError(w, err, http.StatusInternalServerError)
			return
		}
		ids = append(ids, id)
	}
	writeJSON(w, map[string]any{"saved": len(ids), "bound": len(ids), "ids": ids, "source": source}, http.StatusAccepted)
}

func (s *Server) deleteParent(w http.ResponseWriter, r *http.Request) {
	parentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || parentID <= 0 {
		writeError(w, errors.New("母号 ID 无效"), http.StatusBadRequest)
		return
	}
	parent, err := s.store.ParentAccountByID(r.Context(), parentID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("母号不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	if err := s.store.DeleteParentAccount(r.Context(), parentID); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, errors.New("母号不存在"), http.StatusNotFound)
		} else {
			writeError(w, err, http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, map[string]any{"deleted": true, "id": parentID, "email": parent.Email}, http.StatusOK)
}

func (s *Server) enableParentAutoAuth(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	parentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || parentID <= 0 {
		writeError(w, errors.New("母号 ID 无效"), http.StatusBadRequest)
		return
	}
	workspaceID := strings.TrimSpace(r.FormValue("workspace_id"))
	if !validWorkspaceID(workspaceID) {
		writeError(w, errors.New("Workspace ID 格式无效"), http.StatusBadRequest)
		return
	}
	parent, err := s.store.ParentAccountByID(r.Context(), parentID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("母号不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	httpClient, err := NewHTTPClient("")
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	client := WorkspaceClient{BaseURL: "https://chatgpt.com", HTTP: httpClient}
	if err := client.EnableAutoAuthorization(r.Context(), workspaceID, parent.Token, randomDeviceID()); err != nil {
		writeError(w, err, http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{
		"status":       "enabled",
		"parent_email": parent.Email,
		"workspace_id": workspaceID,
		"message":      "自动授权已开通",
	}, http.StatusOK)
}

func (s *Server) setParentDefaultChatGPTSeat(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	parentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || parentID <= 0 {
		writeError(w, errors.New("母号 ID 无效"), http.StatusBadRequest)
		return
	}
	workspaceID := strings.TrimSpace(r.FormValue("workspace_id"))
	if !validWorkspaceID(workspaceID) {
		writeError(w, errors.New("Workspace ID 格式无效"), http.StatusBadRequest)
		return
	}
	parent, err := s.store.ParentAccountByID(r.Context(), parentID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("母号不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	httpClient, err := NewHTTPClient("")
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	client := WorkspaceClient{BaseURL: "https://chatgpt.com", HTTP: httpClient}
	if err := client.SetDefaultChatGPTSeat(r.Context(), workspaceID, parent.Token, randomDeviceID()); err != nil {
		var workspaceErr *WorkspaceError
		if errors.As(err, &workspaceErr) && workspaceErr.StatusCode >= 400 && workspaceErr.StatusCode < 500 {
			writeError(w, err, workspaceErr.StatusCode)
		} else {
			writeError(w, err, http.StatusBadGateway)
		}
		return
	}
	writeJSON(w, map[string]any{
		"status":       "enabled",
		"parent_email": parent.Email,
		"workspace_id": workspaceID,
		"seat_type":    "default",
		"message":      "默认 ChatGPT 席位已设置",
	}, http.StatusOK)
}

func (s *Server) changeParentChatGPTSeats(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	parentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || parentID <= 0 {
		writeError(w, errors.New("母号 ID 无效"), http.StatusBadRequest)
		return
	}
	workspaceID := strings.TrimSpace(r.FormValue("workspace_id"))
	if !validWorkspaceID(workspaceID) {
		writeError(w, errors.New("Workspace ID 格式无效"), http.StatusBadRequest)
		return
	}
	concurrency, err := boundedInt(defaultValue(r.FormValue("concurrency"), "20"), "席位转换并发数", 1, 50)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	job, err := s.manager.CreateSeatChangeJob(r.Context(), parentID, SeatChangeConfig{
		WorkspaceID: workspaceID,
		Concurrency: concurrency,
		BatchDelay:  200 * time.Millisecond,
	})
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("母号不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, job, http.StatusAccepted)
}

func (s *Server) createJoin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	workspaceID := strings.TrimSpace(r.FormValue("workspace_id"))
	if !validWorkspaceID(workspaceID) {
		writeError(w, errors.New("Workspace ID 格式无效"), http.StatusBadRequest)
		return
	}
	mode := strings.ToLower(strings.TrimSpace(defaultValue(r.FormValue("mode"), joinModeBatch)))
	switch mode {
	case joinModeBatch, joinModeBarrier:
	default:
		writeError(w, errors.New("mode 仅支持 batch 或 barrier"), http.StatusBadRequest)
		return
	}
	maxConcurrency := 200
	if mode == joinModeBarrier {
		maxConcurrency = maxBarrierShots
	}
	concurrency, err := boundedInt(defaultValue(r.FormValue("concurrency"), "5"), "并发数", 1, maxConcurrency)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}

	waitMembership := r.FormValue("wait_membership") == "true"
	timeoutSeconds := 120
	retryAttempts := 0
	if mode == joinModeBatch {
		timeoutSeconds, err = boundedInt(defaultValue(r.FormValue("member_timeout"), "120"), "成员等待时间", 5, 1800)
		if err != nil {
			writeError(w, err, http.StatusBadRequest)
			return
		}
		retryAttempts, err = boundedInt(defaultValue(r.FormValue("retry_attempts"), "3"), "失败重试次数", 0, 20)
		if err != nil {
			writeError(w, err, http.StatusBadRequest)
			return
		}
	} else {
		// barrier: force one-shot semantics regardless of form leftovers
		waitMembership = false
		retryAttempts = 0
		timeoutSeconds = 120
	}

	var accountIDs []int64
	if rawTokens := strings.TrimSpace(r.FormValue("access_tokens")); rawTokens != "" {
		parsed, err := ParseAccessTokens(rawTokens)
		if err != nil {
			writeError(w, err, http.StatusBadRequest)
			return
		}
		for _, item := range parsed {
			id, err := s.store.UpsertAccount(r.Context(), item.Email, item.WorkspaceID, item.Token)
			if err != nil {
				writeError(w, err, http.StatusInternalServerError)
				return
			}
			accountIDs = append(accountIDs, id)
		}
	}
	if r.FormValue("use_stored") == "true" {
		storedIDs, err := s.store.AllAccountIDs(r.Context())
		if err != nil {
			writeError(w, err, http.StatusInternalServerError)
			return
		}
		accountIDs = append(accountIDs, storedIDs...)
	}
	accountIDs = uniqueIDs(accountIDs)
	requestConfig, err := s.store.GetRequestConfig(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	accountIDs = rotateIDs(accountIDs, requestConfig.AssignmentOffset)
	if len(accountIDs) == 0 {
		writeError(w, errors.New("请录入 AT 或选择使用 Redis 中的账号"), http.StatusBadRequest)
		return
	}
	if mode == joinModeBarrier && len(accountIDs) > maxBarrierShots && concurrency > maxBarrierShots {
		concurrency = maxBarrierShots
	}

	var proxyIDs []int64
	if rawProxies := strings.TrimSpace(r.FormValue("proxies_text")); rawProxies != "" {
		proxies, err := ParseProxySeedList(rawProxies)
		if err != nil {
			writeError(w, err, http.StatusBadRequest)
			return
		}
		for _, proxyURL := range proxies {
			id, err := s.store.UpsertProxy(r.Context(), proxyURL)
			if err != nil {
				writeError(w, err, http.StatusInternalServerError)
				return
			}
			proxyIDs = append(proxyIDs, id)
		}
	}
	if r.FormValue("use_stored_proxies") == "true" {
		storedProxyIDs, err := s.store.AllProxyIDs(r.Context())
		if err != nil {
			writeError(w, err, http.StatusInternalServerError)
			return
		}
		proxyIDs = append(proxyIDs, storedProxyIDs...)
	}
	proxyIDs = uniqueIDs(proxyIDs)

	job, err := s.manager.CreateJoinJob(context.Background(), accountIDs, JoinConfig{
		WorkspaceID:      workspaceID,
		ProxyIDs:         proxyIDs,
		Concurrency:      concurrency,
		Mode:             mode,
		WaitMember:       waitMembership,
		MemberTimeout:    time.Duration(timeoutSeconds) * time.Second,
		RetryAttempts:    retryAttempts,
		AssignmentOffset: requestConfig.AssignmentOffset,
		Country:          requestConfig.Country,
		MaxSIDAttempts:   requestConfig.MaxSIDAttempts,
	})
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, job, http.StatusAccepted)
}

func (s *Server) createTeamAuth(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
		return
	}
	workspaceID := strings.TrimSpace(r.FormValue("workspace_id"))
	if !validWorkspaceID(workspaceID) {
		writeError(w, errors.New("Team Workspace ID 格式无效"), http.StatusBadRequest)
		return
	}
	accountIDs, err := parseAccountIDs(r.FormValue("account_ids"))
	if err != nil || len(accountIDs) == 0 {
		writeError(w, errors.New("请至少选择一个已匹配邮箱令牌的账号"), http.StatusBadRequest)
		return
	}
	concurrency, err := boundedInt(defaultValue(r.FormValue("concurrency"), "5"), "授权并发数", 1, 20)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	retries, err := boundedInt(defaultValue(r.FormValue("retries"), "2"), "授权重试次数", 0, 5)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	job, err := s.manager.CreateTeamAuthJob(context.Background(), accountIDs, TeamAuthConfig{
		WorkspaceID: workspaceID,
		Concurrency: concurrency,
		Retries:     retries,
	})
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, job, http.StatusAccepted)
}

func (s *Server) downloadTeamSub2(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.Context(), r.PathValue("id"), false)
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("任务不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	if job.Kind != "team_auth" || job.Status != "succeeded" {
		writeError(w, errors.New("sub2 文件尚未生成"), http.StatusConflict)
		return
	}
	if _, err := os.Stat(job.OutputDir); err != nil {
		writeError(w, errors.New("sub2 文件不存在"), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="team-sub2-%s.json"`, job.ID))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	http.ServeFile(w, r, job.OutputDir)
}

func (s *Server) proxies(w http.ResponseWriter, r *http.Request) {
	proxies, err := s.store.ListProxyDetails(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, proxies, http.StatusOK)
}

func (s *Server) deleteProxy(w http.ResponseWriter, r *http.Request) {
	proxyID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || proxyID <= 0 {
		writeError(w, errors.New("代理 ID 无效"), http.StatusBadRequest)
		return
	}
	if err := s.store.DeleteProxy(r.Context(), proxyID); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, errors.New("代理不存在"), http.StatusNotFound)
		} else {
			writeError(w, err, http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, map[string]any{"deleted": true, "id": proxyID}, http.StatusOK)
}

func (s *Server) importProxies(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		if err != http.ErrNotMultipart {
			writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
			return
		}
		_ = r.ParseForm()
	}
	raw := strings.TrimSpace(r.FormValue("proxies_text"))
	if raw == "" {
		writeError(w, errors.New("请粘贴代理列表"), http.StatusBadRequest)
		return
	}
	parsed, err := ParseProxyList(raw)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	ids := make([]int64, 0, len(parsed))
	for _, proxyURL := range parsed {
		id, err := s.store.UpsertProxy(r.Context(), proxyURL)
		if err != nil {
			writeError(w, err, http.StatusInternalServerError)
			return
		}
		ids = append(ids, id)
	}
	writeJSON(w, map[string]any{"imported": len(ids), "ids": uniqueIDs(ids)}, http.StatusAccepted)
}

func (s *Server) seeds(w http.ResponseWriter, r *http.Request) {
	s.proxies(w, r)
}

func (s *Server) deleteSeed(w http.ResponseWriter, r *http.Request) {
	s.deleteProxy(w, r)
}

func (s *Server) importSeeds(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		if err != http.ErrNotMultipart {
			writeError(w, errors.New("提交数据过大或格式无效"), http.StatusBadRequest)
			return
		}
		_ = r.ParseForm()
	}
	raw := strings.TrimSpace(r.FormValue("seeds_text"))
	if raw == "" {
		raw = strings.TrimSpace(r.FormValue("proxies_text"))
	}
	if raw == "" {
		writeError(w, errors.New("请粘贴 seed 列表"), http.StatusBadRequest)
		return
	}
	parsed, err := ParseProxySeedList(raw)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	ids := make([]int64, 0, len(parsed))
	for _, seedURL := range parsed {
		id, err := s.store.UpsertProxy(r.Context(), seedURL)
		if err != nil {
			writeError(w, err, http.StatusInternalServerError)
			return
		}
		ids = append(ids, id)
	}
	writeJSON(w, map[string]any{"imported": len(ids), "ids": uniqueIDs(ids)}, http.StatusAccepted)
}

func (s *Server) probeSeed(w http.ResponseWriter, r *http.Request) {
	seedID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || seedID <= 0 {
		writeError(w, errors.New("seed ID 无效"), http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeError(w, errors.New("提交格式无效"), http.StatusBadRequest)
		return
	}
	country := normalizeProxyRegion(r.FormValue("country"), "JP")
	seeds, err := s.store.ProxiesByIDs(r.Context(), []int64{seedID})
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	if len(seeds) == 0 {
		writeError(w, errors.New("seed 不存在"), http.StatusNotFound)
		return
	}
	seed, err := ParseProxySeedEntry(seeds[0])
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	session, err := BuildProxySession(seed, country, 10)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	client, err := NewBarrierHTTPClient(session.URL)
	if err != nil {
		writeError(w, err, http.StatusBadGateway)
		return
	}
	deviceID := randomDeviceID()
	probe, err := ProbeChatGPTSurface(r.Context(), client, s.manager.workspaceBaseURL, deviceID)
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadGateway
	}
	errorText := ""
	if err != nil {
		errorText = err.Error()
	}
	writeJSON(w, map[string]any{
		"ok":          err == nil && probe.OK,
		"seed_id":     seedID,
		"country":     country,
		"sid":         session.SID,
		"style":       seed.Style,
		"status_code": probe.StatusCode,
		"risk":        probe.Risk,
		"error":       errorText,
	}, status)
}

func (s *Server) getRequestConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetRequestConfig(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, cfg, http.StatusOK)
}

func (s *Server) saveRequestConfig(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	cfg, err := s.store.GetRequestConfig(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		var patch requestConfigPatch
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&patch); err != nil {
			writeError(w, errors.New("JSON 无效"), http.StatusBadRequest)
			return
		}
		if patch.WorkspaceID != nil {
			cfg.WorkspaceID = strings.TrimSpace(*patch.WorkspaceID)
		}
		if patch.Concurrency != nil {
			cfg.Concurrency = *patch.Concurrency
		}
		if patch.Mode != nil {
			cfg.Mode = strings.TrimSpace(*patch.Mode)
		}
		if patch.ExportFormat != nil {
			cfg.ExportFormat = strings.TrimSpace(*patch.ExportFormat)
		}
		if patch.AutoExtract != nil {
			cfg.AutoExtract = *patch.AutoExtract
		}
		if patch.UseStored != nil {
			cfg.UseStored = *patch.UseStored
		}
		if patch.UseProxies != nil {
			cfg.UseProxies = *patch.UseProxies
		}
		if patch.AssignmentOffset != nil {
			cfg.AssignmentOffset = *patch.AssignmentOffset
		}
		if patch.Country != nil {
			cfg.Country = normalizeProxyRegion(*patch.Country, "JP")
		}
		if patch.MaxSIDAttempts != nil {
			cfg.MaxSIDAttempts = *patch.MaxSIDAttempts
		}
	} else {
		if err := r.ParseMultipartForm(1 << 20); err != nil && err != http.ErrNotMultipart {
			_ = r.ParseForm()
		}
		if values, ok := r.Form["workspace_id"]; ok {
			cfg.WorkspaceID = strings.TrimSpace(values[0])
		}
		if values, ok := r.Form["mode"]; ok {
			cfg.Mode = strings.TrimSpace(values[0])
		}
		if values, ok := r.Form["export_format"]; ok {
			cfg.ExportFormat = strings.TrimSpace(values[0])
		}
		if values, ok := r.Form["concurrency"]; ok {
			n, err := strconv.Atoi(strings.TrimSpace(values[0]))
			if err != nil {
				writeError(w, errors.New("并发数无效"), http.StatusBadRequest)
				return
			}
			cfg.Concurrency = n
		}
		if values, ok := r.Form["auto_extract"]; ok {
			cfg.AutoExtract = values[0] == "true" || values[0] == "1" || values[0] == "on"
		}
		if values, ok := r.Form["use_stored"]; ok {
			cfg.UseStored = values[0] == "true" || values[0] == "1" || values[0] == "on"
		}
		if values, ok := r.Form["use_stored_proxies"]; ok {
			cfg.UseProxies = values[0] == "true" || values[0] == "1" || values[0] == "on"
		}
		if values, ok := r.Form["assignment_offset"]; ok {
			n, err := strconv.Atoi(strings.TrimSpace(values[0]))
			if err != nil {
				writeError(w, errors.New("排布偏移无效"), http.StatusBadRequest)
				return
			}
			cfg.AssignmentOffset = n
		}
		if values, ok := r.Form["country"]; ok {
			cfg.Country = normalizeProxyRegion(values[0], "JP")
		}
		if values, ok := r.Form["max_sid_attempts"]; ok {
			n, err := strconv.Atoi(strings.TrimSpace(values[0]))
			if err != nil {
				writeError(w, errors.New("SID 尝试次数无效"), http.StatusBadRequest)
				return
			}
			cfg.MaxSIDAttempts = n
		}
	}
	if cfg.WorkspaceID != "" && !validWorkspaceID(cfg.WorkspaceID) {
		writeError(w, errors.New("Workspace ID 格式无效"), http.StatusBadRequest)
		return
	}
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode != joinModeBatch && cfg.Mode != joinModeBarrier {
		writeError(w, errors.New("执行模式必须是 batch 或 barrier"), http.StatusBadRequest)
		return
	}
	maxConcurrency := maxBarrierShots
	if cfg.Mode == joinModeBatch {
		maxConcurrency = 200
	}
	if cfg.Concurrency < 1 || cfg.Concurrency > maxConcurrency {
		writeError(w, fmt.Errorf("并发数必须在 1 到 %d 之间", maxConcurrency), http.StatusBadRequest)
		return
	}
	if cfg.ExportFormat != "sub2" && cfg.ExportFormat != "sub2-bundle" {
		writeError(w, errors.New("导出格式无效"), http.StatusBadRequest)
		return
	}
	if cfg.AssignmentOffset < 0 {
		writeError(w, errors.New("排布偏移不能为负数"), http.StatusBadRequest)
		return
	}
	if cfg.Country == "" {
		cfg.Country = "JP"
	}
	if cfg.MaxSIDAttempts < 1 || cfg.MaxSIDAttempts > 20 {
		writeError(w, errors.New("SID 尝试次数必须在 1 到 20 之间"), http.StatusBadRequest)
		return
	}
	cfg.UpdatedAt = nowISO()
	if err := s.store.SaveRequestConfig(r.Context(), cfg); err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, cfg, http.StatusOK)
}

func (s *Server) reshuffleRequestConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.store.GetRequestConfig(r.Context())
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	cfg.AssignmentOffset++
	cfg.UpdatedAt = nowISO()
	if err := s.store.SaveRequestConfig(r.Context(), cfg); err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, cfg, http.StatusOK)
}

func (s *Server) jobResults(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	job, err := s.store.GetJob(r.Context(), jobID, false)
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("任务不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	results, err := s.store.ListJoinResultsByJob(r.Context(), jobID)
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	succeeded, failed, running := 0, 0, 0
	for _, item := range results {
		switch item.Status {
		case "requested", "joined", "succeeded":
			succeeded++
		case "failed":
			failed++
		default:
			running++
		}
	}
	phase := "待命"
	switch job.Status {
	case "queued":
		phase = "排队"
	case "running":
		phase = "执行中"
	case "succeeded":
		phase = "完成"
	case "failed":
		phase = "失败"
	case "cancelled", "interrupted":
		phase = "中断"
	}
	writeJSON(w, map[string]any{
		"job":       job,
		"results":   results,
		"phase":     phase,
		"succeeded": succeeded,
		"failed":    failed,
		"pending":   running,
		"total":     len(results),
		"progress":  fmt.Sprintf("%d/%d", succeeded+failed, max(1, len(results))),
	}, http.StatusOK)
}

func (s *Server) jobDetail(w http.ResponseWriter, r *http.Request) {
	job, err := s.store.GetJob(r.Context(), r.PathValue("id"), true)
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("任务不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, job, http.StatusOK)
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, err := s.store.GetJob(r.Context(), id, false)
	if err != nil {
		writeError(w, errors.New("任务不存在"), http.StatusNotFound)
		return
	}
	s.manager.Cancel(id)
	writeJSON(w, job, http.StatusOK)
}

func validWorkspaceID(value string) bool {
	return regexp.MustCompile(`^[A-Za-z0-9_-]{3,128}$`).MatchString(value)
}

func parseAccountIDs(value string) ([]int64, error) {
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || r == ' ' })
	ids := make([]int64, 0, len(parts))
	for _, part := range parts {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || id <= 0 {
			return nil, errors.New("账号 ID 列表无效")
		}
		ids = append(ids, id)
	}
	return uniqueIDs(ids), nil
}

func boundedInt(value, label string, minimum, maximum int) (int, error) {
	number, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || number < minimum || number > maximum {
		return 0, fmt.Errorf("%s必须在 %d 到 %d 之间", label, minimum, maximum)
	}
	return number, nil
}

func defaultValue(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func uniqueIDs(values []int64) []int64 {
	seen := map[int64]bool{}
	result := make([]int64, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func rotateIDs(values []int64, offset int) []int64 {
	if len(values) < 2 {
		return values
	}
	offset %= len(values)
	if offset < 0 {
		offset += len(values)
	}
	if offset == 0 {
		return values
	}
	rotated := make([]int64, 0, len(values))
	rotated = append(rotated, values[offset:]...)
	return append(rotated, values[:offset]...)
}

func writeJSON(w http.ResponseWriter, value any, status int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, err error, status int) {
	writeErrorContract(w, err, status, "", "", nil)
}

func writeFieldError(w http.ResponseWriter, err error, status int, code, field string) {
	fields := []string{}
	if strings.TrimSpace(field) != "" {
		fields = []string{strings.TrimSpace(field)}
	}
	writeErrorContract(w, err, status, code, field, fields)
}

func writeFieldsError(w http.ResponseWriter, err error, status int, code string, fields ...string) {
	clean := make([]string, 0, len(fields))
	for _, field := range fields {
		if field = strings.TrimSpace(field); field != "" {
			clean = append(clean, field)
		}
	}
	writeErrorContract(w, err, status, code, "", clean)
}

func writeErrorContract(w http.ResponseWriter, err error, status int, code, field string, fields []string) {
	message := "请求失败"
	if err != nil && strings.TrimSpace(err.Error()) != "" {
		message = err.Error()
	}
	if strings.TrimSpace(code) == "" {
		code = apiErrorCode(status, message)
	}
	if fields == nil {
		fields = []string{}
	}
	payload := map[string]any{
		"error":  message, // Backward-compatible human-readable field.
		"code":   code,
		"status": status,
		"fields": fields,
	}
	if strings.TrimSpace(field) != "" {
		payload["field"] = strings.TrimSpace(field)
	}
	if value := strings.TrimSpace(w.Header().Get("Retry-After")); value != "" {
		if seconds, parseErr := strconv.Atoi(value); parseErr == nil && seconds >= 0 {
			payload["retry_after"] = seconds
		}
	}
	writeJSON(w, payload, status)
}

func apiErrorCode(status int, message string) string {
	lower := strings.ToLower(message)
	switch {
	case status == http.StatusUnauthorized:
		return "unauthorized"
	case status == http.StatusForbidden:
		return "forbidden"
	case status == http.StatusNotFound:
		return "not_found"
	case status == http.StatusConflict && strings.Contains(message, "幂等"):
		return "idempotency_conflict"
	case status == http.StatusConflict:
		return "conflict"
	case status == http.StatusPaymentRequired:
		return "insufficient_balance"
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status == http.StatusUnsupportedMediaType:
		return "unsupported_media_type"
	case status == http.StatusBadRequest && strings.Contains(lower, "json"):
		return "invalid_json"
	case status == http.StatusBadRequest:
		return "bad_request"
	case status >= 500:
		return "internal_error"
	default:
		return "error"
	}
}
