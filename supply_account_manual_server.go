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
		writeError(w, fmt.Errorf("one account scan cannot exceed %d accounts", manualSupplyAccountScanLimit), http.StatusBadRequest)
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
		writeError(w, err, http.StatusBadRequest)
		return
	}
	accountText := strings.TrimSpace(string(request.Account))
	if workspaceID == "" || accountText == "" || accountText == "null" {
		writeError(w, errors.New("workspace_id and account are required"), http.StatusBadRequest)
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
		writeError(w, fmt.Errorf("one propagation batch cannot exceed %d accounts", manualSupplyAccountPropagationLimit), http.StatusBadRequest)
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
		writeError(w, errors.New("request must use JSON"), http.StatusUnsupportedMediaType)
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
		writeError(w, fmt.Errorf("manual supply account request body cannot exceed %d MiB", maxManualSupplyAccountJSONBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}
	writeError(w, errors.New("request data is invalid"), http.StatusBadRequest)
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
		strings.Contains(strings.ToLower(err.Error()), "targets"),
		strings.Contains(strings.ToLower(err.Error()), "workspace_id and account"),
		strings.Contains(strings.ToLower(err.Error()), "email is required"),
		strings.Contains(strings.ToLower(err.Error()), "credential email"),
		strings.Contains(strings.ToLower(err.Error()), "credential workspace"),
		strings.Contains(strings.ToLower(err.Error()), "sub2 json"),
		strings.Contains(strings.ToLower(err.Error()), "cannot exceed"):
		status = http.StatusBadRequest
	}
	writeError(w, err, status)
}
