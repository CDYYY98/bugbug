package main

import "time"

const (
	defaultAllocationPoolDwell              = 5 * time.Second
	defaultAllocationAssignTimeout          = 250 * time.Millisecond
	defaultAllocationLease                  = 5 * time.Second
	defaultAllocationMaxUnitsPerWave        = 100
	defaultAllocationMaxShareOrgsPerWave    = 64
)

func allocationPoolEnabled() bool {
	// Fail closed. Enabling this flag on one instance while another still
	// runs the old FIFO worker is a mixed-binary defect (R-ALLOC-13).
	return supplyEnvBoolDefault("CODEXFLOW_ALLOCATION_POOL", false)
}

func allocationPoolDwell() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_ALLOCATION_POOL_DWELL", defaultAllocationPoolDwell),
		time.Second,
		30*time.Second,
	)
}

func allocationAssignTimeout() time.Duration {
	return clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_ALLOCATION_ASSIGN_TIMEOUT", defaultAllocationAssignTimeout),
		50*time.Millisecond,
		defaultAllocationAssignTimeout,
	)
}

func allocationLeaseTTL() time.Duration {
	timeout := allocationAssignTimeout()
	lease := clampDuration(
		supplyEnvDurationDefault("CODEXFLOW_ALLOCATION_LEASE", defaultAllocationLease),
		timeout+50*time.Millisecond,
		30*time.Second,
	)
	return lease
}

func allocationMaxUnitsPerWave() int {
	return clampInt(supplyEnvIntDefault("CODEXFLOW_ALLOCATION_MAX_UNITS", defaultAllocationMaxUnitsPerWave), 1, 100)
}

func allocationMaxShareOrgsPerWave() int {
	return clampInt(supplyEnvIntDefault("CODEXFLOW_ALLOCATION_MAX_ORGS", defaultAllocationMaxShareOrgsPerWave), 1, 64)
}
