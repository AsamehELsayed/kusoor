// Package app ties the engine, the ledger and the broker together. Every
// public method is one database transaction, so a crash leaves either the
// whole step done or nothing.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
)

type App struct {
	Pool   *pgxpool.Pool
	Broker broker.Broker
	// MarginBps is the safety margin for estimating buyers, in basis points
	// (100 = 1%). A batch stores the margin it was planned with.
	MarginBps int64
	// Prices gives the reference price in piastres per share for planning.
	Prices func(ticker string) (int64, error)
}

var (
	ErrBadOrder = errors.New("app: invalid order")
	// ErrUnknownTicker: the ticker has no price, so no batch could ever price it.
	ErrUnknownTicker = errors.New("app: unknown ticker")
	// ErrIdempotencyMismatch: the key was used before with different data.
	ErrIdempotencyMismatch = errors.New("app: idempotency key already used with different data")
)

const maxKeyLen = 100

var tickerRe = regexp.MustCompile(`^[A-Z0-9]{2,12}$`)

func validKey(k string) bool { return k != "" && len(k) <= maxKeyLen }

func (a *App) inTx(ctx context.Context, fn func(pgx.Tx, *db.Queries) error) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error { return fn(tx, db.New(tx)) })
}

// postFunding posts an entry that credits `credit` with `amount` and treats a
// repeated key as a retry. A retry with another amount is a client mistake and
// returns ErrIdempotencyMismatch instead of being silently ignored.
func postFunding(ctx context.Context, tx pgx.Tx, q *db.Queries, e ledger.Entry, credit, amount int64) error {
	_, err := ledger.Post(ctx, tx, e)
	if !errors.Is(err, ledger.ErrDuplicate) {
		return err
	}
	lines, err := q.EntryLinesByKey(ctx, e.Key)
	if err != nil {
		return err
	}
	for _, l := range lines {
		if l.AccountID == credit && l.Amount == amount {
			return nil
		}
	}
	return ErrIdempotencyMismatch
}

// Deposit credits a user's cash. The money sits at the broker, so the other
// side of the entry is the broker account. The key belongs to the user: two
// users may use the same key.
func (a *App) Deposit(ctx context.Context, userID, piastres int64, key string) error {
	if userID <= 0 || piastres <= 0 || !validKey(key) {
		return ErrBadOrder
	}
	return a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		user, err := ledger.Account(ctx, q, ledger.OwnerUser, &userID, ledger.Cash)
		if err != nil {
			return err
		}
		ext, err := ledger.Account(ctx, q, ledger.OwnerBroker, nil, ledger.Cash)
		if err != nil {
			return err
		}
		return postFunding(ctx, tx, q, ledger.Entry{Kind: "deposit", Key: fmt.Sprintf("deposit:%d:%s", userID, key), Lines: []ledger.Line{
			{AccountID: user, Asset: ledger.Cash, Amount: piastres},
			{AccountID: ext, Asset: ledger.Cash, Amount: -piastres},
		}}, user, piastres)
	})
}

// FundHouse gives the house working cash for absorbing fractions.
func (a *App) FundHouse(ctx context.Context, piastres int64, key string) error {
	if piastres <= 0 || !validKey(key) {
		return ErrBadOrder
	}
	return a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		house, err := ledger.Account(ctx, q, ledger.OwnerHouse, nil, ledger.Cash)
		if err != nil {
			return err
		}
		ext, err := ledger.Account(ctx, q, ledger.OwnerBroker, nil, ledger.Cash)
		if err != nil {
			return err
		}
		return postFunding(ctx, tx, q, ledger.Entry{Kind: "house_funding", Key: "fund:" + key, Lines: []ledger.Line{
			{AccountID: house, Asset: ledger.Cash, Amount: piastres},
			{AccountID: ext, Asset: ledger.Cash, Amount: -piastres},
		}}, house, piastres)
	})
}

