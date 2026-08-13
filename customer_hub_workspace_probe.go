package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	hubWorkspaceProbeAttempts     = 10
	hubWorkspaceProbeLease        = 45 * time.Second
	hubWorkspaceProbeInterval     = 15 * time.Second
	hubWorkspaceProbeConcurrency  = 80
	hubWorkspaceProbeMissWarn     = 5
	hubWorkspaceProbeOverdueAfter = 90 * time.Second
)

func hubWorkspaceProbeRoundLimit() int {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_HUB_WORKSPACE_PROBE_CONCURRENCY"))
	if value == "" {
		return hubWorkspaceProbeConcurrency
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return hubWorkspaceProbeConcurrency
	}
	if n > 200 {
		return 200
	}
	return n
}

func runClaimedHubWorkspaceProbes(targets []hubWorkspaceProbeTarget, probe func(hubWorkspaceProbeTarget)) int {
	if len(targets) == 0 {
		return 0
	}
	var wg sync.WaitGroup
	var processed atomic.Int64
	for _, target := range targets {
		target := target
		wg.Add(1)
		go func() {
			defer wg.Done()
			probe(target)
			processed.Add(1)
		}()
	}
	wg.Wait()
	return int(processed.Load())
}

type hubWorkspaceProbeResult struct {
	Target  hubWorkspaceProbeTarget
	ProbeID string
	Hits    []ProbeHit
	Dead    bool
	Alive   bool
	Miss    int
}

func probeTargetKey(hubID, workspaceID string) string {
	return strings.TrimSpace(hubID) + "\x00" + normalizeHubWorkspaceID(workspaceID)
}

type hubWorkspaceProbeTarget struct {
	HubID       string
	HubPublicID string
	HubType     string
	WorkspaceID string
	Owner       string
}

type hubWorkspaceCoverage struct {
	HubType         string
	AliveNeverProbed int
	AliveOverdue     int
}

func hubWorkspaceProbeEnabled() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_HUB_WORKSPACE_PROBE"))
	if value == "0" || strings.EqualFold(value, "false") || strings.EqualFold(value, "off") {
		return false
	}
	if value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "on") {
		return true
	}
	return customerHubLiveAllowed()
}

func hubWorkspaceProbeKillEnabled() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_HUB_WORKSPACE_PROBE_KILL"))
	return value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "yes")
}

func hubWorkspaceProbeOwner() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "extract"
	}
	return fmt.Sprintf("%s-%d-%d", host, os.Getpid(), time.Now().UnixNano())
}

func (repository *CustomerRepository) ProcessHubWorkspaceProbeRound(ctx context.Context, now time.Time) (int, error) {
	return repository.processHubWorkspaceProbeRound(ctx, now, nil)
}

func (repository *CustomerRepository) processHubWorkspaceProbeRound(ctx context.Context, now time.Time, newAdapter func(CustomerHubAdapterConfig) (*CustomerHubHTTPAdapter, error)) (int, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := repository.upsertHubWorkspaceInventory(ctx, now); err != nil {
		return 0, err
	}
	if err := repository.followChatGPTWorkspaceKills(ctx, now); err != nil {
		return 0, err
	}
	repository.logHubWorkspaceCoverage(ctx, now)
	targets, err := repository.claimHubWorkspaceProbes(ctx, now, hubWorkspaceProbeRoundLimit())
	if err != nil {
		return 0, err
	}
	if len(targets) == 0 {
		return 0, nil
	}
	if newAdapter == nil {
		newAdapter = func(config CustomerHubAdapterConfig) (*CustomerHubHTTPAdapter, error) {
			return NewCustomerHubHTTPAdapter(config, nil)
		}
	}
	adapters, err := repository.hubAdaptersForTargets(ctx, targets, newAdapter)
	if err != nil {
		return 0, err
	}
	pins := repository.loadHubWorkspaceProbePins(ctx, targets, adapters)
	results := make([]hubWorkspaceProbeResult, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		i, target := i, target
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = executeHubWorkspaceProbeHTTP(ctx, target, adapters[target.HubID], pins[probeTargetKey(target.HubID, target.WorkspaceID)])
		}()
	}
	wg.Wait()
	for i := range results {
		if results[i].Dead && !hubWorkspaceProbeKillEnabled() {
			log.Printf("hub workspace probe dry-log kill hub=%s type=%s ws=%s probe=%s",
				results[i].Target.HubPublicID, results[i].Target.HubType, results[i].Target.WorkspaceID, results[i].ProbeID)
			results[i].Dead = false
			results[i].Alive = true
			results[i].Miss = 0
		}
	}
	if err := repository.persistHubWorkspaceProbeRound(ctx, results, now); err != nil {
		return 0, err
	}
	repository.applyHubWorkspaceProbeKills(ctx, results, adapters, now)
	return len(results), nil
}

