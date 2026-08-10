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

const maxSupplyUploadBytes = 16 << 20

func (s *Server) adminCreateSupplyUpload(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.adminActor(w, r)
	if !ok {
		return
	}
	if !actor.can(adminRoleOperator) {
		writeError(w, errors.New("当前操作员没有账号供货权限"), http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSupplyUploadBytes)
	if err := r.ParseMultipartForm(maxSupplyUploadBytes); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeError(w, errors.New("上传文件不能超过 16 MiB"), http.StatusRequestEntityTooLarge)
			return
		}
		writeError(w, errors.New("上传表单过大或格式无效"), http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, errors.New("file 是必填的 team-sub2 JSON 文件"), http.StatusBadRequest)
		return
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, maxSupplyUploadBytes+1))
	if err != nil {
		writeError(w, errors.New("读取上传文件失败"), http.StatusBadRequest)
		return
	}
	if len(payload) == 0 || len(payload) > maxSupplyUploadBytes {
		writeError(w, errors.New("上传文件必须非空且不超过 16 MiB"), http.StatusBadRequest)
		return
	}
	serviceExpiresAt, err := parseSupplyServiceExpiry(r.FormValue("service_expires_at"), time.Now())
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	digest := sha256.Sum256(payload)
	dryRun := strings.EqualFold(strings.TrimSpace(r.FormValue("dry_run")), "true") ||
		r.FormValue("dry_run") == "1" ||
		r.URL.Query().Get("dry_run") == "1"
	batch, err := s.customers.ImportSupplyUpload(r.Context(), s.store, actor, SupplyUploadInput{
		ProductCode:      r.FormValue("product_code"),
		SourceFilename:   header.Filename,
		SourceSHA256:     fmt.Sprintf("%x", digest[:]),
		ServiceExpiresAt: serviceExpiresAt,
		Payload:          payload,
		DryRun:           dryRun,
	}, time.Now())
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("当前操作员没有账号供货权限"), http.StatusForbidden)
		return
	}
	if errors.Is(err, ErrSupplyUploadInvalidInput) {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("账号供货服务暂时不可用"), http.StatusServiceUnavailable)
		return
	}
	status := http.StatusCreated
	if dryRun {
		status = http.StatusOK
	}
	writeJSON(w, map[string]any{"batch": batch, "dry_run": dryRun}, status)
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
