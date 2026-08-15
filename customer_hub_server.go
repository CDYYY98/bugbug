package main

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	customerHubStatusRefreshLimit  = 4
	customerHubStatusRefreshWindow = time.Minute
)

type customerHubSelectionRequest struct {
	Selected *bool `json:"selected"`
}

func customerHubManager(principal CustomerPrincipal) bool {
	return principal.Role == "customer_owner" || principal.Role == "customer_operator"
}

func (s *Server) requireCustomerHubManager(w http.ResponseWriter, r *http.Request) (CustomerPrincipal, bool) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return CustomerPrincipal{}, false
	}
	if !customerHubManager(principal) {
		writeError(w, errors.New("当前账号无权管理 Hub 配置"), http.StatusForbidden)
		return CustomerPrincipal{}, false
	}
	return principal, true
}

func (s *Server) customerListHubs(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListHubConnections(r.Context(), principal)
	if err != nil {
		writeError(w, errors.New("Hub 配置暂不可用"), http.StatusServiceUnavailable)
		return
	}
	note := "密钥仅密存；live 推送默认关闭。validate 只做本地校验。"
	if customerHubLiveAllowed() {
		note = "live Hub 出站已启用；validate / groups 会调用客户 Hub，推送由受控 adapter 使用同一契约。"
	}
	writeJSON(w, map[string]any{
		"hubs":              items,
		"live_push_allowed": customerHubLiveAllowed(),
		"note":              note,
	}, http.StatusOK)
}

