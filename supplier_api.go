package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Server) supplierActor(w http.ResponseWriter, r *http.Request, minimumRole string) (AdminActor, bool) {
	if s == nil || s.customers == nil {
		writeError(w, errors.New("supplier api is unavailable"), http.StatusServiceUnavailable)
		return AdminActor{}, false
	}
	token := adminAPITokenFromRequest(r)
	if token == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="supplier-api"`)
		writeError(w, errors.New("valid Admin API token is required"), http.StatusUnauthorized)
		return AdminActor{}, false
	}
	actor, err := s.customers.ResolveAdminAPIToken(r.Context(), token, time.Now())
	if err != nil || actor.Scope != adminCredentialScopeSupplier {
		w.Header().Set("WWW-Authenticate", `Bearer realm="supplier-api"`)
		writeError(w, errors.New("Admin API token is invalid or its operator is disabled"), http.StatusUnauthorized)
		return AdminActor{}, false
	}
	if !actor.can(minimumRole) {
		writeError(w, errors.New("Admin API token role is insufficient for this supplier action"), http.StatusForbidden)
		return AdminActor{}, false
	}
	return actor, true
}

func (s *Server) supplierCreateSupplyUpload(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.supplierActor(w, r, adminRoleOperator)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSupplyUploadBytes)
	if err := r.ParseMultipartForm(maxSupplyUploadBytes); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeError(w, errors.New("upload exceeds 16 MiB"), http.StatusRequestEntityTooLarge)
			return
		}
		writeError(w, errors.New("multipart upload is invalid"), http.StatusBadRequest)
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, errors.New("file is required and must be a team-sub2 JSON export"), http.StatusBadRequest)
		return
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, maxSupplyUploadBytes+1))
	if err != nil {
		writeError(w, errors.New("read uploaded file failed"), http.StatusBadRequest)
		return
	}
	if len(payload) == 0 {
		writeError(w, errors.New("uploaded file is empty"), http.StatusBadRequest)
		return
	}
	if len(payload) > maxSupplyUploadBytes {
		writeError(w, errors.New("upload exceeds 16 MiB"), http.StatusRequestEntityTooLarge)
		return
	}
	now := time.Now()
	serviceExpiresAt, err := parseSupplyServiceExpiry(r.FormValue("service_expires_at"), now)
	if err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	productCode := strings.ToLower(strings.TrimSpace(r.FormValue("product_code")))
	if productCode == "" || len(productCode) > 80 {
		writeError(w, errors.New("product_code is required"), http.StatusBadRequest)
		return
	}
	if _, err := ParseTeamSub2Upload(payload); err != nil {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	digest := sha256.Sum256(payload)
	batch, err := s.customers.ImportSupplyUpload(r.Context(), s.store, actor, SupplyUploadInput{
		ProductCode:      productCode,
		SourceFilename:   header.Filename,
		SourceSHA256:     fmt.Sprintf("%x", digest[:]),
		ServiceExpiresAt: serviceExpiresAt,
		Payload:          payload,
	}, now)
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("Admin API token role is insufficient for supply upload"), http.StatusForbidden)
		return
	}
	if errors.Is(err, ErrSupplyUploadInvalidInput) {
		writeError(w, err, http.StatusBadRequest)
		return
	}
	if err != nil {
		writeError(w, errors.New("supplier upload service is unavailable"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"batch": supplierUploadBatchProjection(batch)}, http.StatusCreated)
}

func (s *Server) supplierListSupplyUploads(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.supplierActor(w, r, adminRoleViewer)
	if !ok {
		return
	}
	limit := 50
	if value := r.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 200 {
			writeError(w, errors.New("limit must be between 1 and 200"), http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	batches, err := s.customers.ListSupplierUploadBatches(r.Context(), actor, limit)
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("supplier upload list is forbidden"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeError(w, errors.New("supplier upload list is unavailable"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"batches": batches}, http.StatusOK)
}

func (s *Server) supplierGetSupplyUpload(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.supplierActor(w, r, adminRoleViewer)
	if !ok {
		return
	}
	detail, err := s.customers.GetSupplierUploadBatch(r.Context(), actor, r.PathValue("id"))
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("supplier upload batch was not found"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("supplier upload detail is forbidden"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeError(w, errors.New("supplier upload detail is unavailable"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, detail, http.StatusOK)
}

func (s *Server) supplierSupplyStats(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.supplierActor(w, r, adminRoleViewer)
	if !ok {
		return
	}
	stats, err := s.customers.SupplierUploadStats(r.Context(), actor)
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("supplier stats are forbidden"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeError(w, errors.New("supplier stats are unavailable"), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"stats": stats}, http.StatusOK)
}