// PlaceOrder stores the order and reserves the money (buy) or the shares
// (sell) in one transaction. Sending the same clientOrderID with the same
// data again returns the first order and reserves nothing more; the same ID
// with different data is ErrIdempotencyMismatch. Bad input is refused before
// anything is written.
func (a *App) PlaceOrder(ctx context.Context, userID int64, clientOrderID string, side engine.Side, ticker string, amountOrQty int64) (db.Order, error) {
	if userID <= 0 || !validKey(clientOrderID) || amountOrQty <= 0 ||
		(side != engine.Buy && side != engine.Sell) || ticker == ledger.Cash || !tickerRe.MatchString(ticker) {
		return db.Order{}, ErrBadOrder
	}
	if _, err := a.Prices(ticker); err != nil {
		return db.Order{}, fmt.Errorf("%w: %s", ErrUnknownTicker, ticker)
	}
	var out db.Order
	err := a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		p := db.InsertOrderParams{UserID: userID, ClientOrderID: clientOrderID, Side: string(side), Ticker: ticker}
		asset := ledger.Cash
		if side == engine.Buy {
			p.Amount = &amountOrQty
		} else {
			p.Qty = &amountOrQty
			asset = ticker
		}
		o, err := q.InsertOrder(ctx, p)
		if errors.Is(err, pgx.ErrNoRows) {
			first, err := q.GetOrderByClientID(ctx, db.GetOrderByClientIDParams{UserID: userID, ClientOrderID: clientOrderID})
			if err != nil {
				return err
			}
			if !sameRequest(first, p) {
				return ErrIdempotencyMismatch
			}
			out = first // a retry: same order, no second reservation
			return nil
		}
		if err != nil {
			return err
		}
		acct, err := ledger.Account(ctx, q, ledger.OwnerUser, &userID, asset)
		if err != nil {
			return err
		}
		if err := ledger.Reserve(ctx, q, acct, amountOrQty); err != nil {
			return err // rolls back the order too
		}
		out = o
		return nil
	})
	return out, err
}

func sameRequest(o db.Order, p db.InsertOrderParams) bool {
	return o.Side == p.Side && o.Ticker == p.Ticker && eq(o.Amount, p.Amount) && eq(o.Qty, p.Qty)
}

func eq(a, b *int64) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

type brokerMsg struct {
	BrokerOrderID int64  `json:"broker_order_id"`
	BatchID       int64  `json:"batch_id"`
	Ticker        string `json:"ticker"`
	Side          string `json:"side"`
	Shares        int64  `json:"shares"`
}

// RunBatches closes one batch per ticker that has open orders. Two workers
// can run this at the same time: SKIP LOCKED gives each order to one of them.
func (a *App) RunBatches(ctx context.Context) ([]int64, error) {
	tickers, err := db.New(a.Pool).TickersWithOpenOrders(ctx)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, t := range tickers {
		id, err := a.runBatch(ctx, t)
		if err != nil {
			return ids, fmt.Errorf("batch %s: %w", t, err)
		}
		if id != 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (a *App) runBatch(ctx context.Context, ticker string) (int64, error) {
	ref, err := a.Prices(ticker)
	if err != nil {
		return 0, err
	}
	var batchID int64
	err = a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		orders, err := q.ClaimOpenOrders(ctx, ticker)
		if err != nil || len(orders) == 0 {
			return err
		}
		buys, sells := split(orders)
		houseUnits, err := a.houseUnits(ctx, q, ticker)
		if err != nil {
			return err
		}
		plan, err := engine.PlanBatch(buys, sells, engine.PerShare(ref), houseUnits, a.MarginBps)
		if err != nil {
			return err
		}
		status := "sent"
		if plan.BrokerShares == 0 {
			status = "open" // settled right below, nothing goes to the broker
		}
		b, err := q.InsertBatch(ctx, db.InsertBatchParams{Ticker: ticker, RefPrice: ref, BuyUnits: plan.BuyUnits, SellUnits: plan.SellUnits, Status: status, MarginBps: a.MarginBps})
		if err != nil {
			return err
		}
		batchID = b.ID
		for _, o := range orders {
			n, err := q.MarkOrderBatched(ctx, db.MarkOrderBatchedParams{ID: o.ID, BatchID: &b.ID})
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("order %d changed state while batching", o.ID)
			}
		}
		if plan.BrokerShares == 0 {
			return a.settle(ctx, tx, q, b, nil)
		}
		bo, err := q.InsertBrokerOrder(ctx, db.InsertBrokerOrderParams{BatchID: b.ID, Side: string(plan.BrokerSide), WholeShares: plan.BrokerShares})
		if err != nil {
			return err
		}
		// Outbox: the message is saved with the order, in the same transaction.
		payload, _ := json.Marshal(brokerMsg{BrokerOrderID: bo.ID, BatchID: b.ID, Ticker: ticker, Side: bo.Side, Shares: bo.WholeShares})
		return q.InsertOutbox(ctx, db.InsertOutboxParams{Topic: "broker_order", Payload: payload})
	})
	return batchID, err
}

