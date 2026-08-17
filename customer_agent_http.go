package main

import (
	"errors"
	"net/http"
	"strconv"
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
		query, err := parseAgentChildListQuery(r)
		if err != nil {
			writeError(w, errors.New("分页或查询参数无效"), http.StatusBadRequest)
			return
		}
		listed, err := s.customers.ListAgentDownline(r.Context(), principal, query, time.Now())
		if err != nil {
			if errors.Is(err, ErrAgentListQueryInvalid) {
				writeError(w, errors.New("分页或查询参数无效"), http.StatusBadRequest)
				return
			}
			writeError(w, errors.New("无法加载下级"), http.StatusServiceUnavailable)
			return
		}
		meta, err := s.customers.LoadOrganizationAgentPortalMeta(r.Context(), principal.OrganizationID)
		if err != nil {
			writeError(w, errors.New("无法加载当前代理资料"), http.StatusServiceUnavailable)
			return
		}
		listed.AgentOrganizationPortalMeta = meta
		writeJSON(w, listed, http.StatusOK)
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
			writeError(w, errors.New("密码必须为 8–72 个 UTF-8 字节，不要求字符组合"), http.StatusBadRequest)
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
		Uid                 *int64 `json:"uid"`
		ChildOrganizationID string `json:"child_organization_id"`
		CreditFen           int64  `json:"credit_fen"`
		ExpectedDebitFen    *int64 `json:"expected_debit_fen"`
		IdempotencyKey      string `json:"idempotency_key"`
	}](w, r)
	if !ok {
		return
	}
	if body.IdempotencyKey == "" {
		body.IdempotencyKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	result, err := s.customers.AgentTopupWithExpectedDebit(r.Context(), principal, agentTargetKey(body.Uid, body.ChildOrganizationID), body.CreditFen, body.ExpectedDebitFen, body.IdempotencyKey, time.Now())
	switch {
	case errors.Is(err, ErrAgentNotDirectChild), errors.Is(err, ErrAgentSelfTopup), errors.Is(err, ErrAgentCrossTopupForbidden), errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("只能给直属下级充值，或使用跨户权限按 UID 充值"), http.StatusForbidden)
	case errors.Is(err, ErrAgentInsufficientBalance):
		writeError(w, errors.New("可用余额不足"), http.StatusPaymentRequired)
	case errors.Is(err, ErrAgentIdempotencyConflict):
		writeError(w, errors.New("幂等键已用于不同充值请求"), http.StatusConflict)
	case errors.Is(err, ErrAgentTopupExpectedRequired):
		writeFieldError(w, errors.New("必须先预览并提交预期实扣金额"), http.StatusBadRequest, "topup_expected_debit_required", "expected_debit_fen")
	case errors.Is(err, ErrAgentTopupExpectedConflict):
		writeError(w, errors.New("充值预期实扣已变化，请重新预览"), http.StatusConflict)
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

func (s *Server) customerAgentContact(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		ContactInfo string `json:"contact_info"`
	}](w, r)
	if !ok {
		return
	}
	contact, err := s.customers.SetOwnContactInfo(r.Context(), principal, body.ContactInfo, time.Now())
	switch {
	case errors.Is(err, ErrAgentContactInvalid):
		writeFieldError(w, errors.New("联系方式须为不超过 2000 字的文本"), http.StatusBadRequest, "agent_contact_invalid", "contact_info")
	case errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("无法保存联系方式"), http.StatusForbidden)
	case err != nil:
		writeError(w, errors.New("无法保存联系方式"), http.StatusBadRequest)
	default:
		writeJSON(w, map[string]any{"contact_info": contact}, http.StatusOK)
	}
}

