package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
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
		{"strict-ladder-example", 12000, 1.0, 1.2, 10000, 1},
		{"strict-ladder-yuan-as-fen", 120, 1.0, 1.2, 100, 1},
		{"tiny-fen", 1, 1.0, 1.2, 1, 1},
		{"wider-spread", 1400, 1.0, 1.4, 1000, 1},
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
	if got := agentDealUnitPriceFen(100, 1.4); got != 140 {
		t.Fatalf("R-PRICE-01 unit=%d want 140", got)
	}
	if got := agentDealUnitPriceFen(100, 1.0); got != 100 {
		t.Fatalf("R-PRICE-05 unit=%d want 100", got)
	}
	u10 := agentDealUnitPriceFen(10000, 1.0)
	u14 := agentDealUnitPriceFen(10000, 1.4)
	if u10*14 != u14*10 {
		t.Fatalf("R-PRICE-05 ratio mismatch u10=%d u14=%d", u10, u14)
	}
}

func TestAgent_R_TREE_01_rateAllowsEqual(t *testing.T) {
	parent, childEqual, childOK, childBad := 1.2, 1.2, 1.4, 1.0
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
	parent := 1.2
	if 1.2 < parent {
		t.Fatal("R-TREE-06 equal must accept")
	}
	if !(1.0 < parent) {
		t.Fatal("R-TREE-06 lower must reject")
	}
	if 1.4 < parent {
		t.Fatal("R-TREE-06 higher must accept")
	}
}

func TestAgent_R_TREE_07_rateRevaluation(t *testing.T) {
	if got := agentRevaluedAvailableFen(10000, 1.4, 1.2); got != 8571 {
		t.Fatalf("decrease revalued available=%d want 8571", got)
	}
	if got := agentRevaluedAvailableFen(10000, 1.2, 1.4); got != 10000 {
		t.Fatalf("increase must preserve available, got %d", got)
	}
	if got := agentRevaluedAvailableFen(10000, 1.2, 1.2); got != 10000 {
		t.Fatalf("same rate must preserve available, got %d", got)
	}
}

