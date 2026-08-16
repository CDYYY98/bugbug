package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

const (
	defaultCustomerParallelDeliveryMaxWeight      int64 = 1
	defaultCustomerParallelDeliveryAcquireTimeout       = 2 * time.Second
	defaultCustomerParallelDeliveryWorkerCount          = 4
	defaultCustomerParallelDeliveryPrepareTimeout       = 30 * time.Second
	defaultCustomerParallelDeliveryLease                = 45 * time.Second
	defaultCustomerParallelDeliveryRetryBase            = time.Second
	defaultCustomerParallelDeliveryRetryMax             = time.Minute
	defaultCustomerParallelDeliveryMaxAttempts          = 8
)

var (
	errCustomerParallelDeliveryAdmissionTimeout = errors.New("parallel delivery admission timed out")

	hubDeliveryGateMu sync.Mutex
	hubDeliveryGate   *hubDeliveryAdmissionGate
)

const (
	defaultHubPerHubActiveWeight = 256
	defaultHubGlobalActiveWeight = 1024
	defaultHubAdmissionTimeout   = 60 * time.Second
	defaultCPAWriteConcurrency   = 64
	defaultSub2WriteConcurrency  = 32
	maxCPAWriteConcurrency       = 128
	maxSub2WriteConcurrency      = 64
)

// hubDeliveryAdmissionGate limits in-flight Hub HTTP work.
// Weight is concurrency slots (not order quantity). Capacity is per hub_id
// with a process-wide global ceiling so multi-tenant large pushes can run in
// parallel across hubs without one 300-item order monopolizing the process.
type hubDeliveryAdmissionGate struct {
	perHubWeight int64
	globalWeight int64
	timeout      time.Duration
	global       *semaphore.Weighted
	mu           sync.Mutex
	perHub       map[string]*semaphore.Weighted
}

type customerParallelDeliveryConfig struct {
	Enabled            bool
	AdmissionMaxWeight int64
	AcquireTimeout     time.Duration
	WorkerCount        int
	PrepareTimeout     time.Duration
	Lease              time.Duration
	RetryBase          time.Duration
	RetryMax           time.Duration
	MaxAttempts        int
}

func loadCustomerParallelDeliveryConfig() customerParallelDeliveryConfig {
	cfg := customerParallelDeliveryConfig{
		// Parallel delivery is a migration-gated capability. Missing deployment
		// configuration must fail closed so an older schema cannot accidentally
		// receive new batch states during a rollback or fresh installation.
		Enabled:            supplyEnvBoolDefault("CODEXFLOW_PARALLEL_DELIVERY", false),
		AdmissionMaxWeight: int64(supplyEnvIntDefault("CODEXFLOW_PARALLEL_DELIVERY_MAX_WEIGHT", int(defaultCustomerParallelDeliveryMaxWeight))),
		AcquireTimeout:     supplyEnvDurationDefault("CODEXFLOW_PARALLEL_DELIVERY_ACQUIRE_TIMEOUT", defaultCustomerParallelDeliveryAcquireTimeout),
		WorkerCount:        supplyEnvIntDefault("CODEXFLOW_PARALLEL_DELIVERY_WORKER_COUNT", defaultCustomerParallelDeliveryWorkerCount),
		PrepareTimeout:     supplyEnvDurationDefault("CODEXFLOW_PARALLEL_DELIVERY_PREPARE_TIMEOUT", defaultCustomerParallelDeliveryPrepareTimeout),
		Lease:              supplyEnvDurationDefault("CODEXFLOW_PARALLEL_DELIVERY_LEASE", defaultCustomerParallelDeliveryLease),
		RetryBase:          supplyEnvDurationDefault("CODEXFLOW_PARALLEL_DELIVERY_RETRY_BASE", defaultCustomerParallelDeliveryRetryBase),
		RetryMax:           supplyEnvDurationDefault("CODEXFLOW_PARALLEL_DELIVERY_RETRY_MAX", defaultCustomerParallelDeliveryRetryMax),
		MaxAttempts:        supplyEnvIntDefault("CODEXFLOW_PARALLEL_DELIVERY_MAX_ATTEMPTS", defaultCustomerParallelDeliveryMaxAttempts),
	}
	cfg.AdmissionMaxWeight = clampInt64(cfg.AdmissionMaxWeight, 1, 1024)
	cfg.AcquireTimeout = clampDuration(cfg.AcquireTimeout, 10*time.Millisecond, 30*time.Second)
	cfg.WorkerCount = clampInt(cfg.WorkerCount, 1, 128)
	cfg.PrepareTimeout = clampDuration(cfg.PrepareTimeout, time.Second, 10*time.Minute)
	cfg.Lease = clampDuration(cfg.Lease, 5*time.Second, 30*time.Minute)
	minimumLease := cfg.PrepareTimeout + 5*time.Second
	if minimumLease > 30*time.Minute {
		minimumLease = 30 * time.Minute
	}
	if cfg.Lease < minimumLease {
		cfg.Lease = minimumLease
	}
	cfg.RetryBase = clampDuration(cfg.RetryBase, 100*time.Millisecond, 5*time.Minute)
	cfg.RetryMax = clampDuration(cfg.RetryMax, cfg.RetryBase, time.Hour)
	cfg.MaxAttempts = clampInt(cfg.MaxAttempts, 1, 100)
	return cfg
}