func (repository *CustomerRepository) upsertHubWorkspaceInventory(ctx context.Context, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		INSERT INTO hub_workspace_kill (
			hub_connection_id, workspace_id, hub_type, workspace_short, state,
			next_probe_at, created_at, updated_at
		)
		SELECT DISTINCT hub.id, lower(btrim(source.workspace_id)), hub.hub_type,
		       CASE
		         WHEN position('-' in lower(btrim(source.workspace_id))) > 0
		         THEN left(lower(btrim(source.workspace_id)), position('-' in lower(btrim(source.workspace_id)))-1)
		         ELSE left(lower(btrim(source.workspace_id)), 8)
		       END,
		       'pending', $1::timestamptz, $1::timestamptz, $1::timestamptz
		FROM customer_hub_connections hub
		JOIN (
			SELECT pickup.organization_id, item.workspace_id_snapshot AS workspace_id, NULL::uuid AS hub_id
			FROM supply_delivery_items item
			JOIN supply_delivery_batches batch ON batch.id = item.batch_id
			JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
			WHERE COALESCE(item.workspace_id_snapshot, '') <> ''
			UNION
			SELECT warranty.organization_id, warranty.workspace_external_id, warranty.hub_id
			FROM customer_delivery_warranties warranty
			WHERE COALESCE(warranty.workspace_external_id, '') <> ''
			UNION
			SELECT pickup.organization_id, identity.workspace_external_id, NULL::uuid
			FROM supply_delivery_items item
			JOIN supply_delivery_batches batch ON batch.id = item.batch_id
			JOIN customer_pickup_orders pickup ON pickup.id = batch.commerce_order_id
			JOIN supply_units unit ON unit.id = item.supply_unit_id
			JOIN supply_identities identity ON identity.id = unit.identity_id
			WHERE COALESCE(identity.workspace_external_id, '') <> ''
		) source ON source.organization_id = hub.organization_id
		       AND (source.hub_id IS NULL OR source.hub_id = hub.id)
		WHERE hub.live_push_enabled = TRUE
		  AND hub.hub_type IN ('sub2api', 'cpa')
		  AND COALESCE(btrim(source.workspace_id), '') <> ''
		ON CONFLICT (hub_connection_id, workspace_id) DO NOTHING`, now.UTC())
	return err
}

func (repository *CustomerRepository) followChatGPTWorkspaceKills(ctx context.Context, now time.Time) error {
	rows, err := repository.database.pool.Query(ctx, `
		SELECT k.hub_connection_id::text, hub.public_id, k.hub_type, k.workspace_id
		FROM hub_workspace_kill k
		JOIN chatgpt_workspace_kill g ON g.workspace_id = k.workspace_id
		JOIN customer_hub_connections hub ON hub.id = k.hub_connection_id
		WHERE k.state IN ('pending', 'probing', 'alive')
		ORDER BY hub.public_id, k.workspace_short`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type peer struct {
		hubID, hubPublic, hubType, workspaceID string
	}
	peers := make([]peer, 0, 8)
	for rows.Next() {
		var item peer
		if scanErr := rows.Scan(&item.hubID, &item.hubPublic, &item.hubType, &item.workspaceID); scanErr != nil {
			return scanErr
		}
		peers = append(peers, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range peers {
		if killErr := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
			HubID:       item.hubID,
			HubPublicID: item.hubPublic,
			HubType:     item.hubType,
			WorkspaceID: item.workspaceID,
			Class:       probeClassWorkspaceDead,
			Reason:      hubWorkspaceKilledReason(item.hubType),
			Now:         now,
		}); killErr != nil {
			log.Printf("hub workspace follow-kill hub=%s ws=%s: %v", item.hubPublic, item.workspaceID, killErr)
		}
	}
	return nil
}

func (repository *CustomerRepository) claimHubWorkspaceProbes(ctx context.Context, now time.Time, limit int) ([]hubWorkspaceProbeTarget, error) {
	if limit < 1 {
		limit = hubWorkspaceProbeConcurrency
	}
	owner := hubWorkspaceProbeOwner()
	tx, err := repository.database.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
		SELECT k.hub_connection_id::text, hub.public_id, k.hub_type, k.workspace_id
		FROM hub_workspace_kill k
		JOIN customer_hub_connections hub ON hub.id = k.hub_connection_id
		WHERE (
		        k.state IN ('pending', 'alive')
		        OR (k.state = 'probing' AND (k.probe_lease_until IS NULL OR k.probe_lease_until < $1::timestamptz))
		      )
		  AND k.next_probe_at <= $1::timestamptz
		  AND (k.probe_lease_until IS NULL OR k.probe_lease_until < $1::timestamptz)
		  AND NOT EXISTS (
			SELECT 1 FROM chatgpt_workspace_kill g WHERE g.workspace_id = k.workspace_id
		  )
		ORDER BY k.last_probed_at NULLS FIRST, k.next_probe_at, k.workspace_id
		LIMIT $2
		FOR UPDATE OF k SKIP LOCKED`, now.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("claim hub workspace probes: %w", err)
	}
	targets := make([]hubWorkspaceProbeTarget, 0, limit)
	for rows.Next() {
		var target hubWorkspaceProbeTarget
		if err := rows.Scan(&target.HubID, &target.HubPublicID, &target.HubType, &target.WorkspaceID); err != nil {
			rows.Close()
			return nil, err
		}
		target.Owner = owner
		targets = append(targets, target)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	leaseUntil := now.UTC().Add(hubWorkspaceProbeLease)
	hubIDs := make([]string, len(targets))
	workspaceIDs := make([]string, len(targets))
	for i, target := range targets {
		hubIDs[i] = target.HubID
		workspaceIDs[i] = target.WorkspaceID
	}
	if len(targets) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE hub_workspace_kill k
			SET state='probing',
			    probe_lease_until=$1::timestamptz,
			    probe_lease_owner=$2,
			    updated_at=$3::timestamptz
			FROM unnest($4::uuid[], $5::text[]) AS claimed(hub_id, workspace_id)
			WHERE k.hub_connection_id = claimed.hub_id
			  AND k.workspace_id = claimed.workspace_id`,
			leaseUntil, owner, now.UTC(), hubIDs, workspaceIDs); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return targets, nil
}

func executeHubWorkspaceProbeHTTP(ctx context.Context, target hubWorkspaceProbeTarget, adapter *CustomerHubHTTPAdapter, pins []ProbePin) hubWorkspaceProbeResult {
	result := hubWorkspaceProbeResult{Target: target, Miss: 1}
	probeID, err := newSupplyID()
	if err != nil {
		return result
	}
	result.ProbeID = probeID
	module := hubWorkspaceModuleFor(target.HubType)
	if module == nil || adapter == nil || len(pins) == 0 {
		return result
	}
	hits := make([]ProbeHit, hubWorkspaceProbeAttempts)
	var dead atomic.Bool
	var wg sync.WaitGroup
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for attempt := 0; attempt < hubWorkspaceProbeAttempts; attempt++ {
		pin := pins[attempt%len(pins)]
		wg.Add(1)
		go func(attempt int, pin ProbePin) {
			defer wg.Done()
			if dead.Load() || probeCtx.Err() != nil {
				return
			}
			hit := module.ProbeAttempt(probeCtx, adapter, pin, target.WorkspaceID, attempt)
			hit.HubID = target.HubID
			hit.HubType = target.HubType
			hit.WorkspaceID = target.WorkspaceID
			hit.Attempt = attempt
			if hit.Class == "" {
				hit.Class = module.Classify(hit)
			}
			hits[attempt] = hit
			if hit.Pinned && hit.Class == probeClassWorkspaceDead {
				dead.Store(true)
				cancel()
			}
		}(attempt, pin)
	}
	wg.Wait()
	result.Hits = hits
	_, pinnedDead, pinnedAlive, _ := decideHubWorkspaceProbeOutcome(hits)
	result.Dead = pinnedDead
	result.Alive = pinnedAlive && !pinnedDead
	if result.Alive || result.Dead {
		result.Miss = 0
	}
	return result
}

func collectProbeHitRows(results []hubWorkspaceProbeResult, now time.Time) [][]any {
	rows := make([][]any, 0, len(results)*hubWorkspaceProbeAttempts)
	for _, result := range results {
		for _, hit := range result.Hits {
			if hit.Class == "" && hit.HTTPStatus == 0 && hit.PinRef == "" {
				continue
			}
			rows = append(rows, []any{
				result.ProbeID, result.Target.HubID, result.Target.HubType, result.Target.WorkspaceID, hit.Attempt,
				hit.HTTPStatus, string(hit.Class), hit.Pinned, hit.PinRef, hit.LatencyMS, now.UTC(),
			})
		}
	}
	return rows
}

func collectProbeSettlements(results []hubWorkspaceProbeResult) (hubIDs, workspaceIDs, states []string, misses []int32) {
	for _, result := range results {
		if result.Dead {
			continue
		}
		state := "pending"
		miss := result.Miss
		if result.Alive {
			state = "alive"
			miss = 0
		}
		hubIDs = append(hubIDs, result.Target.HubID)
		workspaceIDs = append(workspaceIDs, result.Target.WorkspaceID)
		states = append(states, state)
		misses = append(misses, int32(miss))
	}
	return hubIDs, workspaceIDs, states, misses
}

func (repository *CustomerRepository) persistHubWorkspaceProbeRound(ctx context.Context, results []hubWorkspaceProbeResult, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return nil
	}
	if rows := collectProbeHitRows(results, now); len(rows) > 0 {
		_, err := repository.database.pool.CopyFrom(ctx, pgx.Identifier{"hub_workspace_probe_hit"},
			[]string{"probe_id", "hub_connection_id", "hub_type", "workspace_id", "attempt", "http_status", "class", "pinned", "pin_ref", "latency_ms", "created_at"},
			pgx.CopyFromSlice(len(rows), func(i int) ([]any, error) { return rows[i], nil }))
		if err != nil {
			return fmt.Errorf("copy probe hits: %w", err)
		}
	}
	hubIDs, workspaceIDs, states, misses := collectProbeSettlements(results)
	if len(hubIDs) == 0 {
		return nil
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE hub_workspace_kill k
		SET state = v.state,
		    last_probed_at = $1::timestamptz,
		    next_probe_at = $1::timestamptz + interval '60 seconds',
		    probe_lease_until = NULL,
		    probe_lease_owner = '',
		    consecutive_miss = CASE
		        WHEN v.state = 'alive' THEN 0
		        ELSE k.consecutive_miss + v.miss
		    END,
		    updated_at = $1::timestamptz
		FROM unnest($2::uuid[], $3::text[], $4::text[], $5::int[]) AS v(hub_id, workspace_id, state, miss)
		WHERE k.hub_connection_id = v.hub_id
		  AND k.workspace_id = v.workspace_id
		  AND k.state IN ('pending', 'probing', 'alive')`,
		now.UTC(), hubIDs, workspaceIDs, states, misses)
	return err
}

