package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeAgentContactInfoKeepsFreeformText(t *testing.T) {
	got, err := normalizeAgentContactInfo("  微信: foo\r\nQQ：123  \n电话 13800138000  ")
	if err != nil {
		t.Fatal(err)
	}
	if got != "微信: foo\nQQ：123  \n电话 13800138000" {
		t.Fatalf("got %q", got)
	}
}

func TestNormalizeAgentContactInfoRejectsNULAndOversize(t *testing.T) {
	if _, err := normalizeAgentContactInfo("wx\x00hidden"); err != ErrAgentContactInvalid {
		t.Fatalf("nul err=%v", err)
	}
	oversize := strings.Repeat("联", maxAgentContactInfoRunes+1)
	if utf8.RuneCountInString(oversize) != maxAgentContactInfoRunes+1 {
		t.Fatal("fixture rune count")
	}
	if _, err := normalizeAgentContactInfo(oversize); err != ErrAgentContactInvalid {
		t.Fatalf("oversize err=%v", err)
	}
	exact := strings.Repeat("联", maxAgentContactInfoRunes)
	got, err := normalizeAgentContactInfo(exact)
	if err != nil || got != exact {
		t.Fatalf("exact cap got %q err=%v", got, err)
	}
}

func TestNormalizeAgentContactInfoAllowsEmptyClear(t *testing.T) {
	got, err := normalizeAgentContactInfo("   \n\t  ")
	if err != nil || got != "" {
		t.Fatalf("empty got %q err=%v", got, err)
	}
}