func parallelDeliveryWeight(quantity int) int64 {
	if quantity < 1 {
		return 1
	}
	return int64((quantity + 19) / 20)
}

func cappedParallelDeliveryWeight(quantity int, capacity int64) int64 {
	weight := parallelDeliveryWeight(quantity)
	if capacity < 1 {
		capacity = 1
	}
	if weight > capacity {
		return capacity
	}
	return weight
}

type customerParallelDeliveryRuntime struct {
	cfg       customerParallelDeliveryConfig
	admission *semaphore.Weighted
}

func newCustomerParallelDeliveryRuntime(cfg customerParallelDeliveryConfig) *customerParallelDeliveryRuntime {
	if cfg.AdmissionMaxWeight < 1 {
		cfg.AdmissionMaxWeight = 1
	}
	return &customerParallelDeliveryRuntime{
		cfg:       cfg,
		admission: semaphore.NewWeighted(cfg.AdmissionMaxWeight),
	}
}

func (repository *CustomerRepository) parallelDeliveryRuntime() *customerParallelDeliveryRuntime {
	if repository == nil {
		return nil
	}
	repository.deliveryOnce.Do(func() {
		if repository.database == nil {
			repository.delivery = newCustomerParallelDeliveryRuntime(loadCustomerParallelDeliveryConfig())
			return
		}
		repository.database.deliveryOnce.Do(func() {
			repository.database.delivery = newCustomerParallelDeliveryRuntime(loadCustomerParallelDeliveryConfig())
		})
		repository.delivery = repository.database.delivery
	})
	return repository.delivery
}

func (repository *CustomerRepository) parallelDeliveryEnabled() bool {
	runtime := repository.parallelDeliveryRuntime()
	return runtime != nil && runtime.cfg.Enabled
}

func (runtime *customerParallelDeliveryRuntime) acquire(
	ctx context.Context,
	quantity int,
) (release func(), err error) {
	if runtime == nil || !runtime.cfg.Enabled {
		return func() {}, nil
	}
	weight := cappedParallelDeliveryWeight(quantity, runtime.cfg.AdmissionMaxWeight)
	timeout := runtime.cfg.AcquireTimeout
	if timeout <= 0 {
		timeout = defaultCustomerParallelDeliveryAcquireTimeout
	}
	acquireCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := runtime.admission.Acquire(acquireCtx, weight); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errCustomerParallelDeliveryAdmissionTimeout
		}
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			runtime.admission.Release(weight)
		})
	}, nil
}

func newHubDeliveryAdmissionGateFromEnv() *hubDeliveryAdmissionGate {
	perHub := int64(clampInt(supplyEnvIntDefault("CODEXFLOW_HUB_ACTIVE_WEIGHT", defaultHubPerHubActiveWeight), 1, 1024))
	global := int64(clampInt(supplyEnvIntDefault("CODEXFLOW_HUB_GLOBAL_ACTIVE_WEIGHT", defaultHubGlobalActiveWeight), 1, 4096))
	if global < perHub {
		global = perHub
	}
	timeout := clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_HUB_ADMISSION_TIMEOUT", defaultHubAdmissionTimeout),
		10*time.Millisecond,
		10*time.Minute,
	)
	return &hubDeliveryAdmissionGate{
		perHubWeight: perHub,
		globalWeight: global,
		timeout:      timeout,
		global:       semaphore.NewWeighted(global),
		perHub:       make(map[string]*semaphore.Weighted),
	}
}