func (s *Server) customerUpsertHub(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[CustomerHubUpsertInput](w, r)
	if !ok {
		return
	}
	item, err := s.customers.UpsertHubConnection(r.Context(), principal, request, time.Now())
	if errors.Is(err, ErrCustomerHubLivePushDisabled) {
		writeError(w, errors.New("服务器尚未开启 Hub 出站推送，不能启用客户推送开关"), http.StatusConflict)
		return
	}
	if errors.Is(err, ErrCustomerHub) || (err != nil && (strings.Contains(err.Error(), "HTTPS") || strings.Contains(err.Error(), "base_url") || strings.Contains(err.Error(), "hub"))) {
		msg := "Hub 配置无效：需要 http:// 或 https:// base_url，类型为 sub2api 或 cpa"
		writeError(w, errors.New(msg), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法保存 Hub 配置"), http.StatusServiceUnavailable)
		return
	}
	if item.HubType == "sub2api" && item.LivePushEnabled && customerHubLiveAllowed() {
		if ensured, ensureErr := s.customers.EnsureHubMonitorGroup(r.Context(), principal, item.PublicID, nil); ensureErr == nil {
			item = ensured
		} else {
			item.LastValidationNote = "monitor group ensure failed: " + ensureErr.Error()
		}
	}
	writeJSON(w, item, http.StatusOK)
}

func (s *Server) customerDeleteHub(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	if err := s.customers.DeleteHubConnection(r.Context(), principal, r.PathValue("id"), time.Now()); err != nil {
		switch {
		case errors.Is(err, ErrHubNotFound):
			writeError(w, errors.New("Hub 配置不存在"), http.StatusNotFound)
		case errors.Is(err, ErrCustomerHubInUse):
			writeErrorContract(w, errors.New("该 Hub 已有业务记录或重试任务，暂不能删除；请先完成或迁移相关业务"), http.StatusConflict, "hub_in_use", "", nil)
		default:
			log.Printf("customer Hub delete failed org=%s hub=%s: %v", principal.OrganizationID, r.PathValue("id"), err)
			writeError(w, errors.New("无法删除 Hub 配置"), http.StatusServiceUnavailable)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) customerSetHubSelection(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	request, ok := decodeCustomerJSON[customerHubSelectionRequest](w, r)
	if !ok {
		return
	}
	if request.Selected == nil {
		writeError(w, errors.New("selected 为必填布尔值"), http.StatusBadRequest)
		return
	}
	item, err := s.customers.SetHubLivePushEnabled(r.Context(), principal, r.PathValue("id"), *request.Selected, time.Now())
	if errors.Is(err, ErrHubNotFound) {
		writeError(w, errors.New("Hub 配置不存在"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrCustomerHubLivePushDisabled) {
		writeError(w, errors.New("服务器尚未开启 Hub 出站推送，不能选择该 Hub"), http.StatusConflict)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法更新 Hub 选择状态"), http.StatusServiceUnavailable)
		return
	}
	if item.HubType == "sub2api" && item.LivePushEnabled && customerHubLiveAllowed() {
		if ensured, ensureErr := s.customers.EnsureHubMonitorGroup(r.Context(), principal, item.PublicID, nil); ensureErr == nil {
			item = ensured
		} else {
			item.LastValidationNote = "monitor group ensure failed: " + ensureErr.Error()
		}
	}
	writeJSON(w, item, http.StatusOK)
}

func (s *Server) customerValidateHub(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	var item CustomerHubConnection
	var probe CustomerHubProbeResult
	var err error
	if customerHubLiveAllowed() {
		item, probe, err = s.customers.ValidateHubConnectionLive(r.Context(), principal, r.PathValue("id"), time.Now(), nil)
	} else {
		item, err = s.customers.ValidateHubConnection(r.Context(), principal, r.PathValue("id"), time.Now())
	}
	if errors.Is(err, ErrHubNotFound) {
		writeError(w, errors.New("Hub 配置不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法校验 Hub 配置"), http.StatusServiceUnavailable)
		return
	}
	status := http.StatusOK
	if customerHubLiveAllowed() {
		status = customerHubProbeHTTPStatus(probe)
	} else if item.LastValidationStatus == "invalid" {
		status = http.StatusBadRequest
	} else if item.LastValidationStatus == "uncertain" {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, item, status)
}

func (s *Server) customerHubGroups(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	if !customerHubLiveAllowed() {
		writeJSON(w, map[string]any{
			"groups": []CustomerHubGroup{},
			"status": "disabled",
			"note":   "live Hub 出站未启用；请先手动填写分组 ID。",
		}, http.StatusOK)
		return
	}
	probe, err := s.customers.ListHubGroupsLive(r.Context(), principal, r.PathValue("id"), nil)
	if errors.Is(err, ErrHubNotFound) {
		writeError(w, errors.New("Hub 配置不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法读取 Hub 分组"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, probe, customerHubProbeHTTPStatus(probe))
}

func (s *Server) customerHubProxies(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	if !customerHubLiveAllowed() {
		writeError(w, errors.New("服务器尚未开启 Hub 出站，暂时无法读取 Sub2API 代理"), http.StatusConflict)
		return
	}
	items, err := s.customers.ListHubProxiesLive(r.Context(), principal, r.PathValue("id"), nil)
	if errors.Is(err, ErrHubNotFound) {
		writeError(w, errors.New("Hub 配置不存在"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrCustomerSub2Proxy) {
		writeError(w, errors.New("该配置仅支持 Sub2API Hub"), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法读取 Sub2API 代理列表"), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{
		"proxies": items,
		"note":    "只返回脱敏代理信息；用户名和密码不会下发到客户前端。",
	}, http.StatusOK)
}

func customerHubProbeHTTPStatus(probe CustomerHubProbeResult) int {
	if probe.OK || probe.Status == "not_applicable" {
		return http.StatusOK
	}
	if probe.StatusCode == http.StatusUnauthorized || probe.StatusCode == http.StatusForbidden {
		return http.StatusBadRequest
	}
	return http.StatusServiceUnavailable
}

func (s *Server) customerHubStatus(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListCustomerHubStatuses(r.Context(), principal, time.Now())
	if err != nil {
		log.Printf("customer hub-status list failed org=%s: %v", principal.OrganizationID, err)
		writeError(w, errors.New("Hub 状态暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{
		"hubs":                          items,
		"live_read_enabled":             customerHubLiveReadAllowed(),
		"sample_interval_seconds":       int(customerHubStatusWorkerTick.Seconds()),
		"stale_after_seconds":           int(customerHubStatusStaleAfter(5).Seconds()),
		"minimum_stale_after_seconds":   int(customerHubStatusStaleAfter(5).Seconds()),
		"stale_after_interval_multiple": customerHubStatusStaleMultiplier,
		"per_hub_interval":              true,
		"usage_sample_interval_seconds": int(customerHubUsageSampleInterval.Seconds()),
		"usage_stale_after_seconds":     int(customerHubUsageStaleAfter.Seconds()),
	}, http.StatusOK)
}

func (s *Server) customerRefreshHubStatus(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireCustomerHubManager(w, r)
	if !ok {
		return
	}
	if !customerHubLiveReadAllowed() {
		writeError(w, errors.New("服务器尚未开启 Hub 状态读取"), http.StatusConflict)
		return
	}
	limiterKey := "hub-status:" + principal.OrganizationID + ":" + strings.TrimSpace(r.PathValue("id"))
	if allowed, retry := s.hubStatusLimiter.allowLimit(limiterKey, time.Now(), customerHubStatusRefreshWindow, customerHubStatusRefreshLimit); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeError(w, errors.New("Hub 状态刷新过于频繁，请稍后再试"), http.StatusTooManyRequests)
		return
	}
	item, err := s.customers.RefreshCustomerHubStatus(r.Context(), principal, r.PathValue("id"), time.Now(), nil)
	if errors.Is(err, ErrHubNotFound) {
		writeError(w, errors.New("Hub 配置不存在"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrCustomerHubLiveReadDisabled) {
		writeError(w, errors.New("服务器尚未开启 Hub 状态读取"), http.StatusConflict)
		return
	}
	if err != nil {
		writeError(w, errors.New("Hub 状态刷新暂不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, item, http.StatusOK)
}
