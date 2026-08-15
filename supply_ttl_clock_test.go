package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestPinWorkspaceServiceExpiryClampsTeam1hOnly(t *testing.T) {
	now := time.Date(2026, 8, 16, 1, 10, 0, 0, shelfLocation).UTC()
	activeUntil := now.Add(20 * 24 * time.Hour)
	got := pinWorkspaceServiceExpiry("team_1h", activeUntil, now)
	want := now.Add(time.Hour)
	if !got.Equal(want) {
		t.Fatalf("team_1h clamp = %s, want %s", got, want)
	}
	if got := pinWorkspaceServiceExpiry("TEAM_1H", activeUntil, now); !got.Equal(want) {
		t.Fatalf("case-insensitive clamp = %s, want %s", got, want)
	}
	short := now.Add(30 * time.Minute)
	if got := pinWorkspaceServiceExpiry("team_1h", short, now); !got.Equal(short) {
		t.Fatalf("short future team_1h must not clamp up: %s", got)
	}
	other := pinWorkspaceServiceExpiry("oauth_7d", activeUntil, now)
	if !other.Equal(activeUntil) {
		t.Fatalf("non-team_1h must keep form expiry: %s", other)
	}
}

func TestShelfDepartureAtUsesExpiryClockForClampedTeam1h(t *testing.T) {
	depart := time.Date(2026, 8, 16, 1, 3, 0, 0, shelfLocation)
	expires := depart.Add(time.Hour)
	got := shelfDepartureAt("team_1h", expires, depart)
	want := time.Date(2026, 8, 16, 1, 0, 0, 0, shelfLocation)
	if !got.Equal(want) {
		t.Fatalf("clamped departure = %s, want %s", got, want)
	}
}

func TestShelfDepartureAtKeepsUploadClockForLongTTLLeftovers(t *testing.T) {
	uploaded := time.Date(2026, 8, 16, 1, 7, 0, 0, shelfLocation)
	expires := uploaded.Add(7 * 24 * time.Hour)
	got := shelfDepartureAt("team_1h", expires, uploaded)
	want := time.Date(2026, 8, 16, 1, 0, 0, 0, shelfLocation)
	if !got.Equal(want) {
		t.Fatalf("leftover departure = %s, want upload floor %s", got, want)
	}
}

func TestAutoReplenishFreshCeilingPrefersCommercialBand(t *testing.T) {
	now := time.Date(2026, 8, 16, 3, 0, 0, 0, time.UTC)
	hour := now.Add(55 * time.Minute)
	week := now.Add(7 * 24 * time.Hour)
	got := autoReplenishFreshCeiling(&week, &hour)
	if got == nil || !got.Equal(hour) {
		t.Fatalf("mixed stock ceiling = %v, want commercial %s", got, hour)
	}
	leftoverOnly := autoReplenishFreshCeiling(&week, nil)
	if leftoverOnly == nil || !leftoverOnly.Equal(week) {
		t.Fatalf("leftover-only ceiling = %v, want %s", leftoverOnly, week)
	}
	fresh := autoReplenishFreshAfter(&hour, 20)
	if fresh == nil || !fresh.Equal(hour.Add(-20*time.Minute)) {
		t.Fatalf("fresh after = %v", fresh)
	}
}

func TestPurchaseAndTTLContractsStayOnExpiryClock(t *testing.T) {
	files := []string{
		"shelf_commerce.go",
		"shelf_commerce_shelves.go",
		"customer_pickup_take.go",
		"customer_pickup_worker.go",
		"supply_parallel_finalise.go",
		"supply_upload.go",
	}
	joined := ""
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		joined += string(raw)
	}
	for _, required := range []string{
		"unit.expires_at >= $",
		"pickup.expiry_bucket_start",
		"ON CONFLICT (workspace_external_id) DO NOTHING",
		"pinWorkspaceServiceExpiry",
		"autoReplenishFreshCeiling",
		"shelfDepartureAt",
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("clock contract missing %q", required)
		}
	}
	if !strings.Contains(joined, "anchors.source_batch_id IS DISTINCT FROM") {
		t.Fatal("parallel inherit must follow source_batch_id, not form service_expires_at")
	}
	if strings.Contains(joined, "AND unit.effective_from >=") && strings.Contains(joined, "lockSellableUnits") {
		t.Fatal("purchase lock must not filter by effective_from")
	}
}
