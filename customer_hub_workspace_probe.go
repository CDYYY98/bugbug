package main

import (
	"context"
	"encoding/json"
	"errors"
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
	hubWorkspaceProbeHTTPSlots    = 100
	hubWorkspaceProbeMissWarn     = 5
	hubWorkspaceProbeOverdueAfter = 90 * time.Second
)

var hubWorkspaceProbeHTTP = make(chan struct{}, hubWorkspaceProbeHTTPSlots)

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

func acquireHubWorkspaceProbeHTTP(ctx context.Context) func() {
	select {
	case hubWorkspaceProbeHTTP <- struct{}{}:
		return func() { <-hubWorkspaceProbeHTTP }
	case <-ctx.Done():
		return func() {}
	}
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
	if newAdapter == nil {
		newAdapter = func(config CustomerHubAdapterConfig) (*CustomerHubHTTPAdapter, error) {
			return NewCustomerHubHTTPAdapter(config, nil)
		}
	}
	processed := runClaimedHubWorkspaceProbes(targets, func(target hubWorkspaceProbeTarget) {
		if err := repository.probeOneHubWorkspace(ctx, target, now, newAdapter); err != nil {
			log.Printf("hub workspace probe hub=%s type=%s ws=%s: %v", target.HubPublicID, target.HubType, hubWorkspaceShortID(target.WorkspaceID), err)
		}
	})
	return processed, nil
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
	for _, target := range targets {
		if _, err := tx.Exec(ctx, `
			UPDATE hub_workspace_kill
			SET state='probing',
			    probe_lease_until=$3::timestamptz,
			    probe_lease_owner=$4,
			    updated_at=$1::timestamptz
			WHERE hub_connection_id=$2::uuid AND workspace_id=$5`,
			now.UTC(), target.HubID, leaseUntil, owner, target.WorkspaceID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return targets, nil
}

func (repository *CustomerRepository) probeOneHubWorkspace(ctx context.Context, target hubWorkspaceProbeTarget, now time.Time, newAdapter func(CustomerHubAdapterConfig) (*CustomerHubHTTPAdapter, error)) error {
	module := hubWorkspaceModuleFor(target.HubType)
	if module == nil {
		log.Printf("hub workspace probe skip unknown hub_type=%s hub=%s", target.HubType, target.HubPublicID)
		return repository.finishHubWorkspaceProbeMiss(ctx, target, now, 0)
	}
	config, err := repository.loadHubAdapterConfigByInternalID(ctx, target.HubID)
	if err != nil {
		return repository.finishHubWorkspaceProbeMiss(ctx, target, now, 0)
	}
	adapter, err := newAdapter(config)
	if err != nil {
		return repository.finishHubWorkspaceProbeMiss(ctx, target, now, 0)
	}
	pins, err := module.PinCandidates(ctx, repository, adapter, target.WorkspaceID)
	if err != nil {
		var management *CustomerHubManagementError
		if errors.As(err, &management) && management.Unauthorized() {
			return repository.finishHubWorkspaceProbeMiss(ctx, target, now, 0)
		}
		if len(pins) == 0 {
			return repository.finishHubWorkspaceProbeMiss(ctx, target, now, 0)
		}
	}
	if len(pins) == 0 {
		return repository.finishHubWorkspaceProbeMiss(ctx, target, now, 0)
	}
	probeID, err := newSupplyID()
	if err != nil {
		return err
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
			if dead.Load() {
				return
			}
			release := acquireHubWorkspaceProbeHTTP(probeCtx)
			defer release()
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
	if err := repository.insertHubWorkspaceProbeHits(ctx, probeID, target, hits, now); err != nil {
		log.Printf("hub workspace probe hit persist: %v", err)
	}
	return repository.finishHubWorkspaceProbeRound(ctx, target, probeID, hits, now)
}

func (repository *CustomerRepository) insertHubWorkspaceProbeHits(ctx context.Context, probeID string, target hubWorkspaceProbeTarget, hits []ProbeHit, now time.Time) error {
	args := make([]any, 0, len(hits)*11)
	var values []string
	for _, hit := range hits {
		if hit.Class == "" && hit.HTTPStatus == 0 && hit.PinRef == "" {
			continue
		}
		n := len(args) + 1
		values = append(values, fmt.Sprintf(
			"($%d,$%d::uuid,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d::timestamptz)",
			n, n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8, n+9, n+10,
		))
		args = append(args, probeID, target.HubID, target.HubType, target.WorkspaceID, hit.Attempt,
			hit.HTTPStatus, string(hit.Class), hit.Pinned, hit.PinRef, hit.LatencyMS, now.UTC())
	}
	if len(values) == 0 {
		return nil
	}
	_, err := repository.database.pool.Exec(ctx, `
		INSERT INTO hub_workspace_probe_hit (
			probe_id, hub_connection_id, hub_type, workspace_id, attempt,
			http_status, class, pinned, pin_ref, latency_ms, created_at
		) VALUES `+strings.Join(values, ","), args...)
	return err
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

func (repository *CustomerRepository) finishHubWorkspaceProbeRound(ctx context.Context, target hubWorkspaceProbeTarget, probeID string, hits []ProbeHit, now time.Time) error {
	class, pinnedDead, pinnedAlive, hubAuth := decideHubWorkspaceProbeOutcome(hits)
	if pinnedDead {
		if !hubWorkspaceProbeKillEnabled() {
			log.Printf("hub workspace probe dry-log kill hub=%s type=%s ws=%s probe=%s", target.HubPublicID, target.HubType, target.WorkspaceID, probeID)
			return repository.finishHubWorkspaceProbeAlive(ctx, target, now, 0)
		}
		if err := repository.KillHubWorkspace(ctx, KillHubWorkspaceInput{
			HubID:       target.HubID,
			HubPublicID: target.HubPublicID,
			HubType:     target.HubType,
			WorkspaceID: target.WorkspaceID,
			Class:       probeClassWorkspaceDead,
			Reason:      hubWorkspaceKilledReason(target.HubType),
			ProbeID:     probeID,
			Now:         now,
		}); err != nil {
			return err
		}
		module := hubWorkspaceModuleFor(target.HubType)
		if module == nil {
			return nil
		}
		config, cfgErr := repository.loadHubAdapterConfigByInternalID(ctx, target.HubID)
		if cfgErr != nil {
			return nil
		}
		adapter, adErr := NewCustomerHubHTTPAdapter(config, nil)
		if adErr != nil {
			return nil
		}
		var organizationID string
		_ = repository.database.pool.QueryRow(ctx, `SELECT organization_id::text FROM customer_hub_connections WHERE id=$1::uuid`, target.HubID).Scan(&organizationID)
		if compErr := module.ComplementAfterKill(ctx, repository, adapter, organizationID, target.WorkspaceID); compErr != nil {
			log.Printf("hub workspace complement hub=%s ws=%s: %v", target.HubPublicID, target.WorkspaceID, compErr)
		}
		return nil
	}
	if pinnedAlive {
		return repository.finishHubWorkspaceProbeAlive(ctx, target, now, 0)
	}
	_ = class
	_ = hubAuth
	return repository.finishHubWorkspaceProbeMiss(ctx, target, now, 1)
}

func (repository *CustomerRepository) finishHubWorkspaceProbeAlive(ctx context.Context, target hubWorkspaceProbeTarget, now time.Time, missDelta int) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE hub_workspace_kill
		SET state='alive',
		    last_probed_at=$1::timestamptz,
		    next_probe_at=$1::timestamptz + interval '60 seconds',
		    probe_lease_until=NULL,
		    probe_lease_owner='',
		    consecutive_miss=CASE WHEN $4 > 0 THEN consecutive_miss + $4 ELSE 0 END,
		    updated_at=$1::timestamptz
		WHERE hub_connection_id=$2::uuid AND workspace_id=$3 AND state IN ('pending', 'probing', 'alive')`,
		now.UTC(), target.HubID, target.WorkspaceID, missDelta)
	return err
}

func (repository *CustomerRepository) finishHubWorkspaceProbeMiss(ctx context.Context, target hubWorkspaceProbeTarget, now time.Time, missDelta int) error {
	if missDelta < 1 {
		missDelta = 1
	}
	var miss int
	err := repository.database.pool.QueryRow(ctx, `
		UPDATE hub_workspace_kill
		SET state='pending',
		    last_probed_at=$1::timestamptz,
		    next_probe_at=$1::timestamptz + interval '60 seconds',
		    probe_lease_until=NULL,
		    probe_lease_owner='',
		    consecutive_miss=consecutive_miss + $4,
		    updated_at=$1::timestamptz
		WHERE hub_connection_id=$2::uuid AND workspace_id=$3 AND state IN ('pending', 'probing', 'alive')
		RETURNING consecutive_miss`,
		now.UTC(), target.HubID, target.WorkspaceID, missDelta).Scan(&miss)
	if err == nil && miss >= hubWorkspaceProbeMissWarn {
		log.Printf("hub workspace probe miss hub=%s type=%s ws=%s consecutive_miss=%d", target.HubPublicID, target.HubType, target.WorkspaceID, miss)
	}
	return err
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
