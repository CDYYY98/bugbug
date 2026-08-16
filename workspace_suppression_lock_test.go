package main

import (
	"reflect"
	"testing"
)

func TestNormalizeWorkspaceSuppressionLockIDs(t *testing.T) {
	got := normalizeWorkspaceSuppressionLockIDs([]string{
		" WS-B ",
		"ws-a",
		"",
		"WS-A",
		"  ",
		"ws-b",
	})
	want := []string{"ws-a", "ws-b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized workspace locks = %#v, want %#v", got, want)
	}
	if key := workspaceSuppressionAdvisoryLockKey(" WS-A "); key != "workspace-suppression:ws-a" {
		t.Fatalf("workspace suppression lock key = %q", key)
	}
}

func TestNormalizeSupplyProductLockCodes(t *testing.T) {
	got := normalizeSupplyProductLockCodes([]string{" OAuth ", "team", "oauth", "", " TEAM "})
	want := []string{"oauth", "team"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized product locks = %#v, want %#v", got, want)
	}
	if key := supplyProductAdvisoryLockKey(" OAuth "); key != "supply-product:oauth" {
		t.Fatalf("supply product lock key = %q", key)
	}
}
