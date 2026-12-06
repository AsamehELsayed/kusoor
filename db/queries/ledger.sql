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

-- name: InsertLine :exec
INSERT INTO journal_lines (entry_id, account_id, asset, amount) VALUES ($1, $2, $3, $4);

-- Conditional update: succeeds only if there is enough available balance.
-- name: Reserve :execrows
UPDATE balances
SET available = available - sqlc.arg(amount), reserved = reserved + sqlc.arg(amount), version = version + 1
WHERE account_id = sqlc.arg(account_id) AND available >= sqlc.arg(amount);

-- Moves `used` out of reserved and applies the journal amount to available:
-- reserved -= used; available += used + amount.
-- name: ApplyLine :execrows
UPDATE balances
SET reserved = reserved - sqlc.arg(used),
    available = available + sqlc.arg(used) + sqlc.arg(amount),
    version = version + 1
WHERE account_id = sqlc.arg(account_id) AND reserved >= sqlc.arg(used);

-- name: AccountLineSum :one
SELECT COALESCE(sum(amount), 0)::bigint FROM journal_lines WHERE account_id = $1;

-- Holdings we owe to users and the house, per asset.
-- name: OurTotals :many
SELECT a.asset, COALESCE(sum(b.available + b.reserved), 0)::bigint AS total
FROM balances b JOIN accounts a ON a.id = b.account_id
WHERE a.owner_type IN ('user', 'house')
GROUP BY a.asset
ORDER BY a.asset;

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

-- name: InsertReconciliation :exec
INSERT INTO reconciliations (asset, our_total, broker_total, diff, status)
VALUES ($1, $2, $3, $4, $5);

-- name: GetEntry :one
SELECT id, kind, reverses_id FROM journal_entries WHERE id = $1;

-- name: EntryLines :many
SELECT account_id, asset, amount FROM journal_lines WHERE entry_id = $1 ORDER BY id;

-- name: EntryLinesByKey :many
SELECT l.account_id, l.asset, l.amount
FROM journal_lines l JOIN journal_entries e ON e.id = l.entry_id
WHERE e.idempotency_key = $1
ORDER BY l.id;

-- name: AccountAsset :one
SELECT asset FROM accounts WHERE id = $1;