func (s *Server) customerAgentAnnouncement(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		Announcement string `json:"announcement"`
	}](w, r)
	if !ok {
		return
	}
	announcement, err := s.customers.SetOwnAnnouncement(r.Context(), principal, body.Announcement, time.Now())
	switch {
	case errors.Is(err, ErrAgentContactInvalid):
		writeFieldError(w, errors.New("公告须为不超过 2000 字的文本"), http.StatusBadRequest, "agent_announcement_invalid", "announcement")
	case errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("无法保存公告"), http.StatusForbidden)
	case err != nil:
		writeError(w, errors.New("无法保存公告"), http.StatusBadRequest)
	default:
		writeJSON(w, map[string]any{"announcement": announcement}, http.StatusOK)
	}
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
	query, err := parseAgentCDKBatchListQuery(r)
	if err != nil {
		writeError(w, errors.New("分页或查询参数无效"), http.StatusBadRequest)
		return
	}
	listed, err := s.customers.ListAgentCDKBatches(r.Context(), principal, query, time.Now())
	if err != nil {
		if errors.Is(err, ErrAgentListQueryInvalid) {
			writeError(w, errors.New("分页或查询参数无效"), http.StatusBadRequest)
			return
		}
		writeError(w, errors.New("无法加载造码记录"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, listed, http.StatusOK)
}

func (s *Server) customerAgentDeduct(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		Uid                 *int64 `json:"uid"`
		ChildOrganizationID string `json:"child_organization_id"`
		DeductFen           int64  `json:"deduct_fen"`
		ExpectedRefundFen   *int64 `json:"expected_refund_fen"`
		Reason              string `json:"reason"`
		IdempotencyKey      string `json:"idempotency_key"`
	}](w, r)
	if !ok {
		return
	}
	if body.IdempotencyKey == "" {
		body.IdempotencyKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	result, err := s.customers.AgentDeductWithExpectedRefund(r.Context(), principal, agentTargetKey(body.Uid, body.ChildOrganizationID), body.DeductFen, body.ExpectedRefundFen, body.Reason, body.IdempotencyKey, time.Now())
	switch {
	case errors.Is(err, ErrAgentNotDirectChild), errors.Is(err, ErrAgentSelfTopup), errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("只能扣除直属下级余额"), http.StatusForbidden)
	case errors.Is(err, ErrAgentInsufficientBalance):
		writeError(w, errors.New("下级可用余额不足"), http.StatusPaymentRequired)
	case errors.Is(err, ErrAgentIdempotencyConflict):
		writeError(w, errors.New("幂等键已用于不同扣除请求"), http.StatusConflict)
	case errors.Is(err, ErrAgentDeductExpectedRequired):
		writeFieldError(w, errors.New("必须先预览并提交预期返还金额"), http.StatusBadRequest, "deduct_expected_refund_required", "expected_refund_fen")
	case errors.Is(err, ErrAgentDeductExpectedConflict):
		writeError(w, errors.New("扣除预期返还已变化，请重新预览"), http.StatusConflict)
	case errors.Is(err, ErrAgentRateInvalid):
		writeError(w, errors.New("扣除参数无效"), http.StatusBadRequest)
	case err != nil:
		writeError(w, errors.New("扣除失败"), http.StatusBadRequest)
	default:
		writeJSON(w, result, http.StatusOK)
	}
}

func (s *Server) customerAgentDeductPreview(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		Uid                 *int64 `json:"uid"`
		ChildOrganizationID string `json:"child_organization_id"`
		DeductFen           int64  `json:"deduct_fen"`
	}](w, r)
	if !ok {
		return
	}
	preview, err := s.customers.PreviewAgentDeduct(r.Context(), principal, agentTargetKey(body.Uid, body.ChildOrganizationID), body.DeductFen)
	switch {
	case errors.Is(err, ErrAgentNotDirectChild), errors.Is(err, ErrAgentSelfTopup), errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("只能扣除直属下级余额"), http.StatusForbidden)
	case errors.Is(err, ErrAgentRateInvalid):
		writeError(w, errors.New("扣除参数无效"), http.StatusBadRequest)
	case err != nil:
		writeError(w, errors.New("无法预览扣除"), http.StatusBadRequest)
	default:
		writeJSON(w, preview, http.StatusOK)
	}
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
		Uid                 *int64 `json:"uid"`
		ChildOrganizationID string `json:"child_organization_id"`
		CreditFen           int64  `json:"credit_fen"`
	}](w, r)
	if !ok {
		return
	}
	preview, err := s.customers.PreviewAgentTopup(r.Context(), principal, agentTargetKey(body.Uid, body.ChildOrganizationID), body.CreditFen)
	switch {
	case errors.Is(err, ErrAgentNotDirectChild), errors.Is(err, ErrAgentSelfTopup), errors.Is(err, ErrAgentCrossTopupForbidden), errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("只能给直属下级充值，或使用跨户权限按 UID 充值"), http.StatusForbidden)
	case errors.Is(err, ErrAgentRateInvalid):
		writeError(w, errors.New("充值参数无效"), http.StatusBadRequest)
	case err != nil:
		writeError(w, errors.New("无法预览充值"), http.StatusBadRequest)
	default:
		writeJSON(w, preview, http.StatusOK)
	}
}

