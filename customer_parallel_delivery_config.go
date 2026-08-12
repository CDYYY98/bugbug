package main

import (
	"context"
	"errors"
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
	hubDeliveryAdmissionOnce                    sync.Once
	hubDeliveryAdmission                        *semaphore.Weighted
	hubDeliveryAdmissionWeight                  int64
)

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

func acquireHubDelivery(ctx context.Context, quantity int) (func(), error) {
	hubDeliveryAdmissionOnce.Do(func() {
		hubDeliveryAdmissionWeight = int64(clampInt(
			supplyEnvIntDefault("CODEXFLOW_HUB_ACTIVE_WEIGHT", 20),
			1,
			512,
		))
		hubDeliveryAdmission = semaphore.NewWeighted(hubDeliveryAdmissionWeight)
	})
	weight := int64(quantity)
	if weight < 1 {
		weight = 1
	}
	if weight > hubDeliveryAdmissionWeight {
		weight = hubDeliveryAdmissionWeight
	}
	timeout := supplyEnvDurationDefault(
		"CODEXFLOW_HUB_ADMISSION_TIMEOUT",
		defaultCustomerParallelDeliveryAcquireTimeout,
	)
	admitCtx, cancel := context.WithTimeout(ctx, clampDuration(timeout, 10*time.Millisecond, 30*time.Second))
	defer cancel()
	if err := hubDeliveryAdmission.Acquire(admitCtx, weight); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errCustomerParallelDeliveryAdmissionTimeout
		}
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			hubDeliveryAdmission.Release(weight)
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
