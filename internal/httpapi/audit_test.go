package httpapi

import (
	"context"
	"os"
	"strings"
	"testing"
)

// Tests for what the final audit (M11) found.

// A key the database cannot store must be refused before the broker records
// the deposit, or the broker stays ahead of the ledger and cash is halted.
func TestUnstorableIdempotencyKeyChangesNothing(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	before, _ := e.fake.Positions(context.Background())

	code, out := e.do("POST", "/v1/admin/deposits", adminToken, "bad\xff",
		map[string]any{"user_id": 1, "amount_piastres": 500})
	if code != 400 {
		t.Errorf("deposit: %d %s, want 400", code, out)
	}
	after, _ := e.fake.Positions(context.Background())
	if after["EGP"] != before["EGP"] {
		t.Errorf("the broker recorded %d piastres the ledger did not", after["EGP"]-before["EGP"])
	}
	if code, out := e.do("POST", "/v1/orders", key, "bad\xff", buy(1000)); code != 400 {
		t.Errorf("order: %d %s, want 400", code, out)
	}
}

func TestOrderWithTheOtherSidesFieldIsRefused(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	for name, body := range map[string]string{
		"buy with a quantity": `{"side":"buy","ticker":"COMI","amount_piastres":1000,"qty_units":5}`,
		"sell with an amount": `{"side":"sell","ticker":"COMI","qty_units":5,"amount_piastres":1000}`,
	} {
		if code, out := e.do("POST", "/v1/orders", key, name, body); code != 400 {
			t.Errorf("%s: %d %s, want 400", name, code, out)
		}
	}
}

// A database failure is our fault, not a missing order.
func TestDatabaseFailureIsNotReportedAsMissingOrder(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	rename := func(from, to string) {
		if _, err := e.a.Pool.Exec(context.Background(), "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
			t.Fatal(err)
		}
	}
	rename("orders", "orders_away")
	defer rename("orders_away", "orders")

	if code, out := e.do("GET", "/v1/orders/1", key, "", nil); code != 500 {
		t.Fatalf("%d %s, want 500", code, out)
	}
}

// The repository is public: copying the example settings unchanged must not
// start a server with a known admin token, or one other machines can reach.
func TestExampleSettingsAreNotUsableAsIs(t *testing.T) {
	raw, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(k, "#") {
			values[k] = v
		}
	}
	if len(values["ADMIN_TOKEN"]) >= MinAdminToken {
		t.Errorf("the example admin token would be accepted")
	}
	if err := CheckDemoAddr(values["HTTP_ADDR"]); err != nil {
		t.Errorf("example HTTP_ADDR %q is reachable from other machines", values["HTTP_ADDR"])
	}
}
