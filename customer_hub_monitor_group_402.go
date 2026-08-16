package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var sub2PaymentRequiredHTTPCodePattern = regexp.MustCompile(`(?i)(?:^|[^0-9])402(?:[^0-9]|$)`)

type sub2MonitorGroup402CleanupResult struct {
	Workspaces int
	Accounts   int
}

type sub2AccountMembership struct {
	Account  CustomerHubAccountHealth
	GroupIDs []int
	ETag     string
}

func sub2AccountReportsPaymentRequired(account CustomerHubAccountHealth) bool {
	if account.LastHTTPStatus != 0 {
		return account.LastHTTPStatus == http.StatusPaymentRequired
	}
	for _, value := range []string{account.Status, account.DisabledReason, account.ErrorMessage} {
		value = strings.TrimSpace(value)
		if sub2PaymentRequiredHTTPCodePattern.MatchString(value) {
			return true
		}
		value = strings.ToLower(value)
		if strings.Contains(value, "payment_required") || strings.Contains(value, "payment required") {
			return true
		}
	}
	return false
}

func sub2GroupIDsContain(groupIDs []int, groupID int) bool {
	return slices.Contains(groupIDs, groupID)
}

func equalSub2GroupIDs(left, right []int) bool {
	return slices.Equal(unionHubGroupIDs(left), unionHubGroupIDs(right))
}

func sub2GroupDescriptionHasConnection(group CustomerHubGroup, connectionID string) bool {
	want := sub2MonitorGroupConnMarker + "=" + strings.TrimSpace(connectionID)
	for _, line := range strings.Split(strings.ReplaceAll(group.Description, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

func (adapter *CustomerHubHTTPAdapter) validateSub2MonitorGroupOwnership(ctx context.Context) error {
	if err := adapter.requireSub2HealthAdapter(); err != nil {
		return err
	}
	monitorGroupID := adapter.config.MonitorGroupID
	if monitorGroupID <= 0 {
		return fmt.Errorf("%w: %s", ErrSub2MonitorGroupUnavailable, errSub2MonitorGroupNotReady)
	}
	targetName, err := adapter.monitorGroupName()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSub2MonitorGroupUnavailable, err)
	}
	connectionID, err := adapter.monitorGroupConnectionID()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSub2MonitorGroupUnavailable, err)
	}
	group, status, err := adapter.getSub2Group(ctx, monitorGroupID)
	if err != nil {
		return fmt.Errorf("%w: monitor group read failed: %v", ErrSub2MonitorGroupUnavailable, err)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return fmt.Errorf("%w: monitor group read http_%d", ErrSub2MonitorGroupUnavailable, status)
	}
	owned := sub2GroupBelongsToConnection(group, targetName) ||
		(sub2GroupHasMonitorMarker(group) && sub2GroupDescriptionHasConnection(group, connectionID))
	if group.ID != monitorGroupID || !owned {
		return fmt.Errorf("%w: monitor group ownership marker mismatch", ErrSub2MonitorGroupUnavailable)
	}
	return nil
}

func (adapter *CustomerHubHTTPAdapter) readSub2AccountMembership(ctx context.Context, accountID int64) (sub2AccountMembership, error) {
	if accountID <= 0 {
		return sub2AccountMembership{}, errors.New("sub2 account id must be positive")
	}
	pathname := sub2HealthPath + "/" + strconv.FormatInt(accountID, 10)
	request, err := adapter.newJSONRequest(ctx, http.MethodGet, pathname, nil)
	if err != nil {
		return sub2AccountMembership{}, err
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return sub2AccountMembership{}, fmt.Errorf("%w: sub2 account membership read failed", ErrSupplyOperationUncertain)
	}
	if response.StatusCode == http.StatusNotFound {
		return sub2AccountMembership{}, fmt.Errorf("%w: account %d", ErrCustomerHubAccountNotFound, accountID)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return sub2AccountMembership{}, newCustomerHubManagementError("get_account_membership", response.StatusCode, body, response.Status)
	}
	if message := sub2ManagementEnvelopeError(body); message != "" {
		return sub2AccountMembership{}, &CustomerHubManagementError{
			Operation: "get_account_membership", StatusCode: response.StatusCode, Message: message,
		}
	}
	account, err := parseSub2AccountHealthDetail(body)
	if err != nil {
		return sub2AccountMembership{}, fmt.Errorf("parse sub2 account %d membership: %w", accountID, err)
	}
	if account.ID != accountID {
		return sub2AccountMembership{}, fmt.Errorf("%w: requested id %d, response id %d", ErrCustomerHubAccountIdentityMismatch, accountID, account.ID)
	}
	groupIDs, present := extractSub2AccountGroupIDsWithPresence(body)
	if !present {
		return sub2AccountMembership{}, fmt.Errorf("%w: sub2 account %d omitted group_ids", ErrSupplyOperationUncertain, accountID)
	}
	return sub2AccountMembership{Account: account, GroupIDs: groupIDs, ETag: response.Header.Get("ETag")}, nil
}

