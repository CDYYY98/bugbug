package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	manualSupplyAccountBatchLimit       = 5000
	manualSupplyAccountScanLimit        = manualSupplyAccountBatchLimit // accounts, not workspaces
	manualSupplyAccountPropagationLimit = manualSupplyAccountBatchLimit // accounts
	manualSupplyAccountScanWorkers      = 4
	manualSupplyAccountScanTimeout      = 110 * time.Second
)

var (
	ErrSupplyAccountNotFound      = errors.New("supply account was not found")
	ErrSupplyAccountNotRepairable = errors.New("supply account is not awaiting credential repair")
	errSupplyAccountScanStale     = errors.New("supply account credentials changed while the health scan was running")
	manualJSONSecretPattern       = regexp.MustCompile(`(?i)("(?:access_token|refresh_token|id_token)"\s*:\s*")[^"]*(")`)
	manualBearerSecretPattern     = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]+`)
	manualAssignedSecretPattern   = regexp.MustCompile(`(?i)((?:access_token|refresh_token|id_token)\s*[=:]\s*)[^\s,;]+`)
)

type SupplyAccountHealth struct {
	WorkspaceID          string     `json:"workspace_id"`
	Email                string     `json:"email"`
	State                string     `json:"state"`
	LatestSupplier       string     `json:"latest_supplier"`
	LastHTTPStatus       int        `json:"last_http_status,omitempty"`
	LastError            string     `json:"last_error,omitempty"`
	LastCheckedAt        *time.Time `json:"last_checked_at,omitempty"`
	LastCheckedBy        string     `json:"last_checked_by,omitempty"`
	CredentialsUpdatedAt *time.Time `json:"credentials_updated_at,omitempty"`
	CredentialsUpdatedBy string     `json:"credentials_updated_by,omitempty"`
	LastPropagatedAt     *time.Time `json:"last_propagated_at,omitempty"`
	UpdatedAt            *time.Time `json:"updated_at,omitempty"`
}

type SupplyAccountScanResult struct {
	WorkspaceID    string `json:"workspace_id"`
	Email          string `json:"email"`
	State          string `json:"state"`
	HTTPStatus     int    `json:"http_status,omitempty"`
	Message        string `json:"message,omitempty"`
	LatestSupplier string `json:"latest_supplier"`
}

type SupplyCredentialUpdateReceipt struct {
	WorkspaceID string    `json:"workspace_id"`
	Email       string    `json:"email"`
	State       string    `json:"state"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type centralSupplyAccount struct {
	IdentityID  string
	WorkspaceID string
	Email       string
	SecretRef   string
	Fingerprint string
	Owner       string
}

type centralAccountProbeResult struct {
	StatusCode int
	Healthy    bool
	Message    string
	RetryAfter time.Duration
}

type manualSupplyAccountClock func() time.Time

func newManualSupplyAccountClock(base time.Time) manualSupplyAccountClock {
	return newManualSupplyAccountClockFrom(base, time.Now)
}

func newManualSupplyAccountClockFrom(base time.Time, source func() time.Time) manualSupplyAccountClock {
	startedAt := source()
	if base.IsZero() || base.Before(startedAt) {
		base = startedAt
	}
	base = base.UTC()
	return func() time.Time {
		elapsed := source().Sub(startedAt)
		if elapsed < 0 {
			elapsed = 0
		}
		return base.Add(elapsed).UTC()
	}
}

func manualSupplyAccountScope(actor AdminActor, mutate bool) (operator string, all bool, err error) {
	username := strings.ToLower(strings.TrimSpace(actor.Username))
	switch strings.ToLower(strings.TrimSpace(actor.Role)) {
	case adminRoleAdmin:
		if username == "" {
			return "", false, ErrAdminForbidden
		}
		return "", true, nil
	case adminRoleOperator, adminRoleFinance:
		if username == "" {
			return "", false, ErrAdminForbidden
		}
		return username, false, nil
	case adminRoleViewer:
		if mutate || username == "" {
			return "", false, ErrAdminForbidden
		}
		return username, false, nil
	default:
		return "", false, ErrAdminForbidden
	}
}

func normalizeManualWorkspaceIDs(values []string) ([]string, error) {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || !validSupplyWorkspaceID(value) {
			return nil, errors.New("workspace_ids contains an invalid workspace_id")
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
		if len(result) > manualSupplyAccountBatchLimit {
			return nil, fmt.Errorf("workspace_ids cannot exceed %d items", manualSupplyAccountBatchLimit)
		}
	}
	return result, nil
}

func normalizeManualSupplyAccountTargets(targets []supplyAccountTarget) ([]supplyAccountTarget, error) {
	if len(targets) == 0 {
		return nil, errors.New("targets is required")
	}
	if len(targets) > manualSupplyAccountBatchLimit {
		return nil, fmt.Errorf("targets cannot exceed %d items", manualSupplyAccountBatchLimit)
	}
	result := make([]supplyAccountTarget, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		workspaceID := strings.TrimSpace(target.WorkspaceID)
		email := normalizedEmail(target.Email)
		if workspaceID == "" || !validSupplyWorkspaceID(workspaceID) || email == "" {
			return nil, errors.New("targets contain an invalid workspace_id or email")
		}
		key := workspaceID + "\x00" + email
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, supplyAccountTarget{WorkspaceID: workspaceID, Email: email})
	}
	return result, nil
}

