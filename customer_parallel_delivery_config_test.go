package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLoadCustomerParallelDeliveryConfigDefaults(t *testing.T) {
	for _, name := range []string{
		"CODEXFLOW_PARALLEL_DELIVERY",
		"CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT",
		"CODEXFLOW_PARALLEL_DELIVERY_ACQUIRE_TIMEOUT",
		"CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT",
		"CODEXFLOW_PARALLEL_DELIVERY_PREPARE_TIMEOUT",
		"CODEXFLOW_PARALLEL_DELIVERY_LEASE",
		"CODEXFLOW_PARALLEL_DELIVERY_RETRY_BASE",
		"CODEXFLOW_PARALLEL_DELIVERY_RETRY_MAX",
		"CODEXFLOW_PARALLEL_DELIVERY_MAX_ATTEMPTS",
	} {
		t.Setenv(name, "")
	}

	cfg := loadCustomerParallelDeliveryConfig()
	if cfg.Enabled ||
		cfg.AdmissionMaxWeight != defaultCustomerParallelDeliveryMaxWeight ||
		cfg.AcquireTimeout != defaultCustomerParallelDeliveryAcquireTimeout ||
		cfg.WorkerCount != defaultCustomerParallelDeliveryWorkerCount ||
		cfg.PrepareTimeout != defaultCustomerParallelDeliveryPrepareTimeout ||
		cfg.Lease != defaultCustomerParallelDeliveryLease ||
		cfg.RetryBase != defaultCustomerParallelDeliveryRetryBase ||
		cfg.RetryMax != defaultCustomerParallelDeliveryRetryMax ||
		cfg.MaxAttempts != defaultCustomerParallelDeliveryMaxAttempts {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadCustomerParallelDeliveryConfigBounds(t *testing.T) {
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY", "0")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT", "999999")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_ACQUIRE_TIMEOUT", "1ns")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT", "0")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_PREPARE_TIMEOUT", "24h")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_LEASE", "1ms")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_RETRY_BASE", "2m")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_RETRY_MAX", "1s")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_MAX_ATTEMPTS", "1000")

	cfg := loadCustomerParallelDeliveryConfig()
	if cfg.Enabled {
		t.Fatal("parallel delivery should be disabled")
	}
	if cfg.AdmissionMaxWeight != 1024 ||
		cfg.AcquireTimeout != 10*time.Millisecond ||
		cfg.WorkerCount != 1 ||
		cfg.PrepareTimeout != 10*time.Minute ||
		cfg.Lease != 10*time.Minute+5*time.Second ||
		cfg.RetryBase != 2*time.Minute ||
		cfg.RetryMax != 2*time.Minute ||
		cfg.MaxAttempts != 100 {
		t.Fatalf("unexpected bounded config: %+v", cfg)
	}
}

func TestParallelDeliveryWeight(t *testing.T) {
	tests := map[int]int64{
		-1: 1,
		0:  1,
		1:  1,
		20: 1,
		21: 2,
		40: 2,
		41: 3,
	}
	for quantity, want := range tests {
		if got := parallelDeliveryWeight(quantity); got != want {
			t.Errorf("weight(%d)=%d want %d", quantity, got, want)
		}
	}
	if got := cappedParallelDeliveryWeight(1000, 2); got != 2 {
		t.Fatalf("capped weight=%d want 2", got)
	}
}

func TestCustomerParallelDeliveryAdmission(t *testing.T) {
	runtime := newCustomerParallelDeliveryRuntime(customerParallelDeliveryConfig{
		Enabled:            true,
		AdmissionMaxWeight: 1,
		AcquireTimeout:     20 * time.Millisecond,
	})
	release, err := runtime.acquire(context.Background(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.acquire(context.Background(), 1); !errors.Is(err, errCustomerParallelDeliveryAdmissionTimeout) {
		t.Fatalf("contended acquire error=%v", err)
	}
	release()
	release()
	nextRelease, err := runtime.acquire(context.Background(), 20)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	nextRelease()

	oversizeRelease, err := runtime.acquire(context.Background(), 1000)
	if err != nil {
		t.Fatalf("oversize acquire should consume full capacity: %v", err)
	}
	oversizeRelease()
}

func TestCustomerParallelDeliveryAdmissionSharedByRepositories(t *testing.T) {
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY", "1")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT", "1")
	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_ACQUIRE_TIMEOUT", "10ms")
	database := &SupplyPostgres{}
	first := (&CustomerRepository{database: database}).parallelDeliveryRuntime()
	second := (&CustomerRepository{database: database}).parallelDeliveryRuntime()
	if first != second {
		t.Fatal("repositories sharing one database must share delivery admission")
	}
	release, err := first.acquire(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := second.acquire(context.Background(), 1); !errors.Is(err, errCustomerParallelDeliveryAdmissionTimeout) {
		t.Fatalf("second repository acquire error=%v, want admission timeout", err)
	}
}

func TestCustomerParallelDeliveryAdmissionDisabledAndLazy(t *testing.T) {
	runtime := newCustomerParallelDeliveryRuntime(customerParallelDeliveryConfig{
		Enabled:            false,
		AdmissionMaxWeight: 1,
	})
	release, err := runtime.acquire(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	release()

	t.Setenv("CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT", "7")
	repository := &CustomerRepository{}
	first := repository.parallelDeliveryRuntime()
	second := repository.parallelDeliveryRuntime()
	if first == nil || first != second {
		t.Fatalf("repository runtime was not initialized once: first=%p second=%p", first, second)
	}
	if first.cfg.AdmissionMaxWeight != 7 {
		t.Fatalf("repository runtime config=%+v", first.cfg)
	}
}
