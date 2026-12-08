// Package sim runs the whole system under load and faults and checks the five
// invariants after every round.
//
// The checker below does not use the code it checks: no ledger package, no
// Reconcile. It reads the tables with plain SQL and compares them with two
// sources outside the system: the fake broker's own record of what it
// executed, and the simulation's own record of the money it deposited.
package sim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"kusoor/internal/broker"
)

// Conn is a pool or a transaction.
type Conn interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Violation is one broken rule.
type Violation struct {
	Check  string `json:"check"`
	Detail string `json:"detail"`
}

// Checker remembers the journal as it was at the last check, so it can tell
// whether anything old changed.
type Checker struct {
	Broker *broker.Fake
	// Deposited is every piastre the simulation sent in (customer deposits and
	// house funding), counted by the simulation itself.
	Deposited int64

	print fingerprint
	// Runs counts the checks run, by name.
	Runs map[string]int
}

type fingerprint struct {
	maxLine int64
	hash    string
}

func (c *Checker) ran(name string) {
	if c.Runs == nil {
		c.Runs = map[string]int{}
	}
	c.Runs[name]++
}

// Round runs the checks that must hold at every moment.
func (c *Checker) Round(ctx context.Context, conn Conn) ([]Violation, error) {
	var out []Violation
	for _, f := range []func(context.Context, Conn) ([]Violation, error){
		c.sumZero, c.immutable, c.nonNegative, c.cacheMatchesJournal, c.noHalt,
	} {
		v, err := f(ctx, conn)
		if err != nil {
			return out, err
		}
		out = append(out, v...)
	}
	return out, nil
}

// Final runs everything, including the checks that only hold once every
// order is finished and every message is sent.
func (c *Checker) Final(ctx context.Context, conn Conn) ([]Violation, error) {
	out, err := c.Round(ctx, conn)
	if err != nil {
		return out, err
	}
	for _, f := range []func(context.Context, Conn) ([]Violation, error){
		c.noDoubleExec, c.brokerMatch, c.deposits, c.drained, c.lastReconcile,
	} {
		v, err := f(ctx, conn)
		if err != nil {
			return out, err
		}
		out = append(out, v...)
	}
	return out, nil
}

// rows runs a query whose every row is a violation described by its text column.
func rows(ctx context.Context, conn Conn, check, sql string, args ...any) ([]Violation, error) {
	r, err := conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", check, err)
	}
	texts, err := pgx.CollectRows(r, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", check, err)
	}
	out := make([]Violation, len(texts))
	for i, t := range texts {
		out[i] = Violation{Check: check, Detail: t}
	}
	return out, nil
}

// Invariant 1: every asset sums to zero, in the whole journal and in each entry.
func (c *Checker) sumZero(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("SumZero")
	return rows(ctx, conn, "SumZero", `
		SELECT format('asset %s sums to %s', asset, sum(amount)) FROM journal_lines
		GROUP BY asset HAVING sum(amount) <> 0
		UNION ALL
		SELECT format('entry %s asset %s sums to %s', entry_id, asset, sum(amount)) FROM journal_lines
		GROUP BY entry_id, asset HAVING sum(amount) <> 0`)
}

// Invariant 2: lines seen at the last check are unchanged, and the database
// refuses to change or delete them.
func (c *Checker) immutable(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("Immutable")
	var out []Violation
	if c.print.maxLine > 0 {
		h, err := journalHash(ctx, conn, c.print.maxLine)
		if err != nil {
			return nil, err
		}
		if h != c.print.hash {
			out = append(out, Violation{"Immutable", fmt.Sprintf("journal lines up to id %d changed", c.print.maxLine)})
		}
	}
	var maxLine int64
	if err := conn.QueryRow(ctx, `SELECT COALESCE(max(id), 0) FROM journal_lines`).Scan(&maxLine); err != nil {
		return nil, err
	}
	if maxLine == 0 {
		return out, nil
	}
	h, err := journalHash(ctx, conn, maxLine)
	if err != nil {
		return nil, err
	}
	c.print = fingerprint{maxLine, h}

	for _, stmt := range []string{
		`UPDATE journal_lines SET amount = amount WHERE id = (SELECT min(id) FROM journal_lines)`,
		`DELETE FROM journal_lines WHERE id = (SELECT min(id) FROM journal_lines)`,
		`UPDATE journal_entries SET kind = kind WHERE id = (SELECT min(id) FROM journal_entries)`,
	} {
		allowed, err := tryWrite(ctx, conn, stmt)
		if err != nil {
			return nil, err
		}
		if allowed {
			out = append(out, Violation{"Immutable", "the database allowed: " + stmt})
		}
	}
	return out, nil
}