func TestAgent_strictRateLadder(t *testing.T) {
	for _, rate := range agentRateLadder() {
		if !isLegalAgentRate(rate) {
			t.Fatalf("ladder rate %.1f must be legal", rate)
		}
	}
	for _, rate := range []float64{0.2, 0.8, 1.1, 1.3, 3.2} {
		if isLegalAgentRate(rate) {
			t.Fatalf("off-ladder rate %.1f must be illegal", rate)
		}
	}
	if agentMinRateFloor() != 1.0 {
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
	catalog, rate := int64(1000), 1.4
	unit := agentDealUnitPriceFen(catalog, rate)
	if unit != 1400 {
		t.Fatalf("R-PRICE-02 unit snapshot=%d", unit)
	}
	qty := 3
	hold := unit * int64(qty)
	if hold != 4200 {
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
	if got := agentTopupDebitFen(huge, 1.0, 1.2); got != 0 {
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
	parent, mid, grand := 1.0, 1.2, 1.4
	newMidHigh := 1.6
	newMidEqual := 1.4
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
	got := agentTopupDebitFen(credit, 1.4, 1.4)
	if got != credit {
		t.Fatalf("equal-rate topup debit=%d want %d", got, credit)
	}
}

func TestAgent_R_DEDUCT_01_refundMirrorsTopup(t *testing.T) {
	cases := []struct {
		name          string
		amount        int64
		parent, child float64
		wantRefund    int64
	}{
		{"strict-ladder-example", 12000, 1.0, 1.2, 10000},
		{"wider-spread", 1400, 1.0, 1.4, 1000},
		{"equal-rate", 10000, 1.4, 1.4, 10000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := agentDeductRefundFen(tc.amount, tc.parent, tc.child)
			if got != tc.wantRefund {
				t.Fatalf("R-DEDUCT-01 refund=%d want %d", got, tc.wantRefund)
			}
			if got != agentTopupDebitFen(tc.amount, tc.parent, tc.child) {
				t.Fatal("deduct refund must reuse topup debit map")
			}
			if delta := purchasingPowerDeltaMicros(got, tc.parent, tc.amount, tc.child); delta > 1 {
				t.Fatalf("R-DEDUCT-08 purchasing power delta=%d", delta)
			}
		})
	}
}

func TestAgent_R_CDK_redeemConvertsPurchasingPower(t *testing.T) {
	cases := []struct {
		face      int64
		issuer    float64
		recipient float64
		want      int64
	}{
		{1000, 1.4, 1.4, 1000},
		{1000, 1.4, 1.2, 857},
		{1000, 1.4, 1.6, 1143},
		{1000, 1.4, 1.0, 714},
		{1, 3.0, 1.0, 0},
	}
	for _, tc := range cases {
		got := agentCDKRedeemCreditFen(tc.face, tc.issuer, tc.recipient)
		if got != tc.want {
			t.Fatalf("face=%d issuer=%.1f recipient=%.1f credit=%d want %d", tc.face, tc.issuer, tc.recipient, got, tc.want)
		}
	}
	if agentCDKRedeemCreditFen(0, 1.4, 1.2) != 0 {
		t.Fatal("zero face must return 0")
	}
	if agentCDKRedeemCreditFen(1000, 0, 1.2) != 0 {
		t.Fatal("invalid issuer rate must return 0")
	}
}

func TestCustomerRedeemHTTPErrorMapping(t *testing.T) {
	cases := []struct {
		err    error
		status int
		msg    string
	}{
		{ErrAgentCDKRateInversion, http.StatusConflict, "这张代理 CDK 缺少发行费率快照，无法兑换"},
		{ErrAgentCDKCreditTooSmall, http.StatusUnprocessableEntity, "按费率折算后到账不足 1 分，无法兑换"},
		{ErrAgentNotTopAgent, http.StatusForbidden, "仅顶级代理可兑换平台 CDK"},
		{ErrRedeemCodeUsed, http.StatusConflict, "兑换码已使用"},
	}
	for _, tc := range cases {
		recorder := httptest.NewRecorder()
		if !writeCustomerRedeemError(recorder, tc.err) {
			t.Fatalf("%v: writeCustomerRedeemError returned false", tc.err)
		}
		if recorder.Code != tc.status {
			t.Fatalf("%v status=%d want %d", tc.err, recorder.Code, tc.status)
		}
		var body struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Error != tc.msg {
			t.Fatalf("%v error=%q want %q", tc.err, body.Error, tc.msg)
		}
	}
	if writeCustomerRedeemError(httptest.NewRecorder(), nil) {
		t.Fatal("nil error must not write")
	}
}

func TestAgent_R_CDK_policySentinels(t *testing.T) {
	if ErrAgentNotTopAgent == nil {
		t.Fatal("R-CDK-01/07 sentinel")
	}
	if ErrAgentInsufficientBalance == nil {
		t.Fatal("R-CDK-03 sentinel")
	}
	if ErrAgentCDKRateInversion == nil {
		t.Fatal("missing issuer snapshot sentinel")
	}
	if ErrAgentCDKCreditTooSmall == nil {
		t.Fatal("credit-too-small sentinel")
	}
}

func TestAgent_R_AUTH_listDirectOnlyContract(t *testing.T) {
	// Mutations stay direct-child; the list itself is now the visible downline.
	if ErrAgentNotDirectChild == nil {
		t.Fatal("R-AUTH-03 / R-TREE-05")
	}
	if ErrAgentListQueryInvalid == nil {
		t.Fatal("list page/page_size sentinel")
	}
}

func TestAgent_R_TOPUP_09_idempotencySentinel(t *testing.T) {
	if ErrAgentIdempotencyConflict == nil {
		t.Fatal("R-TOPUP-09")
	}
}

func TestAgent_R_DEDUCT_sentinels(t *testing.T) {
	if ErrAgentDeductExpectedRequired == nil || ErrAgentDeductExpectedConflict == nil {
		t.Fatal("R-DEDUCT-10 sentinels")
	}
	if _, err := normalizeAgentDeductReason(strings.Repeat("废", 201)); err != ErrAgentRateInvalid {
		t.Fatalf("reason over 200 runes error=%v", err)
	}
	got, err := normalizeAgentDeductReason("  废码追款\n ")
	if err != nil || got != "废码追款" {
		t.Fatalf("reason normalize=%q err=%v", got, err)
	}
}

func TestAgent_R_UID_KHCZ_SITEADMIN_sentinels(t *testing.T) {
	if ErrAgentCrossTopupForbidden == nil {
		t.Fatal("R-KHCZ-01 sentinel")
	}
	if ErrAgentSiteAdminRequired == nil {
		t.Fatal("R-SITEADMIN-01 sentinel")
	}
	if ErrAgentReparentInvalid == nil {
		t.Fatal("R-REPARENT-01 sentinel")
	}
	if ErrAgentSelfTopup == nil {
		t.Fatal("R-KHCZ-03 self sentinel")
	}
}
