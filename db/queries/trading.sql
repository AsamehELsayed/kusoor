-- name: InsertOrder :one
INSERT INTO orders (user_id, client_order_id, side, ticker, amount, qty)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (user_id, client_order_id) DO NOTHING
RETURNING *;

-- name: GetOrderByClientID :one
SELECT * FROM orders WHERE user_id = $1 AND client_order_id = $2;

-- name: GetOrder :one
SELECT * FROM orders WHERE id = $1;

-- name: TickersWithOpenOrders :many
SELECT DISTINCT ticker FROM orders WHERE status = 'open' ORDER BY ticker;

-- Rows locked by another worker are skipped, so two workers never batch the same order.
-- Oldest first, up to the batch cap; the rest wait for the next round.
-- name: ClaimOpenOrders :many
SELECT * FROM orders
WHERE ticker = sqlc.arg(ticker) AND status = 'open'
ORDER BY id
LIMIT sqlc.arg(max_orders)::int
FOR UPDATE SKIP LOCKED;

-- name: InsertBatch :one
INSERT INTO batches (ticker, ref_price, buy_units, sell_units, status, margin_bps)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetBatchForUpdate :one
SELECT * FROM batches WHERE id = $1 FOR UPDATE;

-- name: MarkOrderBatched :execrows
UPDATE orders SET status = 'batched', batch_id = $2 WHERE id = $1 AND status = 'open';

-- name: BatchOrders :many
SELECT * FROM orders WHERE batch_id = $1 ORDER BY id;

-- name: FinishOrder :execrows
UPDATE orders SET status = $2, filled_units = $3, cash = $4
WHERE id = $1 AND status = 'batched';

-- name: SetBatchStatus :execrows
UPDATE batches SET status = sqlc.arg(new_status),
       settled_at = CASE WHEN sqlc.arg(new_status) = 'settled' THEN now() ELSE settled_at END
WHERE id = sqlc.arg(id) AND status = sqlc.arg(old_status);

-- name: InsertBrokerOrder :one
INSERT INTO broker_orders (batch_id, side, whole_shares) VALUES ($1, $2, $3) RETURNING *;

-- name: GetBrokerOrderByBatch :one
SELECT * FROM broker_orders WHERE batch_id = $1;

-- name: SetBrokerOrderStatus :execrows
UPDATE broker_orders SET status = sqlc.arg(new_status)
WHERE id = sqlc.arg(id) AND status = sqlc.arg(old_status);

-- A duplicate report from the broker inserts nothing.
-- name: InsertExecution :execrows
INSERT INTO executions (broker_order_id, broker_exec_id, units, cost)
VALUES ($1, $2, $3, $4)
ON CONFLICT (broker_exec_id) DO NOTHING;

-- name: ExecutionTotals :one
SELECT COALESCE(sum(units), 0)::bigint AS units, COALESCE(sum(cost), 0)::bigint AS cost
FROM executions WHERE broker_order_id = $1;

-- name: InsertOutbox :exec
INSERT INTO outbox (topic, payload) VALUES ($1, $2);

-- name: ClaimOutbox :many
SELECT * FROM outbox
WHERE published_at IS NULL AND next_attempt_at <= now()
ORDER BY id
LIMIT $1
FOR UPDATE SKIP LOCKED;

-- name: MarkPublished :exec
UPDATE outbox SET published_at = now() WHERE id = $1;

-- A failed try: count it, remember why, and wait before the next one.
-- needs_attention stays set once it is set.
-- name: RecordOutboxFailure :exec
UPDATE outbox
SET attempts = attempts + 1,
    last_error = sqlc.arg(last_error),
    next_attempt_at = now() + make_interval(secs => sqlc.arg(delay_secs)::float8),
    needs_attention = needs_attention OR attempts + 1 >= sqlc.arg(attention_after)::int
WHERE id = sqlc.arg(id);

-- name: StuckOutbox :many
SELECT * FROM outbox WHERE published_at IS NULL AND needs_attention ORDER BY id;

-- name: GetExecution :one
SELECT * FROM executions WHERE broker_exec_id = $1;

-- A user's latest orders, with how far each one's batch has got.
-- name: ListUserOrders :many
SELECT sqlc.embed(o), b.status AS batch_status, bo.status AS broker_status
FROM orders o
LEFT JOIN batches b ON b.id = o.batch_id
LEFT JOIN broker_orders bo ON bo.batch_id = b.id
WHERE o.user_id = $1
ORDER BY o.id DESC
LIMIT 50;

-- The queries below feed the demo screen only. They read and never write.
-- name: RecentBatches :many
SELECT * FROM batches ORDER BY id DESC LIMIT 20;

-- name: BrokerOrdersForBatches :many
SELECT * FROM broker_orders WHERE batch_id = ANY(sqlc.arg(batch_ids)::bigint[]) ORDER BY batch_id;

-- name: ExecutionsForBatches :many
SELECT bo.batch_id, e.units, e.cost
FROM executions e
JOIN broker_orders bo ON bo.id = e.broker_order_id
WHERE bo.batch_id = ANY(sqlc.arg(batch_ids)::bigint[])
ORDER BY e.id;

-- name: OrdersForBatches :many
SELECT * FROM orders WHERE batch_id = ANY(sqlc.arg(batch_ids)::bigint[]) ORDER BY id;

-- name: SettlementLinesForBatches :many
SELECT je.batch_id, a.owner_type, a.user_id, l.asset, l.amount
FROM journal_entries je
JOIN journal_lines l ON l.entry_id = je.id
JOIN accounts a ON a.id = l.account_id
WHERE je.kind = 'settlement' AND je.batch_id = ANY(sqlc.arg(batch_ids)::bigint[])
ORDER BY je.batch_id, l.asset, l.id;