func (adapter *CustomerHubHTTPAdapter) removeSub2MonitorGroupMembership(ctx context.Context, membership sub2AccountMembership, workspaceID string) (bool, error) {
	monitorGroupID := adapter.config.MonitorGroupID
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if membership.Account.ID <= 0 || workspaceID == "" {
		return false, errors.New("sub2 account membership identity is incomplete")
	}
	if normalizeHubWorkspaceID(membership.Account.WorkspaceID) != workspaceID {
		return false, nil
	}
	if !sub2GroupIDsContain(membership.GroupIDs, monitorGroupID) {
		return false, nil
	}
	// Refresh immediately before the full-array PUT. If Sub2 exposes an ETag,
	// send it as an optimistic concurrency guard; otherwise the second read at
	// least preserves groups added before this update began.
	latest, err := adapter.readSub2AccountMembership(ctx, membership.Account.ID)
	if isSub2AccountNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if normalizeHubWorkspaceID(latest.Account.WorkspaceID) != workspaceID || !sub2GroupIDsContain(latest.GroupIDs, monitorGroupID) {
		return false, nil
	}
	membership = latest
	remaining := stripHubGroupID(unionHubGroupIDs(membership.GroupIDs), monitorGroupID)
	pathname := sub2HealthPath + "/" + strconv.FormatInt(membership.Account.ID, 10)
	request, err := adapter.newJSONRequest(ctx, http.MethodPut, pathname, map[string]any{"group_ids": remaining})
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(membership.ETag) != "" {
		request.Header.Set("If-Match", membership.ETag)
	}
	response, body, err := adapter.do(request)
	if err != nil {
		return false, fmt.Errorf("%w: sub2 account monitor membership update failed", ErrSupplyOperationUncertain)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return false, newCustomerHubManagementError("remove_monitor_group_membership", response.StatusCode, body, response.Status)
	}
	if message := sub2ManagementEnvelopeError(body); message != "" {
		return false, &CustomerHubManagementError{
			Operation: "remove_monitor_group_membership", StatusCode: response.StatusCode, Message: message,
		}
	}
	verified, err := adapter.readSub2AccountMembership(ctx, membership.Account.ID)
	if err != nil {
		return false, fmt.Errorf("%w: sub2 account monitor membership verification failed: %v", ErrSupplyOperationUncertain, err)
	}
	if normalizeHubWorkspaceID(verified.Account.WorkspaceID) != workspaceID {
		return false, fmt.Errorf("%w: sub2 account workspace changed during monitor membership update", ErrSupplyOperationUncertain)
	}
	if sub2GroupIDsContain(verified.GroupIDs, monitorGroupID) {
		return false, fmt.Errorf("%w: sub2 account remains in monitor group after update", ErrSupplyOperationUncertain)
	}
	if !equalSub2GroupIDs(verified.GroupIDs, remaining) {
		return false, fmt.Errorf("%w: non-monitor group membership changed during update", ErrSupplyOperationUncertain)
	}
	return true, nil
}

func (adapter *CustomerHubHTTPAdapter) monitorGroupWorkspaceHasPaymentRequired(ctx context.Context, accounts []CustomerHubAccountHealth, workspaceID string) (bool, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	for _, account := range accounts {
		listedWorkspaceID := normalizeHubWorkspaceID(account.WorkspaceID)
		if listedWorkspaceID != "" && listedWorkspaceID != workspaceID {
			continue
		}
		membership, err := adapter.readSub2AccountMembership(ctx, account.ID)
		if isSub2AccountNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if normalizeHubWorkspaceID(membership.Account.WorkspaceID) != workspaceID || !sub2GroupIDsContain(membership.GroupIDs, adapter.config.MonitorGroupID) {
			continue
		}
		// The detail response is the current account-level evidence. A stale
		// 402 left in the filtered list must not evict a recovered account.
		if sub2AccountReportsPaymentRequired(membership.Account) {
			return true, nil
		}
	}
	return false, nil
}

