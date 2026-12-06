// Package main runs the HTTP API and the batch worker in one process.
// They share the in-memory fake broker, so for this simulation they must live
// together; against a real broker they could be split.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/db"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	pool, err := pgxpool.New(ctx, mustEnv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	fake := broker.NewFake(42, broker.Faults{Partial: 0.1, Timeout: 0.05, Duplicate: 0.1},
		map[string]int64{"COMI": 8015, "FWRY": 1250, "TMGH": 6230})
	a := &app.App{Pool: pool, Broker: fake, Prices: fake.Price, MarginBps: 100}
	if err := a.FundHouse(ctx, 100_000_00, "initial"); err != nil {
		log.Fatal(err)
	}
	fake.Deposit(100_000_00)

	interval, err := time.ParseDuration(envOr("BATCH_INTERVAL", "60s"))
	if err != nil {
		log.Fatal(err)
	}
	go worker(ctx, a, interval)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("POST /v1/deposits", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			UserID int64 `json:"user_id"`
			Amount int64 `json:"amount_piastres"`
		}
		key := r.Header.Get("Idempotency-Key")
		if json.NewDecoder(r.Body).Decode(&in) != nil || key == "" {
			http.Error(w, "need JSON body and Idempotency-Key header", http.StatusBadRequest)
			return
		}
		if err := a.Deposit(r.Context(), in.UserID, in.Amount, key); err != nil {
			writeErr(w, err)
			return
		}
		fake.Deposit(in.Amount) // the money arrives at the broker too
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /v1/orders", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			UserID int64  `json:"user_id"`
			Side   string `json:"side"`
			Ticker string `json:"ticker"`
			Amount int64  `json:"amount_piastres"` // buy
			Qty    int64  `json:"qty_units"`       // sell
		}
		key := r.Header.Get("Idempotency-Key")
		if json.NewDecoder(r.Body).Decode(&in) != nil || key == "" {
			http.Error(w, "need JSON body and Idempotency-Key header", http.StatusBadRequest)
			return
		}
		n := in.Amount
		if in.Side == "sell" {
			n = in.Qty
		}
		o, err := a.PlaceOrder(r.Context(), in.UserID, key, engine.Side(in.Side), in.Ticker, n)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, o)
	})
	mux.HandleFunc("GET /v1/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		o, err := db.New(pool).GetOrder(r.Context(), id)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, o)
	})

	srv := &http.Server{Addr: envOr("HTTP_ADDR", ":8080"), Handler: mux}
	go func() { <-ctx.Done(); srv.Shutdown(context.Background()) }()
	log.Printf("kusoor listening on %s, batching every %s", srv.Addr, interval)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func worker(ctx context.Context, a *app.App, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if ids, err := a.RunBatches(ctx); err != nil {
			log.Printf("batches: %v", err)
		} else if len(ids) > 0 {
			log.Printf("closed batches %v", ids)
		}
		if _, err := a.Relay(ctx, 100); err != nil {
			log.Printf("relay: %v", err)
		}
		res, err := a.Reconcile(ctx)
		if err != nil {
			log.Printf("reconcile: %v", err)
		}
		for _, r := range res.Rows {
			if r.Status == "mismatch" || r.Status == "stale" {
				log.Printf("RECONCILIATION %s %s: ours %d broker %d", strings.ToUpper(r.Status), r.Asset, r.OurTotal, r.BrokerTotal)
			}
		}
		if stuck, err := a.Stuck(ctx); err == nil && len(stuck) > 0 {
			log.Printf("STUCK: %d broker messages failed too often; in_flight assets cannot be confirmed until they are sent", len(stuck))
		}
		for _, asset := range res.Halted {
			log.Printf("ASSET HALTED %s: batching stopped until ResolveHalt", asset)
		}
		if len(res.Drifted) > 0 || len(res.ExecMismatch) > 0 {
			log.Printf("INTEGRITY: drifted accounts %v, execution mismatches %v", res.Drifted, res.ExecMismatch)
		}
	}
}

func writeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ledger.ErrInsufficient):
		http.Error(w, "insufficient balance", http.StatusUnprocessableEntity)
	case errors.Is(err, app.ErrBadOrder):
		http.Error(w, "invalid order", http.StatusBadRequest)
	case errors.Is(err, pgx.ErrNoRows):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		log.Printf("error: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("%s is not set", k)
	}
	return v
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
