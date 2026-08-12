package main

import (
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
