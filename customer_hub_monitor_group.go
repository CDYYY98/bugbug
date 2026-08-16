package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

const (
	sub2GroupsAllPath           = "/api/v1/admin/groups/all"
	sub2MonitorGroupName        = "【爆炸车】专用监控分组，不可删！后果自负！"
	sub2MonitorGroupMarker      = "teambug-monitor-group"
	sub2MonitorGroupConnMarker  = "teambug-monitor-connection"
	sub2MonitorGroupDescription = "teambug-monitor-group。由爆炸车 Team 自动创建，仅统计本系统推送的账号。请不要删除此分组，不要把用户 API Key 绑到此组，也不要手动往里加号。"
	sub2MonitorGroupPlatform    = "openai"
	errSub2MonitorGroupNotReady = "sub2 monitor group is not ready"
)

// ErrSub2MonitorGroupUnavailable marks a failure which happened before the
// account import was sent. Callers can safely retry the same idempotency key;
// it is deliberately distinct from ErrSupplyOperationUncertain.
var ErrSub2MonitorGroupUnavailable = errors.New("sub2 monitor group is unavailable")

// ErrSub2MonitorGroupPrivacyUnconfirmed marks a known monitor group whose
// exclusive state could not be established. Imports must not fall back to a
// persisted public group after this error.
var ErrSub2MonitorGroupPrivacyUnconfirmed = errors.New("sub2 monitor group privacy is unconfirmed")