func (repository *CustomerRepository) applyHubWorkspaceProbeKills(ctx context.Context, results []hubWorkspaceProbeResult, adapters map[string]*CustomerHubHTTPAdapter, now time.Time) {
	for _, result := range results {
		if !result.Dead {
			continue
		}
		if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
			HubID:       result.Target.HubID,
			HubPublicID: result.Target.HubPublicID,
			HubType:     result.Target.HubType,
			WorkspaceID: result.Target.WorkspaceID,
			Class:       probeClassWorkspaceDead,
			Reason:      hubWorkspaceKilledReason(result.Target.HubType),
			ProbeID:     result.ProbeID,
			Now:         now,
		}); err != nil {
			log.Printf("hub workspace probe kill hub=%s ws=%s: %v", result.Target.HubPublicID, result.Target.WorkspaceID, err)
			continue
		}
		module := hubWorkspaceModuleFor(result.Target.HubType)
		adapter := adapters[result.Target.HubID]
		if module == nil || adapter == nil {
			continue
		}
		var organizationID string
		_ = repository.database.pool.QueryRow(ctx, `SELECT organization_id::text FROM customer_hub_connections WHERE id=$1::uuid`, result.Target.HubID).Scan(&organizationID)
		if err := module.ComplementAfterKill(ctx, repository, adapter, organizationID, result.Target.WorkspaceID); err != nil {
			log.Printf("hub workspace complement hub=%s ws=%s: %v", result.Target.HubPublicID, result.Target.WorkspaceID, err)
		}
	}
}

