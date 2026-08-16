package main

import "time"

const (
	defaultBillingBaseSeconds = 3600
	minimumBillingBaseSeconds = 60
	maximumBillingBaseSeconds = 86400
	// remainingHighTierSeconds is the 3r cutoff: remaining >= 30 minutes
	// charges the full unit price. Below that (and still sellable) is 2r.
	remainingHighTierSeconds = 30 * 60
)

func normalizeBillingBaseSeconds(value int) int {
	if value == 0 {
		return defaultBillingBaseSeconds
	}
	return value
}

func remainingBillableSeconds(expiresAt, now time.Time, billingBaseSeconds int) int {
	billingBaseSeconds = normalizeBillingBaseSeconds(billingBaseSeconds)
	if billingBaseSeconds <= 0 {
		return 0
	}
	remaining := int(expiresAt.UTC().Sub(now.UTC()) / time.Second)
	if remaining <= 0 {
		return 0
	}
	if remaining > billingBaseSeconds {
		return billingBaseSeconds
	}
	return remaining
}

// proratedChargeFen is the customer settlement price for one delivered account.
// It is no longer a continuous remaining-time ratio. 3r is remaining >= 30
// minutes (full unit price). 2r is remaining below 30 minutes (two-thirds of
// that price, commercial half-up). billingBaseSeconds is kept so callers and
// the portal helper stay aligned; remaining time is already capped upstream.
func proratedChargeFen(basePriceFen int64, remainingSeconds, billingBaseSeconds int) int64 {
	_ = billingBaseSeconds
	if basePriceFen <= 0 || remainingSeconds <= 0 {
		return 0
	}
	if remainingSeconds >= remainingHighTierSeconds {
		return basePriceFen
	}
	return remainingLowTierChargeFen(basePriceFen)
}

func remainingLowTierChargeFen(highFen int64) int64 {
	if highFen <= 0 {
		return 0
	}
	numerator := highFen * 2
	whole := numerator / 3
	remainder := numerator % 3
	if remainder*2 >= 3 {
		whole++
	}
	return whole
}

func roundedAverageFen(totalFen int64, quantity int) int64 {
	if totalFen <= 0 || quantity <= 0 {
		return 0
	}
	divisor := int64(quantity)
	whole := totalFen / divisor
	remainder := totalFen % divisor
	return whole + (2*remainder+divisor)/(2*divisor)
}