func unionHubGroupIDs(groupIDs []int, extra ...int) []int {
	seen := map[int]struct{}{}
	out := make([]int, 0, len(groupIDs)+len(extra))
	for _, id := range append(append([]int(nil), groupIDs...), extra...) {
		if id <= 0 {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}

func stripHubGroupID(groupIDs []int, stripID int) []int {
	if stripID <= 0 {
		if groupIDs == nil {
			return []int{}
		}
		return append([]int(nil), groupIDs...)
	}
	out := make([]int, 0, len(groupIDs))
	for _, id := range groupIDs {
		if id == stripID {
			continue
		}
		out = append(out, id)
	}
	return out
}

func sub2MonitorGroupNameForHub(hubPublicID string) string {
	return sub2MonitorGroupName + "·" + strings.TrimSpace(hubPublicID)
}

func sub2MonitorGroupDescriptionForHub(hubConnectionID string) string {
	return sub2MonitorGroupDescription + "\n" + sub2MonitorGroupConnMarker + "=" + strings.TrimSpace(hubConnectionID)
}

// monitorGroupConnectionID is intentionally the TeamBug Hub connection id,
// rather than a remote Sub2 property. Two customer connections can target the
// same remote Sub2 instance, but their capacity must never be co-mingled.
func (adapter *CustomerHubHTTPAdapter) monitorGroupConnectionID() (string, error) {
	if adapter == nil {
		return "", errors.New("hub adapter is nil")
	}
	for _, candidate := range []string{adapter.config.HubID, adapter.config.InternalID} {
		if id := strings.TrimSpace(candidate); id != "" {
			return id, nil
		}
	}
	return "", errors.New("sub2 monitor group requires a stable hub connection id")
}

func (adapter *CustomerHubHTTPAdapter) monitorGroupName() (string, error) {
	connectionID, err := adapter.monitorGroupConnectionID()
	if err != nil {
		return "", err
	}
	return sub2MonitorGroupNameForHub(connectionID), nil
}

func (adapter *CustomerHubHTTPAdapter) monitorGroupDescription() (string, error) {
	connectionID, err := adapter.monitorGroupConnectionID()
	if err != nil {
		return "", err
	}
	return sub2MonitorGroupDescriptionForHub(connectionID), nil
}

func sub2GroupHasMonitorMarker(group CustomerHubGroup) bool {
	return strings.Contains(group.Description, sub2MonitorGroupMarker)
}

func (adapter *CustomerHubHTTPAdapter) effectiveImportGroupIDs() []int {
	if adapter == nil {
		return nil
	}
	return unionHubGroupIDs(adapter.config.GroupIDs, adapter.config.MonitorGroupID)
}

func (adapter *CustomerHubHTTPAdapter) EnsureMonitorGroup(ctx context.Context) (CustomerHubGroup, error) {
	if adapter == nil {
		return CustomerHubGroup{}, errors.New("hub adapter is nil")
	}
	if adapter.config.HubType != "sub2api" {
		return CustomerHubGroup{}, nil
	}
	adapter.monitorGroupMu.Lock()
	defer adapter.monitorGroupMu.Unlock()
	if adapter.monitorGroupAttempted {
		return adapter.monitorGroup, adapter.monitorGroupErr
	}
	adapter.monitorGroupAttempted = true
	group, err := adapter.resolveMonitorGroup(ctx)
	if err != nil {
		adapter.monitorGroupErr = err
		return CustomerHubGroup{}, adapter.monitorGroupErr
	}
	adapter.config.MonitorGroupID = group.ID
	adapter.config.MonitorGroupName = group.Name
	if persist := adapter.config.PersistMonitorGroup; persist != nil {
		if err := persist(ctx, group.ID, group.Name); err != nil {
			adapter.monitorGroupErr = err
			return CustomerHubGroup{}, adapter.monitorGroupErr
		}
	}
	adapter.monitorGroup = group
	return adapter.monitorGroup, nil
}

func (adapter *CustomerHubHTTPAdapter) resolveMonitorGroup(ctx context.Context) (CustomerHubGroup, error) {
	targetName, err := adapter.monitorGroupName()
	if err != nil {
		return CustomerHubGroup{}, err
	}
	if adapter.config.MonitorGroupID > 0 {
		group, status, err := adapter.getSub2Group(ctx, adapter.config.MonitorGroupID)
		if err == nil && status >= 200 && status < 300 && adapter.persistedMonitorGroupIsUsable(group, targetName) {
			return adapter.ensureMonitorGroupPrivate(ctx, group)
		}
		if err != nil || (status != http.StatusNotFound && status != 0 && (status < 200 || status >= 300)) {
			return CustomerHubGroup{ID: adapter.config.MonitorGroupID, Name: adapter.config.MonitorGroupName}, nil
		}
	}
	groups, err := adapter.listAllSub2Groups(ctx)
	if err != nil {
		if adapter.config.MonitorGroupID > 0 {
			return CustomerHubGroup{ID: adapter.config.MonitorGroupID, Name: adapter.config.MonitorGroupName}, nil
		}
		return CustomerHubGroup{}, err
	}
	// Keep a legacy shared monitor group when this exact Hub connection already
	// persisted it. Moving it silently would orphan the accounts already in the
	// group from capacity accounting and can trigger an unnecessary refill. New
	// connections (which have no persisted id) never take this path.
	if adapter.config.MonitorGroupID > 0 {
		if persisted, ok := findGroupByID(groups, adapter.config.MonitorGroupID); ok && adapter.persistedMonitorGroupIsUsable(persisted, targetName) {
			return adapter.ensureMonitorGroupPrivate(ctx, persisted)
		}
	}
	if found, ok := findOwnedMonitorGroup(groups, targetName); ok {
		return adapter.ensureMonitorGroupPrivate(ctx, found)
	}
	description, err := adapter.monitorGroupDescription()
	if err != nil {
		return CustomerHubGroup{}, err
	}
	created, status, body, err := adapter.createSub2Group(ctx, targetName, description)
	if err != nil {
		return CustomerHubGroup{}, err
	}
	if status >= 200 && status < 300 && created.ID > 0 && sub2GroupBelongsToConnection(created, targetName) {
		// Do not treat an omitted response field as proof of privacy. Older
		// deployments may accept the request but omit or ignore the flag.
		if created.IsExclusive == nil || !*created.IsExclusive {
			return adapter.ensureMonitorGroupPrivate(ctx, created)
		}
		return created, nil
	}
	if status == http.StatusConflict || status == http.StatusBadRequest || status >= http.StatusInternalServerError {
		groups, listErr := adapter.listAllSub2Groups(ctx)
		if listErr != nil {
			return CustomerHubGroup{}, listErr
		}
		if found, ok := findOwnedMonitorGroup(groups, targetName); ok {
			return adapter.ensureMonitorGroupPrivate(ctx, found)
		}
	}
	if status < 200 || status >= 300 {
		return CustomerHubGroup{}, fmt.Errorf("sub2 create monitor group http_%d %s", status, trimHubBody(body, http.StatusText(status)))
	}
	return CustomerHubGroup{}, errors.New("sub2 create monitor group omitted id")
}

func findGroupByName(groups []CustomerHubGroup, name string) (CustomerHubGroup, bool) {
	for _, group := range groups {
		if group.Name == name && group.ID > 0 {
			return group, true
		}
	}
	return CustomerHubGroup{}, false
}

func findOwnedMonitorGroup(groups []CustomerHubGroup, name string) (CustomerHubGroup, bool) {
	group, ok := findGroupByName(groups, name)
	if !ok || !sub2GroupHasMonitorMarker(group) {
		return CustomerHubGroup{}, false
	}
	return group, true
}

func sub2GroupBelongsToConnection(group CustomerHubGroup, targetName string) bool {
	return group.ID > 0 && group.Name == targetName && sub2GroupHasMonitorMarker(group)
}

func (adapter *CustomerHubHTTPAdapter) persistedMonitorGroupIsUsable(group CustomerHubGroup, targetName string) bool {
	if group.ID <= 0 || !sub2GroupHasMonitorMarker(group) {
		return false
	}
	if sub2GroupBelongsToConnection(group, targetName) || group.Name == sub2MonitorGroupName {
		return true
	}
	connectionID, err := adapter.monitorGroupConnectionID()
	return err == nil && strings.Contains(group.Description, sub2MonitorGroupConnMarker+"="+connectionID)
}

func (adapter *CustomerHubHTTPAdapter) ensureMonitorGroupPrivate(ctx context.Context, group CustomerHubGroup) (CustomerHubGroup, error) {
	if group.ID <= 0 {
		return CustomerHubGroup{}, monitorGroupPrivacyError(errors.New("sub2 monitor group omitted id"))
	}
	if group.IsExclusive != nil && *group.IsExclusive {
		return group, nil
	}
	updated, status, body, err := adapter.updateSub2GroupPrivacy(ctx, group.ID)
	if err != nil {
		return CustomerHubGroup{}, monitorGroupPrivacyError(err)
	}
	if status < 200 || status >= 300 {
		return CustomerHubGroup{}, monitorGroupPrivacyError(fmt.Errorf("sub2 update monitor group privacy http_%d %s", status, trimHubBody(body, http.StatusText(status))))
	}
	if updated.IsExclusive == nil {
		verified, verifyStatus, verifyErr := adapter.getSub2Group(ctx, group.ID)
		if verifyErr != nil {
			return CustomerHubGroup{}, monitorGroupPrivacyError(verifyErr)
		}
		if verifyStatus < 200 || verifyStatus >= 300 {
			return CustomerHubGroup{}, monitorGroupPrivacyError(fmt.Errorf("sub2 verify monitor group privacy http_%d", verifyStatus))
		}
		updated = verified
	}
	if updated.IsExclusive == nil || !*updated.IsExclusive {
		return CustomerHubGroup{}, monitorGroupPrivacyError(errors.New("Sub2 did not confirm is_exclusive=true"))
	}
	if updated.ID <= 0 {
		updated.ID = group.ID
	}
	if updated.Name == "" {
		updated.Name = group.Name
	}
	if updated.Description == "" {
		updated.Description = group.Description
	}
	return updated, nil
}

func monitorGroupPrivacyError(cause error) error {
	if cause == nil {
		return ErrSub2MonitorGroupPrivacyUnconfirmed
	}
	return fmt.Errorf("%w: %v", ErrSub2MonitorGroupPrivacyUnconfirmed, cause)
}

func findGroupByID(groups []CustomerHubGroup, id int) (CustomerHubGroup, bool) {
	for _, group := range groups {
		if group.ID == id && group.ID > 0 {
			return group, true
		}
	}
	return CustomerHubGroup{}, false
}

func (adapter *CustomerHubHTTPAdapter) getSub2Group(ctx context.Context, groupID int) (CustomerHubGroup, int, error) {
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, fmt.Sprintf("%s/%d", sub2GroupsPath, groupID), nil)
	if err != nil {
		return CustomerHubGroup{}, 0, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubGroup{}, 0, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return CustomerHubGroup{}, response.StatusCode, nil
	}
	group := parseSub2Group(body)
	if group.ID == 0 {
		group.ID = groupID
	}
	return group, response.StatusCode, nil
}

func (adapter *CustomerHubHTTPAdapter) listAllSub2Groups(ctx context.Context) ([]CustomerHubGroup, error) {
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, sub2GroupsAllPath, nil)
	if err != nil {
		return nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("sub2 list groups http_%d", response.StatusCode)
	}
	return extractHubGroups(body), nil
}

