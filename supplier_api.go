package main

import (
	"errors"
	"net/http"
	"strconv"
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
	now := time.Now()
	input, err := parseParallelSupplyUploadRequest(w, r, now)
	if err != nil {
		writeSupplyUploadClientError(w, err)
		return
	}
	if input.DryRun {
		writeErrorContract(w, errors.New("dry-run is not supported by the asynchronous supplier upload endpoint"), http.StatusBadRequest, "supply_upload_dry_run_removed", "dry_run", nil)
		return
	}
	batch, err := s.customers.BeginParallelSupplyUpload(r.Context(), s.store, actor, input, now)
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("Admin API token role is insufficient for supply upload"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeSupplyUploadClientError(w, err)
		return
	}
	location := "/api/supplier/v1/uploads/" + batch.PublicID
	w.Header().Set("Location", location)
	writeJSON(w, map[string]any{"batch": supplierUploadBatchProjection(batch), "location": location}, http.StatusAccepted)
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
	writeJSON(w, map[string]any{"batch": detail.Batch}, http.StatusOK)
}

func (s *Server) supplierListSupplyUploadItems(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.supplierActor(w, r, adminRoleViewer)
	if !ok {
		return
	}
	limit := 500
	if value := r.URL.Query().Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 1000 {
			writeError(w, errors.New("limit must be between 1 and 1000"), http.StatusBadRequest)
			return
		}
		limit = parsed
	}
	items, next, err := s.customers.ListSupplyUploadItemsPage(r.Context(), actor, r.PathValue("id"), r.URL.Query().Get("cursor"), limit)
	if errors.Is(err, ErrNotFound) {
		writeError(w, errors.New("supplier upload batch was not found"), http.StatusNotFound)
		return
	}
	if errors.Is(err, ErrAdminForbidden) {
		writeError(w, errors.New("supplier upload items are forbidden"), http.StatusForbidden)
		return
	}
	if err != nil {
		writeSupplyUploadClientError(w, err)
		return
	}
	writeJSON(w, map[string]any{"items": items, "next_cursor": next}, http.StatusOK)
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