func (s *Server) customerAgentRateLegacy(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	writeError(
		w,
		errors.New("旧改价协议已停用，请先调用 /api/customer/agent/rate/preview，再携带预期状态调用 /api/customer/agent/rate/commit"),
		http.StatusUpgradeRequired,
	)
}

func (s *Server) customerAgentRatePreview(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		Uid                 *int64  `json:"uid"`
		ChildOrganizationID string  `json:"child_organization_id"`
		Rate                float64 `json:"rate"`
	}](w, r)
	if !ok {
		return
	}
	preview, err := s.customers.PreviewChildRateChange(r.Context(), principal, agentTargetKey(body.Uid, body.ChildOrganizationID), body.Rate, time.Now())
	switch {
	case errors.Is(err, ErrAgentRateInvalid), errors.Is(err, ErrAgentTierInvalid):
		writeError(w, errors.New("费率无效、倒挂或不在等级表"), http.StatusBadRequest)
	case errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("当前等级不允许改价"), http.StatusForbidden)
	case errors.Is(err, ErrAgentNotDirectChild):
		writeError(w, errors.New("只能改直属下级费率"), http.StatusForbidden)
	case err != nil:
		writeError(w, errors.New("无法预览改价"), http.StatusBadRequest)
	default:
		writeJSON(w, preview, http.StatusOK)
	}
}

func (s *Server) customerAgentRateCommit(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[AgentRateChangeInput](w, r)
	if !ok {
		return
	}
	if body.IdempotencyKey == "" {
		body.IdempotencyKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	result, err := s.customers.CommitChildRateChange(r.Context(), principal, body, time.Now())
	switch {
	case errors.Is(err, ErrAgentExpectedStateConflict), errors.Is(err, ErrAgentIdempotencyConflict):
		writeError(w, errors.New("改价预期状态或幂等键冲突，请重新预览"), http.StatusConflict)
	case errors.Is(err, ErrAgentRateResidualHold):
		writeError(w, errors.New("存在未清理的冻结余额，暂不能降低费率"), http.StatusConflict)
	case errors.Is(err, ErrAgentRateUnusedCDK):
		writeError(w, errors.New("存在未使用的自产 CDK，暂不能降低费率"), http.StatusConflict)
	case errors.Is(err, ErrAgentRateCooldown):
		writeError(w, errors.New("距上次改价不足 24 小时"), http.StatusTooManyRequests)
	case errors.Is(err, ErrAgentRateInvalid), errors.Is(err, ErrAgentTierInvalid):
		writeError(w, errors.New("费率无效、倒挂或不在等级表"), http.StatusBadRequest)
	case errors.Is(err, ErrAgentForbidden), errors.Is(err, ErrAgentNotDirectChild):
		writeError(w, errors.New("只能修改允许改价的直属下级"), http.StatusForbidden)
	case err != nil:
		writeError(w, errors.New("改价失败"), http.StatusBadRequest)
	default:
		writeJSON(w, result, http.StatusOK)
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
		Uid                 *int64 `json:"uid"`
		ChildOrganizationID string `json:"child_organization_id"`
		NewPassword         string `json:"new_password"`
	}](w, r)
	if !ok {
		return
	}
	temp, err := s.customers.ResetChildPassword(r.Context(), principal, agentTargetKey(body.Uid, body.ChildOrganizationID), body.NewPassword, time.Now())
	switch {
	case errors.Is(err, ErrAgentNotDirectChild), errors.Is(err, ErrAgentSelfTopup):
		writeError(w, errors.New("只能重置直属下级密码"), http.StatusForbidden)
	case errors.Is(err, ErrWeakPassword):
		writeError(w, errors.New("密码必须为 8–72 个 UTF-8 字节，不要求字符组合"), http.StatusBadRequest)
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
		switch {
		case errors.Is(err, ErrAdminForbidden):
			writeErrorContract(w, errors.New("仅 admin 可设置顶级代理"), http.StatusForbidden, "admin_role_required", "", nil)
		case errors.Is(err, ErrAgentInviteInvalid):
			writeFieldError(w, errors.New("组织不存在；设为顶级时还要求费率为 1.0"), http.StatusConflict, "top_agent_precondition_failed", "organization_id")
		default:
			writeFieldError(w, errors.New("组织 public_id 无效"), http.StatusBadRequest, "organization_id_invalid", "organization_id")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) customerAgentTopupHistory(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	uid, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("uid")), 10, 64)
	if err != nil || uid < 1001 {
		writeError(w, errors.New("请输入有效 UID"), http.StatusBadRequest)
		return
	}
	entries, err := s.customers.ListAgentTopupHistory(r.Context(), principal, uid, 50)
	switch {
	case errors.Is(err, ErrAgentForbidden), errors.Is(err, ErrAgentNotDirectChild):
		writeError(w, errors.New("不能查看该组织的充值记录"), http.StatusForbidden)
	case errors.Is(err, ErrAgentRateInvalid):
		writeError(w, errors.New("请输入有效 UID"), http.StatusBadRequest)
	case err != nil:
		writeError(w, errors.New("无法加载充值记录"), http.StatusBadRequest)
	default:
		writeJSON(w, map[string]any{"entries": entries, "uid": uid}, http.StatusOK)
	}
}