func (adapter *CustomerHubHTTPAdapter) createSub2Group(ctx context.Context, name, description string) (CustomerHubGroup, int, []byte, error) {
	payload := map[string]any{
		"name":            name,
		"description":     description,
		"platform":        sub2MonitorGroupPlatform,
		"is_exclusive":    true,
		"rate_multiplier": 1,
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodPost, sub2GroupsPath, payload)
	if err != nil {
		return CustomerHubGroup{}, 0, nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubGroup{}, 0, nil, err
	}
	group := parseSub2Group(body)
	if group.Name == "" {
		group.Name = name
	}
	if group.Description == "" {
		group.Description = description
	}
	return group, response.StatusCode, body, nil
}

func (adapter *CustomerHubHTTPAdapter) updateSub2GroupPrivacy(ctx context.Context, groupID int) (CustomerHubGroup, int, []byte, error) {
	request, err := adapter.newJSONRequest(ctx, http.MethodPut, fmt.Sprintf("%s/%d", sub2GroupsPath, groupID), map[string]any{
		"is_exclusive": true,
	})
	if err != nil {
		return CustomerHubGroup{}, 0, nil, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return CustomerHubGroup{}, 0, nil, err
	}
	return parseSub2Group(body), response.StatusCode, body, nil
}

func parseSub2Group(body []byte) CustomerHubGroup {
	groups := extractHubGroups(body)
	if len(groups) == 1 {
		return groups[0]
	}
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return CustomerHubGroup{}
	}
	object, ok := decoded.(map[string]any)
	if !ok {
		return CustomerHubGroup{}
	}
	if nested, exists := object["data"].(map[string]any); exists {
		object = nested
	}
	group := CustomerHubGroup{
		ID:          intFromAny(object["id"]),
		Name:        stringFromAny(object["name"]),
		Description: stringFromAny(object["description"]),
		IsExclusive: optionalBoolFromAny(object["is_exclusive"]),
	}
	if group.ID == 0 {
		group.ID = intFromAny(object["group_id"])
	}
	return group
}

