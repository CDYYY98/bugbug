package main

import (
	"math"
	"testing"
	"time"
)

func TestProratedChargeFen(t *testing.T) {
	tests := []struct {
		name             string
		basePriceFen     int64
		remainingSeconds int
		baseSeconds      int
		want             int64
	}{
		{name: "3r fifty minutes", basePriceFen: 300, remainingSeconds: 3000, baseSeconds: 3600, want: 300},
		{name: "3r exactly thirty minutes", basePriceFen: 300, remainingSeconds: 1800, baseSeconds: 3600, want: 300},
		{name: "2r just under thirty minutes", basePriceFen: 300, remainingSeconds: 1799, baseSeconds: 3600, want: 200},
		{name: "2r twenty minutes", basePriceFen: 300, remainingSeconds: 1200, baseSeconds: 3600, want: 200},
		{name: "3r full hour still full price", basePriceFen: 500, remainingSeconds: 3600, baseSeconds: 3600, want: 500},
		{name: "3r caps excess lifetime", basePriceFen: 500, remainingSeconds: 7200, baseSeconds: 3600, want: 500},
		{name: "2r two thirds of five yuan", basePriceFen: 500, remainingSeconds: 600, baseSeconds: 3600, want: 333},
		{name: "expired is free", basePriceFen: 500, remainingSeconds: 0, baseSeconds: 3600, want: 0},
		{name: "3r ignores unused billing base", basePriceFen: 300, remainingSeconds: 3000, baseSeconds: 0, want: 300},
		{name: "3r avoids overflow", basePriceFen: math.MaxInt64, remainingSeconds: 3600, baseSeconds: 3600, want: math.MaxInt64},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := proratedChargeFen(test.basePriceFen, test.remainingSeconds, test.baseSeconds); got != test.want {
				t.Fatalf("proratedChargeFen(%d, %d, %d) = %d, want %d", test.basePriceFen, test.remainingSeconds, test.baseSeconds, got, test.want)
			}
		})
	}
}

func TestProratedChargeFenMultipleItems(t *testing.T) {
	remaining := []int{3000, 1800, 1200}
	var total int64
	for _, seconds := range remaining {
		total += proratedChargeFen(300, seconds, 3600)
	}
	if total != 800 {
		t.Fatalf("mixed remaining-time total = %d, want 800", total)
	}
}

func TestRemainingBillableSeconds(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	if got := remainingBillableSeconds(now.Add(50*time.Minute), now, 3600); got != 3000 {
		t.Fatalf("50-minute remainder = %d, want 3000", got)
	}
	if got := remainingBillableSeconds(now.Add(2*time.Hour), now, 3600); got != 3600 {
		t.Fatalf("overlong remainder = %d, want 3600", got)
	}
	if got := remainingBillableSeconds(now.Add(-time.Second), now, 3600); got != 0 {
		t.Fatalf("expired remainder = %d, want 0", got)
	}
}