func (repository *CustomerRepository) loadCentralSupplyAccounts(ctx context.Context, actor AdminActor, workspaceIDs []string, mutate bool) ([]centralSupplyAccount, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	operator, all, err := manualSupplyAccountScope(actor, mutate)
	if err != nil {
		return nil, err
	}
	workspaceIDs, err = normalizeManualWorkspaceIDs(workspaceIDs)
	if err != nil {
		return nil, err
	}
	rows, err := repository.database.pool.Query(ctx, `
		SELECT identity.id, identity.workspace_external_id,
		       identity.canonical_email_normalized,
		       revision.secret_ref, revision.fingerprint,
		       ownership.operator_username
		FROM supply_identities identity
		JOIN LATERAL (
		    SELECT credential.secret_ref, credential.fingerprint
		    FROM supply_credential_revisions credential
		    WHERE credential.identity_id=identity.id
		      AND credential.kind='session'
		      AND credential.revoked_at IS NULL
		    ORDER BY credential.observed_at DESC, credential.created_at DESC
		    LIMIT 1
		) revision ON TRUE
		JOIN LATERAL (
		    SELECT batch.operator_username
		    FROM supply_upload_items item
		    JOIN supply_upload_batches batch ON batch.id=item.batch_id
		    WHERE item.identity_id=identity.id
		      AND item.status='inserted'
		    ORDER BY batch.created_at, item.created_at, item.item_index
		    LIMIT 1
		) ownership ON TRUE
		WHERE identity.status <> 'retired'
		  AND identity.workspace_external_id IS NOT NULL
		  AND identity.canonical_email_normalized IS NOT NULL
		  AND ($1::boolean OR ownership.operator_username=$2)
		  AND (cardinality($3::text[])=0 OR identity.workspace_external_id=ANY($3::text[]))
		ORDER BY identity.updated_at DESC, identity.id
		LIMIT $4`, all, operator, workspaceIDs, manualSupplyAccountBatchLimit+1)
	if err != nil {
		return nil, fmt.Errorf("load central supply accounts: %w", err)
	}
	defer rows.Close()
	accounts := make([]centralSupplyAccount, 0)
	for rows.Next() {
		var account centralSupplyAccount
		if err := rows.Scan(&account.IdentityID, &account.WorkspaceID, &account.Email, &account.SecretRef, &account.Fingerprint, &account.Owner); err != nil {
			return nil, err
		}
		accounts = append(accounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(accounts) > manualSupplyAccountBatchLimit {
		return nil, fmt.Errorf("resolved supply accounts cannot exceed %d accounts; use targets to split the batch", manualSupplyAccountBatchLimit)
	}
	if len(workspaceIDs) > 0 {
		missing := missingRequestedWorkspaces(workspaceIDs, accounts)
		if len(missing) == len(workspaceIDs) {
			if all {
				return nil, ErrSupplyAccountNotFound
			}
			return nil, ErrAdminForbidden
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("workspace_ids contain unknown or inaccessible workspace_id: %s", strings.Join(missing, ", "))
		}
	}
	return accounts, nil
}

func missingRequestedWorkspaces(requested []string, accounts []centralSupplyAccount) []string {
	if len(requested) == 0 {
		return nil
	}
	found := make(map[string]struct{}, len(accounts))
	for _, account := range accounts {
		found[strings.TrimSpace(account.WorkspaceID)] = struct{}{}
	}
	missing := make([]string, 0)
	seenMissing := make(map[string]struct{}, len(requested))
	for _, workspaceID := range requested {
		workspaceID = strings.TrimSpace(workspaceID)
		if workspaceID == "" {
			continue
		}
		if _, ok := found[workspaceID]; ok {
			continue
		}
		if _, dup := seenMissing[workspaceID]; dup {
			continue
		}
		seenMissing[workspaceID] = struct{}{}
		missing = append(missing, workspaceID)
	}
	return missing
}

func supplyAccountMutationLockKey(workspaceID, email string) string {
	return "supply-account:" + supplyIdentityLockKey(workspaceID, email)
}

func (repository *CustomerRepository) loadCentralSupplyAccountsByTargets(ctx context.Context, actor AdminActor, targets []supplyAccountTarget, mutate bool) ([]centralSupplyAccount, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil, errors.New("customer repository is not initialized")
	}
	targets, err := normalizeManualSupplyAccountTargets(targets)
	if err != nil {
		return nil, err
	}
	operator, all, err := manualSupplyAccountScope(actor, mutate)
	if err != nil {
		return nil, err
	}
	workspaceIDs := make([]string, len(targets))
	emails := make([]string, len(targets))
	for index, target := range targets {
		workspaceIDs[index] = target.WorkspaceID
		emails[index] = target.Email
	}
	rows, err := repository.database.pool.Query(ctx, `
		WITH requested AS (
			SELECT request.workspace_id, request.email, request.ordinality
			FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS request(workspace_id, email, ordinality)
		)
		SELECT identity.id, identity.workspace_external_id,
		       identity.canonical_email_normalized,
		       revision.secret_ref, revision.fingerprint,
		       ownership.operator_username
		FROM requested
		JOIN supply_identities identity
		  ON identity.workspace_external_id=requested.workspace_id
		 AND identity.canonical_email_normalized=requested.email
		JOIN LATERAL (
		    SELECT credential.secret_ref, credential.fingerprint
		    FROM supply_credential_revisions credential
		    WHERE credential.identity_id=identity.id
		      AND credential.kind='session'
		      AND credential.revoked_at IS NULL
		    ORDER BY credential.observed_at DESC, credential.created_at DESC
		    LIMIT 1
		) revision ON TRUE
		JOIN LATERAL (
		    SELECT batch.operator_username
		    FROM supply_upload_items item
		    JOIN supply_upload_batches batch ON batch.id=item.batch_id
		    WHERE item.identity_id=identity.id
		      AND item.status='inserted'
		    ORDER BY batch.created_at, item.created_at, item.item_index
		    LIMIT 1
		) ownership ON TRUE
		WHERE identity.status <> 'retired'
		  AND ($3::boolean OR ownership.operator_username=$4)
		ORDER BY requested.ordinality`, workspaceIDs, emails, all, operator)
	if err != nil {
		return nil, fmt.Errorf("load central supply accounts by targets: %w", err)
	}
	defer rows.Close()
	accounts := make([]centralSupplyAccount, 0, len(targets))
	found := make(map[string]struct{}, len(targets))
	for rows.Next() {
		var account centralSupplyAccount
		if err := rows.Scan(&account.IdentityID, &account.WorkspaceID, &account.Email, &account.SecretRef, &account.Fingerprint, &account.Owner); err != nil {
			return nil, err
		}
		accounts = append(accounts, account)
		found[account.WorkspaceID+"\x00"+normalizedEmail(account.Email)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	missing := make([]string, 0)
	for _, target := range targets {
		if _, ok := found[target.WorkspaceID+"\x00"+target.Email]; !ok {
			missing = append(missing, target.WorkspaceID+"/"+target.Email)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: targets contain unknown account: %s", ErrSupplyAccountNotFound, strings.Join(missing, ", "))
	}
	return accounts, nil
}

func (repository *CustomerRepository) ListSupplyAccountHealth(ctx context.Context, actor AdminActor, workspaceIDs []string) ([]SupplyAccountHealth, error) {
	accounts, err := repository.loadCentralSupplyAccounts(ctx, actor, workspaceIDs, false)
	if err != nil {
		return nil, err
	}
	result := make([]SupplyAccountHealth, 0, len(accounts))
	for _, account := range accounts {
		item := SupplyAccountHealth{
			WorkspaceID: account.WorkspaceID, Email: account.Email,
			State: "unknown", LatestSupplier: account.Owner,
		}
		var status *int
		err := repository.database.pool.QueryRow(ctx, `
			SELECT state, last_http_status, last_error, last_checked_at, last_checked_by,
			       credentials_updated_at, credentials_updated_by, last_propagated_at, updated_at
			FROM supply_account_health WHERE identity_id=$1`, account.IdentityID).Scan(
			&item.State, &status, &item.LastError, &item.LastCheckedAt, &item.LastCheckedBy,
			&item.CredentialsUpdatedAt, &item.CredentialsUpdatedBy, &item.LastPropagatedAt, &item.UpdatedAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if status != nil {
			item.LastHTTPStatus = *status
		}
		result = append(result, item)
	}
	return result, nil
}

func (repository *CustomerRepository) resolveManualSupplyAccounts(ctx context.Context, actor AdminActor, request supplyAccountWorkspaceRequest, mutate bool) ([]centralSupplyAccount, error) {
	targets, precise, err := manualSupplyAccountPreciseTargets(request)
	if err != nil {
		return nil, err
	}
	if precise {
		return repository.loadCentralSupplyAccountsByTargets(ctx, actor, targets, mutate)
	}
	if len(request.WorkspaceIDs) == 0 {
		return nil, errors.New("workspace_ids or targets is required")
	}
	return repository.loadCentralSupplyAccounts(ctx, actor, request.WorkspaceIDs, mutate)
}

func manualSupplyAccountPreciseTargets(request supplyAccountWorkspaceRequest) ([]supplyAccountTarget, bool, error) {
	if len(request.Targets) > 0 {
		return request.Targets, true, nil
	}
	if strings.TrimSpace(request.Email) == "" {
		return nil, false, nil
	}
	targets, err := expandManualSupplyAccountWorkspaceEmail(request.WorkspaceIDs, request.Email)
	if err != nil {
		return nil, false, err
	}
	return targets, true, nil
}

func expandManualSupplyAccountWorkspaceEmail(workspaceIDs []string, email string) ([]supplyAccountTarget, error) {
	workspaceIDs, err := normalizeManualWorkspaceIDs(workspaceIDs)
	if err != nil {
		return nil, err
	}
	if len(workspaceIDs) == 0 {
		return nil, errors.New("workspace_ids or targets is required")
	}
	email = normalizedEmail(email)
	if email == "" {
		return nil, errors.New("email is required")
	}
	targets := make([]supplyAccountTarget, len(workspaceIDs))
	for index, workspaceID := range workspaceIDs {
		targets[index] = supplyAccountTarget{WorkspaceID: workspaceID, Email: email}
	}
	return targets, nil
}

func (repository *CustomerRepository) ScanSupplyAccounts(ctx context.Context, actor AdminActor, workspaceIDs []string, now time.Time, client *http.Client, baseURL string) ([]SupplyAccountScanResult, error) {
	accounts, err := repository.loadCentralSupplyAccounts(ctx, actor, workspaceIDs, true)
	if err != nil {
		return nil, err
	}
	if len(accounts) > manualSupplyAccountScanLimit {
		return nil, fmt.Errorf("one account scan cannot exceed %d accounts", manualSupplyAccountScanLimit)
	}
	return repository.ScanSupplyAccountsLoaded(ctx, actor, accounts, now, client, baseURL)
}

func (repository *CustomerRepository) ScanSupplyAccountsLoaded(ctx context.Context, actor AdminActor, accounts []centralSupplyAccount, now time.Time, client *http.Client, baseURL string) ([]SupplyAccountScanResult, error) {
	if len(accounts) == 0 {
		return nil, errors.New("workspace_ids or targets is required for a manual account scan")
	}
	if len(accounts) > manualSupplyAccountScanLimit {
		return nil, fmt.Errorf("one account scan cannot exceed %d accounts", manualSupplyAccountScanLimit)
	}
	if repository.store == nil {
		return nil, errors.New("credential store is not initialized")
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = strings.TrimSpace(os.Getenv("CODEXFLOW_CHATGPT_BASE_URL"))
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://chatgpt.com"
	}
	refs := make([]string, len(accounts))
	for index := range accounts {
		refs[index] = accounts[index].SecretRef
	}
	secretResults, err := repository.store.AuthorizedSub2AccountResultsBySecretRefs(ctx, refs)
	if err != nil {
		return nil, err
	}
	if len(secretResults) != len(accounts) {
		return nil, errors.New("credential store returned an invalid aligned batch")
	}
	results := make([]SupplyAccountScanResult, len(accounts))
	clock := newManualSupplyAccountClock(now)
	scanCtx, cancel := context.WithTimeout(ctx, manualSupplyAccountScanTimeout)
	defer cancel()
	jobs := make(chan int)
	var wait sync.WaitGroup
	var errorMu sync.Mutex
	var scanErrors []error
	recordError := func(err error) {
		if err == nil {
			return
		}
		errorMu.Lock()
		if len(scanErrors) < 64 {
			scanErrors = append(scanErrors, err)
		}
		errorMu.Unlock()
	}
	worker := func() {
		defer wait.Done()
		for index := range jobs {
			account := accounts[index]
			jobNow := clock()
			if err := scanCtx.Err(); err != nil {
				results[index] = manualSupplyAccountScanFailure(account, "manual account scan deadline exceeded")
				recordError(err)
				continue
			}
			claimed, claimErr := repository.claimSupplyAccountHealthCheck(scanCtx, account, actor.Username, jobNow)
			if claimErr != nil {
				results[index] = manualSupplyAccountScanFailure(account, claimErr.Error())
				recordError(claimErr)
				continue
			}
			if !claimed {
				results[index] = SupplyAccountScanResult{
					WorkspaceID: account.WorkspaceID, Email: account.Email, State: "checking",
					Message: "account is already being checked", LatestSupplier: account.Owner,
				}
				continue
			}
			if secretResults[index].Err != nil {
				message := "stored account credential could not be loaded"
				if err := repository.recordSupplyAccountHealth(scanCtx, account, actor.Username, "manual_review", 0, message, clock()); err != nil {
					results[index] = manualSupplyAccountScanFailure(account, err.Error())
					recordError(err)
					continue
				}
				results[index] = SupplyAccountScanResult{
					WorkspaceID: account.WorkspaceID, Email: account.Email, State: "manual_review",
					Message: message, LatestSupplier: account.Owner,
				}
				recordError(fmt.Errorf("workspace %s email %s: %w", account.WorkspaceID, account.Email, secretResults[index].Err))
				continue
			}
			state := "transient"
			status := 0
			message := ""
			accessToken, tokenErr := sub2AccountCredentialString(secretResults[index].Secret.Account, "access_token")
			if tokenErr != nil || accessToken == "" {
				state = "manual_review"
				message = "stored account has no valid access_token"
			} else if workspace, identityErr := workspaceIDFromSupplyToken(accessToken); identityErr != nil || workspace != account.WorkspaceID {
				state = "manual_review"
				message = "stored access_token workspace does not match supply identity"
			} else if email, identityErr := EmailFromAccessToken(accessToken); identityErr != nil || normalizedEmail(email) != normalizedEmail(account.Email) {
				state = "manual_review"
				message = "stored access_token email does not match supply identity"
			} else {
				probe := probeCentralSupplyAccount(scanCtx, client, baseURL, account.WorkspaceID, accessToken)
				status = probe.StatusCode
				message = probe.Message
				switch {
				case probe.Healthy:
					state = "healthy"
				case probe.StatusCode == http.StatusUnauthorized:
					state = "unauthorized"
				case probe.StatusCode == http.StatusTooManyRequests:
					state = "rate_limited"
				default:
					state = "transient"
				}
			}
			if err := repository.recordSupplyAccountHealth(scanCtx, account, actor.Username, state, status, message, clock()); err != nil {
				results[index] = manualSupplyAccountScanFailure(account, err.Error())
				recordError(err)
				continue
			}
			results[index] = SupplyAccountScanResult{
				WorkspaceID: account.WorkspaceID, Email: account.Email, State: state,
				HTTPStatus: status, Message: safeManualAccountError(message), LatestSupplier: account.Owner,
			}
		}
	}
	workerCount := manualSupplyAccountScanWorkerCount(len(accounts))
	for index := 0; index < workerCount; index++ {
		wait.Add(1)
		go worker()
	}
	queueStopped := false
	for index := range accounts {
		select {
		case jobs <- index:
		case <-scanCtx.Done():
			for remaining := index; remaining < len(accounts); remaining++ {
				results[remaining] = manualSupplyAccountScanFailure(accounts[remaining], "manual account scan deadline exceeded")
			}
			recordError(scanCtx.Err())
			queueStopped = true
		}
		if queueStopped {
			break
		}
	}
	close(jobs)
	wait.Wait()
	return results, errors.Join(scanErrors...)
}

func manualSupplyAccountScanWorkerCount(accountCount int) int {
	if accountCount <= 0 {
		return 0
	}
	if accountCount < manualSupplyAccountScanWorkers {
		return accountCount
	}
	return manualSupplyAccountScanWorkers
}

func manualSupplyAccountScanFailure(account centralSupplyAccount, message string) SupplyAccountScanResult {
	return SupplyAccountScanResult{
		WorkspaceID:    account.WorkspaceID,
		Email:          account.Email,
		State:          "transient",
		Message:        safeManualAccountError(message),
		LatestSupplier: account.Owner,
	}
}

func probeCentralSupplyAccount(ctx context.Context, client *http.Client, baseURL, workspaceID, accessToken string) centralAccountProbeResult {
	result := centralAccountProbeResult{}
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		result.Message = "central account probe base URL is invalid"
		return result
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/backend-api/codex/responses"
	parsed.RawQuery = ""
	parsed.Fragment = ""
	payload, _ := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"input": []any{map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "input_text", "text": "hi"}},
		}},
		"instructions": "Reply briefly.",
		"stream":       true,
		"store":        false,
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), bytes.NewReader(payload))
	if err != nil {
		result.Message = safeWarrantyError(err.Error())
		return result
	}
	applyBrowserHeaders(request, BrowserHeaderInput{
		Base: parsed.Scheme + "://" + parsed.Host, Token: accessToken, Accept: "text/event-stream", ContentType: "application/json",
		FetchDest: "empty", FetchMode: "cors", FetchSite: "same-origin",
		Extra: map[string]string{
			"chatgpt-account-id": workspaceID,
			"OpenAI-Beta":        "responses=experimental",
			"Originator":         "codex_cli_rs",
		},
	})
	request.Header.Set("User-Agent", "codex_cli_rs")
	safeClient := *client
	safeClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	response, err := safeClient.Do(request)
	if err != nil {
		result.Message = "central account probe request failed"
		return result
	}
	defer response.Body.Close()
	result.StatusCode = response.StatusCode
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 256<<10))
	if readErr != nil {
		result.Message = "central account probe response could not be read"
		return result
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusTooManyRequests {
			result.RetryAfter = parseCodexRetryAfter(response.Header.Get("Retry-After"), time.Now())
		}
		result.Message = fmt.Sprintf("central account probe http_%d", response.StatusCode)
		return result
	}
	healthy, eventStatus, message := classifyCentralProbeSSE(body)
	if eventStatus != 0 {
		result.StatusCode = eventStatus
		result.Message = message
		return result
	}
	if !healthy {
		result.Message = message
		if result.Message == "" {
			result.Message = "central account probe returned no recognized success SSE event"
		}
		return result
	}
	result.Healthy = true
	return result
}