func split(orders []db.Order) ([]engine.BuyOrder, []engine.SellOrder) {
	var buys []engine.BuyOrder
	var sells []engine.SellOrder
	for _, o := range orders {
		if o.Side == string(engine.Buy) {
			buys = append(buys, engine.BuyOrder{ID: o.ID, Amount: *o.Amount})
		} else {
			sells = append(sells, engine.SellOrder{ID: o.ID, Qty: *o.Qty})
		}
	}
	return buys, sells
}

func (a *App) houseUnits(ctx context.Context, q *db.Queries, ticker string) (int64, error) {
	acct, err := ledger.Account(ctx, q, ledger.OwnerHouse, nil, ticker)
	if err != nil {
		return 0, err
	}
	b, err := q.GetBalance(ctx, acct)
	return b.Available, err
}

// Relay sends pending outbox messages to the broker. If the broker times out,
// the message stays pending and is sent again later; the broker recognises
// the retry by ClientID, and executions are deduplicated by their id.
func (a *App) Relay(ctx context.Context, maxAttempts int) (sent int, err error) {
	for i := 0; i < maxAttempts; i++ {
		claimed, err := a.relayOne(ctx)
		if err != nil || !claimed {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

// relayOne handles the oldest pending message. It reports false when there is
// nothing left to send.
func (a *App) relayOne(ctx context.Context) (bool, error) {
	var did bool
	var failedID int64
	err := a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		msgs, err := q.ClaimOutbox(ctx, 1)
		if err != nil || len(msgs) == 0 {
			return err
		}
		m := msgs[0]
		var msg brokerMsg
		if err := json.Unmarshal(m.Payload, &msg); err != nil {
			return err
		}
		rep, err := a.Broker.Submit(ctx, broker.Order{ClientID: strconv.FormatInt(msg.BrokerOrderID, 10), Ticker: msg.Ticker, Side: msg.Side, Shares: msg.Shares})
		if err != nil {
			// Keep the message for the next run. The attempt is counted after
			// this transaction rolls back and releases the row lock.
			failedID = m.ID
			return errSkip
		}
		for _, e := range rep.Execs {
			if _, err := q.InsertExecution(ctx, db.InsertExecutionParams{BrokerOrderID: msg.BrokerOrderID, BrokerExecID: e.ID, Units: e.Units, Cost: e.Cost}); err != nil {
				return err
			}
		}
		newStatus := "done"
		if rep.Rejected {
			newStatus = "rejected"
		}
		if n, err := q.SetBrokerOrderStatus(ctx, db.SetBrokerOrderStatusParams{ID: msg.BrokerOrderID, OldStatus: "pending", NewStatus: newStatus}); err != nil || n != 1 {
			return fmt.Errorf("broker order %d not pending (%d rows): %v", msg.BrokerOrderID, n, err)
		}
		if err := q.MarkPublished(ctx, m.ID); err != nil {
			return err
		}
		b, err := q.GetBatchForUpdate(ctx, msg.BatchID)
		if err != nil {
			return err
		}
		did = true
		return a.settle(ctx, tx, q, b, &msg)
	})
	if errors.Is(err, errSkip) {
		return true, db.New(a.Pool).BumpAttempts(ctx, failedID)
	}
	return did, err
}

var errSkip = errors.New("skip")

// settle prices the batch and posts one ledger entry that moves everything.
func (a *App) settle(ctx context.Context, tx pgx.Tx, q *db.Queries, b db.Batch, msg *brokerMsg) error {
	orders, err := q.BatchOrders(ctx, &b.ID)
	if err != nil {
		return err
	}
	buys, sells := split(orders)
	houseUnits, err := a.houseUnits(ctx, q, b.Ticker)
	if err != nil {
		return err
	}
	ref := engine.PerShare(b.RefPrice)
	// Re-plan from the stored inputs: the plan is a pure function of them.
	plan, err := engine.PlanBatch(buys, sells, ref, houseUnits, b.MarginBps)
	if err != nil {
		return err
	}
	var fill engine.Fill
	if msg != nil {
		tot, err := q.ExecutionTotals(ctx, msg.BrokerOrderID)
		if err != nil {
			return err
		}
		fill = engine.Fill{Units: tot.Units, Cost: tot.Cost}
		plan.BrokerSide, plan.BrokerShares = engine.Side(msg.Side), msg.Shares
	}
	s, err := engine.Settle(buys, sells, plan, fill, ref, houseUnits)
	if err != nil {
		return err
	}

	acct := func(owner string, user *int64, asset string) int64 {
		if err != nil {
			return 0
		}
		var id int64
		id, err = ledger.Account(ctx, q, owner, user, asset)
		return id
	}
	byID := map[int64]db.Order{}
	for _, o := range orders {
		byID[o.ID] = o
	}
	var lines []ledger.Line
	for _, r := range s.Orders {
		o := byID[r.OrderID]
		cashAcct := acct(ledger.OwnerUser, &o.UserID, ledger.Cash)
		shareAcct := acct(ledger.OwnerUser, &o.UserID, b.Ticker)
		if r.Side == engine.Buy {
			lines = append(lines,
				ledger.Line{AccountID: cashAcct, Asset: ledger.Cash, Amount: -r.Cash, Used: *o.Amount},
				ledger.Line{AccountID: shareAcct, Asset: b.Ticker, Amount: r.Units})
		} else {
			lines = append(lines,
				ledger.Line{AccountID: shareAcct, Asset: b.Ticker, Amount: -r.Units, Used: *o.Qty},
				ledger.Line{AccountID: cashAcct, Asset: ledger.Cash, Amount: r.Cash})
		}
	}
	lines = append(lines,
		ledger.Line{AccountID: acct(ledger.OwnerHouse, nil, ledger.Cash), Asset: ledger.Cash, Amount: s.HouseCash},
		ledger.Line{AccountID: acct(ledger.OwnerHouse, nil, b.Ticker), Asset: b.Ticker, Amount: s.HouseUnits},
		ledger.Line{AccountID: acct(ledger.OwnerBroker, nil, ledger.Cash), Asset: ledger.Cash, Amount: -s.BrokerCash},
		ledger.Line{AccountID: acct(ledger.OwnerBroker, nil, b.Ticker), Asset: b.Ticker, Amount: -s.BrokerUnits})
	if err != nil {
		return err
	}
	if _, err := ledger.Post(ctx, tx, ledger.Entry{Kind: "settlement", Key: fmt.Sprintf("settle:%d", b.ID), BatchID: &b.ID, Lines: lines}); err != nil {
		return err
	}

	for _, r := range s.Orders {
		status := "filled"
		var full int64
		if r.Side == engine.Buy {
			if full, err = engine.QtyForAmount(*byID[r.OrderID].Amount, s.Price); err != nil {
				return err
			}
		}
		switch {
		case r.Units == 0:
			status = "unfilled"
		case (r.Side == engine.Sell && r.Refund > 0) || (r.Side == engine.Buy && r.Units < full):
			status = "partially_filled"
		}
		units, cash := r.Units, r.Cash
		n, err := q.FinishOrder(ctx, db.FinishOrderParams{ID: r.OrderID, Status: status, FilledUnits: &units, Cash: &cash})
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("order %d not in batched state", r.OrderID)
		}
	}
	n, err := q.SetBatchStatus(ctx, db.SetBatchStatusParams{ID: b.ID, OldStatus: b.Status, NewStatus: "settled"})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("batch %d changed state while settling", b.ID)
	}
	return nil
}

// Reconcile compares what we owe users and the house with what the broker
// says it holds, per asset, and records the result.
func (a *App) Reconcile(ctx context.Context) ([]db.InsertReconciliationParams, error) {
	pos, err := a.Broker.Positions(ctx)
	if err != nil {
		return nil, err
	}
	var out []db.InsertReconciliationParams
	err = a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		ours, err := q.OurTotals(ctx)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		add := func(asset string, our int64) error {
			r := db.InsertReconciliationParams{Asset: asset, OurTotal: our, BrokerTotal: pos[asset], Diff: pos[asset] - our, Status: "match"}
			if r.Diff != 0 {
				r.Status = "mismatch"
			}
			out = append(out, r)
			return q.InsertReconciliation(ctx, r)
		}
		for _, o := range ours {
			seen[o.Asset] = true
			if err := add(o.Asset, o.Total); err != nil {
				return err
			}
		}
		for asset := range pos {
			if !seen[asset] && pos[asset] != 0 {
				if err := add(asset, 0); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return out, err
}
