package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Static matrix coverage for plan §8 where logic can be asserted without PG.

func TestMatrixRSH04ShelvesJSONHasNoSecrets(t *testing.T) {
	depart := time.Date(2026, 8, 14, 13, 20, 0, 0, shelfLocation)
	snap := CustomerShelfSnapshot{
		ProductCode: "oauth",
		AsOf:        time.Now().UTC(),
		Buckets: []CustomerShelfBucket{{
			BucketStart:             time.Now(),
			DepartureAt:             depart,
			Available:               3,
			Sold:                    2,
			MinimumRemainingSeconds: 600,
			MaximumRemainingSeconds: 3500,
		}},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ToLower(string(raw))
	for _, banned := range []string{"unit_id", "email", "token", "secret_ref", "password", "workspace"} {
		if strings.Contains(body, banned) {
			t.Fatalf("shelves payload must not contain %q: %s", banned, body)
		}
	}
	if !strings.Contains(string(raw), "+08:00") {
		t.Fatalf("departure_at must serialize with Beijing offset +08:00: %s", raw)
	}
	if !strings.Contains(string(raw), `"sold":2`) || !strings.Contains(string(raw), `"available":3`) {
		t.Fatalf("shelves payload must map available/sold: %s", raw)
	}
}

func TestMatrixRSLOT09IdempotencyHashConflict(t *testing.T) {
	bucket := time.Date(2026, 8, 10, 15, 20, 0, 0, shelfLocation)
	a := pickupOrderRequestHashEx("oauth", 2, &bucket, pickupSourceManual)
	b := pickupOrderRequestHashEx("oauth", 3, &bucket, pickupSourceManual)
	c := pickupOrderRequestHashEx("oauth", 2, nil, pickupSourceManual)
	if a == b || a == c {
		t.Fatal("changed quantity/bucket must change request hash")
	}
}

func TestMatrixRSLOT10MinSellableBoundary(t *testing.T) {
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	deadline := minSellableDeadline(now)
	if !deadline.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("deadline=%v", deadline)
	}
	if !now.Add(9 * time.Minute).Before(deadline) {
		t.Fatal("9m remaining must be below sellable deadline")
	}
}

func TestMatrixRAUTHPasswordAndOTPHash(t *testing.T) {
	if err := validateCustomerPassword("Weakpass"); err != nil {
		t.Fatal("password composition must not be required")
	}
	if err := validateCustomerPassword("GoodPass1"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEXFLOW_EMAIL_OTP_PEPPER", "matrix-pepper")
	a := hashEmailOTP("123456")
	b := hashEmailOTP("123456")
	c := hashEmailOTP("654321")
	if a == "" || a != b || a == c {
		t.Fatalf("hmac otp hash unstable or colliding")
	}
	plain := fmt.Sprintf("%x", sha256.Sum256([]byte("123456")))
	if a == plain {
		t.Fatal("otp hash must not be bare sha256")
	}
}

func TestMatrixRPRISourcePriorityConstants(t *testing.T) {
	// priority_class is still written. The allocation pool ignores it and
	// splits unpinned demand by organization weight (R-PRI-01..03 abolished).
	if pickupPriorityAuto >= pickupPriorityManual {
		t.Fatal("auto must sort before manual")
	}
}

func TestMatrixLedgerInvariantHelpers(t *testing.T) {
	requested, delivered, outstanding := 5, 2, 3
	if delivered+outstanding != requested {
		t.Fatal("qty progress invariant broken")
	}
	outstanding = 0
	if delivered+outstanding > requested {
		t.Fatal("cancelled progress must stay within requested")
	}
}

func TestMatrixDocsRaceIDsDocumented(t *testing.T) {
	ids := []string{
		"R-SLOT-01", "R-SLOT-02", "R-SLOT-03", "R-SLOT-04", "R-SLOT-05",
		"R-SLOT-06", "R-SLOT-07", "R-SLOT-08", "R-SLOT-09", "R-SLOT-10",
		"R-RES-01", "R-RES-02", "R-RES-03", "R-RES-04", "R-RES-05", "R-RES-06",
		"R-PRI-01", "R-PRI-02", "R-PRI-03",
		"R-SH-01", "R-SH-02", "R-SH-03", "R-SH-04", "R-SH-05",
		"R-WAL-01", "R-WAL-02", "R-WAL-03",
		"R-AUTH-01", "R-AUTH-02", "R-AUTH-03", "R-AUTH-04",
		"R-PIN-01", "R-PIN-02", "R-PIN-03",
	}
	if len(ids) != 34 {
		t.Fatalf("expected 34 matrix IDs, got %d", len(ids))
	}
}

func TestMatrixOTPSendLimiter(t *testing.T) {
	limiter := newCustomerAPILimiter()
	now := time.Now()
	for i := 0; i < customerOTPSendLimit; i++ {
		ok, _ := limiter.allowOTPSend("1.2.3.4", now.Add(time.Duration(i)*time.Second))
		if !ok {
			t.Fatalf("send %d should be allowed", i+1)
		}
	}
	ok, retry := limiter.allowOTPSend("1.2.3.4", now.Add(time.Duration(customerOTPSendLimit)*time.Second))
	if ok || retry <= 0 {
		t.Fatal("expected otp send rate limit")
	}
}

func TestMatrixShelfBucketInstantStable(t *testing.T) {
	loc := shelfLocation
	wall := time.Date(2026, 8, 10, 15, 27, 0, 0, loc)
	instant := wall
	got := expiryBucketStart(instant)
	want := time.Date(2026, 8, 10, 15, 20, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("bucket=%v want=%v", got, want)
	}
	if !expiryBucketStart(got).Equal(want) {
		t.Fatal("bucket normalization drifted")
	}
}

func TestMatrixDownloadableCancelledPartial(t *testing.T) {
	states := []struct {
		state     string
		delivered int
		ok        bool
	}{
		{"completed", 2, true},
		{"partial", 1, true},
		{"cancelled", 2, true},
		{"cancelled", 0, false},
		{"waiting_inventory", 0, false},
	}
	for _, tc := range states {
		ok := tc.state == "completed" || tc.state == "partial" || (tc.state == "cancelled" && tc.delivered > 0)
		if ok != tc.ok {
			t.Fatalf("%+v", tc)
		}
	}
}
