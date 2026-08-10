package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

type supplyAccountWorkspaceRequest struct {
	WorkspaceIDs []string `json:"workspace_ids"`
}

type supplyAccountCredentialRequest struct {
	Account json.RawMessage `json:"account"`
}

// Suggested routes for server.go wiring:
//   GET  /admin/api/supply/accounts/health
//   POST /admin/api/supply/accounts/scan
//   PUT  /admin/api/supply/accounts/{id}/credentials
//   POST /admin/api/supply/accounts/propagate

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
	request, ok := decodeCustomerJSON[supplyAccountWorkspaceRequest](w, r)
	if !ok {
		return
	}
	items, err := s.customers.ScanSupplyAccounts(r.Context(), actor, request.WorkspaceIDs, time.Now().UTC(), nil, "")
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
	request, ok := decodeCustomerJSON[supplyAccountCredentialRequest](w, r)
	if !ok {
		return
	}
	accountText := strings.TrimSpace(string(request.Account))
	if workspaceID == "" || accountText == "" || accountText == "null" {
		writeError(w, errors.New("workspace_id and account are required"), http.StatusBadRequest)
		return
	}
	receipt, err := s.customers.UpdateSupplyAccountCredentials(r.Context(), actor, workspaceID, request.Account, time.Now().UTC())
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
	request, ok := decodeCustomerJSON[supplyAccountWorkspaceRequest](w, r)
	if !ok {
		return
	}
	items, err := s.customers.PropagateSupplyAccountCredentials(r.Context(), actor, request.WorkspaceIDs, time.Now().UTC(), nil)
	if err != nil && len(items) == 0 {
		writeSupplyAccountHTTPError(w, err)
		return
	}
	writeSupplyAccountPropagationResponse(w, items, err)
}

func writeSupplyAccountPropagationResponse(w http.ResponseWriter, items []SupplyAccountPropagationResult, err error) {
	status := http.StatusOK
	partial := false
	if err != nil {
		status = http.StatusMultiStatus
		partial = true
	}
	writeJSON(w, map[string]any{"accounts": items, "partial": partial}, status)
}

func writeSupplyAccountHTTPError(w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, ErrAdminForbidden):
		status = http.StatusForbidden
	case errors.Is(err, ErrSupplyAccountNotFound), errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrSupplyAccountNotRepairable):
		status = http.StatusConflict
	case errors.Is(err, ErrCustomerHubLivePushDisabled):
		status = http.StatusConflict
	case strings.Contains(strings.ToLower(err.Error()), "workspace_ids"),
		strings.Contains(strings.ToLower(err.Error()), "workspace_id and account"),
		strings.Contains(strings.ToLower(err.Error()), "credential email"),
		strings.Contains(strings.ToLower(err.Error()), "credential workspace"),
		strings.Contains(strings.ToLower(err.Error()), "sub2 json"):
		status = http.StatusBadRequest
	}
	writeError(w, err, status)
}
