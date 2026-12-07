package sim

import (
	"context"
	"strings"
	"testing"

	"kusoor/internal/testdb"
)

func small(sc Scenario) Scenario {
	sc.Rounds = min(sc.Rounds, 6)
	if sc.OutageTo > sc.OutageFrom {
		sc.OutageFrom, sc.OutageTo = 2, 4
	}
	return sc
}

// Every scenario, a few seeds, every invariant after every round.
func TestSimScenariosShort(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := context.Background()
	for _, sc := range Scenarios() {
		for _, seed := range []uint64{1, 2} {
			res, err := Run(ctx, pool, small(sc), seed)
			if err != nil {
				t.Fatalf("%s seed %d: %v", sc.Name, seed, err)
			}
			for _, v := range res.Violations {
				t.Errorf("%s seed %d round %d: %s: %s", sc.Name, seed, v.Round, v.Check, v.Detail)
			}
			if res.Placed == 0 || res.Batches == 0 {
				t.Errorf("%s seed %d did nothing: %+v", sc.Name, seed, res)
			}
		}
	}
}

// The same seed gives the same end state, so any failure can be replayed.
func TestSimDeterministic(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := context.Background()
	for _, name := range []string{"faulty", "outage", "crash", "mixed"} {
		sc, _ := Find(name)
		sc = small(sc)
		a, err := Run(ctx, pool, sc, 7)
		if err != nil {
			t.Fatal(err)
		}
		b, err := Run(ctx, pool, sc, 7)
		if err != nil {
			t.Fatal(err)
		}
		if a.Fingerprint != b.Fingerprint {
			t.Errorf("%s: seed 7 gave %s then %s", name, a.Fingerprint, b.Fingerprint)
		}
		c, err := Run(ctx, pool, sc, 8)
		if err != nil {
			t.Fatal(err)
		}
		if c.Fingerprint == a.Fingerprint {
			t.Errorf("%s: seeds 7 and 8 gave the same end state; the seed is not used", name)
		}
	}
}

// The checker itself must work: each kind of damage, done inside a
// transaction that is rolled back, has to be caught by the right check.
func TestInvariantsCatchCorruption(t *testing.T) {
	pool := testdb.Pool(t)
	ctx := context.Background()
	sc, _ := Find("calm")
	sc.Users, sc.Rounds = 8, 4
	r, err := run(ctx, pool, sc, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.res.Violations) > 0 {
		t.Fatalf("clean run has violations: %+v", r.res.Violations)
	}

	cases := []struct {
		want   string
		damage []string
		before func(*Checker)
		after  func(*Checker)
	}{
		{want: "SumZero", damage: []string{
			`ALTER TABLE journal_lines DISABLE TRIGGER journal_lines_balanced`,
			`INSERT INTO journal_lines (entry_id, account_id, asset, amount)
			 SELECT entry_id, account_id, asset, 1 FROM journal_lines ORDER BY id LIMIT 1`}},
		{want: "Immutable", damage: []string{
			`ALTER TABLE journal_lines DISABLE TRIGGER journal_lines_append_only`,
			`UPDATE journal_lines SET amount = amount * 2 WHERE id = (SELECT min(id) FROM journal_lines)`}},
		{want: "NonNegative", damage: []string{
			`DO $$ DECLARE c text; BEGIN
			   SELECT conname INTO c FROM pg_constraint WHERE conrelid = 'balances'::regclass
			   AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%available >= 0%';
			   EXECUTE format('ALTER TABLE balances DROP CONSTRAINT %I', c); END $$`,
			`UPDATE balances SET available = -1 WHERE account_id =
			 (SELECT min(a.id) FROM accounts a WHERE a.owner_type = 'user')`}},
		{want: "CacheMatchesJournal", damage: []string{
			`UPDATE balances SET available = available + 1 WHERE account_id =
			 (SELECT min(a.id) FROM accounts a WHERE a.owner_type = 'user')`}},
		{want: "NoDoubleExec", damage: []string{
			`INSERT INTO executions (broker_order_id, broker_exec_id, units, cost)
			 SELECT broker_order_id, 'NOT-FROM-BROKER', units, cost FROM executions ORDER BY id LIMIT 1`}},
		{want: "BrokerMatch",
			before: func(*Checker) { r.fake.Hold("COMI", 1) },
			after:  func(*Checker) { r.fake.Hold("COMI", -1) }},
		{want: "Deposits", before: func(c *Checker) { c.Deposited++ }},
		{want: "Drained", damage: []string{`INSERT INTO outbox (topic, payload) VALUES ('broker_order', '{}')`}},
		{want: "NoHalt", damage: []string{
			`INSERT INTO reconciliations (run_id, asset, our_total, broker_total, diff, status)
			 SELECT max(run_id), 'COMI', 1, 0, 1, 'mismatch' FROM reconciliations`}},
		{want: "LastReconcile", damage: []string{
			`INSERT INTO reconciliations (run_id, asset, our_total, broker_total, diff, status)
			 SELECT max(run_id), 'FWRY', 1, 0, 1, 'mismatch' FROM reconciliations`}},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			c := *r.chk // a copy: its fingerprint must not learn the damage
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			for _, stmt := range tc.damage {
				if _, err := tx.Exec(ctx, stmt); err != nil {
					t.Fatalf("damage %q: %v", stmt, err)
				}
			}
			if tc.before != nil {
				tc.before(&c)
			}
			if tc.after != nil {
				defer tc.after(&c)
			}
			vs, err := c.Final(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, v := range vs {
				if v.Check == tc.want {
					return
				}
				got = append(got, v.Check+": "+v.Detail)
			}
			t.Errorf("damage not caught by %s; checks said: %s", tc.want, strings.Join(got, " | "))
		})
	}

	// And the clean state is still clean.
	vs, err := r.chk.Final(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) > 0 {
		t.Errorf("clean state reported: %+v", vs)
	}
}
