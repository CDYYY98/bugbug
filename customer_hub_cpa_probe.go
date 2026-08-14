package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

func init() {
	registerHubWorkspaceModule(cpaWorkspaceModule{})
}

type cpaWorkspaceModule struct{}

func (cpaWorkspaceModule) HubType() string { return "cpa" }

func (cpaWorkspaceModule) PinCandidates(ctx context.Context, repository *CustomerRepository, adapter *CustomerHubHTTPAdapter, workspaceID string) ([]ProbePin, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if repository == nil || repository.database == nil || repository.database.pool == nil || workspaceID == "" {
		return nil, nil
	}
	seen := map[string]struct{}{}
	pins := make([]ProbePin, 0, 10)
	add := func(ref string) {
		ref = trustedCPAFileNameOverride(ref)
		if ref == "" {
			return
		}
		key := normalizeCPAAuthFileName(ref)
		if _, exists := seen[key]; exists || len(pins) >= 10 {
			return
		}
		seen[key] = struct{}{}
		pins = append(pins, ProbePin{Ref: ref, WorkspaceID: workspaceID})
	}
	// Prefer the exact filename recorded when this Hub received the delivery.
	// This supports both the current product--remaining--workspace naming and
	// historical email.workspace files without guessing from an email address.
	if adapter != nil && strings.TrimSpace(adapter.config.InternalID) != "" {
		rows, err := repository.database.pool.Query(ctx, `
			SELECT DISTINCT warranty.hub_account_id
			FROM customer_delivery_warranties warranty
			WHERE warranty.hub_id=$1::uuid
			  AND lower(warranty.workspace_external_id)=$2
			  AND lower(COALESCE(warranty.hub_account_id, '')) LIKE '%.json'
			LIMIT 10`, adapter.config.InternalID, workspaceID)
		if err == nil {
			for rows.Next() {
				var ref string
				if scanErr := rows.Scan(&ref); scanErr == nil {
					add(ref)
				}
			}
			rows.Close()
		}
	}
	if len(pins) > 0 {
		return pins, nil
	}
	short := hubWorkspaceShortID(workspaceID)
	rows, err := repository.database.pool.Query(ctx, `
		SELECT DISTINCT lower(email)
		FROM (
			SELECT identity.canonical_email_normalized AS email
			FROM supply_identities identity
			WHERE lower(identity.workspace_external_id)=$1
			UNION
			SELECT item.email_snapshot
			FROM supply_delivery_items item
			WHERE lower(item.workspace_id_snapshot)=$1
			UNION
			SELECT warranty.email_normalized
			FROM customer_delivery_warranties warranty
			WHERE lower(warranty.workspace_external_id)=$1
		) emails
		WHERE email IS NOT NULL AND btrim(email) <> ''
		LIMIT 10`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return nil, err
		}
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "" || short == "" {
			continue
		}
		add(email + "." + short + ".json")
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(pins) == 0 && short != "" {
		add("probe." + short + ".json")
	}
	return pins, nil
}

func (module cpaWorkspaceModule) ProbeAttempt(ctx context.Context, adapter *CustomerHubHTTPAdapter, pin ProbePin, workspaceID string, attempt int) ProbeHit {
	hit := ProbeHit{
		HubType:     "cpa",
		WorkspaceID: normalizeHubWorkspaceID(workspaceID),
		Attempt:     attempt,
		PinRef:      strings.TrimSpace(pin.Ref),
		Class:       probeClassTimeout,
	}
	if adapter != nil {
		hit.HubID = adapter.config.InternalID
	}
	started := time.Now()
	status, body, err := adapter.probeCPAWorkspaceUsage(ctx, pin.Ref, workspaceID)
	hit.LatencyMS = int(time.Since(started).Milliseconds())
	if err != nil {
		if ctx.Err() != nil || strings.Contains(strings.ToLower(err.Error()), "timeout") {
			hit.Class = probeClassTimeout
			return hit
		}
		hit.Class = probeClassOther
		hit.Note = err.Error()
		return hit
	}
	hit.HTTPStatus = status
	hit.Pinned = cpaProbePinned(body, pin.Ref, workspaceID)
	hit.Class = module.Classify(hit)
	if !hit.Pinned && hit.Class == probeClassWorkspaceDead {
		hit.Class = probeClassUnpinned
	}
	return hit
}

