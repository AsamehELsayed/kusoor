// Package worker runs the periodic work: close batches, send broker orders,
// reconcile. One Tick is one round; it never panics and never runs forever.
package worker

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"kusoor/internal/app"
)

type Worker struct {
	App         *app.App
	Interval    time.Duration
	TickTimeout time.Duration // the whole round must finish in this time (default 2 minutes)
	Logf        func(format string, args ...any)
}

// TickResult is what one round did.
type TickResult struct {
	Batches   []int64
	Relayed   int
	Reconcile app.ReconcileResult
	Errors    []error
}

func (w *Worker) logf(f string, a ...any) {
	if w.Logf != nil {
		w.Logf(f, a...)
		return
	}
	log.Printf(f, a...)
}

// step runs one stage; a crash in it becomes an error and later stages still run.
func (w *Worker) step(name string, res *TickResult, fn func() error) {
	defer func() {
		if v := recover(); v != nil {
			res.Errors = append(res.Errors, fmt.Errorf("%s: panic: %v", name, v))
		}
	}()
	if err := fn(); err != nil {
		res.Errors = append(res.Errors, fmt.Errorf("%s: %w", name, err))
	}
}

func (w *Worker) Tick(parent context.Context) TickResult {
	var res TickResult
	timeout := w.TickTimeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	w.step("batches", &res, func() (err error) { res.Batches, err = w.App.RunBatches(ctx); return })
	w.step("relay", &res, func() (err error) { res.Relayed, err = w.App.Relay(ctx, 100); return })
	w.step("reconcile", &res, func() (err error) { res.Reconcile, err = w.App.Reconcile(ctx); return })

	if len(res.Batches) > 0 {
		w.logf("closed batches %v", res.Batches)
	}
	for _, r := range res.Reconcile.Rows {
		if r.Status == "mismatch" || r.Status == "stale" {
			w.logf("RECONCILIATION %s %s: ours %d broker %d", strings.ToUpper(r.Status), r.Asset, r.OurTotal, r.BrokerTotal)
		}
	}
	for _, asset := range res.Reconcile.Halted {
		w.logf("ASSET HALTED %s: batching stopped until it is resolved", asset)
	}
	if len(res.Reconcile.Drifted) > 0 || len(res.Reconcile.ExecMismatch) > 0 {
		w.logf("INTEGRITY: drifted accounts %v, execution mismatches %v", res.Reconcile.Drifted, res.Reconcile.ExecMismatch)
	}
	if stuck, err := w.App.Stuck(ctx); err == nil && len(stuck) > 0 {
		w.logf("STUCK: %d broker messages failed too often; in_flight assets cannot be confirmed until they are sent", len(stuck))
	}
	for _, err := range res.Errors {
		w.logf("tick error: %v", err)
	}
	return res
}

// Run ticks every Interval until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	every := w.Interval
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Tick(ctx)
		}
	}
}
