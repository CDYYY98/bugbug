package main

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

func (s *Server) requireAgentEnabled(w http.ResponseWriter) bool {
	if !agentSystemEnabled() {
		writeError(w, errors.New("代理功能未启用"), http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (s *Server) customerAgentChildren(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		children, err := s.customers.ListDirectChildren(r.Context(), principal, time.Now())
		if err != nil {
			writeError(w, errors.New("无法加载下级"), http.StatusServiceUnavailable)
			return
		}
		rate, isTop, _ := s.customers.LoadOrganizationAgentMeta(r.Context(), principal.OrganizationID)
		writeJSON(w, map[string]any{"children": children, "rate": rate, "is_top_agent": isTop}, http.StatusOK)
	case http.MethodPost:
		body, ok := decodeCustomerJSON[struct {
			Email             string  `json:"email"`
			Username          string  `json:"username"`
			Password          string  `json:"password"`
			Rate              float64 `json:"rate"`
			InitialCreditFen  int64   `json:"initial_credit_fen"`
			EnableInvite      bool    `json:"enable_invite"`
			InviteDefaultRate float64 `json:"invite_default_rate"`
		}](w, r)
		if !ok {
			return
		}
		child, err := s.customers.OpenAgentChild(r.Context(), principal, AgentOpenChildInput{
			Email: body.Email, Username: body.Username, Password: body.Password,
			Rate: body.Rate, InitialCreditFen: body.InitialCreditFen,
			EnableInvite: body.EnableInvite, InviteDefaultRate: body.InviteDefaultRate,
		}, time.Now())
		switch {
		case errors.Is(err, ErrAgentRateInvalid), errors.Is(err, ErrAgentTierInvalid):
			writeError(w, errors.New("费率无效或不在等级表"), http.StatusBadRequest)
		case errors.Is(err, ErrAgentForbidden):
			writeError(w, errors.New("当前等级不允许开下级"), http.StatusForbidden)
		case errors.Is(err, ErrAgentInsufficientBalance):
			writeError(w, errors.New("可用余额不足"), http.StatusPaymentRequired)
		case errors.Is(err, ErrWeakPassword):
			writeError(w, errors.New("密码至少 8 位，需包含大小写字母和数字"), http.StatusBadRequest)
		case errors.Is(err, errCustomerAlreadyRegistered):
			writeError(w, errors.New("该邮箱或用户名已注册"), http.StatusConflict)
		case err != nil:
			writeError(w, errors.New("开户失败"), http.StatusBadRequest)
		default:
			writeJSON(w, map[string]any{"child": child}, http.StatusCreated)
		}
	default:
		writeError(w, errors.New("method not allowed"), http.StatusMethodNotAllowed)
	}
}

func (s *Server) customerAgentTopup(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		ChildOrganizationID string `json:"child_organization_id"`
		CreditFen           int64  `json:"credit_fen"`
		IdempotencyKey      string `json:"idempotency_key"`
	}](w, r)
	if !ok {
		return
	}
	if body.IdempotencyKey == "" {
		body.IdempotencyKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	result, err := s.customers.AgentTopup(r.Context(), principal, body.ChildOrganizationID, body.CreditFen, body.IdempotencyKey, time.Now())
	switch {
	case errors.Is(err, ErrAgentNotDirectChild), errors.Is(err, ErrAgentSelfTopup):
		writeError(w, errors.New("只能给直属下级充值"), http.StatusForbidden)
	case errors.Is(err, ErrAgentInsufficientBalance):
		writeError(w, errors.New("可用余额不足"), http.StatusPaymentRequired)
	case errors.Is(err, ErrAgentIdempotencyConflict):
		writeError(w, errors.New("幂等键已用于不同充值请求"), http.StatusConflict)
	case errors.Is(err, ErrAgentRateInvalid):
		writeError(w, errors.New("充值参数无效"), http.StatusBadRequest)
	case err != nil:
		writeError(w, errors.New("充值失败"), http.StatusBadRequest)
	default:
		writeJSON(w, result, http.StatusOK)
	}
}

func (s *Server) customerAgentInvite(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		DefaultRate float64 `json:"default_rate"`
		Rotate      bool    `json:"rotate"`
	}](w, r)
	if !ok {
		return
	}
	code, rate, err := s.customers.SetOwnInviteCode(r.Context(), principal, body.DefaultRate, body.Rotate, time.Now())
	if errors.Is(err, ErrAgentRateInvalid) {
		writeError(w, errors.New("邀请费率不能低于自己的费率"), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("无法设置邀请码"), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"invite_code": code, "invite_default_rate": rate}, http.StatusOK)
}

