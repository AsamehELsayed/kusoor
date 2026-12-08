// Package main runs the HTTP API and the batch worker in one process. They
// share the in-memory fake broker, so for this simulation they live together;
// the code is split into two packages so a real broker lets them separate.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/httpapi"
	"kusoor/internal/worker"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := pgxpool.ParseConfig(mustEnv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	// Run as the limited role, so even a bug cannot rewrite the journal.
	if role := envOr("DB_APP_ROLE", "kusoor_app"); role != "none" {
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize())
			return err
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()

	fake := broker.NewFake(42, broker.Faults{Partial: 0.1, Timeout: 0.05, Duplicate: 0.1},
		map[string]int64{"COMI": 8015, "FWRY": 1250, "TMGH": 6230})
	a := &app.App{Pool: pool, Broker: fake, Prices: fake.Price, MarginBps: 100}
	if err := fake.DepositOnce("initial", 100_000_00); err != nil {
		log.Fatal(err)
	}
	if err := a.FundHouse(ctx, 100_000_00, "initial"); err != nil {
		log.Fatal(err)
	}

	interval, err := time.ParseDuration(envOr("BATCH_INTERVAL", "60s"))
	if err != nil {
		log.Fatal(err)
	}
	go (&worker.Worker{App: a, Interval: interval}).Run(ctx)

	// This computer only unless asked: there is no TLS and no rate limit.
	addr := envOr("HTTP_ADDR", "127.0.0.1:8080")
	cfgAPI := httpapi.Config{App: a, AdminToken: mustEnv("ADMIN_TOKEN"), Broker: fake}
	if os.Getenv("DEMO_MODE") == "1" {
		if err := httpapi.CheckDemoAddr(addr); err != nil {
			log.Fatal(err)
		}
		cfgAPI.Demo = &httpapi.Demo{Dir: envOr("WEB_DIR", "web/dist"), Tickers: []string{"COMI", "FWRY", "TMGH"}}
	}
	api, err := httpapi.New(cfgAPI)
	if err != nil {
		log.Fatal(err)
	}
	srv := api.HTTPServer(addr)
	// ListenAndServe returns as soon as Shutdown starts, so main waits on this
	// for the requests still running to finish.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Printf("kusoor listening on %s, batching every %s", srv.Addr, interval)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-stopped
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
