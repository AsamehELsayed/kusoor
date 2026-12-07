-- name: EnsureAccount :one
INSERT INTO accounts (owner_type, user_id, asset)
VALUES ($1, $2, $3)
ON CONFLICT (owner_type, user_id, asset) DO UPDATE SET asset = EXCLUDED.asset
RETURNING id;

-- name: EnsureBalance :exec
INSERT INTO balances (account_id, owner_type) VALUES ($1, $2)
ON CONFLICT (account_id) DO NOTHING;

-- name: GetBalance :one
SELECT b.account_id, b.available, b.reserved, a.asset, a.owner_type
FROM balances b JOIN accounts a ON a.id = b.account_id
WHERE b.account_id = $1;

-- name: InsertEntry :one
INSERT INTO journal_entries (kind, idempotency_key, batch_id, reverses_id)
VALUES ($1, $2, $3, $4)
ON CONFLICT (idempotency_key) DO NOTHING
RETURNING id;

-- All lines of an entry go in one statement: the balance check runs once per
-- statement and the statement must leave the entry balanced (00009).
-- name: InsertLines :exec
INSERT INTO journal_lines (entry_id, account_id, asset, amount)
-- The three arrays have the same length (Post builds them together), so the
-- unnests run side by side.
SELECT sqlc.arg(entry_id)::bigint, unnest(sqlc.arg(account_ids)::bigint[]),
       unnest(sqlc.arg(assets)::text[]), unnest(sqlc.arg(amounts)::bigint[]);

-- Conditional update: succeeds only if there is enough available balance.
-- name: Reserve :execrows
UPDATE balances
SET available = available - sqlc.arg(amount), reserved = reserved + sqlc.arg(amount), version = version + 1
WHERE account_id = sqlc.arg(account_id) AND available >= sqlc.arg(amount);

-- Locks the balance rows of an entry in account order, so two entries that
-- touch the same accounts always lock them in the same order (no deadlock).
-- name: LockBalances :many
SELECT account_id, owner_type, available, reserved
FROM balances
WHERE account_id = ANY(sqlc.arg(account_ids)::bigint[])
ORDER BY account_id
FOR UPDATE;

-- One update for every account of an entry. Per account: reserved -= used;
-- available += used + amount. The arrays hold one row per account (Post sums
-- the lines first). The conditions repeat the checks Post already made, so a
-- row that does not fit is skipped and Post sees fewer rows than accounts.
-- name: ApplyBalances :execrows
UPDATE balances b
SET reserved = b.reserved - u.used,
    available = b.available + u.used + u.amount,
    version = b.version + 1
FROM (SELECT unnest(sqlc.arg(account_ids)::bigint[]) AS account_id,
             unnest(sqlc.arg(used)::bigint[]) AS used,
             unnest(sqlc.arg(amounts)::bigint[]) AS amount) u
WHERE b.account_id = u.account_id
  AND b.reserved >= u.used
  AND (b.owner_type = 'broker' OR b.available + u.used + u.amount >= 0);

-- name: AccountLineSum :one
SELECT COALESCE(sum(amount), 0)::bigint FROM journal_lines WHERE account_id = $1;

-- Holdings we owe to users and the house, per asset, from the journal (the
-- source of truth), not from the cached balances.
-- name: OurTotals :many
SELECT l.asset, COALESCE(sum(l.amount), 0)::bigint AS total
FROM journal_lines l JOIN accounts a ON a.id = l.account_id
WHERE a.owner_type IN ('user', 'house')
GROUP BY l.asset
ORDER BY l.asset;

-- The newest journal entry. If it moved while we read the broker, our totals
-- and the broker's were not taken at the same moment.
-- name: JournalWatermark :one
SELECT COALESCE(max(id), 0)::bigint FROM journal_entries;

-- Tickers with a batch the broker may have executed but we have not settled.
-- name: InFlightTickers :many
SELECT DISTINCT ticker FROM batches WHERE status = 'sent' ORDER BY ticker;

-- name: NextReconciliationRun :one
SELECT nextval('reconciliation_runs')::bigint;