func (s *Server) customerAgentCDKMint(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[AdminRedeemCodeInput](w, r)
	if !ok {
		return
	}
	result, err := s.customers.MintAgentRedeemCodes(r.Context(), principal, body, time.Now())
	switch {
	case errors.Is(err, ErrAgentInsufficientBalance):
		writeError(w, errors.New("可用余额不足"), http.StatusPaymentRequired)
	case err != nil:
		writeError(w, errors.New("造码失败"), http.StatusBadRequest)
	default:
		writeJSON(w, result, http.StatusCreated)
	}
}

func (s *Server) customerAgentCDKBatches(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	batches, err := s.customers.ListAgentCDKBatches(r.Context(), principal, time.Now(), 50)
	if err != nil {
		writeError(w, errors.New("无法加载造码记录"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"batches": batches}, http.StatusOK)
}

func (s *Server) customerAgentTopupPreview(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		ChildOrganizationID string `json:"child_organization_id"`
		CreditFen           int64  `json:"credit_fen"`
	}](w, r)
	if !ok {
		return
	}
	debit, err := s.customers.PreviewAgentTopup(r.Context(), principal, body.ChildOrganizationID, body.CreditFen)
	if err != nil {
		writeError(w, errors.New("无法预览充值"), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"credit_fen": body.CreditFen, "debit_fen": debit}, http.StatusOK)
}

func (s *Server) customerAgentRate(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		ChildOrganizationID string  `json:"child_organization_id"`
		Rate                float64 `json:"rate"`
	}](w, r)
	if !ok {
		return
	}
	err := s.customers.ChangeChildRate(r.Context(), principal, body.ChildOrganizationID, body.Rate, time.Now())
	switch {
	case errors.Is(err, ErrAgentRateDecreaseForbidden):
		writeError(w, errors.New("当前不允许直接降低费率，请联系管理员进行资产迁移"), http.StatusConflict)
	case errors.Is(err, ErrAgentRateInvalid), errors.Is(err, ErrAgentTierInvalid):
		writeError(w, errors.New("费率无效、倒挂或不在等级表"), http.StatusBadRequest)
	case errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("当前等级不允许改价"), http.StatusForbidden)
	case errors.Is(err, ErrAgentNotDirectChild):
		writeError(w, errors.New("只能改直属下级费率"), http.StatusForbidden)
	case err != nil:
		writeError(w, errors.New("改价失败"), http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) customerAgentResetPassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		ChildOrganizationID string `json:"child_organization_id"`
		NewPassword         string `json:"new_password"`
	}](w, r)
	if !ok {
		return
	}
	temp, err := s.customers.ResetChildPassword(r.Context(), principal, body.ChildOrganizationID, body.NewPassword, time.Now())
	switch {
	case errors.Is(err, ErrAgentNotDirectChild), errors.Is(err, ErrAgentSelfTopup):
		writeError(w, errors.New("只能重置直属下级密码"), http.StatusForbidden)
	case errors.Is(err, ErrWeakPassword):
		writeError(w, errors.New("密码至少 8 位，需包含大小写字母和数字"), http.StatusBadRequest)
	case err != nil:
		writeError(w, errors.New("重置密码失败"), http.StatusBadRequest)
	default:
		writeJSON(w, map[string]any{"temporary_password": temp}, http.StatusOK)
	}
}