func decideHubWorkspaceProbeOutcome(hits []ProbeHit) (class ProbeClass, pinnedDead bool, pinnedAlive bool, hubAuth bool) {
	for _, hit := range hits {
		if hit.Class == probeClassHubAuth {
			hubAuth = true
		}
		if hit.Pinned && hit.Class == probeClassWorkspaceDead {
			return probeClassWorkspaceDead, true, false, hubAuth
		}
		if hit.Pinned && hit.Class != probeClassWorkspaceDead && hit.Class != "" && hit.Class != probeClassTimeout && hit.Class != probeClassUnpinned && hit.Class != probeClassHubAuth {
			pinnedAlive = true
		}
		if hit.Pinned && hit.Class == probeClassOK {
			pinnedAlive = true
		}
	}
	if pinnedAlive {
		return probeClassOK, false, true, hubAuth
	}
	return probeClassTimeout, false, false, hubAuth
}

func (repository *CustomerRepository) loadHubWorkspaceCoverage(ctx context.Context, now time.Time) ([]hubWorkspaceCoverage, error) {
	rows, err := repository.database.pool.Query(ctx, `
		SELECT hub_type,
		       count(*) FILTER (WHERE last_probed_at IS NULL)::int,
		       count(*) FILTER (WHERE last_probed_at IS NOT NULL AND last_probed_at < $1)::int
		FROM hub_workspace_kill
		WHERE state IN ('pending', 'alive')
		GROUP BY hub_type`, now.UTC().Add(-hubWorkspaceProbeOverdueAfter))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]hubWorkspaceCoverage, 0, 2)
	for rows.Next() {
		var row hubWorkspaceCoverage
		if err := rows.Scan(&row.HubType, &row.AliveNeverProbed, &row.AliveOverdue); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (repository *CustomerRepository) logHubWorkspaceCoverage(ctx context.Context, now time.Time) {
	rows, err := repository.loadHubWorkspaceCoverage(ctx, now)
	if err != nil {
		return
	}
	for _, row := range rows {
		if row.AliveNeverProbed > 0 {
			log.Printf("hub workspace probe leak hub_type=%s alive_never_probed=%d", row.HubType, row.AliveNeverProbed)
		}
		if row.AliveOverdue > 0 {
			log.Printf("hub workspace probe overdue hub_type=%s alive_overdue=%d", row.HubType, row.AliveOverdue)
		}
	}
}

func (repository *CustomerRepository) hubAdaptersForTargets(ctx context.Context, targets []hubWorkspaceProbeTarget, newAdapter func(CustomerHubAdapterConfig) (*CustomerHubHTTPAdapter, error)) (map[string]*CustomerHubHTTPAdapter, error) {
	adapters := make(map[string]*CustomerHubHTTPAdapter, 4)
	for _, target := range targets {
		if _, ok := adapters[target.HubID]; ok {
			continue
		}
		config, err := repository.loadHubAdapterConfigByInternalID(ctx, target.HubID)
		if err != nil {
			return nil, err
		}
		adapter, err := newAdapter(config)
		if err != nil {
			return nil, err
		}
		adapters[target.HubID] = adapter
	}
	return adapters, nil
}

func appendProbePin(pins map[string][]ProbePin, seen map[string]map[string]struct{}, key, ref, workspaceID string) {
	if ref == "" || len(pins[key]) >= 10 {
		return
	}
	if seen[key] == nil {
		seen[key] = map[string]struct{}{}
	}
	if _, ok := seen[key][ref]; ok {
		return
	}
	seen[key][ref] = struct{}{}
	pins[key] = append(pins[key], ProbePin{Ref: ref, WorkspaceID: workspaceID})
}

func (repository *CustomerRepository) loadHubWorkspaceProbePins(ctx context.Context, targets []hubWorkspaceProbeTarget, adapters map[string]*CustomerHubHTTPAdapter) map[string][]ProbePin {
	pins := make(map[string][]ProbePin, len(targets))
	seen := make(map[string]map[string]struct{}, len(targets))
	cpaIDs := make([]string, 0, len(targets))
	sub2Hubs := map[string]struct{}{}
	sub2IDs := make([]string, 0, len(targets))
	cpaKeys := map[string][]string{}
	for _, target := range targets {
		workspaceID := normalizeHubWorkspaceID(target.WorkspaceID)
		switch strings.ToLower(target.HubType) {
		case "cpa":
			cpaIDs = append(cpaIDs, workspaceID)
			cpaKeys[workspaceID] = append(cpaKeys[workspaceID], probeTargetKey(target.HubID, workspaceID))
		case "sub2api":
			sub2Hubs[target.HubID] = struct{}{}
			sub2IDs = append(sub2IDs, workspaceID)
		}
	}
	if len(cpaIDs) > 0 && repository != nil && repository.database != nil && repository.database.pool != nil {
		rows, err := repository.database.pool.Query(ctx, `
			SELECT lower(btrim(workspace_id)), lower(btrim(email))
			FROM (
				SELECT identity.workspace_external_id AS workspace_id, identity.canonical_email_normalized AS email
				FROM supply_identities identity
				WHERE lower(identity.workspace_external_id) = ANY($1::text[])
				UNION
				SELECT item.workspace_id_snapshot, item.email_snapshot
				FROM supply_delivery_items item
				WHERE lower(item.workspace_id_snapshot) = ANY($1::text[])
				UNION
				SELECT warranty.workspace_external_id, warranty.email_normalized
				FROM customer_delivery_warranties warranty
				WHERE lower(warranty.workspace_external_id) = ANY($1::text[])
			) emails
			WHERE email IS NOT NULL AND btrim(email) <> ''`, cpaIDs)
		if err == nil {
			for rows.Next() {
				var workspaceID, email string
				if rows.Scan(&workspaceID, &email) != nil {
					continue
				}
				short := hubWorkspaceShortID(workspaceID)
				if short == "" {
					continue
				}
				for _, key := range cpaKeys[workspaceID] {
					appendProbePin(pins, seen, key, email+"."+short+".json", workspaceID)
				}
			}
			rows.Close()
		}
	}
	for _, target := range targets {
		if !strings.EqualFold(target.HubType, "cpa") {
			continue
		}
		key := probeTargetKey(target.HubID, target.WorkspaceID)
		if len(pins[key]) > 0 {
			continue
		}
		if short := hubWorkspaceShortID(target.WorkspaceID); short != "" {
			appendProbePin(pins, seen, key, "probe."+short+".json", normalizeHubWorkspaceID(target.WorkspaceID))
		}
	}
	if len(sub2IDs) > 0 && repository != nil && repository.database != nil && repository.database.pool != nil {
		hubIDs := make([]string, 0, len(sub2Hubs))
		for hubID := range sub2Hubs {
			hubIDs = append(hubIDs, hubID)
		}
		rows, err := repository.database.pool.Query(ctx, `
			SELECT warranty.hub_id::text, lower(warranty.workspace_external_id), warranty.hub_account_id
			FROM customer_delivery_warranties warranty
			WHERE warranty.hub_id = ANY($1::uuid[])
			  AND lower(warranty.workspace_external_id) = ANY($2::text[])
			  AND COALESCE(warranty.hub_account_id, '') ~ '^[0-9]+$'`, hubIDs, sub2IDs)
		if err == nil {
			for rows.Next() {
				var hubID, workspaceID, accountID string
				if rows.Scan(&hubID, &workspaceID, &accountID) != nil {
					continue
				}
				appendProbePin(pins, seen, probeTargetKey(hubID, workspaceID), strings.TrimSpace(accountID), workspaceID)
			}
			rows.Close()
		}
	}
	for hubID := range sub2Hubs {
		adapter := adapters[hubID]
		if adapter == nil {
			continue
		}
		accounts, err := adapter.ListSub2Accounts(ctx)
		if err != nil {
			continue
		}
		for _, account := range accounts {
			workspaceID := normalizeHubWorkspaceID(account.WorkspaceID)
			appendProbePin(pins, seen, probeTargetKey(hubID, workspaceID), strconv.FormatInt(account.ID, 10), workspaceID)
		}
	}
	return pins
}

func (repository *CustomerRepository) loadHubAdapterConfigByInternalID(ctx context.Context, hubID string) (CustomerHubAdapterConfig, error) {
	var config CustomerHubAdapterConfig
	var keyCipher, groupRaw []byte
	err := repository.database.pool.QueryRow(ctx, `
		SELECT id, public_id, hub_type, base_url, api_key_cipher, group_ids_json,
		       account_concurrency, update_existing, live_push_enabled
		FROM customer_hub_connections
		WHERE id=$1::uuid`, hubID).Scan(
		&config.InternalID, &config.HubID, &config.HubType, &config.BaseURL, &keyCipher, &groupRaw,
		&config.AccountConcurrency, &config.UpdateExisting, &config.LivePushEnabled,
	)
	if err != nil {
		return CustomerHubAdapterConfig{}, err
	}
	if err := json.Unmarshal(groupRaw, &config.GroupIDs); err != nil {
		config.GroupIDs = []int{}
	}
	apiKey, err := decryptCustomerSecret(keyCipher)
	if err != nil {
		return CustomerHubAdapterConfig{}, err
	}
	config.APIKey = apiKey
	return config, nil
}
