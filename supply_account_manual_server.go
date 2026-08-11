package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxManualSupplyAccountJSONBytes = 8 << 20

type supplyAccountTarget struct {
	WorkspaceID string `json:"workspace_id"`
	Email       string `json:"email"`
}

type supplyAccountWorkspaceRequest struct {
	WorkspaceIDs []string              `json:"workspace_ids"`
	Targets      []supplyAccountTarget `json:"targets"`
	Email        string                `json:"email"`
}

type supplyAccountCredentialRequest struct {
	Account json.RawMessage `json:"account"`
	Email   string          `json:"email"`
}

type supplyAccountExistsRequest struct {
	WorkspaceID string `json:"workspace_id"`
	Email       string `json:"email"`
}

func (s *Server) adminListSupplyAccountHealth(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	workspaceIDs := append([]string(nil), r.URL.Query()["workspace_id"]...)
	items, err := s.customers.ListSupplyAccountHealth(r.Context(), actor, workspaceIDs)
	if err != nil {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	writeJSON(w, map[string]any{"accounts": items}, http.StatusOK)
}

func (s *Server) adminScanSupplyAccounts(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	request, ok := decodeManualSupplyAccountJSON[supplyAccountWorkspaceRequest](w, r)
	if !ok {
		return
	}
	accounts, err := s.customers.resolveManualSupplyAccounts(r.Context(), actor, request, true)
	if err != nil {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	if len(accounts) > manualSupplyAccountScanLimit {
		writeFieldError(w, fmt.Errorf("检测单批最多 %d 个账号", manualSupplyAccountScanLimit), http.StatusBadRequest, "supply_scan_account_limit_exceeded", "targets")
		return
	}
	items, err := s.customers.ScanSupplyAccountsLoaded(r.Context(), actor, accounts, time.Now().UTC(), nil, "")
	if err != nil && len(items) == 0 {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	status := http.StatusOK
	partial := false
	if err != nil {
		status = http.StatusMultiStatus
		partial = true
	}
	writeJSON(w, map[string]any{"accounts": items, "partial": partial}, status)
}

func (s *Server) adminUpdateSupplyAccountCredentials(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	workspaceID := strings.TrimSpace(r.PathValue("id"))
	request, ok := decodeManualSupplyAccountJSON[supplyAccountCredentialRequest](w, r)
	if !ok {
		return
	}
	email, err := resolveManualSupplyCredentialEmail(r.URL.Query().Get("email"), request.Email)
	if err != nil {
		writeFieldError(w, errors.New("query email 与 body email 必须一致"), http.StatusBadRequest, "supply_credential_email_conflict", "email")
		return
	}
	accountText := strings.TrimSpace(string(request.Account))
	if workspaceID == "" || accountText == "" || accountText == "null" {
		writeFieldsError(w, errors.New("workspace_id 与 account 修复凭据必填"), http.StatusBadRequest, "supply_credential_fields_required", "workspace_id", "account")
		return
	}
	receipt, err := s.customers.UpdateSupplyAccountCredentials(r.Context(), actor, workspaceID, email, request.Account, time.Now().UTC())
	if err != nil {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	writeJSON(w, map[string]any{"account": receipt}, http.StatusOK)
}

func (s *Server) adminPropagateSupplyAccountCredentials(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	request, ok := decodeManualSupplyAccountJSON[supplyAccountWorkspaceRequest](w, r)
	if !ok {
		return
	}
	accounts, err := s.customers.resolveManualSupplyAccounts(r.Context(), actor, request, true)
	if err != nil {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	if len(accounts) > manualSupplyAccountPropagationLimit {
		writeFieldError(w, fmt.Errorf("推送单批最多 %d 个账号", manualSupplyAccountPropagationLimit), http.StatusBadRequest, "supply_propagation_account_limit_exceeded", "targets")
		return
	}
	items, err := s.customers.PropagateSupplyAccountCredentialsLoaded(r.Context(), actor, accounts, time.Now().UTC(), nil)
	writeSupplyAccountPropagationResponse(w, items, err)
}

func (s *Server) adminSupplyAccountExists(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	var workspaceID, email string
	if r.Method == http.MethodGet {
		workspaceID = strings.TrimSpace(r.URL.Query().Get("workspace_id"))
		email = strings.TrimSpace(r.URL.Query().Get("email"))
	} else {
		request, ok := decodeCustomerJSON[supplyAccountExistsRequest](w, r)
		if !ok {
			return
		}
		workspaceID = strings.TrimSpace(request.WorkspaceID)
		email = strings.TrimSpace(request.Email)
	}
	result, err := s.customers.SupplyAccountExists(r.Context(), actor, workspaceID, email)
	if err != nil {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	writeJSON(w, result, http.StatusOK)
}

func writeSupplyAccountPropagationResponse(w http.ResponseWriter, items []SupplyAccountPropagationResult, err error) {
	if err != nil && len(items) == 0 {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	status := http.StatusOK
	partial := false
	if err != nil {
		status = http.StatusMultiStatus
		partial = true
	}
	writeJSON(w, map[string]any{"accounts": items, "partial": partial}, status)
}

func resolveManualSupplyCredentialEmail(queryEmail, bodyEmail string) (string, error) {
	queryEmail = normalizedEmail(queryEmail)
	bodyEmail = normalizedEmail(bodyEmail)
	if queryEmail != "" && bodyEmail != "" && queryEmail != bodyEmail {
		return "", errors.New("query email and body email must match")
	}
	if queryEmail != "" {
		return queryEmail, nil
	}
	return bodyEmail, nil
}

func decodeManualSupplyAccountJSON[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var value T
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))), "application/json") {
		writeErrorContract(w, errors.New("请求必须使用 JSON"), http.StatusUnsupportedMediaType, "unsupported_media_type", "", nil)
		return value, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxManualSupplyAccountJSONBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		writeManualSupplyAccountJSONError(w, err)
		return value, false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeManualSupplyAccountJSONError(w, err)
		return value, false
	}
	return value, true
}

func writeManualSupplyAccountJSONError(w http.ResponseWriter, err error) {
	var maxBytesError *http.MaxBytesError
	if errors.As(err, &maxBytesError) {
		writeErrorContract(w, fmt.Errorf("账号操作请求体不能超过 %d MiB", maxManualSupplyAccountJSONBytes>>20), http.StatusRequestEntityTooLarge, "supply_request_too_large", "", nil)
		return
	}
	writeErrorContract(w, errors.New("请求 JSON 无效或包含未知字段"), http.StatusBadRequest, "invalid_json", "", nil)
}

func writeSupplyAccountHTTPError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrAdminForbidden):
		writeErrorContract(w, errors.New("当前角色或操作员归属无权执行此账号操作"), http.StatusForbidden, "supply_account_forbidden", "", nil)
	case errors.Is(err, ErrSupplyAccountNotFound), errors.Is(err, ErrNotFound):
		writeFieldsError(w, errors.New("账号不存在，或当前操作员无权查看该 (workspace_id, email)"), http.StatusNotFound, "supply_account_not_found", "workspace_id", "email")
	case errors.Is(err, ErrSupplyAccountNotRepairable):
		writeErrorContract(w, errors.New("仅 unauthorized 账号可更新凭据；推送还要求更新后复检为 healthy"), http.StatusConflict, "supply_account_not_repairable", "", nil)
	case errors.Is(err, ErrCustomerHubLivePushDisabled):
		writeErrorContract(w, errors.New("客户 Hub 实时推送未启用，不能执行 propagate"), http.StatusConflict, "hub_live_push_disabled", "", nil)
	case strings.Contains(strings.ToLower(err.Error()), "workspace_ids"),
		strings.Contains(strings.ToLower(err.Error()), "targets"),
		strings.Contains(strings.ToLower(err.Error()), "workspace_id and account"),
		strings.Contains(strings.ToLower(err.Error()), "email is required"),
		strings.Contains(strings.ToLower(err.Error()), "credential email"),
		strings.Contains(strings.ToLower(err.Error()), "credential workspace"),
		strings.Contains(strings.ToLower(err.Error()), "sub2 json"),
		strings.Contains(strings.ToLower(err.Error()), "cannot exceed"):
		writeFieldsError(w, errors.New("账号请求参数无效，请核对 workspace_id、email、targets 与 Sub2 JSON"), http.StatusBadRequest, "supply_account_request_invalid", "workspace_id", "email", "targets")
	default:
		writeError(w, errors.New("账号健康服务暂时不可用，请稍后重试"), http.StatusServiceUnavailable)
	}
}