func (s *Server) customerAgentCDKRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		BatchID string `json:"batch_id"`
	}](w, r)
	if !ok {
		return
	}
	refund, revoked, err := s.customers.RevokeAgentCDKBatch(r.Context(), principal, body.BatchID, time.Now())
	switch {
	case errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("只能作废自己发出的批次"), http.StatusForbidden)
	case err != nil:
		writeError(w, errors.New("作废失败"), http.StatusBadRequest)
	default:
		writeJSON(w, map[string]any{"revoked": revoked, "refunded_fen": refund}, http.StatusOK)
	}
}

func (s *Server) adminSetTopAgent(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		OrganizationID string `json:"organization_id"`
		IsTopAgent     bool   `json:"is_top_agent"`
	}](w, r)
	if !ok {
		return
	}
	if err := s.customers.AdminSetTopAgent(r.Context(), actor, body.OrganizationID, body.IsTopAgent, time.Now()); err != nil {
		writeError(w, errors.New("设置顶级失败"), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) customerAgentTiers(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	if _, ok := s.requireCustomerSession(w, r); !ok {
		return
	}
	tiers, err := s.customers.ListAgentRateTiers(r.Context(), true)
	if err != nil {
		writeError(w, errors.New("无法加载等级"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"tiers": tiers}, http.StatusOK)
}

func (s *Server) adminAgentTiers(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		tiers, err := s.customers.ListAgentRateTiers(r.Context(), false)
		if err != nil {
			writeError(w, errors.New("无法加载等级"), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{"tiers": tiers}, http.StatusOK)
	case http.MethodPost:
		body, ok := decodeCustomerJSON[AgentRateTier](w, r)
		if !ok {
			return
		}
		tier, err := s.customers.UpsertAgentRateTier(r.Context(), actor, body, time.Now())
		if errors.Is(err, ErrAdminForbidden) {
			writeError(w, errors.New("仅 admin 可操作"), http.StatusForbidden)
			return
		}
		if err != nil {
			writeError(w, errors.New("保存等级失败"), http.StatusBadRequest)
			return
		}
		writeJSON(w, tier, http.StatusOK)
	default:
		writeError(w, errors.New("method not allowed"), http.StatusMethodNotAllowed)
	}
}

func (s *Server) adminPlatformInvites(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		items, err := s.customers.ListPlatformInviteCodes(r.Context(), actor)
		if err != nil {
			writeError(w, errors.New("无法加载邀请码"), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, map[string]any{"invites": items}, http.StatusOK)
	case http.MethodPost:
		body, ok := decodeCustomerJSON[struct {
			DefaultRate    float64 `json:"default_rate"`
			MaxRedemptions int     `json:"max_redemptions"`
		}](w, r)
		if !ok {
			return
		}
		item, err := s.customers.CreatePlatformInviteCode(r.Context(), actor, body.DefaultRate, body.MaxRedemptions, time.Now())
		if errors.Is(err, ErrAdminForbidden) {
			writeError(w, errors.New("仅 admin 可操作"), http.StatusForbidden)
			return
		}
		if errors.Is(err, ErrAgentTierInvalid) {
			writeError(w, errors.New("默认费率必须命中启用中的等级档"), http.StatusBadRequest)
			return
		}
		if err != nil {
			writeError(w, errors.New("创建邀请码失败"), http.StatusBadRequest)
			return
		}
		writeJSON(w, item, http.StatusCreated)
	default:
		writeError(w, errors.New("method not allowed"), http.StatusMethodNotAllowed)
	}
}

func (s *Server) adminRevokePlatformInvite(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	code := strings.TrimSpace(r.PathValue("code"))
	if err := s.customers.RevokePlatformInviteCode(r.Context(), actor, code, time.Now()); err != nil {
		if errors.Is(err, ErrAdminForbidden) {
			writeError(w, errors.New("仅 admin 可操作"), http.StatusForbidden)
			return
		}
		writeError(w, errors.New("作废失败"), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
