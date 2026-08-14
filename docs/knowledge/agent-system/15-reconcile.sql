-- Agent wallet reconcile (Phase 2 / admin ops).
-- Run against production replica; expect zero rows for healthy orgs.

-- posted_balance_fen must equal sum of ledger amounts
SELECT
  w.organization_id,
  o.public_id,
  w.posted_balance_fen AS posted,
  COALESCE(SUM(l.amount_fen), 0) AS ledger_sum,
  w.posted_balance_fen - COALESCE(SUM(l.amount_fen), 0) AS delta
FROM customer_wallets w
JOIN customer_organizations o ON o.id = w.organization_id
LEFT JOIN customer_wallet_ledger l ON l.wallet_id = w.id
GROUP BY w.organization_id, o.public_id, w.posted_balance_fen
HAVING w.posted_balance_fen <> COALESCE(SUM(l.amount_fen), 0)
ORDER BY ABS(w.posted_balance_fen - COALESCE(SUM(l.amount_fen), 0)) DESC;

-- available = posted - active holds (sanity; not a hard DB constraint)
SELECT
  o.public_id,
  w.posted_balance_fen,
  COALESCE((
    SELECT SUM(h.original_fen - h.captured_fen - h.released_fen)
    FROM customer_wallet_holds h
    WHERE h.wallet_id = w.id AND h.state IN ('held', 'uncertain') AND h.expires_at > now()
  ), 0) AS held_fen,
  w.posted_balance_fen - COALESCE((
    SELECT SUM(h.original_fen - h.captured_fen - h.released_fen)
    FROM customer_wallet_holds h
    WHERE h.wallet_id = w.id AND h.state IN ('held', 'uncertain') AND h.expires_at > now()
  ), 0) AS available_fen
FROM customer_wallets w
JOIN customer_organizations o ON o.id = w.organization_id
WHERE w.posted_balance_fen < COALESCE((
  SELECT SUM(h.original_fen - h.captured_fen - h.released_fen)
  FROM customer_wallet_holds h
  WHERE h.wallet_id = w.id AND h.state IN ('held', 'uncertain') AND h.expires_at > now()
), 0);

-- Tree invariant: every active child rate must be greater than or equal to parent
SELECT
  child.public_id AS child_id,
  child.rate AS child_rate,
  parent.public_id AS parent_id,
  parent.rate AS parent_rate
FROM customer_organizations child
JOIN customer_organizations parent ON parent.id = child.parent_organization_id
WHERE child.status = 'active'
  AND parent.status = 'active'
  AND child.rate < parent.rate;

-- Active organizations must hit the strict active public ladder.
SELECT o.public_id, o.rate
FROM customer_organizations o
WHERE o.status = 'active'
  AND NOT EXISTS (
    SELECT 1 FROM agent_rate_tiers t
    WHERE t.status = 'active' AND t.rate = o.rate
  );

-- Top agents must stay on rate 1.0; they may hang under the unique root.
SELECT public_id, uid, rate, parent_organization_id
FROM customer_organizations
WHERE status = 'active' AND is_top_agent
  AND rate <> 1.0;

-- Site admin is the unique root at 1.0.
SELECT public_id, uid, rate, parent_organization_id
FROM customer_organizations
WHERE status = 'active' AND is_site_admin
  AND (rate <> 1.0 OR parent_organization_id IS NOT NULL OR NOT is_top_agent);

-- Rate-revaluation audit must agree with the burn ledger written at the same
-- wallet/time. Zero-burn (rate increase) audits intentionally have no ledger.
SELECT
  a.id,
  target.public_id,
  a.old_rate,
  a.new_rate,
  a.burned_fen,
  COALESCE(-SUM(l.amount_fen) FILTER (
    WHERE l.kind = 'agent_rate_revaluation_burn'
      AND l.created_at = a.created_at
  ), 0) AS ledger_burned_fen
FROM agent_rate_change_audits a
JOIN customer_organizations target ON target.id = a.target_organization_id
JOIN customer_wallets w ON w.organization_id = target.id
LEFT JOIN customer_wallet_ledger l ON l.wallet_id = w.id
GROUP BY a.id, target.public_id
HAVING a.burned_fen <> COALESCE(-SUM(l.amount_fen) FILTER (
  WHERE l.kind = 'agent_rate_revaluation_burn'
    AND l.created_at = a.created_at
), 0);
