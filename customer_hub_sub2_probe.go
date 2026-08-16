package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

func init() {
	registerHubWorkspaceModule(sub2WorkspaceModule{})
}

type sub2WorkspaceModule struct{}

func (sub2WorkspaceModule) HubType() string { return "sub2api" }

func (sub2WorkspaceModule) PinCandidates(ctx context.Context, repository *CustomerRepository, adapter *CustomerHubHTTPAdapter, workspaceID string) ([]ProbePin, error) {
	workspaceID = normalizeHubWorkspaceID(workspaceID)
	if workspaceID == "" {
		return nil, nil
	}
	seen := map[string]struct{}{}
	pins := make([]ProbePin, 0, 10)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		if len(pins) >= 10 {
			return
		}
		seen[id] = struct{}{}
		pins = append(pins, ProbePin{Ref: id, WorkspaceID: workspaceID})
	}
	if repository != nil && repository.database != nil && repository.database.pool != nil && adapter != nil {
		rows, err := repository.database.pool.Query(ctx, `
			SELECT DISTINCT warranty.hub_account_id
			FROM customer_delivery_warranties warranty
			WHERE warranty.hub_id=$1::uuid
			  AND lower(warranty.workspace_external_id)=$2
			  AND COALESCE(warranty.hub_account_id, '') ~ '^[0-9]+$'
			LIMIT 10`, adapter.config.InternalID, workspaceID)
		if err == nil {
			for rows.Next() {
				var id string
				if scanErr := rows.Scan(&id); scanErr == nil {
					add(id)
				}
			}
			rows.Close()
		}
	}
	if adapter == nil || len(pins) >= 10 {
		return pins, nil
	}
	accounts, err := adapter.ListSub2Accounts(ctx)
	if err != nil {
		var management *CustomerHubManagementError
		if errors.As(err, &management) && management.Unauthorized() {
			return pins, err
		}
		if len(pins) > 0 {
			return pins, nil
		}
		return nil, err
	}
	for _, account := range accounts {
		if normalizeHubWorkspaceID(account.WorkspaceID) != workspaceID {
			continue
		}
		add(strconv.FormatInt(account.ID, 10))
		if len(pins) >= 10 {
			break
		}
	}
	return pins, nil
}

func (module sub2WorkspaceModule) ProbeAttempt(ctx context.Context, adapter *CustomerHubHTTPAdapter, pin ProbePin, workspaceID string, attempt int) ProbeHit {
	hit := ProbeHit{
		HubType:     "sub2api",
		WorkspaceID: normalizeHubWorkspaceID(workspaceID),
		Attempt:     attempt,
		PinRef:      strings.TrimSpace(pin.Ref),
		Class:       probeClassTimeout,
	}
	if adapter != nil {
		hit.HubID = adapter.config.InternalID
	}
	accountID, err := strconv.ParseInt(strings.TrimSpace(pin.Ref), 10, 64)
	if err != nil || accountID <= 0 {
		hit.Class = probeClassUnpinned
		hit.Note = "sub2 pin is not a numeric account id"
		return hit
	}
	started := time.Now()
	account, getErr := adapter.GetSub2Account(ctx, accountID)
	if getErr != nil {
		hit.LatencyMS = int(time.Since(started).Milliseconds())
		var management *CustomerHubManagementError
		if errors.As(getErr, &management) && management.Unauthorized() {
			hit.HTTPStatus = management.StatusCode
			hit.Class = probeClassHubAuth
			hit.Note = management.Error()
			return hit
		}
		if ctx.Err() != nil {
			hit.Class = probeClassTimeout
			return hit
		}
		hit.Class = probeClassOther
		hit.Note = getErr.Error()
		return hit
	}
	hit.Pinned = normalizeHubWorkspaceID(account.WorkspaceID) == normalizeHubWorkspaceID(workspaceID)
	result, testErr := adapter.TestSub2Account(ctx, accountID)
	hit.LatencyMS = int(time.Since(started).Milliseconds())
	if testErr != nil {
		var management *CustomerHubManagementError
		if errors.As(testErr, &management) && management.Unauthorized() {
			hit.HTTPStatus = management.StatusCode
			hit.Class = probeClassHubAuth
			hit.Note = management.Error()
			return hit
		}
		if ctx.Err() != nil {
			hit.Class = probeClassTimeout
			return hit
		}
		hit.Class = probeClassOther
		hit.Note = testErr.Error()
		return hit
	}
	if result.HubUnauthorized {
		hit.HTTPStatus = result.HubStatusCode
		hit.Class = probeClassHubAuth
		hit.Note = result.ErrorMessage
		return hit
	}
	hit.HTTPStatus = result.AccountStatusCode
	if hit.HTTPStatus == 0 {
		hit.HTTPStatus = result.HubStatusCode
	}
	hit.Note = result.ErrorMessage
	if !hit.Pinned {
		hit.Class = probeClassUnpinned
		return hit
	}
	hit.Class = module.Classify(hit)
	return hit
}

func (sub2WorkspaceModule) Classify(hit ProbeHit) ProbeClass {
	if hit.Class == probeClassHubAuth {
		return probeClassHubAuth
	}
	if !hit.Pinned {
		return probeClassUnpinned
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
	if hit.HTTPStatus == 0 && strings.TrimSpace(hit.Note) != "" && !workspaceDeadText(hit.Note) {
		if strings.Contains(strings.ToLower(hit.Note), "unauthor") {
			return probeClassAccountDead
		}
	}
	if hit.HTTPStatus == 0 {
		return probeClassTimeout
	}
	if hit.HTTPStatus >= 200 && hit.HTTPStatus < 300 {
		return probeClassOK
	}
	return probeClassOther
}

func (sub2WorkspaceModule) ComplementAfterKill(ctx context.Context, _ *CustomerRepository, adapter *CustomerHubHTTPAdapter, _ string, workspaceID string) error {
	if adapter == nil {
		return errors.New("sub2 hub adapter is nil")
	}
	_, err := adapter.RemoveSub2MonitorGroupWorkspace(ctx, workspaceID)
	return err
}
