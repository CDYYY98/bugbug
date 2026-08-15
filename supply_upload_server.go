package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxSupplyUploadBytes = maxSupplyUploadPayloadBytes

	supplyUploadCodePayloadTooLarge     = "supply_upload_payload_too_large"
	supplyUploadCodeTooManyAccounts     = "supply_upload_account_limit_exceeded"
	supplyUploadCodeOperatorMismatch    = "supply_upload_operator_mismatch"
	supplyUploadCodeProtocolUpgrade     = "supply_upload_protocol_upgrade_required"
	supplyUploadCodeAdmissionRejected   = "supply_upload_admission_rejected"
	supplyUploadCodeIdempotencyConflict = "supply_upload_idempotency_conflict"
)

func writeSupplyUploadClientError(w http.ResponseWriter, err error) {
	message := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case errors.Is(err, ErrSupplyUploadProtocolUpgrade):
		writeErrorContract(w, errors.New("供货上传已切换为 application/x-ndjson 流式协议，请升级客户端"), http.StatusUnsupportedMediaType, supplyUploadCodeProtocolUpgrade, "", nil)
	case errors.Is(err, ErrSupplyUploadAdmissionRejected):
		w.Header().Set("Retry-After", "2")
		writeErrorContract(w, errors.New("供货上传繁忙，请稍后重试"), http.StatusTooManyRequests, supplyUploadCodeAdmissionRejected, "", nil)
	case errors.Is(err, ErrSupplyUploadIdempotencyConflict):
		writeErrorContract(w, errors.New("Idempotency-Key 已用于不同请求内容"), http.StatusConflict, supplyUploadCodeIdempotencyConflict, "Idempotency-Key", nil)
	case errors.Is(err, ErrSupplyUploadPayloadTooLarge):
		writeFieldError(w, errors.New("team-sub2 文件超过 256 MiB"), http.StatusRequestEntityTooLarge, supplyUploadCodePayloadTooLarge, "body")
	case errors.Is(err, ErrSupplyUploadTooManyAccounts):
		writeFieldError(w, errors.New("team-sub2 文件最多包含 10000 个账号"), http.StatusBadRequest, supplyUploadCodeTooManyAccounts, "X-Declared-Count")
	case errors.Is(err, ErrSupplyUploadOperatorMismatch):
		writeFieldError(w, errors.New("账号已绑定其他首次供货员；请使用原 operator 处理，不能抢占归属"), http.StatusForbidden, supplyUploadCodeOperatorMismatch, "body")
	case errors.Is(err, ErrSupplyUploadDisabled):
		writeErrorContract(w, errors.New("并行供货入库已暂停接单"), http.StatusServiceUnavailable, "supply_upload_disabled", "", nil)
	case errors.Is(err, ErrSupplyUploadInvalidInput):
		switch {
		case strings.Contains(message, "product"):
			writeFieldError(w, errors.New("所选商品不可用或不接受 team-sub2 账号"), http.StatusBadRequest, "supply_upload_product_invalid", "product_code")
		case strings.Contains(message, "service_expires_at"):
			writeFieldError(w, errors.New("Team 服务到期时间必填且必须晚于当前时间"), http.StatusBadRequest, "supply_upload_expiry_invalid", "service_expires_at")
		case strings.Contains(message, "idempotency"):
			writeFieldError(w, err, http.StatusBadRequest, "supply_upload_idempotency_invalid", "Idempotency-Key")
		case strings.Contains(message, "declared"), strings.Contains(message, "ndjson"), strings.Contains(message, "account"), strings.Contains(message, "credential"), strings.Contains(message, "content-encoding"), strings.Contains(message, "content-sha256"):
			writeFieldError(w, err, http.StatusBadRequest, "supply_upload_file_invalid", "body")
		default:
			writeErrorContract(w, errors.New("供货请求参数无效"), http.StatusBadRequest, "supply_upload_invalid", "", nil)
		}
	default:
		writeErrorContract(w, errors.New("供货上传服务暂时不可用"), http.StatusServiceUnavailable, "supply_upload_unavailable", "", nil)
	}
}

