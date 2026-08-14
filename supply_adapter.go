package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

var ErrSupplyOperationUncertain = errors.New("supply operation outcome is unknown")

type SupplyImportOperation struct {
	OrderID        string
	DeliveryItemID string
	IdempotencyKey string
	Item           SupplyDeliveryItem
}

type SupplyImportReceipt struct {
	ExternalReference string
	AccountID         int64
}

type SupplyImportAdapter interface {
	Import(context.Context, SupplyImportOperation) (SupplyImportReceipt, error)
}

type supplyImportBatchValidator interface {
	ValidateSupplyImportBatch([]SupplyDeliveryItem) error
}

// SupplyAuthPresenceChecker optionally lets push reconcile uncertain ops against
// the remote hub (e.g. CPA auth-file list) before deciding retry vs keep.
type SupplyAuthPresenceChecker interface {
	AuthFilePresent(ctx context.Context, name string) (bool, error)
}

type SupplyAdapterOperationState string

const (
	supplyOperationSucceeded SupplyAdapterOperationState = "succeeded"
	supplyOperationRetryable SupplyAdapterOperationState = "retryable"
	supplyOperationUncertain SupplyAdapterOperationState = "uncertain"
)

type SupplyAdapterOperationResult struct {
	DeliveryItemID string
	Ordinal        int
	IdempotencyKey string
	State          SupplyAdapterOperationState
	Receipt        SupplyImportReceipt
	Err            error
}

// RunSupplyImportBatch fans a single order out into bounded, idempotent adapter
// operations. It intentionally does not perform billing, artifact generation, or
// secret persistence; those concerns belong to their respective services.
func RunSupplyImportBatch(
	ctx context.Context,
	adapter SupplyImportAdapter,
	orderID string,
	items []SupplyDeliveryItem,
	concurrency int,
	now func() time.Time,
	keyBuilders ...func(string, string) string,
) ([]SupplyAdapterOperationResult, error) {
	if adapter == nil {
		return nil, errors.New("supply import adapter is required")
	}
	if concurrency < 1 {
		return nil, errors.New("supply import concurrency must be positive")
	}
	if now == nil {
		return nil, errors.New("supply import clock is required")
	}
	keyBuilder := SupplyImportIdempotencyKey
	if len(keyBuilders) > 0 && keyBuilders[0] != nil {
		keyBuilder = keyBuilders[0]
	}
	sorted, err := validateSupplyDeliveryItems(orderID, items, now())
	if err != nil {
		return nil, err
	}
	if validator, ok := adapter.(supplyImportBatchValidator); ok {
		if err := validator.ValidateSupplyImportBatch(sorted); err != nil {
			return nil, err
		}
	}
	if concurrency > len(sorted) {
		concurrency = len(sorted)
	}

	jobs := make(chan SupplyDeliveryItem)
	results := make(chan SupplyAdapterOperationResult, len(sorted))
	var workers sync.WaitGroup
	for range concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for item := range jobs {
				operation := SupplyImportOperation{
					OrderID:        orderID,
					DeliveryItemID: item.ID,
					IdempotencyKey: keyBuilder(orderID, item.ID),
					Item:           item,
				}
				receipt, importErr := adapter.Import(ctx, operation)
				state := supplyOperationSucceeded
				if importErr != nil {
					state = supplyOperationRetryable
					if errors.Is(importErr, ErrSupplyOperationUncertain) {
						state = supplyOperationUncertain
					}
				}
				results <- SupplyAdapterOperationResult{
					DeliveryItemID: item.ID,
					Ordinal:        item.Ordinal,
					IdempotencyKey: operation.IdempotencyKey,
					State:          state,
					Receipt:        receipt,
					Err:            importErr,
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, item := range sorted {
			jobs <- item
		}
	}()
	go func() {
		workers.Wait()
		close(results)
	}()

	collected := make([]SupplyAdapterOperationResult, 0, len(sorted))
	for result := range results {
		collected = append(collected, result)
	}
	sort.Slice(collected, func(i, j int) bool { return collected[i].Ordinal < collected[j].Ordinal })
	return collected, nil
}

func SupplyImportIdempotencyKey(orderID, deliveryItemID string) string {
	sum := sha256.Sum256([]byte(orderID + "\x00" + deliveryItemID))
	return "supply-import-" + hex.EncodeToString(sum[:])
}

func VersionedSupplyImportIdempotencyKey(version, orderID, deliveryItemID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(version) + "\x00" + orderID + "\x00" + deliveryItemID))
	return "supply-import-" + hex.EncodeToString(sum[:])
}

// MockSupplyAdapter models an idempotent Hub without any network or credentials.
// It is intentionally available to tests and local simulations only.
type MockSupplyAdapter struct {
	mu         sync.Mutex
	operations map[string]SupplyImportReceipt
	failures   map[string]error
	calls      map[string]int
}

func NewMockSupplyAdapter() *MockSupplyAdapter {
	return &MockSupplyAdapter{
		operations: make(map[string]SupplyImportReceipt),
		failures:   make(map[string]error),
		calls:      make(map[string]int),
	}
}

func (adapter *MockSupplyAdapter) SetFailure(deliveryItemID string, err error) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	adapter.failures[deliveryItemID] = err
}

func (adapter *MockSupplyAdapter) ClearFailure(deliveryItemID string) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	delete(adapter.failures, deliveryItemID)
}

func (adapter *MockSupplyAdapter) Import(ctx context.Context, operation SupplyImportOperation) (SupplyImportReceipt, error) {
	if err := ctx.Err(); err != nil {
		return SupplyImportReceipt{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	adapter.calls[operation.IdempotencyKey]++
	if err := adapter.failures[operation.DeliveryItemID]; err != nil {
		return SupplyImportReceipt{}, err
	}
	if receipt, exists := adapter.operations[operation.IdempotencyKey]; exists {
		return receipt, nil
	}
	receipt := SupplyImportReceipt{ExternalReference: fmt.Sprintf("mock-%s", operation.IdempotencyKey[len("supply-import-"):len("supply-import-")+12])}
	adapter.operations[operation.IdempotencyKey] = receipt
	return receipt, nil
}

func (adapter *MockSupplyAdapter) ExternalOperationCount() int {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return len(adapter.operations)
}

func (adapter *MockSupplyAdapter) CallCount(idempotencyKey string) int {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.calls[idempotencyKey]
}
