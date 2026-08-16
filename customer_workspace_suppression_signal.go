package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const cpaDisabledScanNameLimit = 20

type customerHubCPAAuthFileBinding struct {
	Filename    string
	WorkspaceID string
}

type workspaceDisabledSignal struct {
	WorkspaceID     string
	ReasonCode      string
	Reason          string
	RemoteReference string
}

func workspaceDisabledSignalDedupeKey(signal workspaceDisabledSignal) string {
	return normalizeHubWorkspaceID(signal.WorkspaceID) + "\x00" +
		strings.TrimSpace(signal.ReasonCode) + "\x00" + strings.TrimSpace(signal.RemoteReference)
}

var explicitDisabledHTTPCodePattern = regexp.MustCompile(`(?i)(?:^|[^0-9])(401|429)(?:[^0-9]|$)`)

func explicitDisabledReasonCode(status int, values ...string) string {
	if status == http.StatusUnauthorized || status == http.StatusTooManyRequests {
		return strconv.Itoa(status)
	}
	for _, value := range values {
		match := explicitDisabledHTTPCodePattern.FindStringSubmatch(strings.TrimSpace(value))
		if len(match) == 2 {
			return match[1]
		}
	}
	return ""
}

func (account CustomerHubAccountHealth) explicitDisabledSignal() (workspaceDisabledSignal, bool) {
	disabled := account.Disabled || strings.EqualFold(strings.TrimSpace(account.Status), "disabled")
	workspaceID := normalizeHubWorkspaceID(account.WorkspaceID)
	code := explicitDisabledReasonCode(account.LastHTTPStatus, account.DisabledReason, account.ErrorMessage)
	if !disabled || workspaceID == "" || code == "" {
		return workspaceDisabledSignal{}, false
	}
	reason := strings.TrimSpace(account.DisabledReason)
	if reason == "" {
		reason = strings.TrimSpace(account.ErrorMessage)
	}
	return workspaceDisabledSignal{
		WorkspaceID:     workspaceID,
		ReasonCode:      code,
		Reason:          reason,
		RemoteReference: strconv.FormatInt(account.ID, 10),
	}, true
}

func (adapter *CustomerHubHTTPAdapter) ScanExplicitDisabledWorkspaceSignals(ctx context.Context) ([]workspaceDisabledSignal, error) {
	if adapter == nil {
		return nil, fmt.Errorf("hub adapter is nil")
	}
	switch adapter.config.HubType {
	case "sub2api":
		accounts, err := adapter.ListSub2Accounts(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]workspaceDisabledSignal, 0)
		seen := map[string]struct{}{}
		for _, account := range accounts {
			signal, ok := account.explicitDisabledSignal()
			if !ok && normalizeHubWorkspaceID(account.WorkspaceID) == "" {
				disabled := account.Disabled || strings.EqualFold(strings.TrimSpace(account.Status), "disabled")
				code := explicitDisabledReasonCode(account.LastHTTPStatus, account.DisabledReason, account.ErrorMessage)
				if disabled && code != "" {
					detail, detailErr := adapter.GetSub2Account(ctx, account.ID)
					if isSub2AccountNotFound(detailErr) {
						continue
					}
					if detailErr != nil {
						return nil, detailErr
					}
					// The list row is the persisted disabled evidence. The detail
					// endpoint is used only to resolve its exact full workspace.
					account.WorkspaceID = detail.WorkspaceID
					signal, ok = account.explicitDisabledSignal()
				}
			}
			if !ok {
				continue
			}
			key := workspaceDisabledSignalDedupeKey(signal)
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, signal)
		}
		return out, nil
	case "cpa":
		// CPA disabled discovery needs the repository's exact filename set. Do
		// not fall back to an unfiltered management list: large CPA instances
		// make that request expensive and the upstream API may ignore limits.
		return nil, nil
	default:
		return nil, ErrCustomerHub
	}
}

var customerHubCPADisabledScanCursor = struct {
	sync.Mutex
	next map[string]int
}{next: map[string]int{}}

func resetCustomerHubCPADisabledScanCursorForTest() {
	customerHubCPADisabledScanCursor.Lock()
	customerHubCPADisabledScanCursor.next = map[string]int{}
	customerHubCPADisabledScanCursor.Unlock()
}

func nextCustomerHubCPADisabledScanStart(hubID string, count int) int {
	if count <= 0 {
		return 0
	}
	hubID = strings.TrimSpace(hubID)
	customerHubCPADisabledScanCursor.Lock()
	defer customerHubCPADisabledScanCursor.Unlock()
	start := customerHubCPADisabledScanCursor.next[hubID]
	if start < 0 || start >= count {
		return 0
	}
	return start
}

func advanceCustomerHubCPADisabledScanCursor(hubID string, start, checked, count int) {
	if count <= 0 {
		return
	}
	if checked < 0 {
		checked = 0
	}
	hubID = strings.TrimSpace(hubID)
	customerHubCPADisabledScanCursor.Lock()
	customerHubCPADisabledScanCursor.next[hubID] = (start + checked) % count
	customerHubCPADisabledScanCursor.Unlock()
}