func (adapter *CustomerHubHTTPAdapter) healSub2AccountMonitorMembership(ctx context.Context, accountID int64, name string) error {
	if adapter == nil || accountID <= 0 || adapter.config.MonitorGroupID <= 0 {
		return nil
	}
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, fmt.Sprintf("%s/%d", sub2HealthPath, accountID), nil)
	if err != nil {
		return err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return fmt.Errorf("%w: sub2 account group read failed", ErrSupplyOperationUncertain)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("%w: sub2 account group read http_%d", ErrSupplyOperationUncertain, response.StatusCode)
	}
	existing, groupsPresent := extractSub2AccountGroupIDsWithPresence(body)
	if !groupsPresent {
		return fmt.Errorf("%w: sub2 account group read omitted group_ids", ErrSupplyOperationUncertain)
	}
	merged := unionHubGroupIDs(existing, append([]int(nil), adapter.config.GroupIDs...)...)
	merged = unionHubGroupIDs(merged, adapter.config.MonitorGroupID)
	payload := map[string]any{"group_ids": merged}
	if strings.TrimSpace(name) != "" {
		payload["name"] = name
	}
	update, err := adapter.newJSONRequest(ctx, http.MethodPut, fmt.Sprintf("%s/%d", sub2HealthPath, accountID), payload)
	if err != nil {
		return err
	}
	response, _, err = adapter.do(update)
	if err != nil {
		return fmt.Errorf("%w: sub2 account group update failed", ErrSupplyOperationUncertain)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("%w: sub2 account group update http_%d", ErrSupplyOperationUncertain, response.StatusCode)
	}
	return nil
}

func extractSub2AccountGroupIDs(body []byte) []int {
	groups, _ := extractSub2AccountGroupIDsWithPresence(body)
	return groups
}

func extractSub2AccountGroupIDsWithPresence(body []byte) ([]int, bool) {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, false
	}
	candidates := []any{decoded}
	if root, ok := decoded.(map[string]any); ok {
		if nested, exists := root["data"]; exists {
			candidates = append(candidates, nested)
			if object, ok := nested.(map[string]any); ok {
				if account, exists := object["account"]; exists {
					candidates = append(candidates, account)
				}
			}
		}
		if nested, exists := root["account"]; exists {
			candidates = append(candidates, nested)
		}
	}
	for _, candidate := range candidates {
		object, ok := candidate.(map[string]any)
		if !ok {
			continue
		}
		raw, exists := object["group_ids"]
		if !exists {
			raw, exists = object["groups"]
		}
		if !exists {
			continue
		}
		typed, ok := raw.([]any)
		if !ok {
			return nil, false
		}
		out := make([]int, 0, len(typed))
		for _, item := range typed {
			id := intFromAny(item)
			if id <= 0 {
				if nested, ok := item.(map[string]any); ok {
					id = intFromAny(nested["id"])
					if id <= 0 {
						id = intFromAny(nested["group_id"])
					}
				}
			}
			if id <= 0 {
				return nil, false
			}
			out = append(out, id)
		}
		return unionHubGroupIDs(out), true
	}
	return nil, false
}