func getHubDeliveryGate() *hubDeliveryAdmissionGate {
	hubDeliveryGateMu.Lock()
	defer hubDeliveryGateMu.Unlock()
	if hubDeliveryGate == nil {
		hubDeliveryGate = newHubDeliveryAdmissionGateFromEnv()
	}
	return hubDeliveryGate
}

func resetHubDeliveryAdmissionForTest() {
	hubDeliveryGateMu.Lock()
	defer hubDeliveryGateMu.Unlock()
	hubDeliveryGate = nil
}

func hubDeliveryPerHubWeight() int {
	return int(getHubDeliveryGate().perHubWeight)
}

// hubPushInFlightSlots clamps requested concurrency to the per-hub in-flight cap.
func hubPushWriteConcurrency(hubType string, accountConc, itemCount int) int {
	if accountConc < 1 {
		accountConc = 1
	}
	n := accountConc
	if itemCount > 0 && itemCount < n {
		n = itemCount
	}
	switch strings.ToLower(strings.TrimSpace(hubType)) {
	case "sub2api":
		n = clampInt(supplyEnvIntDefault("CODEXFLOW_SUB2_WRITE_CONCURRENCY", defaultSub2WriteConcurrency), 8, maxSub2WriteConcurrency)
		if itemCount > 0 && itemCount < n {
			n = itemCount
		}
	case "cpa":
		n = clampInt(supplyEnvIntDefault("CODEXFLOW_CPA_WRITE_CONCURRENCY", defaultCPAWriteConcurrency), 8, maxCPAWriteConcurrency)
		if itemCount > 0 && itemCount < n {
			n = itemCount
		}
	}
	if n < 1 {
		return 1
	}
	return n
}

func hubPushInFlightSlots(requested int) int {
	if requested < 1 {
		requested = 1
	}
	max := hubDeliveryPerHubWeight()
	if requested > max {
		return max
	}
	return requested
}

func (gate *hubDeliveryAdmissionGate) hubSemaphore(hubKey string) *semaphore.Weighted {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	key := strings.TrimSpace(hubKey)
	if key == "" {
		key = "_default"
	}
	sem, ok := gate.perHub[key]
	if !ok {
		sem = semaphore.NewWeighted(gate.perHubWeight)
		gate.perHub[key] = sem
	}
	return sem
}

// acquireHubDelivery reserves in-flight Hub push slots for one hub.
// slots is intended concurrency (not order quantity). Callers should pass the
// worker count they will actually use. Waits up to HUB_ADMISSION_TIMEOUT so
// concurrent tenants queue instead of failing in ~2s.
func acquireHubDelivery(ctx context.Context, hubKey string, slots int) (func(), error) {
	gate := getHubDeliveryGate()
	weight := int64(slots)
	if weight < 1 {
		weight = 1
	}
	if weight > gate.perHubWeight {
		weight = gate.perHubWeight
	}
	timeout := gate.timeout
	if timeout <= 0 {
		timeout = defaultHubAdmissionTimeout
	}
	admitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Global first, then per-hub — fixed order avoids cross-hub deadlock.
	if err := gate.global.Acquire(admitCtx, weight); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errCustomerParallelDeliveryAdmissionTimeout
		}
		return nil, err
	}
	hubSem := gate.hubSemaphore(hubKey)
	if err := hubSem.Acquire(admitCtx, weight); err != nil {
		gate.global.Release(weight)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errCustomerParallelDeliveryAdmissionTimeout
		}
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			hubSem.Release(weight)
			gate.global.Release(weight)
		})
	}, nil
}

func clampInt(value, minimum, maximum int) int {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func clampInt64(value, minimum, maximum int64) int64 {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func clampDuration(value, minimum, maximum time.Duration) time.Duration {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}
