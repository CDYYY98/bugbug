package main

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultSupplyParseWorkers       = 8
	defaultSupplyRedisWorkers       = 4
	defaultSupplyCopyWriters        = 2
	defaultSupplyFinaliserWorkers   = 4
	defaultSupplyShardCount         = 8
	defaultSupplyCopyChunkRows      = 1000
	defaultSupplyRedisPipelineItems = 250
	defaultSupplyRedisPipelineBytes = 8 << 20
	defaultSupplyAdmissionMaxWeight = 4
	defaultSupplyRedisMemoryLimit   = 3 << 30
	defaultSupplyRedisMemoryAdmit   = int64(float64(defaultSupplyRedisMemoryLimit) * 0.75)
	defaultSupplyShardLease         = 30 * time.Second
	defaultSupplyShardRenew         = 10 * time.Second
	defaultSupplyStagingSecretTTL   = 2 * time.Hour
)

type ParallelSupplyConfig struct {
	Enabled            bool
	ParseWorkers       int
	RedisWorkers       int
	CopyWriters        int
	FinaliserWorkers   int
	ShardCount         int
	CopyChunkRows      int
	RedisPipelineItems int
	RedisPipelineBytes int
	AdmissionMaxWeight int
	RedisMemoryAdmit   int64
	ShardLease         time.Duration
	ShardRenew         time.Duration
	StagingSecretTTL   time.Duration
}

func loadParallelSupplyConfig() ParallelSupplyConfig {
	cfg := ParallelSupplyConfig{
		Enabled:            supplyEnvBoolDefault("CODEXFLOW_SUPPLY_PARALLEL_INGEST", true),
		ParseWorkers:       supplyEnvIntDefault("CODEXFLOW_SUPPLY_PARSE_WORKERS", defaultSupplyParseWorkers),
		RedisWorkers:       supplyEnvIntDefault("CODEXFLOW_SUPPLY_REDIS_WORKERS", defaultSupplyRedisWorkers),
		CopyWriters:        supplyEnvIntDefault("CODEXFLOW_SUPPLY_COPY_WRITERS", defaultSupplyCopyWriters),
		FinaliserWorkers:   supplyEnvIntDefault("CODEXFLOW_SUPPLY_FINALISER_WORKERS", defaultSupplyFinaliserWorkers),
		ShardCount:         supplyEnvIntDefault("CODEXFLOW_SUPPLY_SHARD_COUNT", defaultSupplyShardCount),
		CopyChunkRows:      supplyEnvIntDefault("CODEXFLOW_SUPPLY_COPY_CHUNK_ROWS", defaultSupplyCopyChunkRows),
		RedisPipelineItems: supplyEnvIntDefault("CODEXFLOW_SUPPLY_REDIS_PIPELINE_ITEMS", defaultSupplyRedisPipelineItems),
		RedisPipelineBytes: supplyEnvIntDefault("CODEXFLOW_SUPPLY_REDIS_PIPELINE_BYTES", defaultSupplyRedisPipelineBytes),
		AdmissionMaxWeight: supplyEnvIntDefault("CODEXFLOW_SUPPLY_ADMISSION_MAX_WEIGHT", defaultSupplyAdmissionMaxWeight),
		RedisMemoryAdmit:   supplyEnvInt64Default("CODEXFLOW_SUPPLY_REDIS_MEMORY_ADMIT", defaultSupplyRedisMemoryAdmit),
		ShardLease:         supplyEnvDurationDefault("CODEXFLOW_SUPPLY_SHARD_LEASE", defaultSupplyShardLease),
		ShardRenew:         supplyEnvDurationDefault("CODEXFLOW_SUPPLY_SHARD_RENEW", defaultSupplyShardRenew),
		StagingSecretTTL:   supplyEnvDurationDefault("CODEXFLOW_SUPPLY_STAGING_SECRET_TTL", defaultSupplyStagingSecretTTL),
	}
	if cfg.ParseWorkers < 1 {
		cfg.ParseWorkers = 1
	}
	if cfg.RedisWorkers < 1 {
		cfg.RedisWorkers = 1
	}
	if cfg.CopyWriters < 1 {
		cfg.CopyWriters = 1
	}
	if cfg.FinaliserWorkers < 1 {
		cfg.FinaliserWorkers = 1
	}
	if cfg.ShardCount < 1 {
		cfg.ShardCount = 1
	}
	if cfg.CopyChunkRows < 100 {
		cfg.CopyChunkRows = 100
	}
	if cfg.RedisPipelineItems < 1 {
		cfg.RedisPipelineItems = 1
	}
	if cfg.RedisPipelineBytes < 1<<20 {
		cfg.RedisPipelineBytes = 1 << 20
	}
	if cfg.AdmissionMaxWeight < 1 {
		cfg.AdmissionMaxWeight = 1
	}
	return cfg
}

