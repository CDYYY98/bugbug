package main

import "time"

const (
	defaultBillingBaseSeconds = 3600
	minimumBillingBaseSeconds = 60
	maximumBillingBaseSeconds = 86400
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

// proratedChargeFen prices the remaining lifetime against the product's full-price
// lifetime. The result uses commercial half-up rounding to the nearest fen.
func proratedChargeFen(basePriceFen int64, remainingSeconds, billingBaseSeconds int) int64 {
	billingBaseSeconds = normalizeBillingBaseSeconds(billingBaseSeconds)
	if basePriceFen <= 0 || remainingSeconds <= 0 || billingBaseSeconds <= 0 {
		return 0
	}
	if remainingSeconds >= billingBaseSeconds {
		return basePriceFen
	}

	denominator := int64(billingBaseSeconds)
	numeratorFactor := int64(remainingSeconds)
	whole := (basePriceFen / denominator) * numeratorFactor
	remainderNumerator := (basePriceFen % denominator) * numeratorFactor
	roundedRemainder := (2*remainderNumerator + denominator) / (2 * denominator)
	return whole + roundedRemainder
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
