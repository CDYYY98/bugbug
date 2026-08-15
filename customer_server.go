package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const customerSessionCookie = "codexflow_customer_session"

type customerLoginRequest struct {
	Account  string `json:"account"`
	Login    string `json:"login"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

type adminCreateCustomerRequest struct {
	OrganizationName string `json:"organization_name"`
	Email            string `json:"email"`
	DisplayName      string `json:"display_name"`
	Password         string `json:"password"`
}

type customerPickupOrderRequest struct {
	Product           string     `json:"product"`
	Quantity          int        `json:"quantity"`
	ExpiryBucketStart *time.Time `json:"expiry_bucket_start"`
}

type customerAPICredentialRequest struct {
	Label string `json:"label"`
}

type customerSettingsRequest struct {
	Enabled                      *bool   `json:"enabled"`
	ProductCode                  *string `json:"product_code"`
	LowWatermark                 *int    `json:"low_watermark"`
	ReplenishLimit               *int    `json:"replenish_limit"`
	ReplenishMinimum             *int    `json:"replenish_minimum"`
	ReplenishOnETA               *bool   `json:"replenish_on_eta"`
	ForecastLeadMinutes          *int    `json:"forecast_lead_minutes"`
	ProjectedInterruptionEnabled *bool   `json:"projected_interruption_enabled"`
	InterruptionLeadMinutes      *int    `json:"interruption_lead_minutes"`
	UtilizationTriggerEnabled    *bool   `json:"utilization_trigger_enabled"`
	UtilizationThresholdPercent  *int    `json:"utilization_threshold_percent"`
	ReplenishOnSchedule          *bool   `json:"replenish_on_schedule"`
	ScheduleIntervalMinutes      *int    `json:"schedule_interval_minutes"`
	ScheduleQuantity             *int    `json:"schedule_quantity"`
	PollIntervalSeconds          *int    `json:"poll_interval_seconds"`
	ExecutionMode                *string `json:"execution_mode"`
	HubID                        *string `json:"hub_id"`
	LivePush                     *bool   `json:"live_push"`
	TargetWatermark              *int    `json:"target_watermark"`
	CooldownMinutes              *int    `json:"cooldown_minutes"`
	MaxBudgetFen                 *int64  `json:"max_budget_fen"`
	PreferFreshQueue             *bool   `json:"prefer_fresh_queue"`
	FreshWindowMinutes           *int    `json:"fresh_window_minutes"`
	AutoRepushOnCredentialUpdate *bool   `json:"auto_repush_on_credential_update"`
	DeleteCPAOnTTL               *bool   `json:"delete_cpa_on_ttl"`
	DeleteCPAWsOn402             *bool   `json:"delete_cpa_ws_on_402"`
	Sub2ProxyMode                *string `json:"sub2_proxy_mode"`
	Sub2ProxyID                  *int64  `json:"sub2_proxy_id"`
	Sub2ProxyName                *string `json:"sub2_proxy_name"`
	Sub2ProxyURL                 *string `json:"sub2_proxy_url"`
	Sub2ProxyFingerprint         *string `json:"sub2_proxy_fingerprint"`
	TriggerMode                  *string `json:"trigger_mode"`
}

func isOLTPBusy(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "pool exhausted") ||
		(strings.Contains(message, "acquire") && strings.Contains(message, "timeout")) ||
		strings.Contains(message, "conn busy")
}

func (s *Server) guardCustomerOLTP(w http.ResponseWriter, r *http.Request) bool {
	if s == nil || s.customers == nil || s.customers.database == nil || s.customers.database.OLTP() == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), oltpAcquireTimeout())
	conn, err := s.customers.database.OLTP().Acquire(ctx)
	cancel()
	if err != nil {
		writeError(w, errors.New("服务繁忙"), http.StatusServiceUnavailable)
		return false
	}
	conn.Release()
	return true
}

func (s *Server) customerLogin(w http.ResponseWriter, r *http.Request) {
	if !s.requireCustomerRepository(w) {
		return
	}
	if !s.guardCustomerOLTP(w, r) {
		return
	}
	request, ok := decodeCustomerJSON[customerLoginRequest](w, r)
	if !ok {
		return
	}
	account := request.Account
	if account == "" {
		account = request.Login
	}
	if account == "" {
		account = request.Email
	}
	principal, err := s.customers.Authenticate(r.Context(), account, request.Password)
	if err != nil {
		if isOLTPBusy(err) {
			writeError(w, errors.New("服务繁忙"), http.StatusServiceUnavailable)
			return
		}
		failure := classifyCustomerLoginError(err)
		writeFieldError(w, errors.New(failure.Message), failure.Status, failure.Code, failure.Field)
		return
	}
	token, err := s.customers.CreateSession(r.Context(), principal, time.Now())
	if err != nil {
		writeError(w, errors.New("无法创建登录会话"), http.StatusServiceUnavailable)
		return
	}
	setCustomerSessionCookie(w, token, customerSessionLifetime)
	writeJSON(w, map[string]any{"customer": principal, "session": token}, http.StatusOK)
}

func (s *Server) customerLogout(w http.ResponseWriter, r *http.Request) {
	if !s.requireCustomerRepository(w) {
		return
	}
	if token, err := customerSessionToken(r); err == nil {
		if err := s.customers.RevokeSession(r.Context(), token, time.Now()); err != nil {
			writeError(w, errors.New("无法注销会话"), http.StatusServiceUnavailable)
			return
		}
	}
	setCustomerSessionCookie(w, "", -time.Hour)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) customerMe(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	writeJSON(w, map[string]any{"customer": principal}, http.StatusOK)
}

func (s *Server) customerDashboard(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	if !s.guardCustomerOLTP(w, r) {
		return
	}
	dashboard, err := s.customers.Dashboard(r.Context(), principal)
	if err != nil {
		writeError(w, errors.New("客户数据暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, dashboard, http.StatusOK)
}

func (s *Server) customerProducts(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	dashboard, err := s.customers.Dashboard(r.Context(), principal)
	if err != nil {
		writeError(w, errors.New("商品目录暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, dashboard.Products, http.StatusOK)
}

func (s *Server) customerInventory(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	if !s.guardCustomerOLTP(w, r) {
		return
	}
	quantity, err := strconv.Atoi(r.URL.Query().Get("quantity"))
	if err != nil {
		writeError(w, errors.New("数量无效"), http.StatusBadRequest)
		return
	}
	var bucket *time.Time
	if raw := strings.TrimSpace(r.URL.Query().Get("expiry_bucket_start")); raw != "" {
		parsed, parseErr := time.Parse(time.RFC3339, raw)
		if parseErr != nil {
			parsed, parseErr = time.Parse(time.RFC3339Nano, raw)
		}
		if parseErr != nil {
			writeError(w, errors.New("expiry_bucket_start 无效"), http.StatusBadRequest)
			return
		}
		start, _ := bucketBounds(parsed)
		bucket = &start
	}
	rate := 1.0
	if s.customers != nil && s.customers.database != nil && s.customers.database.pool != nil {
		_ = s.customers.database.pool.QueryRow(r.Context(), `SELECT COALESCE(rate::float8, 1) FROM customer_organizations WHERE id=$1`, principal.OrganizationID).Scan(&rate)
	}
	if rate <= 0 {
		rate = 1.0
	}
	product := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("product")))
	now := time.Now()
	cacheKey := inventoryCacheKey(product, quantity, bucket, rate)
	if cached, ok := loadCachedInventory(cacheKey, now); ok {
		writeJSON(w, cached, http.StatusOK)
		return
	}
	result, err, _ := inventorySnapshotFlight.Do(cacheKey, func() (any, error) {
		if cached, ok := loadCachedInventory(cacheKey, time.Now()); ok {
			return cached, nil
		}
		inventory, invErr := s.customers.PickupInventoryEx(r.Context(), product, quantity, bucket, rate, time.Now())
		if invErr != nil {
			return nil, invErr
		}
		rememberInventory(cacheKey, inventory, time.Now())
		return inventory, nil
	})
	if err != nil {
		if isOLTPBusy(err) {
			writeError(w, errors.New("服务繁忙"), http.StatusServiceUnavailable)
			return
		}
		writeError(w, errors.New("商品不可用"), http.StatusNotFound)
		return
	}
	inventory, _ := result.(CustomerPickupInventory)
	writeJSON(w, inventory, http.StatusOK)
}

func (s *Server) customerInventoryShelves(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireCustomerSession(w, r); !ok {
		return
	}
	if !s.guardCustomerOLTP(w, r) {
		return
	}
	product := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("product")))
	if snapshot, ok := loadCachedShelfSnapshot(product, time.Now()); ok {
		writeJSON(w, snapshot, http.StatusOK)
		return
	}
	result, err, _ := shelfSnapshotFlight.Do(product, func() (any, error) {
		if snapshot, ok := loadCachedShelfSnapshot(product, time.Now()); ok {
			return snapshot, nil
		}
		snapshot, err := s.customers.ListInventoryShelves(r.Context(), product, time.Now())
		if err != nil {
			return nil, err
		}
		rememberShelfSnapshot(product, snapshot, time.Now())
		return snapshot, nil
	})
	if err != nil {
		writeError(w, errors.New("商品不可用"), http.StatusNotFound)
		return
	}
	writeJSON(w, result.(CustomerShelfSnapshot), http.StatusOK)
}

func (s *Server) customerCreatePickupOrder(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[customerPickupOrderRequest](w, r)
	if !ok {
		return
	}
	input := CreatePickupOrderInput{
		ProductCode:       request.Product,
		Quantity:          request.Quantity,
		IdempotencyKey:    r.Header.Get("Idempotency-Key"),
		ExpiryBucketStart: request.ExpiryBucketStart,
		Source:            pickupSourceManual,
		ImmediateSlotBuy:  request.ExpiryBucketStart != nil && !request.ExpiryBucketStart.IsZero(),
	}
	// Customer HTTP pickup is always manual slot-buy or fresh reserve.
	// It must not write the auto-replenish hard-clock interval.
	order, err := s.customers.CreatePickupOrderEx(r.Context(), principal, input, time.Now())
	if errors.Is(err, ErrPickupBalance) {
		writeError(w, errors.New("可用余额不足"), http.StatusPaymentRequired)
		return
	}
	if errors.Is(err, ErrPickupIdempotencyConflict) {
		writeError(w, errors.New("幂等键已用于不同订单内容"), http.StatusConflict)
		return
	}
	if errors.Is(err, ErrPickupShelfStock) || errors.Is(err, ErrPickupNotReady) {
		writeError(w, errors.New("所选档位库存不足，请刷新货架后重试"), http.StatusConflict)
		return
	}
	if errors.Is(err, ErrPickupProduct) {
		writeError(w, errors.New("订单参数无效"), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法创建提货订单"), http.StatusServiceUnavailable)
		return
	}
	status := http.StatusCreated
	if order.State == "completed" {
		status = http.StatusOK
	}
	writeJSON(w, order, status)
}

func (s *Server) customerPickupOrder(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	order, err := s.customers.PickupOrder(r.Context(), principal, r.PathValue("id"))
	if errors.Is(err, ErrPickupNotFound) {
		writeError(w, errors.New("订单不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, errors.New("订单数据暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, order, http.StatusOK)
}

func (s *Server) customerTakePickupOrder(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	result, err := s.customers.TakePickupOrder(r.Context(), principal, r.PathValue("id"), time.Now())
	if errors.Is(err, ErrPickupNotFound) {
		writeError(w, errors.New("订单不存在"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrPickupBalance) {
		writeError(w, errors.New("可用余额不足，原锁款可能已过期"), http.StatusPaymentRequired)
		return
	}
	if errors.Is(err, ErrPickupReservationExpired) {
		writeError(w, errors.New("订单锁款已过期，冻结金额已释放，请重新下单"), http.StatusConflict)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	if result.Status == "waiting_inventory" || (result.Status == "ready" && result.Artifact == nil && result.RetryAfterSeconds > 0) {
		writeJSON(w, result, http.StatusAccepted)
		return
	}
	writeJSON(w, result, http.StatusOK)
}

func (s *Server) customerCancelPickupOrder(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	order, err := s.customers.CancelPickupOrder(r.Context(), principal, r.PathValue("id"), time.Now())
	if errors.Is(err, ErrPickupNotFound) {
		writeError(w, errors.New("订单不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, order, http.StatusOK)
}

func (s *Server) customerDownloadPickupOrder(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	format, err := normalizePickupDownloadFormat(r.URL.Query().Get("format"))
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	filename, contentType, payload, err := s.customers.DownloadPickupArtifact(r.Context(), principal, r.PathValue("id"), format, time.Now())
	if errors.Is(err, ErrPickupNotFound) {
		writeError(w, errors.New("订单不存在"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrPickupNotReady) {
		writeError(w, errors.New("订单尚未交付，暂不可下载"), http.StatusConflict)
		return
	}
	if errors.Is(err, ErrPickupArtifact) || errors.Is(err, ErrPickupPushUnsupported) {
		writeError(w, errors.New("该订单没有可用的下载文件"), http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		writeError(w, errors.New("下载文件暂不可用"), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (s *Server) customerPushPickupOrder(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	_, err := s.customers.PickupOrder(r.Context(), principal, r.PathValue("id"))
	if errors.Is(err, ErrPickupNotFound) {
		writeError(w, errors.New("订单不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, errors.New("订单数据暂不可用"), http.StatusServiceUnavailable)
		return
	}
	var request struct {
		HubID string `json:"hub_id"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || strings.TrimSpace(request.HubID) == "" {
		writeError(w, errors.New("请选择要推送的 Hub"), http.StatusBadRequest)
		return
	}
	result, err := s.customers.EnqueuePickupPushJob(r.Context(), principal, r.PathValue("id"), request.HubID, "manual", time.Now())
	if errors.Is(err, ErrPickupNotFound) || errors.Is(err, ErrHubNotFound) {
		writeError(w, errors.New("订单或 Hub 不存在"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrPickupNotReady) {
		writeError(w, errors.New("订单尚未完成，暂不可推送"), http.StatusConflict)
		return
	}
	if errors.Is(err, ErrPickupPushDisabled) {
		writeError(w, errors.New("服务器尚未启用 Hub 出站推送"), http.StatusServiceUnavailable)
		return
	}
	if errors.Is(err, ErrCustomerHubAuth) {
		writeError(w, errors.New("Hub 密钥或账密无效"), http.StatusBadRequest)
		return
	}
	if errors.Is(err, ErrPickupPushUnsupported) || errors.Is(err, ErrCustomerHub) || errors.Is(err, ErrPickupArtifact) {
		writeError(w, errors.New("该订单或 Hub 不支持 Sub2/CPA 推送"), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("推送入队暂时失败"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, result, http.StatusAccepted)
}

func (s *Server) customerRefreshPickupOrderAftercare(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	if !retail401RecoveryEnabled() {
		writeErrorContract(w, errors.New("散户 401 自动补授权未开启"), http.StatusConflict, "retail_401_recovery_disabled", "", nil)
		return
	}
	if ok, retry := s.apiLimiter.allowRetail401Refresh(principal.OrganizationID, time.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeErrorContract(w, errors.New("检查 401 过于频繁，请稍后再试"), http.StatusTooManyRequests, "rate_limited", "", nil)
		return
	}
	order, err := s.customers.RefreshPickupOrderAftercare(r.Context(), principal, r.PathValue("id"), time.Now().UTC(), nil, nil)
	if errors.Is(err, ErrPickupNotFound) {
		writeError(w, errors.New("订单不存在"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrRetail401RecoveryDisabled) {
		writeErrorContract(w, errors.New("散户 401 自动补授权未开启"), http.StatusConflict, "retail_401_recovery_disabled", "", nil)
		return
	}
	if errors.Is(err, ErrRetail401RepairInProgress) {
		writeErrorContract(w, errors.New("该账号正在补授权，请稍后再试"), http.StatusConflict, "retail_401_repair_in_progress", "", nil)
		return
	}
	if errors.Is(err, ErrRetail401OrderExpired) {
		writeErrorContract(w, errors.New("订单交付已过期，不再补授权"), http.StatusConflict, "retail_401_order_expired", "", nil)
		return
	}
	if err != nil {
		writeError(w, errors.New("检查 401 暂时失败"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, order, http.StatusOK)
}

func (s *Server) customerListOrders(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	limit, queryErr := parseCustomerOrderIntQuery(r.URL.Query(), "limit", 50, 1, 100, "invalid_order_limit")
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	cursor, queryErr := parseCustomerOrderCursor(r.URL.Query())
	if queryErr != nil {
		writeCustomerOrderQueryError(w, queryErr)
		return
	}
	page, err := s.customers.ListPickupOrders(r.Context(), principal, limit, cursor)
	if err != nil {
		writeError(w, errors.New("订单列表暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"orders": page.Items, "next_cursor": page.NextCursor, "limit": page.Limit}, http.StatusOK)
}

func (s *Server) customerListLedger(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	page, err := s.customers.ListLedger(r.Context(), principal, limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, errors.New("账本暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"entries": page.Items, "next_cursor": page.NextCursor, "limit": page.Limit}, http.StatusOK)
}

func (s *Server) adminListProducts(w http.ResponseWriter, r *http.Request) {
	if !s.requireCustomerRepository(w) {
		return
	}
	products, err := s.customers.ListAllProducts(r.Context())
	if err != nil {
		writeError(w, errors.New("商品列表暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, products, http.StatusOK)
}

func (s *Server) adminUpsertProduct(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleAdmin) {
		writeErrorContract(w, errors.New("仅 admin 可保存商品"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	request, ok := decodeCustomerJSON[AdminProductInput](w, r)
	if !ok {
		return
	}
	product, err := s.customers.AdminUpsertProduct(r.Context(), actor, request, time.Now())
	if errors.Is(err, ErrProductPriceRequiresPatch) {
		writeFieldError(w, errors.New("已有商品必须通过“编辑价格”并填写原因调价"), http.StatusConflict, "product_price_requires_governed_patch", "price_fen")
		return
	}
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, product, http.StatusOK)
}

func (s *Server) adminUpdateProductPrice(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleAdmin) {
		writeErrorContract(w, errors.New("仅 admin 可调整商品价格"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	request, ok := decodeCustomerJSON[AdminProductPriceInput](w, r)
	if !ok {
		return
	}
	product, err := s.customers.UpdateProductPrice(r.Context(), actor, r.PathValue("code"), request, time.Now())
	switch {
	case errors.Is(err, ErrAdminForbidden):
		writeErrorContract(w, errors.New("仅 admin 可调整商品价格"), http.StatusForbidden, "admin_role_required", "", nil)
	case errors.Is(err, ErrProductNotFound):
		writeFieldError(w, errors.New("商品不存在"), http.StatusNotFound, "product_not_found", "code")
	case errors.Is(err, ErrProductPriceConflict):
		writeFieldError(w, errors.New("商品版本已变化，请刷新后重新确认"), http.StatusConflict, "product_version_conflict", "expected_version")
	case err != nil:
		writeError(w, err, http.StatusBadRequest)
	default:
		writeJSON(w, product, http.StatusOK)
	}
}

func (s *Server) adminTopupWallet(w http.ResponseWriter, r *http.Request) {
	// Compatibility path: create a dual-control request instead of immediate credit.
	s.adminRequestTopup(w, r)
}

func (s *Server) adminDirectTopupWallet(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleAdmin) {
		writeErrorContract(w, errors.New("仅 admin 可直充；普通加款请走双人审批"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	request, ok := decodeCustomerJSON[AdminTopupInput](w, r)
	if !ok {
		return
	}
	wallet, err := s.customers.AdminTopup(r.Context(), request, time.Now())
	if err != nil {
		writeAdminTopupError(w, err)
		return
	}
	_ = s.customers.WriteAdminAudit(r.Context(), actor.Username, "finance.topup.direct", "wallet", request.Account, map[string]any{
		"amount_fen":      request.AmountFen,
		"organization_id": request.OrganizationPublicID,
		"note":            request.Note,
	}, time.Now())
	writeJSON(w, wallet, http.StatusOK)
}

func (s *Server) adminActor(w http.ResponseWriter, r *http.Request) (AdminActor, bool) {
	if !s.requireCustomerRepository(w) {
		return AdminActor{}, false
	}
	if token := adminAPITokenFromRequest(r); token != "" {
		actor, err := s.customers.ResolveAdminAPIToken(r.Context(), token, time.Now())
		if err != nil || actor.Username == "" || actor.Scope != adminCredentialScopeAdmin {
			writeError(w, errors.New("运营身份解析失败"), http.StatusUnauthorized)
			return AdminActor{}, false
		}
		return actor, true
	}
	actor, ok := s.auth.actorFrom(r)
	if !ok || actor.Username == "" {
		writeError(w, errors.New("运营身份解析失败"), http.StatusServiceUnavailable)
		return AdminActor{}, false
	}
	return actor, true
}

type adminMeResponse struct {
	Username  string `json:"username"`
	Role      string `json:"role"`
	CanSupply bool   `json:"can_supply"`
}

func (s *Server) adminMe(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	writeJSON(w, adminMeResponse{
		Username:  actor.Username,
		Role:      strings.ToLower(strings.TrimSpace(actor.Role)),
		CanSupply: actor.can(adminRoleOperator),
	}, http.StatusOK)
}

func (s *Server) adminRequestTopup(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[AdminTopupInput](w, r)
	if !ok {
		return
	}
	approval, err := s.customers.RequestWalletTopup(r.Context(), actor, request, time.Now())
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("当前角色无加款申请权限，需要 operator、finance 或 admin"), http.StatusForbidden, "finance_request_role_required", "", nil)
		return
	}
	if err != nil {
		writeAdminTopupError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"approval": approval,
		"message":  "加款已进入双人审批，需另一 finance/admin 账号 approve 后入账",
	}, http.StatusAccepted)
}

func (s *Server) adminListFinanceApprovals(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleFinance) {
		writeErrorContract(w, errors.New("仅 finance 或 admin 可查看审批队列"), http.StatusForbidden, "finance_role_required", "", nil)
		return
	}
	items, err := s.customers.ListFinanceApprovals(r.Context(), 50)
	if err != nil {
		writeError(w, errors.New("审批列表暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"approvals": items}, http.StatusOK)
}

func (s *Server) adminDecideFinanceApproval(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	var body struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeError(w, errors.New("请求体无效"), http.StatusBadRequest)
		return
	}
	approval, wallet, err := s.customers.DecideFinanceApproval(r.Context(), actor, r.PathValue("id"), body.Decision, body.Note, time.Now())
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("仅 finance 或 admin 可审批加款"), http.StatusForbidden, "finance_role_required", "", nil)
		return
	}
	if errors.Is(err, ErrFinanceSelfApprove) {
		writeErrorContract(w, errors.New("申请人不能审批自己的加款，请由另一 finance/admin 账号处理"), http.StatusConflict, "finance_self_approval_forbidden", "", nil)
		return
	}
	if errors.Is(err, ErrFinanceApprovalNotFound) {
		writeFieldError(w, errors.New("审批单不存在"), http.StatusNotFound, "finance_approval_not_found", "id")
		return
	}
	if err != nil {
		writeErrorContract(w, errors.New("审批决定无效或审批单状态已变化"), http.StatusConflict, "finance_approval_state_conflict", "", nil)
		return
	}
	writeJSON(w, map[string]any{"approval": approval, "wallet": wallet}, http.StatusOK)
}

func (s *Server) adminUpsertOperator(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	var body struct {
		Username string `json:"username"`
		Role     string `json:"role"`
		Password string `json:"password"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := decoder.Decode(&body); err != nil {
		writeError(w, errors.New("请求体无效"), http.StatusBadRequest)
		return
	}
	err := s.customers.UpsertAdminOperator(r.Context(), actor, body.Username, body.Role, body.Password, time.Now())
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("仅 admin 可管理运营账号"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	if err != nil {
		writeFieldsError(w, errors.New("运营账号参数无效：用户名和合法角色必填，密码至少 10 个字节"), http.StatusBadRequest, "admin_operator_fields_invalid", "username", "role", "password")
		return
	}
	writeJSON(w, map[string]any{
		"username": strings.ToLower(strings.TrimSpace(body.Username)),
		"role":     strings.ToLower(strings.TrimSpace(body.Role)),
	}, http.StatusOK)
}

func writeAdminTopupError(w http.ResponseWriter, err error) {
	message := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case strings.Contains(message, "organization_id or account is required"):
		writeFieldsError(w, errors.New("客户账号与组织 public_id 必须且只能填写一个"), http.StatusBadRequest, "topup_target_required", "account", "organization_id")
	case strings.Contains(message, "organization not found"):
		writeFieldError(w, errors.New("未找到该客户组织 public_id"), http.StatusNotFound, "topup_organization_not_found", "organization_id")
	case strings.Contains(message, "account not found"):
		writeFieldError(w, errors.New("未找到该客户账号"), http.StatusNotFound, "topup_account_not_found", "account")
	case strings.Contains(message, "topup amount"):
		writeFieldError(w, errors.New("加款金额必须为 1–100000000 分的整数"), http.StatusBadRequest, "topup_amount_invalid", "amount_fen")
	case strings.Contains(message, "customer email"), strings.Contains(message, "customer account"):
		writeFieldError(w, errors.New("客户账号格式无效"), http.StatusBadRequest, "topup_account_invalid", "account")
	default:
		writeError(w, errors.New("加款请求暂时无法处理，请稍后重试"), http.StatusServiceUnavailable)
	}
}

func (s *Server) adminListOperators(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListAdminOperators(r.Context(), actor)
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("仅 admin 可查看运营账号"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	if err != nil {
		writeError(w, errors.New("运营账号列表暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"operators": items}, http.StatusOK)
}

func (s *Server) adminListAudit(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleAdmin) {
		writeErrorContract(w, errors.New("仅 admin 可查看管理审计"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	items, err := s.customers.ListAdminAudit(r.Context(), 100)
	if err != nil {
		writeError(w, errors.New("审计列表暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"events": items}, http.StatusOK)
}

func (s *Server) adminProcessOutbox(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleAdmin) {
		writeErrorContract(w, errors.New("仅 admin 可处理 Commerce Outbox"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	processed := 0
	var lastErr error
	for i := 0; i < 20; i++ {
		ok, err := s.customers.ProcessCommerceOutboxOnce(r.Context(), time.Now())
		if err != nil {
			lastErr = err
			break
		}
		if !ok {
			break
		}
		processed++
	}
	payload := map[string]any{"processed": processed}
	if lastErr != nil {
		payload["error"] = "Outbox 已处理部分事件，后续事件暂时失败，请查看服务端日志后重试"
		payload["code"] = "outbox_partial_failure"
		payload["status"] = http.StatusMultiStatus
		payload["fields"] = []string{}
		writeJSON(w, payload, http.StatusMultiStatus)
		return
	}
	writeJSON(w, payload, http.StatusOK)
}

func (s *Server) adminListAPIKeys(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListAdminAPICredentials(r.Context(), actor)
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("仅 admin 可查看 Admin API Key"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	if err != nil {
		writeError(w, errors.New("Admin API Key 列表暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"keys": items}, http.StatusOK)
}

func (s *Server) adminCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	var body struct {
		OperatorUsername string `json:"operator_username"`
		KeyName          string `json:"key_name"`
		Label            string `json:"label"`
		Role             string `json:"role"`
		Scope            string `json:"scope"`
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := decoder.Decode(&body); err != nil {
		writeError(w, errors.New("请求体无效"), http.StatusBadRequest)
		return
	}
	keyName, err := normalizeAdminAPIKeyName(body.KeyName, body.Label)
	if err != nil {
		writeFieldError(w, errors.New("Admin API Key 名称必填、最多 80 个字符且不能包含控制字符"), http.StatusBadRequest, "admin_key_name_invalid", "key_name")
		return
	}
	created, err := s.customers.CreateAdminAPICredential(r.Context(), actor, body.OperatorUsername, keyName, body.Role, body.Scope, time.Now())
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("仅 admin 可创建或轮换 Admin API Key"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	if errors.Is(err, ErrAdminAPICredential) {
		writeFieldsError(w, errors.New("Admin API Key 参数无效：请确认操作员已启用、Key 角色不高于操作员角色且 scope/role 匹配"), http.StatusBadRequest, "admin_key_parameters_invalid", "operator_username", "role", "scope")
		return
	}
	if err != nil {
		writeError(w, errors.New("无法创建 Admin API Key"), http.StatusServiceUnavailable)
		return
	}
	_ = s.customers.WriteAdminAudit(r.Context(), actor.Username, "admin_api_key.create", "admin_api_credentials", created.ID, map[string]any{
		"key_name":          created.KeyName,
		"label":             created.Label,
		"role":              created.Role,
		"scope":             created.Scope,
		"operator_username": created.OperatorUsername,
		"created_by":        created.CreatedBy,
		"prefix":            created.Prefix,
	}, time.Now())
	writeJSON(w, created, http.StatusCreated)
}

func (s *Server) adminRevokeAPIKey(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	credentialID := r.PathValue("id")
	if err := s.customers.RevokeAdminAPICredential(r.Context(), actor, credentialID, time.Now()); err != nil {
		if errors.Is(err, ErrAdminForbidden) {
			writeErrorContract(w, errors.New("仅 admin 可撤销 Admin API Key"), http.StatusForbidden, "admin_role_required", "", nil)
			return
		}
		if errors.Is(err, ErrAdminAPICredential) {
			writeFieldError(w, errors.New("Admin API Key 不存在或已撤销"), http.StatusNotFound, "admin_key_not_found", "id")
			return
		}
		writeError(w, errors.New("无法撤销 Admin API Key"), http.StatusServiceUnavailable)
		return
	}
	_ = s.customers.WriteAdminAudit(r.Context(), actor.Username, "admin_api_key.revoke", "admin_api_credentials", credentialID, nil, time.Now())
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminSeedInventory(w http.ResponseWriter, r *http.Request) {
	writeError(w, errors.New("测试库存注入接口已停用；owned.invalid 占位库存不可交付，请通过账号供货上传真实 team-sub2 JSON"), http.StatusGone)
}

func (s *Server) adminCreateCustomer(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleAdmin) {
		writeErrorContract(w, errors.New("仅 admin 可开通客户组织"), http.StatusForbidden, "admin_role_required", "", nil)
		return
	}
	request, ok := decodeCustomerJSON[adminCreateCustomerRequest](w, r)
	if !ok {
		return
	}
	principal, err := s.customers.CreateCustomer(r.Context(), CreateCustomerInput{
		OrganizationName: request.OrganizationName,
		Email:            request.Email,
		DisplayName:      request.DisplayName,
		Password:         request.Password,
	}, time.Now())
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			writeFieldError(w, errors.New("该客户邮箱或登录账号已存在"), http.StatusConflict, "customer_already_exists", "email")
			return
		}
		if errors.Is(err, ErrWeakPassword) {
			writeFieldError(w, errors.New("客户密码必须为 8–72 个 UTF-8 字节，不要求字符组合"), http.StatusBadRequest, "customer_password_invalid", "password")
			return
		}
		message := strings.ToLower(strings.TrimSpace(err.Error()))
		switch {
		case strings.Contains(message, "customer email"):
			writeFieldError(w, errors.New("客户邮箱格式无效"), http.StatusBadRequest, "customer_email_invalid", "email")
		case strings.Contains(message, "organization and display"):
			writeFieldsError(w, errors.New("组织名称和显示名必填且最多 120 个字符"), http.StatusBadRequest, "customer_names_invalid", "organization_name", "display_name")
		default:
			writeError(w, errors.New("客户创建暂时无法完成，请稍后重试"), http.StatusServiceUnavailable)
		}
		return
	}
	writeJSON(w, map[string]any{"customer": principal}, http.StatusCreated)
}

func (s *Server) customerBalance(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	dashboard, err := s.customers.Dashboard(r.Context(), principal)
	if err != nil {
		writeError(w, errors.New("余额暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, dashboard.Wallet, http.StatusOK)
}

func (s *Server) customerGetSettings(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	settings, err := s.customers.AutoReplenishSettings(r.Context(), principal, time.Now())
	if err != nil {
		writeError(w, errors.New("策略暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, settings, http.StatusOK)
}

func (s *Server) customerPutSettings(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[customerSettingsRequest](w, r)
	if !ok {
		return
	}
	saved, err := s.customers.updateAutoReplenishSettings(r.Context(), principal, time.Now(), func(current *CustomerAutoReplenishSettings) error {
		applyCustomerSettingsPatch(current, request)
		return nil
	})
	if errors.Is(err, ErrCustomerSettings) {
		writeError(w, errors.New("策略参数无效：启用时需选择商品、至少一种触发方式、至少一个 Hub 推送目标并配置预算"), http.StatusBadRequest)
		return
	}
	if errors.Is(err, ErrCustomerSub2Proxy) {
		writeError(w, errors.New("Sub2API 代理配置无效，请重新选择代理或检查代理地址"), http.StatusBadRequest)
		return
	}
	if errors.Is(err, ErrCustomerHubLivePushDisabled) {
		writeError(w, errors.New("服务器尚未开启 Hub 出站，无法保存代理配置"), http.StatusConflict)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法保存策略"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, saved, http.StatusOK)
}

// applyCustomerSettingsPatch overlays a customer request onto an existing
// policy. Both persistence and draft-only preview use this exact merge so a
// preview cannot disagree with what the Save button would later write.
func applyCustomerSettingsPatch(current *CustomerAutoReplenishSettings, request customerSettingsRequest) {
	if current == nil {
		return
	}
	// trigger_mode is returned for legacy clients only. New independent
	// switches must not inherit a stale mode from a prior GET response.
	current.TriggerMode = ""
	if request.Enabled != nil {
		current.Enabled = *request.Enabled
	}
	if request.ProductCode != nil {
		current.ProductCode = *request.ProductCode
	}
	if request.LowWatermark != nil {
		current.LowWatermark = *request.LowWatermark
	}
	if request.ReplenishLimit != nil {
		current.ReplenishLimit = *request.ReplenishLimit
	}
	if request.ReplenishMinimum != nil {
		current.ReplenishMinimum = *request.ReplenishMinimum
	}
	if request.ReplenishOnETA != nil {
		current.ReplenishOnETA = *request.ReplenishOnETA
		if request.ProjectedInterruptionEnabled == nil {
			current.ProjectedInterruptionEnabled = *request.ReplenishOnETA
		}
	}
	if request.ForecastLeadMinutes != nil {
		current.ForecastLeadMinutes = *request.ForecastLeadMinutes
		if request.InterruptionLeadMinutes == nil {
			current.InterruptionLeadMinutes = *request.ForecastLeadMinutes
		}
	}
	if request.ProjectedInterruptionEnabled != nil {
		current.ProjectedInterruptionEnabled = *request.ProjectedInterruptionEnabled
		if request.ReplenishOnETA == nil {
			current.ReplenishOnETA = *request.ProjectedInterruptionEnabled
		}
	}
	if request.InterruptionLeadMinutes != nil {
		current.InterruptionLeadMinutes = *request.InterruptionLeadMinutes
		if request.ForecastLeadMinutes == nil {
			current.ForecastLeadMinutes = *request.InterruptionLeadMinutes
		}
	}
	if request.UtilizationTriggerEnabled != nil {
		current.UtilizationTriggerEnabled = *request.UtilizationTriggerEnabled
	}
	if request.UtilizationThresholdPercent != nil {
		current.UtilizationThresholdPercent = *request.UtilizationThresholdPercent
	}
	if request.ReplenishOnSchedule != nil {
		current.ReplenishOnSchedule = *request.ReplenishOnSchedule
	}
	if request.ScheduleIntervalMinutes != nil {
		current.ScheduleIntervalMinutes = *request.ScheduleIntervalMinutes
	}
	if request.ScheduleQuantity != nil {
		current.ScheduleQuantity = *request.ScheduleQuantity
	}
	if request.PollIntervalSeconds != nil {
		current.PollIntervalSeconds = *request.PollIntervalSeconds
	}
	if request.ExecutionMode != nil {
		current.ExecutionMode = *request.ExecutionMode
	}
	if request.HubID != nil {
		current.HubID = *request.HubID
	}
	if request.LivePush != nil {
		current.LivePush = *request.LivePush
	}
	if request.TargetWatermark != nil {
		current.TargetWatermark = *request.TargetWatermark
	}
	if request.CooldownMinutes != nil {
		current.CooldownMinutes = *request.CooldownMinutes
	}
	if request.MaxBudgetFen != nil {
		current.MaxBudgetFen = *request.MaxBudgetFen
	}
	if request.PreferFreshQueue != nil {
		current.PreferFreshQueue = *request.PreferFreshQueue
	}
	if request.FreshWindowMinutes != nil {
		current.FreshWindowMinutes = *request.FreshWindowMinutes
	}
	if request.AutoRepushOnCredentialUpdate != nil {
		current.AutoRepushOnCredentialUpdate = *request.AutoRepushOnCredentialUpdate
	}
	if request.DeleteCPAOnTTL != nil {
		current.DeleteCPAOnTTL = *request.DeleteCPAOnTTL
	}
	if request.DeleteCPAWsOn402 != nil {
		current.DeleteCPAWsOn402 = *request.DeleteCPAWsOn402
	}
	if request.Sub2ProxyMode != nil {
		current.Sub2ProxyMode = *request.Sub2ProxyMode
	}
	if request.Sub2ProxyID != nil {
		current.Sub2ProxyID = request.Sub2ProxyID
	}
	if request.Sub2ProxyName != nil {
		current.Sub2ProxyName = *request.Sub2ProxyName
	}
	if request.Sub2ProxyURL != nil {
		current.Sub2ProxyURL = *request.Sub2ProxyURL
	}
	if request.Sub2ProxyFingerprint != nil {
		current.Sub2ProxyFingerprint = *request.Sub2ProxyFingerprint
	}
	if request.TriggerMode != nil {
		// Actual legacy clients retain their existing behavior. The new UI does
		// not send this field at all.
		current.TriggerMode = *request.TriggerMode
	}
}

// applyCustomerPreviewRuntime retains runtime state which normalize deliberately
// omits. When the draft changes timed-cycle inputs, mirror the save path by
// starting a fresh slot after a complete interval rather than making it due now.
func applyCustomerPreviewRuntime(draft *CustomerAutoReplenishSettings, current CustomerAutoReplenishSettings, now time.Time) {
	if draft == nil {
		return
	}
	draft.TargetHubIDs = append([]string(nil), current.TargetHubIDs...)
	draft.LastExecutionAt = current.LastExecutionAt
	draft.LastHubAvailable = current.LastHubAvailable
	draft.LastOrderID = current.LastOrderID
	draft.LastError = current.LastError
	draft.LastEvaluatedAt = current.LastEvaluatedAt
	draft.NextEvaluationAt = current.NextEvaluationAt

	resetSchedule := current.Enabled != draft.Enabled ||
		current.ProductCode != draft.ProductCode ||
		current.HubID != draft.HubID ||
		current.ReplenishOnSchedule != draft.ReplenishOnSchedule ||
		current.ScheduleIntervalMinutes != draft.ScheduleIntervalMinutes ||
		current.ScheduleQuantity != draft.ScheduleQuantity
	if draft.ReplenishOnSchedule && resetSchedule {
		dueAt := now.UTC().Add(time.Duration(draft.ScheduleIntervalMinutes) * time.Minute)
		draft.NextScheduleAt = &dueAt
		draft.ScheduleCycleStartedAt = nil
		draft.ScheduleRemaining = 0
		return
	}
	draft.NextScheduleAt = current.NextScheduleAt
	draft.ScheduleCycleStartedAt = current.ScheduleCycleStartedAt
	draft.ScheduleRemaining = current.ScheduleRemaining
}

func (s *Server) customerListAPICredentials(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListAPICredentials(r.Context(), principal)
	if err != nil {
		writeError(w, errors.New("API 凭据暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"credentials": items}, http.StatusOK)
}

func (s *Server) customerCreateAPICredential(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[customerAPICredentialRequest](w, r)
	if !ok {
		return
	}
	created, err := s.customers.CreateAPICredential(r.Context(), principal, request.Label, time.Now())
	if errors.Is(err, ErrCustomerAPICredential) {
		writeError(w, errors.New("凭据参数无效"), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法创建 API 凭据"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, created, http.StatusCreated)
}

func (s *Server) customerRevokeAPICredential(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	if err := s.customers.RevokeAPICredential(r.Context(), principal, r.PathValue("id"), time.Now()); err != nil {
		if errors.Is(err, ErrCustomerAPICredential) {
			writeError(w, errors.New("凭据不存在或已撤销"), http.StatusNotFound)
			return
		}
		writeError(w, errors.New("无法撤销 API 凭据"), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) optionalCustomerPrincipal(r *http.Request) CustomerPrincipal {
	if s == nil || s.customers == nil {
		return CustomerPrincipal{}
	}
	if apiToken := customerAPITokenFromRequest(r); apiToken != "" {
		principal, err := s.customers.PrincipalFromAPIToken(r.Context(), apiToken, time.Now())
		if err == nil {
			return principal
		}
	}
	token, err := customerSessionToken(r)
	if err != nil {
		return CustomerPrincipal{}
	}
	principal, err := s.customers.PrincipalFromSession(r.Context(), token, time.Now())
	if err != nil {
		return CustomerPrincipal{}
	}
	return principal
}

func (s *Server) customerEvaluateSettings(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[customerSettingsRequest](w, r)
	if !ok {
		return
	}
	now := time.Now()
	current, err := s.customers.AutoReplenishSettings(r.Context(), principal, now)
	if err != nil {
		writeError(w, errors.New("策略暂不可用"), http.StatusServiceUnavailable)
		return
	}
	applyCustomerSettingsPatch(&current, request)
	draft, err := normalizeAutoReplenishSettings(current, now)
	if errors.Is(err, ErrCustomerSettings) {
		writeError(w, errors.New("策略参数无效，无法测试当前草稿"), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("策略草稿暂不可用"), http.StatusServiceUnavailable)
		return
	}
	applyCustomerPreviewRuntime(&draft, current, now)
	// This path is intentionally draft-only: no SaveAutoReplenishSettings call,
	// no policy activation, no run creation, and no wallet mutation.
	result, err := s.customers.evaluateAutoReplenishPreviewWithSettings(r.Context(), principal, draft, now, nil)
	if err != nil {
		writeError(w, errors.New("策略评估暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, result, http.StatusOK)
}

func (s *Server) customerListAutoReplenishRuns(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			writeError(w, errors.New("limit 必须在 1 到 100 之间"), http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	runs, err := s.customers.ListAutoReplenishRuns(r.Context(), principal, limit)
	if err != nil {
		writeError(w, errors.New("自动补池运行记录暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"runs": runs}, http.StatusOK)
}

func (s *Server) adminEvaluateAutoReplenish(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.adminActor(w, r); !ok {
		return
	}
	items, err := s.customers.EvaluateAllAutoReplenishPreview(r.Context(), time.Now(), 50, nil)
	if err != nil {
		writeError(w, errors.New("影子评估暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"evaluations": items, "execution_mode": "preview"}, http.StatusOK)
}

func (s *Server) requireCustomerSession(w http.ResponseWriter, r *http.Request) (CustomerPrincipal, bool) {
	if !s.requireCustomerRepository(w) {
		return CustomerPrincipal{}, false
	}
	if apiToken := customerAPITokenFromRequest(r); apiToken != "" {
		principal, err := s.customers.PrincipalFromAPIToken(r.Context(), apiToken, time.Now())
		if err != nil {
			if errors.Is(err, ErrCustomerUnauthenticated) {
				writeError(w, errors.New("API Token 无效或已过期"), http.StatusUnauthorized)
				return CustomerPrincipal{}, false
			}
			writeError(w, errors.New("API 鉴权暂不可用"), http.StatusServiceUnavailable)
			return CustomerPrincipal{}, false
		}
		return principal, true
	}
	token, err := customerSessionToken(r)
	if err != nil {
		writeError(w, errors.New("请先登录"), http.StatusUnauthorized)
		return CustomerPrincipal{}, false
	}
	principal, err := s.customers.PrincipalFromSession(r.Context(), token, time.Now())
	if err != nil {
		if errors.Is(err, ErrCustomerUnauthenticated) {
			// Do not clear the cookie here. A late 401 from page-load dashboard
			// would overwrite a cookie just set by login/reset.
			writeError(w, errors.New("请先登录"), http.StatusUnauthorized)
			return CustomerPrincipal{}, false
		}
		writeError(w, errors.New("客户会话暂不可用"), http.StatusServiceUnavailable)
		return CustomerPrincipal{}, false
	}
	setCustomerSessionCookie(w, token, customerSessionLifetime)
	return principal, true
}

func (s *Server) requireCustomerRepository(w http.ResponseWriter) bool {
	if s.customers == nil {
		writeError(w, errors.New("客户门户尚未初始化：进程未加载 CODEXFLOW_DATABASE_URL"), http.StatusServiceUnavailable)
		return false
	}
	return true
}

func decodeCustomerJSON[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var value T
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeError(w, errors.New("请求必须使用 JSON"), http.StatusUnsupportedMediaType)
		return value, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		writeError(w, errors.New("请求数据无效"), http.StatusBadRequest)
		return value, false
	}
	return value, true
}

func customerSessionToken(r *http.Request) (string, error) {
	if value := strings.TrimSpace(r.Header.Get("X-Customer-Session")); value != "" {
		return value, nil
	}
	cookie, err := r.Cookie(customerSessionCookie)
	if err != nil || cookie.Value == "" {
		return "", ErrCustomerUnauthenticated
	}
	return cookie.Value, nil
}

func customerAPITokenFromRequest(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("X-Customer-Token")); value != "" {
		return value
	}
	authorization := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authorization) >= 7 && strings.EqualFold(authorization[:7], "Bearer ") {
		return strings.TrimSpace(authorization[7:])
	}
	return ""
}

func setCustomerSessionCookie(w http.ResponseWriter, value string, lifetime time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     customerSessionCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   int(lifetime.Seconds()),
		Expires:  time.Now().Add(lifetime),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}
