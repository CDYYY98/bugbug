package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// maxSupplyUploadBytes remains the file payload limit used by callers and
	// tests. The HTTP body gets a separate allowance for multipart boundaries
	// and form fields so a full 64 MiB file is not rejected by framing overhead.
	maxSupplyUploadBytes                = maxSupplyUploadPayloadBytes
	maxSupplyUploadRequestBytes         = maxSupplyUploadPayloadBytes + 1<<20
	maxSupplyUploadMultipartMemoryBytes = 8 << 20

	supplyUploadCodePayloadTooLarge  = "supply_upload_payload_too_large"
	supplyUploadCodeTooManyAccounts  = "supply_upload_account_limit_exceeded"
	supplyUploadCodeOperatorMismatch = "supply_upload_operator_mismatch"
)

type supplyUploadMultipartLimits struct {
	payloadBytes int64
	requestBytes int64
	memoryBytes  int64
}

var defaultSupplyUploadMultipartLimits = supplyUploadMultipartLimits{
	payloadBytes: maxSupplyUploadPayloadBytes,
	requestBytes: maxSupplyUploadRequestBytes,
	memoryBytes:  maxSupplyUploadMultipartMemoryBytes,
}

func parseSupplyUploadHTTPRequest(w http.ResponseWriter, r *http.Request, now time.Time) (SupplyUploadInput, error) {
	return parseSupplyUploadHTTPRequestWithLimits(w, r, now, defaultSupplyUploadMultipartLimits)
}

func parseSupplyUploadHTTPRequestWithLimits(w http.ResponseWriter, r *http.Request, now time.Time, limits supplyUploadMultipartLimits) (SupplyUploadInput, error) {
	if r == nil || r.Body == nil {
		return SupplyUploadInput{}, errors.New("supply upload multipart form is required")
	}
	if limits.payloadBytes <= 0 || limits.requestBytes <= limits.payloadBytes || limits.memoryBytes <= 0 {
		return SupplyUploadInput{}, errors.New("supply upload limits are invalid")
	}

	r.Body = http.MaxBytesReader(w, r.Body, limits.requestBytes)
	if err := r.ParseMultipartForm(limits.memoryBytes); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			return SupplyUploadInput{}, ErrSupplyUploadPayloadTooLarge
		}
		return SupplyUploadInput{}, errors.New("supply upload multipart form is invalid")
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		return SupplyUploadInput{}, errors.New("file is required and must be a team-sub2 JSON export")
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, limits.payloadBytes+1))
	if err != nil {
		return SupplyUploadInput{}, errors.New("read uploaded file failed")
	}
	if len(payload) == 0 {
		return SupplyUploadInput{}, errors.New("uploaded file is empty")
	}
	if int64(len(payload)) > limits.payloadBytes {
		return SupplyUploadInput{}, ErrSupplyUploadPayloadTooLarge
	}

	serviceExpiresAt, err := parseSupplyServiceExpiry(r.FormValue("service_expires_at"), now)
	if err != nil {
		return SupplyUploadInput{}, err
	}
	productCode := strings.ToLower(strings.TrimSpace(r.FormValue("product_code")))
	if productCode == "" || len(productCode) > 80 {
		return SupplyUploadInput{}, errors.New("product_code is required")
	}
	items, err := ParseTeamSub2Upload(payload)
	if err != nil {
		return SupplyUploadInput{}, err
	}

	dryRunForm := strings.TrimSpace(r.FormValue("dry_run"))
	dryRunQuery := strings.TrimSpace(r.URL.Query().Get("dry_run"))
	dryRun := dryRunForm == "1" || strings.EqualFold(dryRunForm, "true") ||
		dryRunQuery == "1" || strings.EqualFold(dryRunQuery, "true")
	digest := sha256.Sum256(payload)
	return SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   header.Filename,
		SourceSHA256:     fmt.Sprintf("%x", digest[:]),
		ServiceExpiresAt: serviceExpiresAt,
		Payload:          payload,
		DryRun:           dryRun,
		parsedItems:      items,
	}, nil
}

func writeSupplyUploadClientError(w http.ResponseWriter, err error) {
	message := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case errors.Is(err, ErrSupplyUploadPayloadTooLarge):
		writeFieldError(w, errors.New("team-sub2 文件超过 64 MiB"), http.StatusRequestEntityTooLarge, supplyUploadCodePayloadTooLarge, "file")
	case errors.Is(err, ErrSupplyUploadTooManyAccounts):
		writeFieldError(w, errors.New("team-sub2 文件最多包含 10000 个账号"), http.StatusBadRequest, supplyUploadCodeTooManyAccounts, "file")
	case errors.Is(err, ErrSupplyUploadOperatorMismatch):
		writeFieldError(w, errors.New("账号已绑定其他首次供货员；请使用原 operator 处理，不能抢占归属"), http.StatusForbidden, supplyUploadCodeOperatorMismatch, "file")
	case strings.Contains(message, "product"):
		writeFieldError(w, errors.New("所选商品不可用或不接受 team-sub2 账号"), http.StatusBadRequest, "supply_upload_product_invalid", "product_code")
	case strings.Contains(message, "service_expires_at"):
		writeFieldError(w, errors.New("Team 服务到期时间必填且必须晚于当前时间"), http.StatusBadRequest, "supply_upload_expiry_invalid", "service_expires_at")
	case strings.Contains(message, "file"), strings.Contains(message, "json"), strings.Contains(message, "account"), strings.Contains(message, "credential"):
		writeFieldError(w, err, http.StatusBadRequest, "supply_upload_file_invalid", "file")
	default:
		writeErrorContract(w, errors.New("供货请求参数无效"), http.StatusBadRequest, "supply_upload_invalid", "", nil)
	}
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
	input, err := parseSupplyUploadHTTPRequest(w, r, now)
	if err != nil {
		writeSupplyUploadClientError(w, err)
		return
	}
	batch, err := s.customers.ImportSupplyUpload(r.Context(), s.store, actor, input, now)
	if errors.Is(err, ErrAdminForbidden) {
		writeErrorContract(w, errors.New("当前角色没有账号供货权限，需要 operator、finance 或 admin"), http.StatusForbidden, "supply_role_required", "", nil)
		return
	}
	if errors.Is(err, ErrSupplyUploadInvalidInput) {
		writeSupplyUploadClientError(w, err)
		return
	}
	if err != nil {
		writeError(w, errors.New("账号供货服务暂时不可用"), http.StatusServiceUnavailable)
		return
	}
	status := http.StatusCreated
	if input.DryRun {
		status = http.StatusOK
	}
	writeJSON(w, map[string]any{"batch": batch, "dry_run": input.DryRun}, status)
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
	writeJSON(w, batch, http.StatusOK)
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
	if parsed, err := time.ParseInLocation("2006-01-02T15:04", value, time.Local); err == nil {
		if !parsed.After(now) {
			return time.Time{}, errors.New("service_expires_at 必须晚于当前时间")
		}
		return parsed.UTC(), nil
	}
	return time.Time{}, errors.New("service_expires_at 必须是 RFC3339 或 YYYY-MM-DDTHH:mm")
}
