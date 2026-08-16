package main

import (
	"database/sql"
	"testing"
)

func TestAgentTargetKeyPrefersUID(t *testing.T) {
	uid := int64(1002)
	if got := agentTargetKey(&uid, "cus_legacy"); got != "1002" {
		t.Fatalf("agentTargetKey uid = %q want 1002", got)
	}
	if got := agentTargetKey(nil, "cus_legacy"); got != "cus_legacy" {
		t.Fatalf("agentTargetKey public = %q want cus_legacy", got)
	}
	low := int64(999)
	if got := agentTargetKey(&low, "cus_legacy"); got != "cus_legacy" {
		t.Fatalf("uid below 1001 must fall back to public id, got %q", got)
	}
}

func TestAuthorizeAgentTopupMatrix(t *testing.T) {
	payer := "org-payer"
	direct := agentOrgRow{
		ID:       "org-child",
		ParentID: sql.NullString{String: payer, Valid: true},
		UID:      1002,
	}
	stranger := agentOrgRow{
		ID:       "org-other",
		ParentID: sql.NullString{String: "org-else", Valid: true},
		UID:      1003,
	}
	root := agentOrgRow{
		ID:          "org-root",
		ParentID:    sql.NullString{},
		UID:         1001,
		IsSiteAdmin: true,
	}

	if cross, err := authorizeAgentTopup(payer, false, false, direct, "1002"); err != nil || cross {
		t.Fatalf("R-UID direct topup: cross=%t err=%v", cross, err)
	}
	if _, err := authorizeAgentTopup(payer, false, false, stranger, "1003"); err != ErrAgentNotDirectChild {
		t.Fatalf("R-KHCZ-01 want not-direct, got %v", err)
	}
	if _, err := authorizeAgentTopup(payer, false, true, stranger, "cus_other"); err != ErrAgentCrossTopupForbidden {
		t.Fatalf("cross topup must require uid, got %v", err)
	}
	cross, err := authorizeAgentTopup(payer, false, true, stranger, "1003")
	if err != nil || !cross {
		t.Fatalf("R-KHCZ-02 want cross success, cross=%t err=%v", cross, err)
	}
	if _, err := authorizeAgentTopup(payer, true, true, direct, "1002"); err != nil {
		t.Fatalf("site admin still uses direct path: %v", err)
	}
	if _, err := authorizeAgentTopup(payer, true, true, root, "1001"); err != ErrAgentForbidden {
		t.Fatalf("R-KHCZ-03 root/site-admin topup want forbidden, got %v", err)
	}
	if _, err := authorizeAgentTopup(payer, true, true, agentOrgRow{ID: payer, UID: 1004}, "1004"); err != ErrAgentSelfTopup {
		t.Fatalf("R-KHCZ-03 self topup want self, got %v", err)
	}
}

func TestAuthorizeAgentDeductMatrix(t *testing.T) {
	payer := "org-payer"
	direct := agentOrgRow{
		ID:       "org-child",
		ParentID: sql.NullString{String: payer, Valid: true},
		UID:      1002,
	}
	stranger := agentOrgRow{
		ID:       "org-other",
		ParentID: sql.NullString{String: "org-else", Valid: true},
		UID:      1003,
	}
	if err := authorizeAgentDeduct(payer, direct); err != nil {
		t.Fatalf("R-DEDUCT-07 direct want nil, got %v", err)
	}
	if err := authorizeAgentDeduct(payer, stranger); err != ErrAgentNotDirectChild {
		t.Fatalf("R-DEDUCT-07 non-direct want not-direct, got %v", err)
	}
	if err := authorizeAgentDeduct(payer, agentOrgRow{ID: payer, UID: 1004}); err != ErrAgentSelfTopup {
		t.Fatalf("R-DEDUCT-06 self want self, got %v", err)
	}
}
