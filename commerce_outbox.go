package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	outboxStatePending    = "pending"
	outboxStateProcessing = "processing"
	outboxStateDone       = "done"
	outboxStateDead       = "dead"

	outboxEventPickupArtifactUpload = "pickup_artifact_upload"
	outboxAggregatePickupOrder      = "pickup_order"

	outboxMaxAttempts     = 8
	outboxStaleProcessing = 2 * time.Minute
)

type CommerceOutboxEvent struct {
	ID            string
	AggregateType string
	AggregateID   string
	EventType     string
	Payload       json.RawMessage
	State         string
	Attempts      int
}

func enqueueCommerceOutbox(ctx context.Context, tx pgx.Tx, aggregateType, aggregateID, eventType string, payload any, now time.Time) error {
	if tx == nil {
		return errors.New("outbox transaction is required")
	}
	id, err := newSupplyID()
	if err != nil {
		return err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal outbox payload: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO commerce_outbox(id, aggregate_type, aggregate_id, event_type, payload_json, state, attempts, available_at, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5::jsonb,'pending',0,$6,$6,$6)`,
		id, aggregateType, aggregateID, eventType, body, now.UTC()); err != nil {
		return fmt.Errorf("enqueue outbox: %w", err)
	}
	return nil
}

func (repository *CustomerRepository) reclaimStaleOutbox(ctx context.Context, now time.Time) error {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return errors.New("customer repository is not initialized")
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE commerce_outbox
		SET state = 'pending', updated_at = $1, last_error = CASE WHEN last_error = '' THEN 'stale_processing_reclaimed' ELSE last_error END
		WHERE state = 'processing' AND updated_at < $2`, now.UTC(), now.UTC().Add(-outboxStaleProcessing))
	return err
}

func (repository *CustomerRepository) claimOutboxEvent(ctx context.Context, now time.Time) (CommerceOutboxEvent, bool, error) {
	if repository == nil || repository.database == nil || repository.database.pool == nil {
		return CommerceOutboxEvent{}, false, errors.New("customer repository is not initialized")
	}
	tx, err := repository.database.pool.Begin(ctx)
	if err != nil {
		return CommerceOutboxEvent{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var event CommerceOutboxEvent
	err = tx.QueryRow(ctx, `
		SELECT id, aggregate_type, aggregate_id, event_type, payload_json, state, attempts
		FROM commerce_outbox
		WHERE state = 'pending' AND available_at <= $1
		ORDER BY available_at, id
		FOR UPDATE SKIP LOCKED
		LIMIT 1`, now.UTC()).Scan(
		&event.ID, &event.AggregateType, &event.AggregateID, &event.EventType, &event.Payload, &event.State, &event.Attempts,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return CommerceOutboxEvent{}, false, nil
	}
	if err != nil {
		return CommerceOutboxEvent{}, false, fmt.Errorf("claim outbox: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE commerce_outbox
		SET state = 'processing', attempts = attempts + 1, updated_at = $2
		WHERE id = $1`, event.ID, now.UTC()); err != nil {
		return CommerceOutboxEvent{}, false, fmt.Errorf("mark outbox processing: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return CommerceOutboxEvent{}, false, err
	}
	event.State = outboxStateProcessing
	event.Attempts++
	return event, true, nil
}

func (repository *CustomerRepository) completeOutboxEvent(ctx context.Context, id string, now time.Time) error {
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE commerce_outbox
		SET state = 'done', processed_at = $2, updated_at = $2, last_error = ''
		WHERE id = $1`, id, now.UTC())
	return err
}

func (repository *CustomerRepository) failOutboxEvent(ctx context.Context, id string, attempts int, cause error, now time.Time) error {
	message := "unknown error"
	if cause != nil {
		message = cause.Error()
		if len(message) > 500 {
			message = message[:500]
		}
	}
	state := outboxStatePending
	availableAt := now.UTC().Add(outboxBackoff(attempts))
	if attempts >= outboxMaxAttempts {
		state = outboxStateDead
		availableAt = now.UTC()
	}
	_, err := repository.database.pool.Exec(ctx, `
		UPDATE commerce_outbox
		SET state = $2, available_at = $3, updated_at = $4, last_error = $5
		WHERE id = $1`, id, state, availableAt, now.UTC(), message)
	return err
}

func outboxBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := time.Duration(attempts*attempts) * time.Second
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	return delay
}

func (repository *CustomerRepository) ProcessCommerceOutboxOnce(ctx context.Context, now time.Time) (bool, error) {
	if !commerceOutboxBreaker.allow() {
		return false, nil
	}
	if err := repository.reclaimStaleOutbox(ctx, now); err != nil {
		commerceOutboxBreaker.failure()
		return false, err
	}
	event, ok, err := repository.claimOutboxEvent(ctx, now)
	if err != nil {
		commerceOutboxBreaker.failure()
		return false, err
	}
	if !ok {
		commerceOutboxBreaker.success()
		return false, nil
	}
	if err := repository.dispatchOutboxEvent(ctx, event, now); err != nil {
		_ = repository.failOutboxEvent(ctx, event.ID, event.Attempts, err, now)
		commerceOutboxBreaker.failure()
		return true, err
	}
	if err := repository.completeOutboxEvent(ctx, event.ID, now); err != nil {
		commerceOutboxBreaker.failure()
		return true, err
	}
	commerceOutboxBreaker.success()
	return true, nil
}

func (repository *CustomerRepository) dispatchOutboxEvent(ctx context.Context, event CommerceOutboxEvent, now time.Time) error {
	switch event.EventType {
	case outboxEventPickupArtifactUpload:
		return repository.processPickupArtifactUpload(ctx, event, now)
	default:
		return fmt.Errorf("unsupported outbox event %q", event.EventType)
	}
}