// probeCentralSupplyUsage is the workspace-kill probe: GET /backend-api/wham/usage.
// 200 means the workspace is reachable (quota-blocked is still alive). Only 402 /
// payment_required / deactivated_workspace kill. 401/429/timeout do not kill.
func probeCentralSupplyUsage(ctx context.Context, client *http.Client, baseURL, workspaceID, accessToken string) centralAccountProbeResult {
	result := centralAccountProbeResult{}
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		result.Message = "central usage probe base URL is invalid"
		return result
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/backend-api/wham/usage"
	parsed.RawQuery = ""
	parsed.Fragment = ""
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		result.Message = safeWarrantyError(err.Error())
		return result
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	if workspaceID = strings.TrimSpace(workspaceID); workspaceID != "" {
		request.Header.Set("ChatGPT-Account-ID", workspaceID)
	}
	request.Header.Set("OpenAI-Beta", "codex-1")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Originator", "Codex Desktop")
	request.Header.Set("User-Agent", "codex-cli/0.91.0")
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	safeClient := *client
	safeClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	response, err := safeClient.Do(request)
	if err != nil {
		result.Message = "central usage probe request failed"
		return result
	}
	defer response.Body.Close()
	result.StatusCode = response.StatusCode
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if readErr != nil {
		result.Message = "central usage probe response could not be read"
		return result
	}
	text := strings.TrimSpace(string(body))
	if response.StatusCode == http.StatusPaymentRequired || workspaceDeadText(text) {
		result.StatusCode = http.StatusPaymentRequired
		result.Message = "payment required"
		return result
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		result.Healthy = true
		return result
	}
	if text == "" {
		result.Message = fmt.Sprintf("central usage probe http_%d", response.StatusCode)
		return result
	}
	result.Message = fmt.Sprintf("central usage probe http_%d", response.StatusCode)
	return result
}

