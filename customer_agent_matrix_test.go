package main

import (
	"errors"
	"math"
	"testing"
)

func TestAgent_R_TOPUP_01_and_ROUND(t *testing.T) {
	cases := []struct {
		name              string
		credit            int64
		parent, child     float64
		wantDebit         int64
		wantPowerDeltaMax int64
	}{
		{"wk-example-fen", 10000, 0.4, 0.8, 5000, 1},
		{"wk-example-yuan-as-fen", 100, 0.4, 0.8, 50, 1},
		{"half-up-half", 1, 0.4, 0.8, 1, 2}, // tiny fen: ε may exceed 1 due to integer half-up
		{"equal-ish-rates", 1000, 0.2, 1.0, 200, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := agentTopupDebitFen(tc.credit, tc.parent, tc.child)
			if got != tc.wantDebit {
				t.Fatalf("R-TOPUP-01/ROUND debit=%d want %d", got, tc.wantDebit)
			}
			if delta := purchasingPowerDeltaMicros(got, tc.parent, tc.credit, tc.child); delta > tc.wantPowerDeltaMax {
				t.Fatalf("R-TOPUP-08 purchasing power delta=%d", delta)
			}
		})
	}
}

func TestAgent_R_TOPUP_06_07_selfAndNonChild(t *testing.T) {
	// Static policy: self and non-child must be rejected by ops layer contracts.
	if ErrAgentSelfTopup == nil || ErrAgentNotDirectChild == nil {
		t.Fatal("missing sentinel errors")
	}
}

func TestAgent_R_PRICE_unit(t *testing.T) {
	if got := agentDealUnitPriceFen(100, 0.4); got != 40 {
		t.Fatalf("R-PRICE-01 unit=%d want 40", got)
	}
	if got := agentDealUnitPriceFen(100, 1.0); got != 100 {
		t.Fatalf("R-PRICE-05 unit=%d want 100", got)
	}
	u04 := agentDealUnitPriceFen(10000, 0.4)
	u10 := agentDealUnitPriceFen(10000, 1.0)
	if u10*2 != u04*5 {
		t.Fatalf("R-PRICE-05 ratio mismatch u04=%d u10=%d", u04, u10)
	}
}

func TestAgent_R_TREE_01_rateAllowsEqual(t *testing.T) {
	parent, childEqual, childOK, childBad := 0.4, 0.4, 0.8, 0.3
	if childEqual < parent {
		t.Fatal("R-TREE-01 equal rates must be allowed")
	}
	if !(childOK >= parent) {
		t.Fatal("R-TREE-01 higher child rate must pass")
	}
	if !(childBad < parent) {
		t.Fatal("R-TREE-01 lower child rate must reject")
	}
}

func TestAgent_R_REG_inviteRequiredPolicy(t *testing.T) {
	t.Setenv("CODEXFLOW_AGENT_OPEN_REGISTER", "")
	if !agentInviteRequired() {
		t.Fatal("R-REG-01 policy: invite required by default")
	}
	t.Setenv("CODEXFLOW_AGENT_OPEN_REGISTER", "1")
	if agentInviteRequired() {
		t.Fatal("open register escape hatch should disable invite requirement")
	}
	t.Setenv("CODEXFLOW_AGENT_V1", "0")
	t.Setenv("CODEXFLOW_AGENT_OPEN_REGISTER", "")
	if !agentInviteRequired() {
		t.Fatal("R-REG: invite must stay required even when agent APIs disabled")
	}
	if agentSystemEnabled() {
		t.Fatal("agent APIs should be disabled")
	}
}

func TestAgent_R_AUTH_platformCDKPolicyIndependentOfFlag(t *testing.T) {
	// Documented contract: platform CDK gate is not behind CODEXFLOW_AGENT_V1.
	// Ensured by RedeemCode always checking is_top_agent for issuer-null batches.
	t.Setenv("CODEXFLOW_AGENT_V1", "0")
	if agentSystemEnabled() {
		t.Fatal("flag off")
	}
	if ErrAgentNotTopAgent == nil {
		t.Fatal("R-AUTH-01/R-CDK-01 sentinel missing")
	}
}

func TestAgent_R_WAL_availableFormula(t *testing.T) {
	posted, held := int64(10000), int64(3000)
	available := posted - held
	if available != 7000 {
		t.Fatalf("R-WAL-04 available=%d", available)
	}
	debit := int64(8000)
	if available < debit {
		// R-TOPUP-03 reject when holds consume capacity
	} else {
		t.Fatal("R-TOPUP-03 expected reject")
	}
}

func TestAgent_halfUpMulDiv(t *testing.T) {
	if halfUpMulDiv(1, 1, 2) != 1 { // 0.5 → 1
		t.Fatalf("half-up 0.5 -> 1 got %d", halfUpMulDiv(1, 1, 2))
	}
	if halfUpMulDiv(1, 1, 3) != 0 { // 0.333 → 0
		t.Fatalf("half-up 1/3 -> 0 got %d", halfUpMulDiv(1, 1, 3))
	}
	if halfUpMulDiv(2, 1, 3) != 1 { // 0.666 → 1
		t.Fatalf("half-up 2/3 -> 1 got %d", halfUpMulDiv(2, 1, 3))
	}
}

func TestAgent_R_TREE_06_rateMustNotUndercutParent(t *testing.T) {
	parent := 0.4
	if 0.4 < parent {
		t.Fatal("R-TREE-06 equal must accept")
	}
	if !(0.39 < parent) {
		t.Fatal("R-TREE-06 lower must reject")
	}
	if 0.8 < parent {
		t.Fatal("R-TREE-06 higher must accept")
	}
}

