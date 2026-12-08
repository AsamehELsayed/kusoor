package app

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"kusoor/internal/db"
	"kusoor/internal/ledger"
)

// ErrNoHalt: there is no open halt for that asset.
var ErrNoHalt = errors.New("app: no open halt for this asset")

// maxSnapshotTries is how many times a reconciliation re-reads when the
// ledger moved while the broker was being read.
const maxSnapshotTries = 3

// ReconcileResult is everything one reconciliation run found.
type ReconcileResult struct {
	RunID int64
	// Rows has one entry per asset: match, mismatch, in_flight or stale.
	Rows []db.InsertReconciliationParams
	// Halted lists the assets stopped by this run (confirmed mismatches).
	Halted []string
	// Drifted lists accounts whose cached balance differs from their journal.
	Drifted []int64
	// ExecMismatch lists settled batches whose recorded executions differ from
	// the broker lines of their settlement entry.
	ExecMismatch []int64
}

// snapshot is our side of the comparison, read in one repeatable-read
// transaction so its numbers belong to one moment.
type snapshot struct {
	ours     map[string]int64
	inflight map[string]bool
	mark     int64 // newest journal entry id
}

// sameMoment is true when nothing that matters changed between two reads.
// The newest entry id alone is not enough: ids are given out at insert time,
// so an older entry can commit after a newer one without moving the maximum.
// Comparing the totals themselves catches that.
func (s snapshot) sameMoment(o snapshot) bool {
	return s.mark == o.mark && maps.Equal(s.inflight, o.inflight) && maps.Equal(s.ours, o.ours)
}

func (a *App) snapshot(ctx context.Context) (snapshot, error) {
	s := snapshot{ours: map[string]int64{}, inflight: map[string]bool{}}
	tx, err := a.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return s, err
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if s.mark, err = q.JournalWatermark(ctx); err != nil {
		return s, err
	}
	totals, err := q.OurTotals(ctx)
	if err != nil {
		return s, err
	}
	for _, t := range totals {
		s.ours[t.Asset] = t.Total
	}
	tickers, err := q.InFlightTickers(ctx)
	if err != nil {
		return s, err
	}
	for _, t := range tickers {
		s.inflight[t] = true
		s.inflight[ledger.Cash] = true // every batch moves cash
	}
	return s, nil
}

// Reconcile compares what we owe users and the house (from the journal) with
// what the broker says it holds, per asset, and records the result.
//
// Our side and the broker's are read at the same moment or not at all: if a
// posting or a new batch appears while the broker is being read, it tries
// again, and after maxSnapshotTries it records every asset as "stale" rather
// than a difference it cannot trust. An asset with a batch still in flight is
// "in_flight", not a difference. A confirmed mismatch halts the asset.
func (a *App) Reconcile(ctx context.Context) (ReconcileResult, error) {
	var (
		res   ReconcileResult
		snap  snapshot
		pos   map[string]int64
		stale = true
	)
	for try := 0; try < maxSnapshotTries && stale; try++ {
		before, err := a.snapshot(ctx)
		if err != nil {
			return res, err
		}
		if pos, err = a.Broker.Positions(ctx); err != nil {
			return res, err
		}
		after, err := a.snapshot(ctx)
		if err != nil {
			return res, err
		}
		snap, stale = before, !before.sameMoment(after)
	}

	assets := map[string]bool{}
	for k := range snap.ours {
		assets[k] = true
	}
	for k, v := range pos {
		if v != 0 {
			assets[k] = true
		}
	}
	err := a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		if res.RunID, err = q.NextReconciliationRun(ctx); err != nil {
			return err
		}
		for _, asset := range slices.Sorted(maps.Keys(assets)) {
			r := db.InsertReconciliationParams{RunID: res.RunID, Asset: asset, OurTotal: snap.ours[asset], BrokerTotal: pos[asset]}
			diff, ok := checkedSub(r.BrokerTotal, r.OurTotal)
			r.Diff = diff
			switch {
			case stale:
				r.Status = "stale"
			case snap.inflight[asset]:
				r.Status = "in_flight"
			case !ok || r.Diff != 0:
				r.Status = "mismatch" // a difference too big for int64 is still a difference
			default:
				r.Status = "match"
			}
			id, err := q.InsertReconciliation(ctx, r)
			if err != nil {
				return err
			}
			if r.Status == "mismatch" {
				n, err := q.HaltAsset(ctx, db.HaltAssetParams{Asset: asset, ReconciliationID: id})
				if err != nil {
					return err
				}
				if n == 1 { // only a new halt, not one already open
					res.Halted = append(res.Halted, asset)
				}
			}
			res.Rows = append(res.Rows, r)
		}
		if res.Drifted, err = q.DriftedBalances(ctx); err != nil {
			return err
		}
		res.ExecMismatch, err = q.SettlementVsExecutions(ctx)
		return err
	})
	return res, err
}

// ResolveHalt lifts the halt on an asset once a person has found the cause.
// The note is required: it is the record of why the asset was let go.
func (a *App) ResolveHalt(ctx context.Context, asset, note string) error {
	if strings.TrimSpace(asset) == "" || strings.TrimSpace(note) == "" {
		return ErrBadOrder
	}
	return a.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		n, err := q.ResolveHalt(ctx, db.ResolveHaltParams{Asset: asset, Note: &note})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNoHalt
		}
		return nil
	})
}

// OpenHalts lists the assets that are stopped now.
func (a *App) OpenHalts(ctx context.Context) ([]db.OpenHaltsRow, error) {
	return db.New(a.Pool).OpenHalts(ctx)
}

// checkedSub returns a-b, and false if the result does not fit in int64. The
// returned value is then saturated, so the stored diff has the right sign.
func checkedSub(a, b int64) (int64, bool) {
	d := a - b
	if (b < 0 && d < a) || (b > 0 && d > a) {
		if b < 0 {
			return math.MaxInt64, false
		}
		return math.MinInt64, false
	}
	return d, true
}
