package main

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunManualSupplyAccountPropagationsBoundsConcurrencyAndPreservesOrder(t *testing.T) {
	accounts := make([]centralSupplyAccount, 60)
	for index := range accounts {
		accounts[index] = centralSupplyAccount{
			WorkspaceID: "workspace-batch",
			Email:       fmt.Sprintf("user-%02d@example.test", index),
		}
	}

	var active int32
	var maximum int32
	results, err := runManualSupplyAccountPropagations(accounts, 6, time.Now, func(account centralSupplyAccount, _ time.Time) (SupplyAccountPropagationResult, error) {
		current := atomic.AddInt32(&active, 1)
		defer atomic.AddInt32(&active, -1)
		for {
			observed := atomic.LoadInt32(&maximum)
			if current <= observed || atomic.CompareAndSwapInt32(&maximum, observed, current) {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
		return SupplyAccountPropagationResult{WorkspaceID: account.WorkspaceID, Email: account.Email, State: "healthy"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if maximum < 2 || maximum > 6 {
		t.Fatalf("maximum concurrency = %d, want 2..6", maximum)
	}
	if len(results) != len(accounts) {
		t.Fatalf("results = %d, want %d", len(results), len(accounts))
	}
	for index := range results {
		if results[index].Email != accounts[index].Email {
			t.Fatalf("result %d email = %q, want %q", index, results[index].Email, accounts[index].Email)
		}
	}
}

func TestRunManualSupplyAccountPropagationsReturnsPartialErrors(t *testing.T) {
	accounts := []centralSupplyAccount{
		{WorkspaceID: "workspace-a", Email: "a@example.test"},
		{WorkspaceID: "workspace-b", Email: "b@example.test"},
	}
	wanted := errors.New("hub unavailable")
	results, err := runManualSupplyAccountPropagations(accounts, 2, time.Now, func(account centralSupplyAccount, _ time.Time) (SupplyAccountPropagationResult, error) {
		result := SupplyAccountPropagationResult{WorkspaceID: account.WorkspaceID, Email: account.Email}
		if account.WorkspaceID == "workspace-b" {
			result.State = "transient"
			return result, wanted
		}
		result.State = "healthy"
		return result, nil
	})
	if !errors.Is(err, wanted) {
		t.Fatalf("error = %v, want wrapped propagation error", err)
	}
	if len(results) != 2 || results[0].State != "healthy" || results[1].State != "transient" {
		t.Fatalf("results = %#v", results)
	}
}

func TestRunManualSupplyAccountPropagationsTimestampsEachJobWhenItStarts(t *testing.T) {
	accounts := []centralSupplyAccount{
		{WorkspaceID: "workspace-one", Email: "one@example.test"},
		{WorkspaceID: "workspace-two", Email: "two@example.test"},
		{WorkspaceID: "workspace-three", Email: "three@example.test"},
	}
	base := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	var tick int64
	clock := func() time.Time {
		return base.Add(time.Duration(atomic.AddInt64(&tick, 1)-1) * time.Minute)
	}
	started := make([]time.Time, 0, len(accounts))
	var resultIndex int
	results, err := runManualSupplyAccountPropagations(accounts, 1, clock, func(account centralSupplyAccount, jobNow time.Time) (SupplyAccountPropagationResult, error) {
		started = append(started, jobNow)
		resultIndex++
		return SupplyAccountPropagationResult{WorkspaceID: account.WorkspaceID, Email: account.Email, State: "healthy"}, nil
	})
	if err != nil || len(results) != len(accounts) || resultIndex != len(accounts) {
		t.Fatalf("results=%d calls=%d err=%v", len(results), resultIndex, err)
	}
	for index := range started {
		want := base.Add(time.Duration(index) * time.Minute)
		if !started[index].Equal(want) {
			t.Fatalf("job %d started at %s, want %s", index, started[index], want)
		}
	}
}
