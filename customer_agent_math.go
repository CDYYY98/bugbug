package main

import (
	"math"
	"math/big"
	"os"
	"strings"
)

const (
	agentMinimumRateMicros = int64(1_000_000)
	agentMaximumRateMicros = int64(3_000_000)
	agentRateStepMicros    = int64(200_000)
)

// agentMaxCreditFen caps topup/open initial credit to avoid int64 wrap and abuse.
// Aligns with platform/agent CDK face value ceiling.
func agentMaxCreditFen() int64 {
	return maximumRedeemAmountFen
}

func agentSystemEnabled() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_AGENT_V1"))
	if value == "0" || strings.EqualFold(value, "false") {
		return false
	}
	return true
}

// agentInviteRequired enforces closed registration (decision 2A) unless explicitly opened.
func agentInviteRequired() bool {
	value := strings.TrimSpace(os.Getenv("CODEXFLOW_AGENT_OPEN_REGISTER"))
	if value == "1" || strings.EqualFold(value, "true") {
		return false
	}
	return true
}

func agentMinRateFloor() float64 {
	return 1.0
}

func assertRateMeetsFloor(rate float64) error {
	if !isLegalAgentRate(rate) {
		return ErrAgentRateInvalid
	}
	return nil
}

func isLegalAgentRate(rate float64) bool {
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		return false
	}
	micros := rateToMicros(rate)
	if math.Abs(rate-float64(micros)/1_000_000) > 1e-9 {
		return false
	}
	return micros >= agentMinimumRateMicros &&
		micros <= agentMaximumRateMicros &&
		(micros-agentMinimumRateMicros)%agentRateStepMicros == 0
}

func agentRateLadder() []float64 {
	rates := make([]float64, 0, 11)
	for micros := agentMinimumRateMicros; micros <= agentMaximumRateMicros; micros += agentRateStepMicros {
		rates = append(rates, float64(micros)/1_000_000)
	}
	return rates
}

// agentRevaluedAvailableFen destroys the purchasing-power increase caused by a
// numerically lower rate. Numerically higher rates leave the balance unchanged.
func agentRevaluedAvailableFen(availableFen int64, oldRate, newRate float64) int64 {
	if availableFen < 0 || !isLegalAgentRate(oldRate) || !isLegalAgentRate(newRate) {
		return 0
	}
	if rateToMicros(newRate) >= rateToMicros(oldRate) {
		return availableFen
	}
	return floorMulDiv(availableFen, rateToMicros(newRate), rateToMicros(oldRate))
}

// agentDealUnitPriceFen = half-up(catalogFen * rate).
func agentDealUnitPriceFen(catalogFen int64, rate float64) int64 {
	if catalogFen <= 0 || rate <= 0 {
		return 0
	}
	micros := rateToMicros(rate)
	return halfUpMulDiv(catalogFen, micros, 1_000_000)
}

// agentDeductRefundFen: child loses D; parent receives halfUp(D * parentRate / childRate).
// Same purchasing-power map as a topup of D, inverted.
func agentDeductRefundFen(deductFen int64, parentRate, childRate float64) int64 {
	return agentTopupDebitFen(deductFen, parentRate, childRate)
}

// agentTopupDebitFen: child credits M; parent pays halfUp(M * parentRate / childRate).
func agentTopupDebitFen(creditFen int64, parentRate, childRate float64) int64 {
	if creditFen <= 0 || parentRate <= 0 || childRate <= 0 {
		return 0
	}
	pm := rateToMicros(parentRate)
	cm := rateToMicros(childRate)
	return halfUpMulDiv(creditFen, pm, cm)
}

// agentCDKRedeemCreditFen converts an agent-minted CDK face value into the
// recipient wallet credit so purchasing power stays aligned:
// credit = halfUp(face * recipientRate / issuerRateSnapshot).
// Same-rate micros return face with no rounding. Invalid inputs return 0.
func agentCDKRedeemCreditFen(face int64, issuerRate, recipientRate float64) int64 {
	if face <= 0 || issuerRate <= 0 || recipientRate <= 0 {
		return 0
	}
	issuerMicros := rateToMicros(issuerRate)
	recipientMicros := rateToMicros(recipientRate)
	if issuerMicros <= 0 || recipientMicros <= 0 {
		return 0
	}
	if issuerMicros == recipientMicros {
		return face
	}
	return halfUpMulDiv(face, recipientMicros, issuerMicros)
}

func rateToMicros(rate float64) int64 {
	return int64(math.Round(rate * 1_000_000))
}

// halfUpMulDiv returns round_half_up(numer * mul / div) for positive operands.
// Overflow-safe via big.Int; returns 0 if the result does not fit in int64.
func halfUpMulDiv(numer, mul, div int64) int64 {
	if numer <= 0 || mul <= 0 || div <= 0 {
		return 0
	}
	n := big.NewInt(numer)
	m := big.NewInt(mul)
	d := big.NewInt(div)
	prod := new(big.Int).Mul(n, m)
	// (2*prod + div) / (2*div)
	numer2 := new(big.Int).Lsh(prod, 1)
	numer2.Add(numer2, d)
	denom := new(big.Int).Lsh(d, 1)
	quot := new(big.Int).Quo(numer2, denom)
	if !quot.IsInt64() {
		return 0
	}
	out := quot.Int64()
	if out < 0 {
		return 0
	}
	return out
}

func floorMulDiv(numer, mul, div int64) int64 {
	if numer < 0 || mul <= 0 || div <= 0 {
		return 0
	}
	product := new(big.Int).Mul(big.NewInt(numer), big.NewInt(mul))
	quotient := new(big.Int).Quo(product, big.NewInt(div))
	if !quotient.IsInt64() {
		return 0
	}
	return quotient.Int64()
}

func assertAgentCreditFen(creditFen int64) error {
	if creditFen < 1 || creditFen > agentMaxCreditFen() {
		return ErrAgentRateInvalid
	}
	return nil
}

func purchasingPowerDeltaMicros(debitFen int64, parentRate float64, creditFen int64, childRate float64) int64 {
	if parentRate <= 0 || childRate <= 0 {
		return 0
	}
	pm := rateToMicros(parentRate)
	cm := rateToMicros(childRate)
	left := halfUpMulDiv(debitFen, 1_000_000, pm)
	right := halfUpMulDiv(creditFen, 1_000_000, cm)
	delta := left - right
	if delta < 0 {
		return -delta
	}
	return delta
}
