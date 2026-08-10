package main

import (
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

func TestValidateCustomerPassword(t *testing.T) {
	if err := validateCustomerPassword("Abcd1234"); err != nil {
		t.Fatalf("expected valid password: %v", err)
	}
	if err := validateCustomerPassword("abcdefgh"); err == nil {
		t.Fatal("expected weak password rejection")
	}
	if err := validateCustomerPassword("short1A"); err == nil {
		t.Fatal("expected short password rejection")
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
