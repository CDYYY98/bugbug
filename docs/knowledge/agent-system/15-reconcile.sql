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

-- Tree invariant: every active child rate must be strictly greater than parent
SELECT
  child.public_id AS child_id,
  child.rate AS child_rate,
  parent.public_id AS parent_id,
  parent.rate AS parent_rate
FROM customer_organizations child
JOIN customer_organizations parent ON parent.id = child.parent_organization_id
WHERE child.status = 'active'
  AND parent.status = 'active'
  AND child.rate::float8 <= parent.rate::float8;