func classifyCentralProbeSSE(body []byte) (healthy bool, statusCode int, message string) {
	sawSuccess := false
	for _, line := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(data), &event) != nil {
			continue
		}
		eventType := strings.ToLower(strings.TrimSpace(stringFromAny(event["type"])))
		switch eventType {
		case "error", "response.failed", "response.incomplete":
			encoded, _ := json.Marshal(event)
			lower := strings.ToLower(string(encoded))
			if strings.Contains(lower, "401") || strings.Contains(lower, "unauthorized") || strings.Contains(lower, "authentication") {
				return false, http.StatusUnauthorized, "central account SSE reported unauthorized"
			}
			if strings.Contains(lower, "402") || strings.Contains(lower, "payment_required") || strings.Contains(lower, "payment required") || strings.Contains(lower, "deactivated_workspace") {
				return false, http.StatusPaymentRequired, "central account SSE reported payment required"
			}
			if strings.Contains(lower, "429") || strings.Contains(lower, "rate_limit") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests") {
				return false, http.StatusTooManyRequests, "central account SSE reported rate limited"
			}
			return false, 0, "central account SSE reported a failed response"
		case "response.created", "response.in_progress", "response.output_item.added",
			"response.content_part.added", "response.output_text.delta", "response.output_text.done",
			"response.completed":
			sawSuccess = true
		}
	}
	if sawSuccess {
		return true, 0, ""
	}
	return false, 0, "central account probe returned no recognized success SSE event"
}

