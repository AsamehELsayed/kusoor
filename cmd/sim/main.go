// Command sim runs the whole system under load and faults and writes what it
// found. It EMPTIES the database it is given, so it refuses to start without
// -wipe.
//
//	go run ./cmd/sim -wipe -scenarios all -seeds 20 -out docs/reports/m9
//	go run ./cmd/sim -wipe -load 1000,10000 -out docs/reports/m9
//	go run ./cmd/sim -http http://localhost:8080        (the API must be running)
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"kusoor/internal/sim"
)

const lockKey = 727001 // the same lock the tests take, so they never run together

func main() {
	var (
		scenarios = flag.String("scenarios", "", "comma-separated names, or all")
		seeds     = flag.Int("seeds", 20, "seeds per scenario")
		first     = flag.Int("first", 1, "first seed, to replay one seed: -first 13 -seeds 1")
		load      = flag.String("load", "", "comma-separated order counts for the load test, e.g. 100,1000,10000")
		clients   = flag.Int("clients", 8, "concurrent clients in the load test")
		out       = flag.String("out", "", "directory for the JSON results")
		wipe      = flag.Bool("wipe", false, "allow emptying the database (required)")
		httpBase  = flag.String("http", "", "run the tour against a running API at this address")
	)
	flag.Parse()
	ctx := context.Background()
	if *seeds < 1 || *seeds > 10_000 || *first < 1 || *first > 1_000_000 {
		log.Fatal("-seeds must be 1..10000 and -first 1..1000000")
	}

	if *httpBase != "" {
		if err := tour(ctx, *httpBase, os.Getenv("ADMIN_TOKEN"), os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if !*wipe {
		log.Fatal("sim empties every table of DATABASE_URL; pass -wipe to confirm")
	}
	cfg, err := pgxpool.ParseConfig(mustEnv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["application_name"] = "kusoor-sim"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	// Wiping a database the API or anything else is using would destroy its
	// data and make the checks see writes that are not ours: refuse.
	var others int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid() AND application_name <> 'kusoor-sim'`).Scan(&others); err != nil {
		log.Fatal(err)
	}
	if others > 0 {
		log.Fatalf("%d other connections use this database (is the API running?); stop them first", others)
	}
	lock, err := pool.Acquire(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := lock.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		log.Fatal(err)
	}
	defer lock.Release()

	failed := false
	if *scenarios != "" {
		failed = runScenarios(ctx, pool, *scenarios, *first, *seeds, *out) || failed
	}
	if *load != "" {
		failed = runLoad(ctx, pool, *load, *clients, *out) || failed
	}
	if failed {
		os.Exit(1)
	}
}

func runScenarios(ctx context.Context, pool *pgxpool.Pool, names string, first, seeds int, out string) (failed bool) {
	var list []sim.Scenario
	if names == "all" {
		list = sim.Scenarios()
	} else {
		for _, n := range strings.Split(names, ",") {
			sc, ok := sim.Find(strings.TrimSpace(n))
			if !ok {
				log.Fatalf("unknown scenario %q", n)
			}
			list = append(list, sc)
		}
	}
	for _, sc := range list {
		var results []sim.Result
		for i := range seeds {
			seed := uint64(first + i) // #nosec G115 -- first and seeds are checked to be small and positive in main
			res, err := sim.Run(ctx, pool, sc, seed)
			if err != nil {
				log.Fatalf("%s seed %d: %v", sc.Name, seed, err)
			}
			// Replay: a scenario without goroutine races must end the same way.
			replay := "-"
			if !sc.Concurrent() && i == 0 {
				again, err := sim.Run(ctx, pool, sc, seed)
				if err != nil {
					log.Fatalf("%s replay: %v", sc.Name, err)
				}
				replay = "same"
				if again.Fingerprint != res.Fingerprint {
					replay = "DIFFERENT"
					failed = true
				}
			}
			status := "ok"
			if !res.OK() {
				status = fmt.Sprintf("%d VIOLATIONS", len(res.Violations))
				failed = true
			}
			fmt.Printf("%-12s seed %2d  %-14s placed %4d  batches %3d  execs %4d  paid>=%dbps below-margin %d  calls %v  replay %s  %.0fms\n",
				sc.Name, seed, status, res.Placed, res.Batches, res.Executions, res.BuyerPaidMinBps, res.BuysBelowMargin, res.BrokerCalls, replay, res.Timing.TotalMs)
			for _, v := range res.Violations {
				fmt.Printf("    round %d %s: %s\n", v.Round, v.Check, v.Detail)
			}
			results = append(results, res)
		}
		write(out, "sim-"+sc.Name+".json", map[string]any{"scenario": sc, "results": results})
	}
	return failed
}

func runLoad(ctx context.Context, pool *pgxpool.Pool, counts string, clients int, out string) (failed bool) {
	var all []sim.LoadResult
	for _, c := range strings.Split(counts, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(c))
		if err != nil {
			log.Fatal(err)
		}
		res, err := sim.Load(ctx, pool, n, clients, 1)
		if err != nil {
			log.Fatalf("load %d: %v", n, err)
		}
		fmt.Printf("load %6d orders, %d clients: %.0f orders/s, %.0f placed/s (p50 %.1fms p95 %.1fms), batch %.0fms, relay %.0fms, reconcile %.0fms, violations %d\n",
			n, clients, res.OrdersPerSec, res.PlacedPerSec, res.PlaceP50Ms, res.PlaceP95Ms, res.BatchMs, res.RelayMs, res.ReconcileMs, len(res.Violations))
		if len(res.Violations) > 0 {
			failed = true
		}
		all = append(all, res)
	}
	write(out, "load.json", all)
	return failed
}

func write(dir, name string, v any) {
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal(err)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Fatalf("%s is not set", k)
	}
	return v
}