-- Every asset whose journal does not sum to zero (should always be empty).
-- name: UnbalancedAssets :many
SELECT asset, sum(amount)::bigint AS total FROM journal_lines GROUP BY asset HAVING sum(amount) <> 0;

-- Accounts whose cached balance differs from their journal, or has no balance
-- row at all (should always be empty). It starts from accounts, so a deleted
-- balance row cannot hide.
-- name: DriftedBalances :many
SELECT a.id AS account_id
FROM accounts a
LEFT JOIN balances b ON b.account_id = a.id
LEFT JOIN (SELECT account_id, sum(amount) AS s FROM journal_lines GROUP BY account_id) l
       ON l.account_id = a.id
WHERE b.account_id IS NULL
   OR b.available + b.reserved <> COALESCE(l.s, 0);

-- name: InsertReconciliation :one
INSERT INTO reconciliations (run_id, asset, our_total, broker_total, diff, status)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id;

-- name: HaltAsset :execrows
INSERT INTO halted_assets (asset, reconciliation_id) VALUES ($1, $2)
ON CONFLICT (asset) WHERE resolved_at IS NULL DO NOTHING;

-- name: ResolveHalt :execrows
UPDATE halted_assets SET resolved_at = now(), note = sqlc.arg(note)
WHERE asset = sqlc.arg(asset) AND resolved_at IS NULL;

-- name: OpenHalts :many
SELECT id, asset, reconciliation_id, halted_at FROM halted_assets WHERE resolved_at IS NULL ORDER BY asset;

-- True when this ticker, or cash (which every batch touches), is halted.
-- name: IsHalted :one
SELECT EXISTS (SELECT 1 FROM halted_assets WHERE resolved_at IS NULL AND asset IN (sqlc.arg(ticker)::text, 'EGP'));

-- Settled batches whose broker lines in the settlement entry differ from the
-- executions we recorded for them (should always be empty).
-- name: SettlementVsExecutions :many
SELECT b.id AS batch_id
FROM batches b
JOIN broker_orders bo ON bo.batch_id = b.id
LEFT JOIN journal_entries e ON e.idempotency_key = 'settle:' || b.id
LEFT JOIN (SELECT l.entry_id, l.asset, l.amount
           FROM journal_lines l JOIN accounts a ON a.id = l.account_id
           WHERE a.owner_type = 'broker') l ON l.entry_id = e.id
LEFT JOIN (SELECT broker_order_id, sum(units) AS units, sum(cost) AS cost
           FROM executions GROUP BY broker_order_id) x ON x.broker_order_id = bo.id
WHERE b.status = 'settled'
GROUP BY b.id, x.units, x.cost
HAVING abs(COALESCE(sum(l.amount) FILTER (WHERE l.asset = 'EGP'), 0)) <> COALESCE(x.cost, 0)
    OR abs(COALESCE(sum(l.amount) FILTER (WHERE l.asset = b.ticker), 0)) <> COALESCE(x.units, 0)
ORDER BY b.id;

-- name: GetEntry :one
SELECT id, kind, reverses_id FROM journal_entries WHERE id = $1;

-- name: EntryLines :many
SELECT account_id, asset, amount FROM journal_lines WHERE entry_id = $1 ORDER BY id;

-- name: EntryLinesByKey :many
SELECT l.account_id, l.asset, l.amount
FROM journal_lines l JOIN journal_entries e ON e.id = l.entry_id
WHERE e.idempotency_key = $1
ORDER BY l.id;

-- The assets of many accounts at once (Post checks lines that move nothing).
-- name: AccountAssets :many
SELECT id, asset FROM accounts WHERE id = ANY(sqlc.arg(ids)::bigint[]);

-- name: InsertAPIKey :one
INSERT INTO api_keys (user_id, key_hash) VALUES ($1, $2) RETURNING id;

-- name: UserForKey :one
SELECT user_id FROM api_keys WHERE key_hash = $1 AND revoked_at IS NULL;

-- name: RevokeAPIKey :execrows
UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL;

-- A user's own balances, from the cached balance rows.
-- name: UserBalances :many
SELECT a.asset, b.available, b.reserved
FROM accounts a JOIN balances b ON b.account_id = a.id
WHERE a.owner_type = 'user' AND a.user_id = $1
ORDER BY a.asset;