func safeManualAccountError(message string) string {
	message = manualJSONSecretPattern.ReplaceAllString(message, `${1}[REDACTED]${2}`)
	message = manualBearerSecretPattern.ReplaceAllString(message, `${1}[REDACTED]`)
	message = manualAssignedSecretPattern.ReplaceAllString(message, `${1}[REDACTED]`)
	return safeWarrantyError(message)
}

func (repository *CustomerRepository) claimSupplyAccountHealthCheck(ctx context.Context, account centralSupplyAccount, actor string, now time.Time) (bool, error) {
	command, err := repository.database.pool.Exec(ctx, `
		INSERT INTO supply_account_health(
			identity_id, workspace_external_id, email_normalized, owner_operator_username,
			state, credential_fingerprint, last_checked_by, lease_until, created_at, updated_at)
		VALUES ($1,$2,$3,$4,'checking',NULLIF($5,''),$6,$7,$8,$8)
		ON CONFLICT (identity_id) DO UPDATE
		SET workspace_external_id=EXCLUDED.workspace_external_id,
		    email_normalized=EXCLUDED.email_normalized,
		    owner_operator_username=EXCLUDED.owner_operator_username,
		    state='checking', last_checked_by=EXCLUDED.last_checked_by,
		    lease_until=EXCLUDED.lease_until, updated_at=EXCLUDED.updated_at,
		    version=supply_account_health.version+1
		WHERE supply_account_health.state <> 'checking'
		   OR supply_account_health.lease_until IS NULL
		   OR supply_account_health.lease_until <= $8`,
		account.IdentityID, account.WorkspaceID, normalizedEmail(account.Email), account.Owner,
		account.Fingerprint, strings.ToLower(strings.TrimSpace(actor)), now.UTC().Add(30*time.Second), now.UTC())
	if err != nil {
		return false, err
	}
	return command.RowsAffected() == 1, nil
}