func (repository *CustomerRepository) listCustomerHubCPAAuthFileBindings(
	ctx context.Context,
	target customerHubStatusTarget,
) ([]customerHubCPAAuthFileBinding, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, fmt.Errorf("customer repository is not initialized")
	}
	if strings.TrimSpace(target.ConnectionID) == "" ||
		strings.TrimSpace(target.OrganizationID) == "" ||
		strings.TrimSpace(target.HubID) == "" {
		return nil, fmt.Errorf("cpa disabled scan target is incomplete")
	}
	rows, err := repository.database.pool.Query(ctx, `
		WITH raw_bindings AS (
			SELECT lower(btrim(warranty.hub_account_id)) AS filename,
			       lower(btrim(COALESCE(
			           NULLIF(warranty.workspace_external_id, ''),
			           NULLIF(item.workspace_id_snapshot, ''),
			           NULLIF(identity.workspace_external_id, ''),
			           ''
			       ))) AS workspace_id
			FROM customer_delivery_warranties warranty
			JOIN customer_hub_connections hub ON hub.id=warranty.hub_id
			JOIN supply_delivery_items item ON item.id=warranty.delivery_item_id
			LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
			LEFT JOIN supply_identities identity
			  ON identity.id=COALESCE(item.identity_id_snapshot, unit.identity_id)
			WHERE hub.id=$1::uuid
			  AND hub.organization_id=$2::uuid
			  AND hub.public_id=$3
			  AND hub.hub_type='cpa'
			  AND NULLIF(btrim(COALESCE(warranty.hub_account_id, '')), '') IS NOT NULL
			UNION ALL
			SELECT lower(btrim(operation.external_reference)) AS filename,
			       lower(btrim(COALESCE(
			           NULLIF(item.workspace_id_snapshot, ''),
			           NULLIF(identity.workspace_external_id, ''),
			           ''
			       ))) AS workspace_id
			FROM supply_adapter_operations operation
			JOIN customer_hub_connections hub ON hub.id=operation.hub_id
			JOIN supply_delivery_items item ON item.id=operation.delivery_item_id
			LEFT JOIN supply_units unit ON unit.id=item.supply_unit_id
			LEFT JOIN supply_identities identity
			  ON identity.id=COALESCE(item.identity_id_snapshot, unit.identity_id)
			WHERE hub.id=$1::uuid
			  AND hub.organization_id=$2::uuid
			  AND hub.public_id=$3
			  AND hub.hub_type='cpa'
			  AND operation.operation='import'
			  AND operation.state='succeeded'
			  AND NULLIF(btrim(COALESCE(operation.external_reference, '')), '') IS NOT NULL
		)
		SELECT filename, min(workspace_id) AS workspace_id
		FROM raw_bindings
		WHERE filename <> '' AND workspace_id <> ''
		GROUP BY filename
		HAVING count(DISTINCT workspace_id)=1
		ORDER BY filename`, target.ConnectionID, target.OrganizationID, target.HubID)
	if err != nil {
		return nil, fmt.Errorf("list CPA disabled scan bindings: %w", err)
	}
	defer rows.Close()

	bindings := make([]customerHubCPAAuthFileBinding, 0)
	for rows.Next() {
		var binding customerHubCPAAuthFileBinding
		if err := rows.Scan(&binding.Filename, &binding.WorkspaceID); err != nil {
			return nil, fmt.Errorf("scan CPA disabled binding: %w", err)
		}
		binding.Filename = normalizeCPAAuthFileName(binding.Filename)
		binding.WorkspaceID = normalizeHubWorkspaceID(binding.WorkspaceID)
		if binding.Filename == "" || binding.WorkspaceID == "" {
			continue
		}
		bindings = append(bindings, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read CPA disabled scan bindings: %w", err)
	}
	return bindings, nil
}

func (repository *CustomerRepository) scanCustomerHubCPAExplicitDisabledSignals(
	ctx context.Context,
	target customerHubStatusTarget,
	adapter *CustomerHubHTTPAdapter,
) ([]workspaceDisabledSignal, error) {
	if adapter == nil || !strings.EqualFold(strings.TrimSpace(adapter.config.HubType), "cpa") {
		return nil, fmt.Errorf("cpa disabled scan adapter is invalid")
	}
	bindings, err := repository.listCustomerHubCPAAuthFileBindings(ctx, target)
	if err != nil || len(bindings) == 0 {
		return nil, err
	}

	hubID := strings.TrimSpace(target.ConnectionID)
	start := nextCustomerHubCPADisabledScanStart(hubID, len(bindings))
	checked := 0
	defer func() {
		advanceCustomerHubCPADisabledScanCursor(hubID, start, checked, len(bindings))
	}()

	out := make([]workspaceDisabledSignal, 0)
	seen := map[string]struct{}{}
	for offset := 0; offset < len(bindings) && checked < cpaDisabledScanNameLimit; offset++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		binding := bindings[(start+offset)%len(bindings)]
		signals, err := adapter.scanCPAAuthFileExplicitDisabledSignalsByBinding(ctx, binding)
		if err != nil {
			return nil, fmt.Errorf("scan CPA auth-file %q: %w", binding.Filename, err)
		}
		checked++
		for _, signal := range signals {
			key := workspaceDisabledSignalDedupeKey(signal)
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, signal)
		}
	}
	return out, nil
}