func parseParallelSupplyUploadRequest(w http.ResponseWriter, r *http.Request, now time.Time) (ParallelSupplyStreamInput, error) {
	if r == nil || r.Body == nil {
		return ParallelSupplyStreamInput{}, ErrSupplyUploadProtocolUpgrade
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if contentType != "application/x-ndjson" {
		return ParallelSupplyStreamInput{}, ErrSupplyUploadProtocolUpgrade
	}
	if r.Header.Get("Expect") == "100-continue" {
		// Go's HTTP server auto-handles 100-continue before body read when handler starts reading.
	}
	productCode := strings.ToLower(strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("product_code"), r.Header.Get("X-Product-Code"))))
	if productCode == "" || len(productCode) > 80 {
		return ParallelSupplyStreamInput{}, invalidSupplyUploadInput(errors.New("product_code is required"))
	}
	serviceExpiresAt, err := parseSupplyServiceExpiry(firstNonEmpty(r.URL.Query().Get("service_expires_at"), r.Header.Get("X-Service-Expires-At")), now)
	if err != nil {
		return ParallelSupplyStreamInput{}, invalidSupplyUploadInput(err)
	}
	filename := firstNonEmpty(r.URL.Query().Get("source_filename"), r.Header.Get("X-Source-Filename"), "team-sub2.ndjson")
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" {
		return ParallelSupplyStreamInput{}, invalidSupplyUploadInput(errors.New("Idempotency-Key is required"))
	}
	declaredCount, err := strconv.Atoi(strings.TrimSpace(r.Header.Get("X-Declared-Count")))
	if err != nil || declaredCount < 1 {
		return ParallelSupplyStreamInput{}, invalidSupplyUploadInput(errors.New("X-Declared-Count is required"))
	}
	declaredBytes, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("X-Declared-Bytes")), 10, 64)
	if err != nil || declaredBytes < 1 {
		if r.ContentLength > 0 {
			declaredBytes = r.ContentLength
		} else {
			return ParallelSupplyStreamInput{}, invalidSupplyUploadInput(errors.New("X-Declared-Bytes is required"))
		}
	}
	contentSHA256 := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Content-SHA256")))
	if contentSHA256 != "" {
		if len(contentSHA256) != 64 {
			return ParallelSupplyStreamInput{}, invalidSupplyUploadInput(errors.New("X-Content-SHA256 must be 64 lowercase hex characters"))
		}
		for _, character := range contentSHA256 {
			if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
				return ParallelSupplyStreamInput{}, invalidSupplyUploadInput(errors.New("X-Content-SHA256 must be 64 lowercase hex characters"))
			}
		}
	}
	dryRun := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("dry_run")), "true") || r.URL.Query().Get("dry_run") == "1"
	r.Body = http.MaxBytesReader(w, r.Body, maxSupplyUploadPayloadBytes+1)
	return ParallelSupplyStreamInput{
		ProductCode:      productCode,
		SourceFilename:   filename,
		ServiceExpiresAt: serviceExpiresAt,
		IdempotencyKey:   idempotencyKey,
		DeclaredCount:    declaredCount,
		DeclaredBytes:    declaredBytes,
		ContentSHA256:    contentSHA256,
		ContentLength:    r.ContentLength,
		ContentEncoding:  strings.TrimSpace(r.Header.Get("Content-Encoding")),
		Body:             r.Body,
		DryRun:           dryRun,
	}, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (s *Server) adminCreateSupplyUpload(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleOperator) {
		writeErrorContract(w, errors.New("当前角色没有账号供货权限，需要 operator、finance 或 admin"), http.StatusForbidden, "supply_role_required", "", nil)
		return
	}
	now := time.Now()
	input, err := parseParallelSupplyUploadRequest(w, r, now)
	if err != nil {
		writeSupplyUploadClientError(w, err)
		return
	}
	if input.DryRun {
		writeErrorContract(w, errors.New("dry-run 请继续使用本地预检；写入路径仅接受异步 NDJSON 上传"), http.StatusBadRequest, "supply_upload_dry_run_removed", "dry_run", nil)
		return
	}
	batch, err := s.customers.BeginParallelSupplyUpload(r.Context(), s.store, actor, input, now)
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("当前角色没有账号供货权限，需要 operator、finance 或 admin"), http.StatusForbidden, "supply_role_required", "", nil)
		return
	}
	if err != nil {
		writeSupplyUploadClientError(w, err)
		return
	}
	location := "/admin/api/supply/uploads/" + batch.PublicID
	w.Header().Set("Location", location)
	writeJSON(w, map[string]any{"batch": batch, "location": location}, http.StatusAccepted)
}

func (s *Server) adminListSupplyUploads(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListSupplyUploadBatches(r.Context(), actor, 100)
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("当前操作员没有账号供货查看权限"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeError(w, errors.New("账号供货批次暂时不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"batches": items}, http.StatusOK)
}

func (s *Server) adminGetSupplyUpload(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	batch, err := s.customers.GetSupplyUploadBatch(r.Context(), actor, r.PathValue("id"))
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("当前操作员没有账号供货查看权限"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeError(w, errors.New("账号供货批次不存在"), http.StatusNotFound)
		return
	}
	// Detail endpoint returns batch progress only; items are paginated separately.
	writeJSON(w, map[string]any{"batch": batch.Batch}, http.StatusOK)
}

func (s *Server) adminListSupplyUploadItems(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	limit := 500
	if value := strings.TrimSpace(r.URL.Query().Get("limit")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 1000 {
			writeError(w, errors.New("limit must be between 1 and 1000"), http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	items, next, err := s.customers.ListSupplyUploadItemsPage(r.Context(), actor, r.PathValue("id"), r.URL.Query().Get("cursor"), limit)
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("当前操作员没有账号供货查看权限"), http.StatusForbidden)
		return
	}
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("账号供货批次不存在"), http.StatusNotFound)
		return
	}
	if err != nil {
		writeSupplyUploadClientError(w, err)
		return
	}
	writeJSON(w, map[string]any{"items": items, "next_cursor": next}, http.StatusOK)
}

func (s *Server) adminListSupplyOperatorStats(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	items, err := s.customers.ListSupplyUploadOperatorStats(r.Context(), actor)
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("当前操作员没有供货统计查看权限"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeError(w, errors.New("供货操作员统计暂时不可用"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"operators": items}, http.StatusOK)
}

func parseSupplyServiceExpiry(value string, now time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, errors.New("service_expires_at 是必填项，且必须是 Team 实际到期时间")
	}
	formats := []string{time.RFC3339Nano, time.RFC3339}
	for _, format := range formats {
		if parsed, err := time.Parse(format, value); err == nil {
			if !parsed.After(now.UTC()) {
				return time.Time{}, errors.New("service_expires_at 必须晚于当前时间")
			}
			return parsed.UTC(), nil
		}
	}
	if parsed, err := time.ParseInLocation("2006-01-02T15:04", value, shelfLocation); err == nil {
		if !parsed.After(now) {
			return time.Time{}, errors.New("service_expires_at 必须晚于当前时间")
		}
		return parsed.UTC(), nil
	}
	return time.Time{}, errors.New("service_expires_at 必须是 RFC3339 或 YYYY-MM-DDTHH:mm")
}

func supplyUploadLocation(publicID string) string {
	return fmt.Sprintf("/admin/api/supply/uploads/%s", strings.TrimSpace(publicID))
}