func (repository *CustomerRepository) recordSupplyAccountHealth(ctx context.Context, account centralSupplyAccount, actor, state string, status int, message string, now time.Time) error {
	unauthorized := 0
	if state == "unauthorized" {
		unauthorized = 1
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
		supplyAccountMutationLockKey(account.WorkspaceID, account.Email)); err != nil {
		return err
	}
	var currentFingerprint string
	if err := tx.QueryRow(ctx, `
		SELECT fingerprint
		FROM supply_credential_revisions
		WHERE identity_id=$1
		  AND kind='session'
		  AND revoked_at IS NULL
		ORDER BY observed_at DESC, created_at DESC, id DESC
		LIMIT 1
		FOR SHARE`, account.IdentityID).Scan(&currentFingerprint); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSupplyAccountNotFound
		}
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(currentFingerprint), strings.TrimSpace(account.Fingerprint)) {
		return fmt.Errorf("%w: expected %s", errSupplyAccountScanStale, account.Fingerprint)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO supply_account_health(
			identity_id, workspace_external_id, email_normalized, owner_operator_username, state,
			consecutive_unauthorized, credential_fingerprint, last_http_status,
			last_error, last_checked_at, last_checked_by, lease_until, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),NULLIF($8,0),$9,$10,$11,NULL,$10,$10)
		ON CONFLICT (identity_id) DO UPDATE
		SET workspace_external_id=EXCLUDED.workspace_external_id,
		    email_normalized=EXCLUDED.email_normalized,
		    owner_operator_username=EXCLUDED.owner_operator_username,
		    state=EXCLUDED.state,
		    consecutive_unauthorized=CASE
		        WHEN EXCLUDED.state='unauthorized' THEN supply_account_health.consecutive_unauthorized+1
		        ELSE 0 END,
		    credential_fingerprint=EXCLUDED.credential_fingerprint,
		    last_http_status=EXCLUDED.last_http_status,
		    last_error=EXCLUDED.last_error,
		    last_checked_at=EXCLUDED.last_checked_at,
		    last_checked_by=EXCLUDED.last_checked_by,
		    lease_until=NULL,
		    updated_at=EXCLUDED.updated_at,
		    version=supply_account_health.version+1`,
		account.IdentityID, account.WorkspaceID, normalizedEmail(account.Email), account.Owner, state,
		unauthorized, currentFingerprint, status, safeManualAccountError(message), now.UTC(), strings.ToLower(strings.TrimSpace(actor)))
	if err != nil {
		return err
	}
	if state == "unauthorized" {
		if _, err := tx.Exec(ctx, `
			WITH quarantined AS (
			    UPDATE supply_units SET status='quarantined', updated_at=$2, version=version+1
			    WHERE identity_id=$1 AND status='ready'
			    RETURNING id
			)
			UPDATE supply_account_health
			SET quarantined_unit_ids=quarantined_unit_ids || COALESCE((SELECT array_agg(id) FROM quarantined), ARRAY[]::uuid[]),
			    quarantined_at=COALESCE(quarantined_at,$2)
			WHERE identity_id=$1`, account.IdentityID, now.UTC()); err != nil {
			return err
		}
	} else if state == "healthy" {
		if _, err := tx.Exec(ctx, `
			UPDATE supply_units unit
			SET status='ready', updated_at=$2, version=unit.version+1
			FROM supply_account_health health
			WHERE health.identity_id=$1 AND unit.identity_id=$1
			  AND unit.id=ANY(health.quarantined_unit_ids)
			  AND unit.status='quarantined' AND unit.expires_at>$2`, account.IdentityID, now.UTC()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE supply_account_health SET quarantined_unit_ids=ARRAY[]::uuid[], quarantined_at=NULL
			WHERE identity_id=$1`, account.IdentityID); err != nil {
			return err
		}
	}
	if state == "unauthorized" {
		if err := upsertCredentialRecoveriesForIdentityTx(
			ctx, tx, account.IdentityID, currentFingerprint, now,
		); err != nil {
			return err
		}
	} else if state == "healthy" {
		if err := verifyCredentialRecoveriesForIdentityTx(
			ctx, tx, account.IdentityID, currentFingerprint, now,
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func parseManualSub2Credential(raw json.RawMessage, expectedEmail, expectedWorkspace string) (json.RawMessage, string, *time.Time, error) {
	if !json.Valid(raw) {
		return nil, "", nil, errors.New("account must be valid Sub2 JSON")
	}
	var envelope struct {
		Credentials supplyUploadCredentials `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, "", nil, errors.New("account must be a Sub2 JSON object")
	}
	accessToken := strings.TrimSpace(envelope.Credentials.AccessToken)
	if len(accessToken) >= 7 && strings.EqualFold(accessToken[:7], "bearer ") {
		accessToken = strings.TrimSpace(accessToken[7:])
	}
	if accessToken == "" || strings.TrimSpace(envelope.Credentials.RefreshToken) == "" {
		return nil, "", nil, errors.New("credentials.access_token and credentials.refresh_token are required")
	}
	workspaceID, err := workspaceIDFromSupplyToken(accessToken)
	if err != nil || workspaceID != strings.TrimSpace(expectedWorkspace) {
		return nil, "", nil, errors.New("credential workspace_id does not match the existing supply identity")
	}
	email := normalizedEmail(envelope.Credentials.Email)
	tokenEmail, tokenErr := EmailFromAccessToken(accessToken)
	if email == "" && tokenErr == nil {
		email = normalizedEmail(tokenEmail)
	}
	if email != normalizedEmail(expectedEmail) || tokenErr != nil || normalizedEmail(tokenEmail) != normalizedEmail(expectedEmail) {
		return nil, "", nil, errors.New("credential email does not match the existing supply identity")
	}
	compacted := new(bytes.Buffer)
	if err := json.Compact(compacted, raw); err != nil {
		return nil, "", nil, err
	}
	fingerprint := supplyCredentialFingerprint(accessToken, envelope.Credentials.RefreshToken, envelope.Credentials.IDToken)
	return json.RawMessage(compacted.Bytes()), fingerprint, parseSupplyCredentialExpiry(envelope.Credentials.ExpiresAt), nil
}

func manualSupplyCredentialUpdateDecision(healthState, currentFingerprint, nextFingerprint string, credentialsUpdatedAt *time.Time) (bool, error) {
	currentFingerprint = strings.TrimSpace(currentFingerprint)
	nextFingerprint = strings.TrimSpace(nextFingerprint)
	// Same fingerprint: treat as successful no-op when a prior PUT already stamped
	// credentials_updated_at (retry after unknown), otherwise reject unchanged repair.
	if currentFingerprint != "" && currentFingerprint == nextFingerprint {
		if credentialsUpdatedAt != nil {
			return true, nil
		}
		return false, fmt.Errorf("%w: replacement credential fingerprint is unchanged", ErrSupplyAccountNotRepairable)
	}
	// Fingerprint changed: allow PUT from any health state. teampro already proved
	// local 401→reauth; extract often still shows healthy and must not soft-block.
	_ = healthState
	return false, nil
}

func (repository *CustomerRepository) UpdateSupplyAccountCredentials(ctx context.Context, actor AdminActor, workspaceID, email string, raw json.RawMessage, now time.Time) (SupplyCredentialUpdateReceipt, error) {
	receipt := SupplyCredentialUpdateReceipt{}
	if repository == nil || repository.database == nil || repository.database.pool == nil || repository.store == nil {
		return receipt, errors.New("supply account credential stores are not initialized")
	}
	workspaceIDs, err := normalizeManualWorkspaceIDs([]string{workspaceID})
	if err != nil {
		return receipt, err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	operator, all, err := manualSupplyAccountScope(actor, true)
	if err != nil {
		return receipt, err
	}
	// Compatibility: if email omitted and exactly one identity under WS, use it.
	if email == "" {
		loaded, loadErr := repository.loadCentralSupplyAccounts(ctx, actor, workspaceIDs, true)
		if loadErr != nil {
			return receipt, loadErr
		}
		switch len(loaded) {
		case 0:
			return receipt, ErrSupplyAccountNotFound
		case 1:
			email = strings.ToLower(strings.TrimSpace(loaded[0].Email))
		default:
			return receipt, errors.New("email is required when the workspace has multiple finished accounts")
		}
	}

	lockKey := supplyAccountMutationLockKey(workspaceIDs[0], email)
	err = repository.withMutationLease(ctx, lockKey, workspaceIDs[0]+"|"+email, func(lockCtx context.Context) error {
		var updateErr error
		receipt, updateErr = repository.updateSupplyAccountCredentialsLocked(lockCtx, actor, workspaceIDs, email, raw, operator, all, now)
		return updateErr
	})
	return receipt, err
}

func (repository *CustomerRepository) updateSupplyAccountCredentialsLocked(ctx context.Context, actor AdminActor, workspaceIDs []string, email string, raw json.RawMessage, operator string, all bool, now time.Time) (SupplyCredentialUpdateReceipt, error) {
	receipt := SupplyCredentialUpdateReceipt{}
	tx, err := repository.workerPool().Begin(ctx)
	if err != nil {
		return receipt, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var account centralSupplyAccount
	var healthState string
	var credentialsUpdatedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT identity.id, identity.workspace_external_id, identity.canonical_email_normalized,
		       revision.secret_ref, revision.fingerprint, ownership.operator_username,
		       COALESCE(health.state,''), health.credentials_updated_at
		FROM supply_identities identity
		JOIN LATERAL (
		    SELECT credential.secret_ref, credential.fingerprint
		    FROM supply_credential_revisions credential
		    WHERE credential.identity_id=identity.id AND credential.kind='session' AND credential.revoked_at IS NULL
		    ORDER BY credential.observed_at DESC, credential.created_at DESC LIMIT 1
		) revision ON TRUE
		JOIN LATERAL (
		    SELECT batch.operator_username
		    FROM supply_upload_items item JOIN supply_upload_batches batch ON batch.id=item.batch_id
		    WHERE item.identity_id=identity.id AND item.status='inserted'
		    ORDER BY batch.created_at, item.created_at, item.item_index LIMIT 1
		) ownership ON TRUE
		JOIN supply_account_health health ON health.identity_id=identity.id
		WHERE identity.workspace_external_id=$1
		  AND identity.canonical_email_normalized=$2
		  AND identity.status <> 'retired'
		  AND ($3::boolean OR ownership.operator_username=$4)
		FOR UPDATE OF health`, workspaceIDs[0], email, all, operator).Scan(
		&account.IdentityID, &account.WorkspaceID, &account.Email, &account.SecretRef,
		&account.Fingerprint, &account.Owner, &healthState, &credentialsUpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return receipt, ErrSupplyAccountNotFound
	}
	if err != nil {
		return receipt, err
	}
	canonical, fingerprint, expiresAt, err := parseManualSub2Credential(raw, account.Email, account.WorkspaceID)
	if err != nil {
		return receipt, err
	}
	idempotent, err := manualSupplyCredentialUpdateDecision(healthState, account.Fingerprint, fingerprint, credentialsUpdatedAt)
	if err != nil {
		return receipt, err
	}
	if idempotent {
		if !credentialRepushEnvDisabled() {
			if _, err := repository.enqueueCredentialRepushForUpdatedIdentities(ctx, tx, []credentialRepushIdentity{{
				IdentityID: account.IdentityID, Fingerprint: fingerprint,
			}}, "", now.UTC(), false); err != nil {
				return receipt, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return receipt, err
		}
		return SupplyCredentialUpdateReceipt{
			WorkspaceID: account.WorkspaceID,
			Email:       account.Email,
			State:       healthState,
			UpdatedAt:   credentialsUpdatedAt.UTC(),
		}, nil
	}
	secrets, err := repository.store.AuthorizedSub2AccountsBySecretRefs(ctx, []string{account.SecretRef})
	if err != nil || len(secrets) != 1 {
		if err == nil {
			err = errors.New("existing credential was not found")
		}
		return receipt, err
	}
	oldAccount := append(json.RawMessage(nil), secrets[0].Account...)
	if healthState == "unauthorized" {
		if err := upsertCredentialRecoveriesForIdentityTx(
			ctx, tx, account.IdentityID, account.Fingerprint, now,
		); err != nil {
			return receipt, err
		}
	}
	if err := repository.store.UpsertAuthorizedSub2Account(ctx, account.WorkspaceID, account.Email, canonical, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return receipt, err
	}
	rollbackRedis := true
	defer func() {
		if rollbackRedis {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = repository.store.UpsertAuthorizedSub2Account(rollbackCtx, account.WorkspaceID, account.Email, oldAccount, time.Now().UTC().Format(time.RFC3339Nano))
		}
	}()
	if _, err := tx.Exec(ctx, `
		UPDATE supply_credential_revisions SET revoked_at=$2
		WHERE identity_id=$1 AND kind='session' AND revoked_at IS NULL`, account.IdentityID, now.UTC()); err != nil {
		return receipt, err
	}
	revisionID, err := newSupplyID()
	if err != nil {
		return receipt, err
	}
	secretRef := sub2PersonSecretRef(account.WorkspaceID, account.Email)
	var targetRevisionID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO supply_credential_revisions(
			id, identity_id, kind, secret_ref, fingerprint, expires_at, observed_at, revoked_at, created_at)
		VALUES ($1,$2,'session',$3,$4,$5,$6,NULL,$6)
		ON CONFLICT (identity_id,kind,fingerprint) DO UPDATE
		SET secret_ref=EXCLUDED.secret_ref, expires_at=EXCLUDED.expires_at,
		    observed_at=EXCLUDED.observed_at, revoked_at=NULL
		RETURNING id::text`,
		revisionID, account.IdentityID, secretRef, fingerprint, expiresAt, now.UTC()).Scan(&targetRevisionID); err != nil {
		return receipt, err
	}
	command, err := tx.Exec(ctx, `
		UPDATE supply_account_health
		SET state='unknown', credential_fingerprint=$2,
		    credentials_updated_at=$3, credentials_updated_by=$4,
		    last_http_status=NULL,
		    last_error='credentials updated; awaiting manual health check',
		    lease_until=NULL,
		    updated_at=$3, version=version+1
		WHERE identity_id=$1`,
		account.IdentityID, fingerprint, now.UTC(), strings.ToLower(strings.TrimSpace(actor.Username)))
	if err != nil {
		return receipt, err
	}
	if command.RowsAffected() != 1 {
		return receipt, ErrSupplyAccountNotFound
	}
	// Keep identity.current_fingerprint in lockstep with the new revision so
	// customer_hub_credential_repush claim (identity.current_fingerprint = job.fingerprint)
	// can see aftercare PUTs. Upload finalize already does this; PUT previously did not.
	if _, err := tx.Exec(ctx, `
		UPDATE supply_identities
		SET current_fingerprint=$2,
		    current_secret_ref=$3,
		    updated_at=$4,
		    version=version+1
		WHERE id=$1`,
		account.IdentityID, fingerprint, secretRef, now.UTC()); err != nil {
		return receipt, err
	}
	if err := attachCredentialRecoveryTargetsForIdentityTx(
		ctx, tx, account.IdentityID, account.Fingerprint,
		targetRevisionID, fingerprint, now,
	); err != nil {
		return receipt, err
	}
	enqueued := 0
	if !credentialRepushEnvDisabled() {
		enqueued, err = repository.enqueueCredentialRepushForUpdatedIdentities(ctx, tx, []credentialRepushIdentity{{
			IdentityID: account.IdentityID, Fingerprint: fingerprint,
		}}, "", now.UTC(), false)
		if err != nil {
			return receipt, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return receipt, err
	}
	rollbackRedis = false
	_ = repository.WriteAdminAudit(ctx, actor.Username, "supply.account.credentials.update", "supply_identity", account.IdentityID, map[string]any{
		"workspace_id": account.WorkspaceID, "email": account.Email,
	}, now)
	if enqueued > 0 {
		log.Printf("credential repush enqueue after credentials put identity=%s jobs=%d", account.IdentityID, enqueued)
	}
	return SupplyCredentialUpdateReceipt{
		WorkspaceID: account.WorkspaceID, Email: account.Email,
		State: "unknown", UpdatedAt: now.UTC(),
	}, nil
}