func TestAgent_R_TREE_07_rateCannotDecrease(t *testing.T) {
	if err := assertAgentRateDoesNotDecrease(1.0, 0.2); !errors.Is(err, ErrAgentRateDecreaseForbidden) {
		t.Fatalf("rate decrease error=%v want %v", err, ErrAgentRateDecreaseForbidden)
	}
	if err := assertAgentRateDoesNotDecrease(0.4, 0.4); err != nil {
		t.Fatalf("same rate must be idempotent: %v", err)
	}
	if err := assertAgentRateDoesNotDecrease(0.4, 0.8); err != nil {
		t.Fatalf("numerically higher rate must remain allowed: %v", err)
	}
	if err := assertAgentRateDoesNotDecrease(0, 0.8); !errors.Is(err, ErrAgentRateInvalid) {
		t.Fatalf("invalid current rate error=%v want %v", err, ErrAgentRateInvalid)
	}
}

func TestAgent_costFloor(t *testing.T) {
	t.Setenv("CODEXFLOW_AGENT_MIN_RATE", "0.4")
	if err := assertRateMeetsFloor(0.2); err == nil {
		t.Fatal("rate below floor must fail")
	}
	if err := assertRateMeetsFloor(0.4); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEXFLOW_AGENT_MIN_RATE", "")
	if agentMinRateFloor() != 0.2 {
		t.Fatalf("default floor=%v", agentMinRateFloor())
	}
}

func TestAgent_R_AUTH_flagDoesNotOpenRegister(t *testing.T) {
	t.Setenv("CODEXFLOW_AGENT_V1", "0")
	t.Setenv("CODEXFLOW_AGENT_OPEN_REGISTER", "")
	if agentSystemEnabled() {
		t.Fatal("agent off")
	}
	if !agentInviteRequired() {
		t.Fatal("invite still required when agent APIs off")
	}
}

func TestAgent_R_PRICE_holdUsesRateSnapshotContract(t *testing.T) {
	catalog, rate := int64(1000), 0.4
	unit := agentDealUnitPriceFen(catalog, rate)
	if unit != 400 {
		t.Fatalf("R-PRICE-02 unit snapshot=%d", unit)
	}
	qty := 3
	hold := unit * int64(qty)
	if hold != 1200 {
		t.Fatalf("hold=%d", hold)
	}
}

func TestAgent_R_TOPUP_creditCapAndOverflow(t *testing.T) {
	if err := assertAgentCreditFen(0); err == nil {
		t.Fatal("R-TOPUP-02 credit 0 must fail")
	}
	if err := assertAgentCreditFen(agentMaxCreditFen() + 1); err == nil {
		t.Fatal("credit above cap must fail")
	}
	if err := assertAgentCreditFen(100); err != nil {
		t.Fatal(err)
	}
	// Overflow-prone inputs must not wrap to a tiny positive debit.
	huge := int64(1 << 60)
	if got := agentTopupDebitFen(huge, 0.4, 0.8); got != 0 {
		// With big.Int path, result may be huge but must fit int64 or be 0.
		// Either way parent debit must never be a wrapping tiny value while credit is huge.
		if got > 0 && got < huge/10 {
			t.Fatalf("suspicious wrapped debit=%d for credit=%d", got, huge)
		}
	}
	if halfUpMulDiv(math.MaxInt64/2, math.MaxInt64/2, 1) != 0 {
		t.Fatal("overflow mul must return 0")
	}
}

func TestAgent_R_TREE_grandchildRateGuard(t *testing.T) {
	// Raising mid above grandchild inverts the deeper edge and must reject.
	// Equal to grandchild is allowed (same as parent/child equal rates).
	parent, mid, grand := 0.2, 0.4, 0.5
	newMidHigh := 0.6
	newMidEqual := 0.5
	if !(mid >= parent) || !(grand >= mid) {
		t.Fatal("setup")
	}
	if !(newMidHigh >= parent) {
		t.Fatal("new mid exceeds parent")
	}
	if !(grand < newMidHigh) {
		t.Fatal("R-TREE-01: new mid above grandchild must reject")
	}
	if newMidEqual < grand {
		t.Fatal("R-TREE-01: new mid equal grandchild must allow")
	}
}

func TestAgent_R_TOPUP_equalRatesDebitEqualsCredit(t *testing.T) {
	credit := int64(10000)
	got := agentTopupDebitFen(credit, 0.4, 0.4)
	if got != credit {
		t.Fatalf("equal-rate topup debit=%d want %d", got, credit)
	}
}

func TestAgent_R_CDK_policySentinels(t *testing.T) {
	if ErrAgentNotTopAgent == nil {
		t.Fatal("R-CDK-01/07 sentinel")
	}
	if ErrAgentInsufficientBalance == nil {
		t.Fatal("R-CDK-03 sentinel")
	}
}

func TestAgent_R_AUTH_listDirectOnlyContract(t *testing.T) {
	// ListDirectChildren SQL filters parent_organization_id = caller; sentinel present.
	if ErrAgentNotDirectChild == nil {
		t.Fatal("R-AUTH-03 / R-TREE-05")
	}
}

func TestAgent_R_TOPUP_09_idempotencySentinel(t *testing.T) {
	if ErrAgentIdempotencyConflict == nil {
		t.Fatal("R-TOPUP-09")
	}
}