func (s *Server) customerAgentDirectory(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	uid, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("uid")), 10, 64)
	if err != nil || uid < 1001 {
		writeError(w, errors.New("请输入有效 UID"), http.StatusBadRequest)
		return
	}
	item, err := s.customers.LookupAgentDirectory(r.Context(), principal, uid)
	switch {
	case errors.Is(err, ErrAgentSiteAdminRequired):
		writeError(w, errors.New("仅站长可检索全站代理"), http.StatusForbidden)
	case errors.Is(err, ErrAgentNotDirectChild):
		writeError(w, errors.New("未找到该 UID"), http.StatusNotFound)
	case err != nil:
		writeError(w, errors.New("无法检索代理"), http.StatusBadRequest)
	default:
		writeJSON(w, item, http.StatusOK)
	}
}

func (s *Server) customerAgentPermissions(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		Uid              int64 `json:"uid"`
		AllowCrossTopup  *bool `json:"allow_cross_topup"`
		AllowOrderLookup *bool `json:"allow_order_lookup"`
	}](w, r)
	if !ok {
		return
	}
	err := s.customers.SetAgentPermissions(r.Context(), principal, body.Uid, body.AllowCrossTopup, body.AllowOrderLookup, time.Now())
	switch {
	case errors.Is(err, ErrAgentPermissionPatchEmpty):
		writeError(w, errors.New("请指定要更新的权限"), http.StatusBadRequest)
	case errors.Is(err, ErrAgentSiteAdminRequired):
		writeError(w, errors.New("仅站长可授予权限"), http.StatusForbidden)
	case errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("不能修改站长权限"), http.StatusForbidden)
	case err != nil:
		writeError(w, errors.New("无法更新权限"), http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) customerAgentReparent(w http.ResponseWriter, r *http.Request) {
	if !s.requireAgentEnabled(w) {
		return
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return
	}
	body, ok := decodeCustomerJSON[struct {
		ChildUID  int64 `json:"child_uid"`
		ParentUID int64 `json:"parent_uid"`
	}](w, r)
	if !ok {
		return
	}
	err := s.customers.ReparentAgentByUID(r.Context(), principal, body.ChildUID, body.ParentUID, time.Now())
	switch {
	case errors.Is(err, ErrAgentSiteAdminRequired):
		writeError(w, errors.New("仅站长可改上级"), http.StatusForbidden)
	case errors.Is(err, ErrAgentRateInvalid):
		writeError(w, errors.New("改绑后会倒挂费率"), http.StatusBadRequest)
	case errors.Is(err, ErrAgentReparentInvalid), errors.Is(err, ErrAgentForbidden):
		writeError(w, errors.New("不能这样改上级"), http.StatusBadRequest)
	case err != nil:
		writeError(w, errors.New("改上级失败"), http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) requireAgentOrderLookup(w http.ResponseWriter, r *http.Request) (CustomerPrincipal, bool) {
	if !s.requireAgentEnabled(w) {
		return CustomerPrincipal{}, false
	}
	principal, ok := s.requireCustomerSession(w, r)
	if !ok {
		return CustomerPrincipal{}, false
	}
	meta, err := s.customers.LoadOrganizationAgentPortalMeta(r.Context(), principal.OrganizationID)
	if err != nil {
		writeError(w, errors.New("无法查询订单"), http.StatusServiceUnavailable)
		return CustomerPrincipal{}, false
	}
	if !meta.CanLookupAllOrders {
		writeAgentOrderLookupError(w, ErrAgentOrderLookupForbidden)
		return CustomerPrincipal{}, false
	}
	return principal, true
}

func agentOrderPathPublicID(r *http.Request) (string, error) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !validCustomerOrderPublicID(id) {
		return "", ErrAgentOrderIDInvalid
	}
	return id, nil
}

func (s *Server) customerAgentOrders(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireAgentOrderLookup(w, r)
	if !ok {
		return
	}
	query, err := parseAgentOrderLookupQuery(r)
	if err != nil {
		writeAgentOrderLookupError(w, err)
		return
	}
	listed, err := s.customers.ListAgentPickupOrders(r.Context(), principal, query)
	if err != nil {
		writeAgentOrderLookupError(w, err)
		return
	}
	writeJSON(w, listed, http.StatusOK)
}

func (s *Server) customerAgentOrderDownload(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireAgentOrderLookup(w, r)
	if !ok {
		return
	}
	publicID, err := agentOrderPathPublicID(r)
	if err != nil {
		writeAgentOrderLookupError(w, err)
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format != "" && format != pickupDownloadSub2 {
		writeError(w, errors.New("仅支持下载 JSON"), http.StatusBadRequest)
		return
	}
	filename, contentType, payload, err := s.customers.DownloadAgentLookupArtifact(r.Context(), principal, publicID, pickupDownloadSub2, time.Now())
	if err != nil {
		writeAgentOrderLookupError(w, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (s *Server) customerAgentOrderRefund(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.requireAgentOrderLookup(w, r)
	if !ok {
		return
	}
	publicID, err := agentOrderPathPublicID(r)
	if err != nil {
		writeAgentOrderLookupError(w, err)
		return
	}
	order, err := s.customers.RefundAgentLookupOrder(r.Context(), principal, publicID, time.Now())
	if err != nil {
		writeAgentOrderLookupError(w, err)
		return
	}
	writeJSON(w, order, http.StatusOK)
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
			writeErrorContract(w, errors.New("仅 admin 可保存费率等级"), http.StatusForbidden, "admin_role_required", "", nil)
			return
		}
		if err != nil {
			writeFieldsError(w, errors.New("等级名称、启用状态、固定费率档或开户费无效"), http.StatusBadRequest, "agent_tier_fields_invalid", "name", "rate", "open_fee_fen", "status")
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
			DefaultRate             float64 `json:"default_rate"`
			DeprecatedRedemptionCap int     `json:"max_redemptions"`
		}](w, r)
		if !ok {
			return
		}
		item, err := s.customers.CreatePlatformInviteCode(r.Context(), actor, body.DefaultRate, time.Now())
		if errors.Is(err, ErrAdminForbidden) {
			writeErrorContract(w, errors.New("仅 admin 可生成平台邀请码"), http.StatusForbidden, "admin_role_required", "", nil)
			return
		}
		if errors.Is(err, ErrAgentTierInvalid) {
			writeFieldError(w, errors.New("默认费率必须命中启用中的 1.0 等级档"), http.StatusBadRequest, "agent_seed_rate_invalid", "default_rate")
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
			writeErrorContract(w, errors.New("仅 admin 可作废平台邀请码"), http.StatusForbidden, "admin_role_required", "", nil)
			return
		}
		writeFieldError(w, errors.New("邀请码不存在或已作废"), http.StatusNotFound, "agent_invite_not_found", "code")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