func (cpaWorkspaceModule) Classify(hit ProbeHit) ProbeClass {
	if !hit.Pinned && hit.HTTPStatus != 0 {
		if hit.HTTPStatus == 402 || workspaceDeadText(hit.Note) {
			return probeClassUnpinned
		}
	}
	if hit.HTTPStatus == 402 || workspaceDeadText(hit.Note) {
		return probeClassWorkspaceDead
	}
	if hit.HTTPStatus == 401 {
		return probeClassAccountDead
	}
	if hit.HTTPStatus == 429 {
		return probeClassRateLimit
	}
	if hit.HTTPStatus == 0 {
		return probeClassTimeout
	}
	if hit.HTTPStatus >= 200 && hit.HTTPStatus < 300 {
		if hit.Pinned {
			return probeClassOK
		}
		return probeClassUnpinned
	}
	return probeClassOther
}

func (cpaWorkspaceModule) ComplementAfterKill(ctx context.Context, repository *CustomerRepository, adapter *CustomerHubHTTPAdapter, organizationID, workspaceID string) error {
	if repository == nil || adapter == nil {
		return nil
	}
	_, err := repository.deleteCollapsedCPAWorkspaceFiles(ctx, adapter, organizationID, workspaceID, nil)
	return err
}

func cpaProbePinned(body []byte, pinRef, workspaceID string) bool {
	pinRef = strings.ToLower(strings.TrimSpace(pinRef))
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	short := hubWorkspaceShortID(workspaceID)
	text := strings.ToLower(string(body))
	if pinRef != "" && strings.Contains(text, pinRef) {
		return true
	}
	if short != "" && strings.Contains(text, short) && (strings.Contains(text, "auth_file") || strings.Contains(text, "account_id")) {
		var decoded map[string]any
		if json.Unmarshal(body, &decoded) != nil {
			return false
		}
		accountID := firstNonEmptyAny(decoded["account_id"], decoded["chatgpt_account_id"], valueFromObject(objectFromAny(decoded["auth_file"]), "account_id"))
		authFile := firstNonEmptyAny(decoded["auth_file"], decoded["filename"], decoded["name"])
		if normalizeHubWorkspaceID(accountID) == workspaceID {
			return true
		}
		if short != "" && strings.Contains(strings.ToLower(authFile), short) {
			return true
		}
		return false
	}
	// No echo: cannot prove pin (R3).
	return false
}

func (adapter *CustomerHubHTTPAdapter) probeCPAWorkspaceUsage(ctx context.Context, pinRef, workspaceID string) (int, []byte, error) {
	if adapter == nil {
		return 0, nil, errors.New("hub adapter is nil")
	}
	payload := map[string]any{
		"model":             cpaWorkspaceProbeModel(),
		"input":             "ping",
		"max_output_tokens": 1,
	}
	probeAdapter := &CustomerHubHTTPAdapter{config: adapter.config, client: adapter.client}
	if override := strings.TrimSpace(os.Getenv("CODEXFLOW_CPA_PROBE_BASE_URL")); override != "" {
		probeAdapter.config.BaseURL = strings.TrimRight(override, "/")
	}
	request, err := probeAdapter.newJSONRequest(ctx, "POST", "/v1/responses", payload)
	if err != nil {
		return 0, nil, err
	}
	if pinRef != "" {
		request.Header.Set("X-Cpa-Auth-File", pinRef)
	}
	if workspaceID != "" {
		request.Header.Set("X-Account-Id", workspaceID)
		request.Header.Set("ChatGPT-Account-ID", workspaceID)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	request = request.WithContext(probeCtx)
	response, body, err := adapter.do(request)
	if err != nil {
		return 0, nil, err
	}
	return response.StatusCode, body, nil
}

func cpaWorkspaceProbeModel() string {
	if model := strings.TrimSpace(os.Getenv("CODEXFLOW_CPA_PROBE_MODEL")); model != "" {
		return model
	}
	return "gpt-4.1-nano"
}
