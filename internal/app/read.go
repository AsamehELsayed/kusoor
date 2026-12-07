package app

import (
	"context"

	"github.com/jackc/pgx/v5"

	"kusoor/internal/db"
)

// OrderView is an order plus how far its batch has got. Both statuses are nil
// while the order is still waiting for a batch; BrokerStatus stays nil when
// the batch netted inside and nothing went to the broker.
type OrderView struct {
	db.Order
	BatchStatus  *string `json:"batch_status"`
	BrokerStatus *string `json:"broker_status"`
}

// UserOrders lists a user's latest orders, newest first.
func (a *App) UserOrders(ctx context.Context, userID int64) ([]OrderView, error) {
	rows, err := db.New(a.Pool).ListUserOrders(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]OrderView, 0, len(rows))
	for _, r := range rows {
		out = append(out, OrderView{Order: r.Order, BatchStatus: r.BatchStatus, BrokerStatus: r.BrokerStatus})
	}
	return out, nil
}

// BatchView is everything that happened to one batch.
type BatchView struct {
	db.Batch
	Orders      []db.Order                        `json:"orders"`
	BrokerOrder *db.BrokerOrder                   `json:"broker_order"`
	Executions  []db.ExecutionsForBatchesRow      `json:"executions"`
	Lines       []db.SettlementLinesForBatchesRow `json:"lines"` // the settlement entry
}

// RecentBatches reads the latest batches with their orders, broker side and
// journal lines. It runs in a read-only snapshot: the database itself refuses
// any write, and the parts shown together belong to the same moment.
func (a *App) RecentBatches(ctx context.Context) ([]BatchView, error) {
	out := []BatchView{}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, a.Pool, opts, func(tx pgx.Tx) error {
		q := db.New(tx)
		batches, err := q.RecentBatches(ctx)
		if err != nil || len(batches) == 0 {
			return err
		}
		ids := make([]int64, len(batches))
		at := make(map[int64]*BatchView, len(batches))
		out = make([]BatchView, len(batches))
		for i, b := range batches {
			ids[i] = b.ID
			out[i] = BatchView{Batch: b, Orders: []db.Order{}, Executions: []db.ExecutionsForBatchesRow{}, Lines: []db.SettlementLinesForBatchesRow{}}
			at[b.ID] = &out[i]
		}
		orders, err := q.OrdersForBatches(ctx, ids)
		if err != nil {
			return err
		}
		for _, o := range orders {
			v := at[*o.BatchID]
			v.Orders = append(v.Orders, o)
		}
		brokerOrders, err := q.BrokerOrdersForBatches(ctx, ids)
		if err != nil {
			return err
		}
		for _, bo := range brokerOrders {
			at[bo.BatchID].BrokerOrder = &bo
		}
		execs, err := q.ExecutionsForBatches(ctx, ids)
		if err != nil {
			return err
		}
		for _, e := range execs {
			v := at[e.BatchID]
			v.Executions = append(v.Executions, e)
		}
		lines, err := q.SettlementLinesForBatches(ctx, ids)
		if err != nil {
			return err
		}
		for _, l := range lines {
			v := at[*l.BatchID]
			v.Lines = append(v.Lines, l)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