func (adapter *CustomerHubHTTPAdapter) removeSub2MonitorGroupWorkspaceFromAccounts(ctx context.Context, accounts []CustomerHubAccountHealth, workspaceID string) (int, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return 0, errors.New("workspace_id is required")
	}
	removed := 0
	for _, account := range accounts {
		listedWorkspaceID := normalizeHubWorkspaceID(account.WorkspaceID)
		if listedWorkspaceID != "" && listedWorkspaceID != workspaceID {
			continue
		}
		membership, err := adapter.readSub2AccountMembership(ctx, account.ID)
		if isSub2AccountNotFound(err) {
			continue
		}
		if err != nil {
			return removed, err
		}
		if normalizeHubWorkspaceID(membership.Account.WorkspaceID) != workspaceID {
			continue
		}
		changed, err := adapter.removeSub2MonitorGroupMembership(ctx, membership, workspaceID)
		if err != nil {
			return removed, err
		}
		if changed {
			removed++
		}
	}
	return removed, nil
}

// RemoveSub2MonitorGroupWorkspace removes one Workspace only from the
// dedicated monitor group. It is used by the workspace probe after a pinned
// workspace-dead result; all other account groups remain untouched.
func (adapter *CustomerHubHTTPAdapter) RemoveSub2MonitorGroupWorkspace(ctx context.Context, workspaceID string) (int, error) {
	if err := adapter.validateSub2MonitorGroupOwnership(ctx); err != nil {
		return 0, err
	}
	accounts, err := adapter.listSub2AccountsInGroup(ctx, adapter.config.MonitorGroupID)
	if err != nil {
		return 0, err
	}
	hasPaymentRequired, err := adapter.monitorGroupWorkspaceHasPaymentRequired(ctx, accounts, workspaceID)
	if err != nil {
		return 0, err
	}
	if !hasPaymentRequired {
		return 0, nil
	}
	return adapter.removeSub2MonitorGroupWorkspaceFromAccounts(ctx, accounts, workspaceID)
}

// ReconcileSub2MonitorGroup402 removes only the monitor-group relationship.
// It never deletes a Sub2 account entity or mutates any of its other groups.
func (adapter *CustomerHubHTTPAdapter) ReconcileSub2MonitorGroup402(ctx context.Context) (sub2MonitorGroup402CleanupResult, error) {
	if err := adapter.validateSub2MonitorGroupOwnership(ctx); err != nil {
		return sub2MonitorGroup402CleanupResult{}, err
	}
	accounts, err := adapter.listSub2AccountsInGroup(ctx, adapter.config.MonitorGroupID)
	if err != nil {
		return sub2MonitorGroup402CleanupResult{}, err
	}
	targetWorkspaces := make(map[string]struct{})
	for _, account := range accounts {
		if !sub2AccountReportsPaymentRequired(account) {
			continue
		}
		membership, err := adapter.readSub2AccountMembership(ctx, account.ID)
		if isSub2AccountNotFound(err) {
			continue
		}
		if err != nil {
			return sub2MonitorGroup402CleanupResult{}, err
		}
		if !sub2GroupIDsContain(membership.GroupIDs, adapter.config.MonitorGroupID) {
			continue
		}
		if !sub2AccountReportsPaymentRequired(membership.Account) {
			// A stale 402 in the paginated list is not enough to evict a
			// currently recovered account.
			continue
		}
		workspaceID := normalizeHubWorkspaceID(membership.Account.WorkspaceID)
		if workspaceID == "" {
			return sub2MonitorGroup402CleanupResult{}, fmt.Errorf("%w: payment-required account %d omitted workspace_id", ErrSupplyOperationUncertain, account.ID)
		}
		targetWorkspaces[workspaceID] = struct{}{}
	}
	result := sub2MonitorGroup402CleanupResult{Workspaces: len(targetWorkspaces)}
	if len(targetWorkspaces) == 0 {
		return result, nil
	}
	for workspaceID := range targetWorkspaces {
		removed, err := adapter.removeSub2MonitorGroupWorkspaceFromAccounts(ctx, accounts, workspaceID)
		if err != nil {
			return result, err
		}
		result.Accounts += removed
	}
	return result, nil
}
