package main

import (
	"strings"
	"testing"
)

func TestAgentStrictRateMigrationsEmbedded(t *testing.T) {
	migrations, err := embeddedSupplyMigrations()
	if err != nil {
		t.Fatal(err)
	}
	required := map[string][]string{
		"028_strict_agent_rate_ladder.sql": {
			"DROP COLUMN IF EXISTS max_redemptions",
			"DROP COLUMN IF EXISTS redemption_count",
			"WHERE organization.rate IN (0.2, 0.4, 0.6, 0.8)",
			"balance_fen=%s,residual_hold_fen=%s,order_count=%s,unused_agent_cdks=%s",
			"WHERE rate IN (0.2, 0.4, 0.6, 0.8)",
			"organization rows still violate the strict agent-rate constraints",
			"'代理 1.0'",
			"'代理 3.0'",
			"agent_rate_revaluation_burn",
			"customer_organizations_top_agent_shape",
		},
		"030_agent_rate_revaluation.sql": {
			"issuer_rate_snapshot",
			"agent_rate_change_audits",
			"actor_user_id",
			"expected_wallet_version",
			"UNIQUE (actor_organization_id, idempotency_key)",
			"historical agent CDK batches require manual handling before migration 030",
		},
		"046_agent_uid_site_admin.sql": {
			"CREATE SEQUENCE IF NOT EXISTS customer_organization_uid_seq START WITH 1001",
			"35844493@qq.com",
			"is_site_admin",
			"allow_cross_topup",
			"NOT is_top_agent OR rate = 1.0",
			"customer_organizations_site_admin_shape",
			"parent_organization_id = anchor_id",
		},
		"051_agent_contact_info.sql": {
			"ADD COLUMN IF NOT EXISTS contact_info TEXT NOT NULL DEFAULT ''",
			"customer_organizations_contact_info_len",
			"char_length(contact_info) <= 2000",
		},
		"052_agent_announcement.sql": {
			"ADD COLUMN IF NOT EXISTS announcement TEXT NOT NULL DEFAULT ''",
			"customer_organizations_announcement_len",
			"char_length(announcement) <= 2000",
		},
		"059_agent_deduct.sql": {
			"CREATE TABLE IF NOT EXISTS agent_deduct_idempotency",
			"agent_deduct_debit",
			"agent_deduct_credit",
			"customer_wallet_ledger_kind_check",
		},
		"061_agent_order_lookup.sql": {
			"ADD COLUMN IF NOT EXISTS allow_order_lookup BOOLEAN NOT NULL DEFAULT FALSE",
		},
		"067_wallet_ledger_reason.sql": {
			"ADD COLUMN IF NOT EXISTS reason TEXT NOT NULL DEFAULT 'legacy_unknown'",
			"ADD COLUMN IF NOT EXISTS counterparty_uid BIGINT NULL",
			"customer_wallet_ledger_reason_check",
			"customer_wallet_ledger_wallet_reason_idx",
			"SET reason = 'parent_topup' WHERE kind = 'agent_topup_credit'",
			"agent_topup uid=",
			"payer_uid=",
			"open_child (cus_[A-Za-z0-9_-]+)",
		},
	}
	seen := make(map[string]bool, len(required))
	for _, migration := range migrations {
		needles, ok := required[migration.Name]
		if !ok {
			continue
		}
		seen[migration.Name] = true
		for _, needle := range needles {
			if !strings.Contains(migration.SQL, needle) {
				t.Errorf("%s missing %q", migration.Name, needle)
			}
		}
		if migration.Name == "030_agent_rate_revaluation.sql" &&
			strings.Contains(migration.SQL, "SET issuer_rate_snapshot = organization.rate") {
			t.Errorf("%s must not fabricate historical issuer snapshots", migration.Name)
		}
		if migration.Name == "028_strict_agent_rate_ladder.sql" &&
			strings.Contains(migration.SQL, "pickup.state NOT IN") {
			t.Errorf("%s must fail fast for any historical order on a legacy-rate organization", migration.Name)
		}
	}
	for name := range required {
		if !seen[name] {
			t.Errorf("migration %s is not embedded", name)
		}
	}
}