func (adapter *CustomerHubHTTPAdapter) scanCPAAuthFileExplicitDisabledSignalsByBinding(
	ctx context.Context,
	binding customerHubCPAAuthFileBinding,
) ([]workspaceDisabledSignal, error) {
	binding.Filename = normalizeCPAAuthFileName(binding.Filename)
	binding.WorkspaceID = normalizeHubWorkspaceID(binding.WorkspaceID)
	if binding.Filename == "" || binding.WorkspaceID == "" {
		return nil, fmt.Errorf("cpa disabled scan binding is invalid")
	}
	response, body, err := adapter.doCPAAuthFileNameGET(ctx, binding.Filename)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("cpa auth-file name http_%d", response.StatusCode)
	}
	return parseCPAExplicitDisabledSignalsByBinding(body, binding)
}

func parseCPAExplicitDisabledSignalsByBinding(
	body []byte,
	binding customerHubCPAAuthFileBinding,
) ([]workspaceDisabledSignal, error) {
	binding.Filename = normalizeCPAAuthFileName(binding.Filename)
	binding.WorkspaceID = normalizeHubWorkspaceID(binding.WorkspaceID)
	if binding.Filename == "" || binding.WorkspaceID == "" {
		return nil, fmt.Errorf("cpa disabled scan binding is invalid")
	}
	var decoded any
	if len(body) == 0 {
		return nil, fmt.Errorf("cpa auth-files name response is empty")
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("decode cpa auth-files name response: %w", err)
	}
	if !cpaAuthFileResponseHasShape(decoded) {
		return nil, fmt.Errorf("cpa auth-files name response has an unknown schema")
	}
	present, _, err := parseCPAAuthFileByName(body, binding.Filename)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}

	parsed := parseCPAExplicitDisabledSignals(body)
	out := make([]workspaceDisabledSignal, 0, len(parsed))
	seen := map[string]struct{}{}
	for _, signal := range parsed {
		if normalizeCPAAuthFileName(signal.RemoteReference) != binding.Filename {
			return nil, errCPAAuthNameFilterIgnored
		}
		signal.WorkspaceID = binding.WorkspaceID
		signal.RemoteReference = binding.Filename
		key := workspaceDisabledSignalDedupeKey(signal)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, signal)
	}
	return out, nil
}

func cpaAuthFileResponseHasShape(node any) bool {
	switch value := node.(type) {
	case []any:
		return true
	case map[string]any:
		if len(value) == 0 {
			return true
		}
		for _, key := range []string{"name", "filename", "file_name", "path", "id"} {
			if candidate := normalizeCPAAuthFileName(stringFromAny(value[key])); candidate != "" {
				return true
			}
		}
		for _, key := range []string{"auth_files", "files", "data", "items"} {
			if nested, ok := value[key]; ok {
				switch nested.(type) {
				case []any, map[string]any:
					return true
				}
			}
		}
		for _, nested := range value {
			if cpaAuthFileResponseHasShape(nested) {
				return true
			}
		}
	}
	return false
}

func parseCPAExplicitDisabledSignals(body []byte) []workspaceDisabledSignal {
	var decoded any
	if len(body) == 0 || json.Unmarshal(body, &decoded) != nil {
		return nil
	}
	out := make([]workspaceDisabledSignal, 0)
	seen := map[string]struct{}{}
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case []any:
			for _, item := range value {
				walk(item)
			}
		case map[string]any:
			name := ""
			for _, key := range []string{"name", "filename", "file_name", "path", "id"} {
				if candidate := normalizeCPAAuthFileName(stringFromAny(value[key])); candidate != "" {
					name = candidate
					break
				}
			}
			disabled, disabledKnown := boolFromAny(value["disabled"])
			if strings.EqualFold(strings.TrimSpace(stringFromAny(value["status"])), "disabled") {
				disabled, disabledKnown = true, true
			}
			reason := firstNonEmptyAny(
				value["disabled_reason"], value["status_message"], value["statusMessage"],
				value["error_message"], value["last_error"], value["error"], value["reason"],
			)
			status := 0
			for _, key := range []string{"last_http_status", "http_status", "status_code", "error_code"} {
				if parsed, ok := int64FromAny(value[key]); ok && parsed >= 100 && parsed <= 599 {
					status = int(parsed)
					break
				}
			}
			code := explicitDisabledReasonCode(status, reason, stringFromAny(value["error_code"]))
			if name != "" && disabledKnown && disabled && code != "" {
				signal := workspaceDisabledSignal{
					ReasonCode: code, Reason: reason, RemoteReference: name,
				}
				key := workspaceDisabledSignalDedupeKey(signal)
				if _, duplicate := seen[key]; !duplicate {
					seen[key] = struct{}{}
					out = append(out, signal)
				}
			}
			for _, key := range []string{"auth_files", "files", "data", "items"} {
				if nested, ok := value[key]; ok {
					walk(nested)
				}
			}
		}
	}
	walk(decoded)
	return out
}
