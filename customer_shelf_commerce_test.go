package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestExpiryBucketStartAlignsToTenMinutes(t *testing.T) {
	loc := shelfLocation
	in := time.Date(2026, 8, 10, 15, 27, 40, 0, loc)
	got := expiryBucketStart(in)
	want := time.Date(2026, 8, 10, 15, 20, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("bucket start = %v, want %v", got, want)
	}
	start, end := bucketBounds(got)
	if !start.Equal(want) || !end.Equal(want.Add(10*time.Minute)) {
		t.Fatalf("bounds = [%v, %v)", start, end)
	}
}

func TestShelfBucketKeepRecentSold(t *testing.T) {
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	if !shelfBucketKeep(3, 0, time.Time{}, now) {
		t.Fatal("unsold stock must stay visible")
	}
	if !shelfBucketKeep(0, 4, now.Add(-30*time.Minute), now) {
		t.Fatal("sold-out bucket with a sale in the last hour must stay visible")
	}
	if shelfBucketKeep(0, 4, now.Add(-2*time.Hour), now) {
		t.Fatal("sold-out bucket older than one hour must drop")
	}
	if shelfBucketKeep(0, 0, now, now) {
		t.Fatal("empty unused bucket must not be invented")
	}
}

func TestListInventoryShelvesQueryCountsSold(t *testing.T) {
	shelves, err := os.ReadFile("shelf_commerce_shelves.go")
	if err != nil {
		t.Fatal(err)
	}
	model, err := os.ReadFile("shelf_commerce.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(shelves)
	for _, required := range []string{
		`unit.status IN ('reserved','delivered')`,
		`unit.updated_at >= $3::timestamptz - interval '1 hour'`,
		`count(*) FILTER (WHERE`,
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("shelves query missing %q", required)
		}
	}
	if !strings.Contains(string(model), `json:"sold"`) {
		t.Fatal("CustomerShelfBucket must expose sold")
	}
}

func TestMinSellableDeadline(t *testing.T) {
	now := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	deadline := minSellableDeadline(now)
	if !deadline.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("deadline = %v", deadline)
	}
}

func TestSellableUnitPredicateAcceptsLegacyAndVersionedSub2Refs(t *testing.T) {
	for _, prefix := range []string{"redis:sub2:workspace:%", "redis:sub2:v1:%"} {
		if !strings.Contains(sellableUnitPredicate, prefix) {
			t.Fatalf("sellable predicate does not accept %q", prefix)
		}
	}
}

func TestValidateCustomerPassword(t *testing.T) {
	for name, password := range map[string]string{
		"minimum ascii without composition": "abcdefgh",
		"maximum ascii":                     strings.Repeat("x", 72),
		"maximum multibyte":                 strings.Repeat("界", 24),
	} {
		if err := validateCustomerPassword(password); err != nil {
			t.Fatalf("%s: expected valid password: %v", name, err)
		}
	}
	for name, password := range map[string]string{
		"seven bytes":       "1234567",
		"seventy-three":     strings.Repeat("x", 73),
		"multibyte over 72": strings.Repeat("界", 25),
		"invalid utf8":      string([]byte{0xff, 0xfe, 0xfd, '1', '2', '3', '4', '5'}),
	} {
		if err := validateCustomerPassword(password); err == nil {
			t.Fatalf("%s: expected password rejection", name)
		}
	}
}

func TestPickupOrderRequestHashIncludesBucket(t *testing.T) {
	bucket := time.Date(2026, 8, 10, 15, 20, 0, 0, shelfLocation)
	a := pickupOrderRequestHashEx("oauth", 2, &bucket, pickupSourceManual)
	b := pickupOrderRequestHashEx("oauth", 2, nil, pickupSourceManual)
	c := pickupOrderRequestHashEx("oauth", 2, &bucket, pickupSourceAutoReplenish)
	if a == b || a == c || b == c {
		t.Fatalf("expected distinct hashes: %s %s %s", a, b, c)
	}
}