func journalHash(ctx context.Context, conn Conn, upTo int64) (string, error) {
	var h string
	err := conn.QueryRow(ctx, `
		SELECT md5(string_agg(l.id || ':' || l.entry_id || ':' || l.account_id || ':' || l.asset || ':' || l.amount
		              || ':' || e.kind || ':' || e.idempotency_key, ',' ORDER BY l.id))
		FROM journal_lines l JOIN journal_entries e ON e.id = l.entry_id
		WHERE l.id <= $1`, upTo).Scan(&h)
	return h, err
}

// tryWrite runs stmt in a transaction (a savepoint if conn is already one)
// that is always rolled back. It reports whether the database let it through.
func tryWrite(ctx context.Context, conn Conn, stmt string) (bool, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, stmt)
	if err == nil {
		return true, nil
	}
	// Only the append-only trigger (raise_exception) or a missing permission
	// counts as a refusal. Any other error means the probe itself is broken
	// and proves nothing.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "P0001" || pgErr.Code == "42501") {
		return false, nil
	}
	return false, fmt.Errorf("immutability probe %q: %w", stmt, err)
}

// Invariant 3: no customer or house balance is ever below zero.
func (c *Checker) nonNegative(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("NonNegative")
	return rows(ctx, conn, "NonNegative", `
		SELECT format('account %s (%s %s): available %s reserved %s', a.id, a.owner_type, a.asset, b.available, b.reserved)
		FROM balances b JOIN accounts a ON a.id = b.account_id
		WHERE (a.owner_type <> 'broker' AND b.available < 0) OR b.reserved < 0`)
}

// The cached balance of every account equals the sum of its journal lines.
func (c *Checker) cacheMatchesJournal(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("CacheMatchesJournal")
	return rows(ctx, conn, "CacheMatchesJournal", `
		SELECT format('account %s: cached %s, journal %s', a.id, COALESCE(b.available + b.reserved, 0), COALESCE(l.s, 0))
		FROM accounts a
		LEFT JOIN balances b ON b.account_id = a.id
		LEFT JOIN (SELECT account_id, sum(amount) AS s FROM journal_lines GROUP BY account_id) l ON l.account_id = a.id
		WHERE b.account_id IS NULL OR b.available + b.reserved <> COALESCE(l.s, 0)`)
}

// Invariant 5, as the system sees it: reconciliation never reported a real
// difference and no asset is halted.
func (c *Checker) noHalt(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("NoHalt")
	return rows(ctx, conn, "NoHalt", `
		SELECT format('reconciliation %s: %s ours %s broker %s', id, asset, our_total, broker_total)
		FROM reconciliations WHERE status = 'mismatch'
		UNION ALL
		SELECT format('asset %s halted', asset) FROM halted_assets WHERE resolved_at IS NULL`)
}

// Invariant 4: one order per key, and every execution the broker made is
// recorded exactly once, against the right broker order, with the same data.
func (c *Checker) noDoubleExec(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("NoDoubleExec")
	out, err := rows(ctx, conn, "NoDoubleExec", `
		SELECT format('user %s key %s has %s orders', user_id, client_order_id, count(*))
		FROM orders GROUP BY user_id, client_order_id HAVING count(*) > 1`)
	if err != nil {
		return nil, err
	}
	type exec struct {
		order       int64
		units, cost int64
	}
	recorded := map[string]exec{}
	r, err := conn.Query(ctx, `SELECT broker_order_id, broker_exec_id, units, cost FROM executions`)
	if err != nil {
		return nil, err
	}
	for r.Next() {
		var e exec
		var id string
		if err := r.Scan(&e.order, &id, &e.units, &e.cost); err != nil {
			return nil, err
		}
		recorded[id] = e
	}
	if err := r.Err(); err != nil {
		return nil, err
	}

	truth := map[string]exec{}
	for client, rep := range c.Broker.Reports() {
		order, err := strconv.ParseInt(client, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("broker client id %q: %w", client, err)
		}
		for _, e := range rep.Execs { // a duplicated report repeats an exec: same key, same value
			truth[e.ID] = exec{order, e.Units, e.Cost}
		}
	}
	for _, id := range sortedKeys(truth) {
		got, ok := recorded[id]
		switch {
		case !ok:
			out = append(out, Violation{"NoDoubleExec", "broker execution " + id + " is not recorded"})
		case got != truth[id]:
			out = append(out, Violation{"NoDoubleExec", fmt.Sprintf("execution %s recorded as %+v, broker says %+v", id, got, truth[id])})
		}
	}
	for _, id := range sortedKeys(recorded) {
		if _, ok := truth[id]; !ok {
			out = append(out, Violation{"NoDoubleExec", "execution " + id + " is recorded but the broker never made it"})
		}
	}
	return out, nil
}

