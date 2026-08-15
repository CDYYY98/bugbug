package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizeAgentAnnouncementSharesContactNormalizer(t *testing.T) {
	got, err := normalizeAgentContactInfo("  到账说明\r\n微信客服  ")
	if err != nil {
		t.Fatal(err)
	}
	if got != "到账说明\n微信客服" {
		t.Fatalf("got %q", got)
	}
	if _, err := normalizeAgentContactInfo("notice\x00hidden"); err != ErrAgentContactInvalid {
		t.Fatalf("nul err=%v", err)
	}
	oversize := strings.Repeat("告", maxAgentContactInfoRunes+1)
	if utf8.RuneCountInString(oversize) != maxAgentContactInfoRunes+1 {
		t.Fatal("fixture rune count")
	}
	if _, err := normalizeAgentContactInfo(oversize); err != ErrAgentContactInvalid {
		t.Fatalf("oversize err=%v", err)
	}
}