func supplyEnvBoolDefault(name string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	switch strings.ToLower(value) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func supplyEnvIntDefault(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func supplyEnvInt64Default(name string, fallback int64) int64 {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func supplyEnvDurationDefault(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func supplyAdmissionWeight(bytes int64, accounts int) int {
	byteWeight := int((bytes + (64 << 20) - 1) / (64 << 20))
	accountWeight := (accounts + 2499) / 2500
	if byteWeight < 1 {
		byteWeight = 1
	}
	if accountWeight < 1 {
		accountWeight = 1
	}
	if byteWeight > accountWeight {
		return byteWeight
	}
	return accountWeight
}

type supplyAdmissionGate struct {
	mu      sync.Mutex
	max     int
	active  int
	waiters int
}

func newSupplyAdmissionGate(maxWeight int) *supplyAdmissionGate {
	if maxWeight < 1 {
		maxWeight = 1
	}
	return &supplyAdmissionGate{max: maxWeight}
}

func (gate *supplyAdmissionGate) TryAcquire(weight int) bool {
	if gate == nil {
		return true
	}
	if weight < 1 {
		weight = 1
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.active+weight > gate.max {
		return false
	}
	gate.active += weight
	return true
}

func (gate *supplyAdmissionGate) Release(weight int) {
	if gate == nil {
		return
	}
	if weight < 1 {
		weight = 1
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.active -= weight
	if gate.active < 0 {
		gate.active = 0
	}
}

func (gate *supplyAdmissionGate) Active() int {
	if gate == nil {
		return 0
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return gate.active
}

type supplyIngestRuntime struct {
	cfg              ParallelSupplyConfig
	admission        *supplyAdmissionGate
	admissionHoldsMu sync.Mutex
	admissionHolds   map[string]int
	wake             chan struct{}
	started          atomic.Bool
}

func newSupplyIngestRuntime(cfg ParallelSupplyConfig) *supplyIngestRuntime {
	return &supplyIngestRuntime{
		cfg:            cfg,
		admission:      newSupplyAdmissionGate(cfg.AdmissionMaxWeight),
		admissionHolds: make(map[string]int),
		wake:           make(chan struct{}, 1),
	}
}

func (runtime *supplyIngestRuntime) admissionHold(batchID string, weight int) {
	if runtime == nil || strings.TrimSpace(batchID) == "" {
		return
	}
	runtime.admissionHoldsMu.Lock()
	if previous := runtime.admissionHolds[batchID]; previous > 0 {
		runtime.admissionHoldsMu.Unlock()
		runtime.admission.Release(weight)
		return
	}
	runtime.admissionHolds[batchID] = weight
	runtime.admissionHoldsMu.Unlock()
}

func (runtime *supplyIngestRuntime) admissionReleaseBatch(batchID string) {
	if runtime == nil || strings.TrimSpace(batchID) == "" {
		return
	}
	runtime.admissionHoldsMu.Lock()
	weight := runtime.admissionHolds[batchID]
	delete(runtime.admissionHolds, batchID)
	runtime.admissionHoldsMu.Unlock()
	if weight > 0 {
		runtime.admission.Release(weight)
	}
}

func (runtime *supplyIngestRuntime) signal() {
	if runtime == nil {
		return
	}
	select {
	case runtime.wake <- struct{}{}:
	default:
	}
}