// Invariant 5, against the broker itself: for every asset, what we owe
// customers and the house equals what the fake broker holds.
func (c *Checker) brokerMatch(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("BrokerMatch")
	ours := map[string]int64{}
	r, err := conn.Query(ctx, `
		SELECT l.asset, sum(l.amount)::bigint FROM journal_lines l JOIN accounts a ON a.id = l.account_id
		WHERE a.owner_type <> 'broker' GROUP BY l.asset`)
	if err != nil {
		return nil, err
	}
	for r.Next() {
		var asset string
		var s int64
		if err := r.Scan(&asset, &s); err != nil {
			return nil, err
		}
		ours[asset] = s
	}
	if err := r.Err(); err != nil {
		return nil, err
	}
	theirs, err := c.Broker.Positions(ctx)
	if err != nil {
		return nil, err
	}
	var out []Violation
	assets := sortedKeys(ours)
	for _, a := range sortedKeys(theirs) {
		if _, ok := ours[a]; !ok {
			assets = append(assets, a)
		}
	}
	for _, a := range assets {
		if ours[a] != theirs[a] {
			out = append(out, Violation{"BrokerMatch", fmt.Sprintf("%s: ours %d, broker %d, diff %d", a, ours[a], theirs[a], ours[a]-theirs[a])})
		}
	}
	return out, nil
}

// Every piastre the simulation sent in is in the journal, once.
func (c *Checker) deposits(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("Deposits")
	var in int64
	err := conn.QueryRow(ctx, `
		SELECT COALESCE(sum(l.amount), 0)::bigint FROM journal_lines l
		JOIN journal_entries e ON e.id = l.entry_id JOIN accounts a ON a.id = l.account_id
		WHERE e.kind IN ('deposit', 'house_funding') AND a.owner_type <> 'broker'`).Scan(&in)
	if err != nil {
		return nil, err
	}
	if in != c.Deposited {
		return []Violation{{"Deposits", fmt.Sprintf("journal has %d piastres of deposits, the simulation sent %d", in, c.Deposited)}}, nil
	}
	return nil, nil
}

// After draining: every order finished, nothing reserved, nothing waiting.
func (c *Checker) drained(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("Drained")
	return rows(ctx, conn, "Drained", `
		SELECT format('order %s still %s', id, status) FROM orders WHERE status IN ('open', 'batched')
		UNION ALL
		SELECT format('account %s still has %s reserved', account_id, reserved) FROM balances WHERE reserved <> 0
		UNION ALL
		SELECT format('outbox message %s not sent', id) FROM outbox WHERE published_at IS NULL
		UNION ALL
		SELECT format('broker order %s still %s', id, status) FROM broker_orders WHERE status IN ('pending', 'sent')
		UNION ALL
		SELECT format('batch %s still %s', id, status) FROM batches WHERE status <> 'settled'`)
}

// The system's own reconciliation, run after draining, agrees on every asset.
func (c *Checker) lastReconcile(ctx context.Context, conn Conn) ([]Violation, error) {
	c.ran("LastReconcile")
	return rows(ctx, conn, "LastReconcile", `
		SELECT 'no reconciliation ran' WHERE NOT EXISTS (SELECT 1 FROM reconciliations)
		UNION ALL
		SELECT format('last reconciliation: %s is %s (ours %s, broker %s)', asset, status, our_total, broker_total)
		FROM reconciliations WHERE run_id = (SELECT max(run_id) FROM reconciliations) AND status <> 'match'`)
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}
