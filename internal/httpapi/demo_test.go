package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/testdb"
)

const indexHTML = "<!doctype html><title>demo page</title>"

// demoSite is a built front end in a temp folder, with a secret next to it
// that must never be served.
func demoSite(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	if err := os.MkdirAll(filepath.Join(dist, "assets"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		filepath.Join(dist, "index.html"):       indexHTML,
		filepath.Join(dist, "assets", "app.js"): "console.log(1)",
		filepath.Join(root, "secret.txt"):       "TOP-SECRET",
	} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dist
}

// newDemoEnv runs the server in demo mode, on the limited database role when
// limited is true.
func newDemoEnv(t *testing.T, limited bool) *env {
	t.Helper()
	pool := testdb.Pool(t)
	if limited {
		pool = testdb.AppPool(t)
	}
	fake := broker.NewFake(1, broker.Faults{}, map[string]int64{"COMI": 8015, "FWRY": 1250})
	a := &app.App{Pool: pool, Broker: fake, Prices: fake.Price, MarginBps: 100}
	if err := fake.DepositOnce("house", 100_000_00); err != nil {
		t.Fatal(err)
	}
	if err := a.FundHouse(context.Background(), 100_000_00, "house"); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{App: a, AdminToken: adminToken, Broker: fake,
		Demo: &Demo{Dir: demoSite(t), Tickers: []string{"COMI", "FWRY"}}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &env{t: t, srv: ts, a: a, fake: fake}
}

func (e *env) settleAll() {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.a.RunBatches(ctx); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.a.Relay(ctx, 100); err != nil {
		e.t.Fatal(err)
	}
}

type listedOrder struct {
	ID           int64   `json:"id"`
	UserID       int64   `json:"user_id"`
	Status       string  `json:"status"`
	BatchStatus  *string `json:"batch_status"`
	BrokerStatus *string `json:"broker_status"`
}

func (e *env) listOrders(key string) []listedOrder {
	e.t.Helper()
	code, out := e.do("GET", "/v1/orders", key, "", nil)
	if code != 200 {
		e.t.Fatalf("list orders: %d %s", code, out)
	}
	var got []listedOrder
	if err := json.Unmarshal(out, &got); err != nil || got == nil {
		e.t.Fatalf("orders must be a JSON array, got %s (%v)", out, err)
	}
	return got
}

func TestListOrdersOwnOnly(t *testing.T) {
	e := newEnv(t) // the list is a normal route: it works without demo mode
	k1 := e.userWithMoney(1, 10_000_000)
	k2 := e.userWithMoney(2, 100_000)
	if got := e.listOrders(k1); len(got) != 0 {
		t.Fatalf("new user: %+v", got)
	}
	for i := int64(0); i < 52; i++ {
		if code, out := e.do("POST", "/v1/orders", k1, "o"+itoa(i), buy(1000)); code != 202 {
			t.Fatalf("%d %s", code, out)
		}
	}
	if code, out := e.do("POST", "/v1/orders", k2, "other", buy(1000)); code != 202 {
		t.Fatalf("%d %s", code, out)
	}
	got := e.listOrders(k1)
	if len(got) != 50 {
		t.Fatalf("%d orders, want the limit of 50", len(got))
	}
	for i, o := range got {
		if o.UserID != 1 {
			t.Fatalf("another user's order in the list: %+v", o)
		}
		if i > 0 && o.ID >= got[i-1].ID {
			t.Fatalf("not newest first: %d after %d", o.ID, got[i-1].ID)
		}
		if o.Status != "open" || o.BatchStatus != nil || o.BrokerStatus != nil {
			t.Fatalf("an open order has no batch yet: %+v", o)
		}
	}
}

func TestListOrdersShowsWhereTheOrderIs(t *testing.T) {
	e := newDemoEnv(t, false)
	key := e.userWithMoney(1, 100_000)
	if code, out := e.do("POST", "/v1/orders", key, "o", buy(20_000)); code != 202 {
		t.Fatalf("%d %s", code, out)
	}
	if _, err := e.a.RunBatches(context.Background()); err != nil {
		t.Fatal(err)
	}
	o := e.listOrders(key)[0]
	if o.Status != "batched" || o.BatchStatus == nil || *o.BatchStatus != "sent" || o.BrokerStatus == nil || *o.BrokerStatus != "pending" {
		t.Fatalf("after batching: %+v", o)
	}
	e.settleAll()
	o = e.listOrders(key)[0]
	if o.Status != "filled" || *o.BatchStatus != "settled" || *o.BrokerStatus != "done" {
		t.Fatalf("after settling: %+v", o)
	}
}

func TestListOrdersNeedsKey(t *testing.T) {
	e := newEnv(t)
	if code, _ := e.do("GET", "/v1/orders", "", "", nil); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	if code, _ := e.do("GET", "/v1/orders", adminToken, "", nil); code != 401 {
		t.Fatalf("admin token is not a user key: %d", code)
	}
}

func TestDemoRoutesOffByDefault(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	for path, token := range map[string]string{
		"/": "", "/index.html": "", "/assets/app.js": "",
		"/v1/demo/prices": key, "/v1/admin/demo/batches": adminToken,
	} {
		if code, _ := e.do("GET", path, token, "", nil); code != 404 {
			t.Errorf("%s without demo mode: %d, want 404", path, code)
		}
	}
}

func TestDemoPrices(t *testing.T) {
	e := newDemoEnv(t, false)
	key := e.userWithMoney(1, 100_000)
	if code, _ := e.do("GET", "/v1/demo/prices", "", "", nil); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	code, out := e.do("GET", "/v1/demo/prices", key, "", nil)
	want := `[{"ticker":"COMI","price_piastres":8015},{"ticker":"FWRY","price_piastres":1250}]`
	if code != 200 || strings.TrimSpace(string(out)) != want {
		t.Fatalf("%d %s", code, out)
	}
}

func TestDemoBatchesNeedsAdmin(t *testing.T) {
	e := newDemoEnv(t, false)
	key := e.userWithMoney(1, 100_000)
	if code, _ := e.do("GET", "/v1/admin/demo/batches", "", "", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := e.do("GET", "/v1/admin/demo/batches", key, "", nil); code != 403 {
		t.Fatalf("user key: %d", code)
	}
	code, out := e.do("GET", "/v1/admin/demo/batches", adminToken, "", nil)
	if code != 200 || strings.TrimSpace(string(out)) != "[]" {
		t.Fatalf("no batches yet: %d %s", code, out)
	}
}

type demoBatch struct {
	ID        int64  `json:"id"`
	Ticker    string `json:"ticker"`
	Status    string `json:"status"`
	BuyUnits  int64  `json:"buy_units"`
	SellUnits int64  `json:"sell_units"`
	Orders    []struct {
		UserID int64 `json:"user_id"`
	} `json:"orders"`
	BrokerOrder *struct {
		WholeShares int64 `json:"whole_shares"`
	} `json:"broker_order"`
	Executions []struct {
		Units int64 `json:"units"`
	} `json:"executions"`
	Lines []struct {
		OwnerType string `json:"owner_type"`
		Asset     string `json:"asset"`
		Amount    int64  `json:"amount"`
	} `json:"lines"`
}

func (e *env) demoBatches() []demoBatch {
	e.t.Helper()
	code, out := e.do("GET", "/v1/admin/demo/batches", adminToken, "", nil)
	if code != 200 {
		e.t.Fatalf("batches: %d %s", code, out)
	}
	var got []demoBatch
	if err := json.Unmarshal(out, &got); err != nil {
		e.t.Fatalf("%v: %s", err, out)
	}
	return got
}

func TestDemoBatchEntrySumsZero(t *testing.T) {
	e := newDemoEnv(t, false)
	k1 := e.userWithMoney(1, 10_000_000)
	for i := int64(0); i < 2; i++ { // two batches, newest first
		if code, out := e.do("POST", "/v1/orders", k1, "o"+itoa(i), buy(100_000)); code != 202 {
			t.Fatalf("%d %s", code, out)
		}
		e.settleAll()
	}
	got := e.demoBatches()
	if len(got) != 2 || got[0].ID <= got[1].ID {
		t.Fatalf("want two batches newest first: %+v", got)
	}
	for _, b := range got {
		if b.Status != "settled" || b.Ticker != "COMI" || b.BuyUnits <= 0 || len(b.Orders) != 1 ||
			b.BrokerOrder == nil || b.BrokerOrder.WholeShares <= 0 || len(b.Executions) == 0 || len(b.Lines) == 0 {
			t.Fatalf("incomplete batch: %+v", b)
		}
		sums := map[string]int64{}
		for _, l := range b.Lines {
			sums[l.Asset] += l.Amount
		}
		if len(sums) != 2 || sums["EGP"] != 0 || sums["COMI"] != 0 {
			t.Fatalf("batch %d entry does not balance: %v", b.ID, sums)
		}
	}
}

// fingerprint changes if any row of any table changes.
func (e *env) fingerprint() string {
	e.t.Helper()
	var all []string
	for _, table := range []string{"accounts", "balances", "journal_entries", "journal_lines", "orders", "batches",
		"broker_orders", "executions", "outbox", "reconciliations", "halted_assets", "api_keys"} {
		var h string
		// The table names are the constants above.
		q := "SELECT md5(coalesce(string_agg(t::text, '|' ORDER BY t::text), '')) FROM " + table + " t"
		if err := e.a.Pool.QueryRow(context.Background(), q).Scan(&h); err != nil {
			e.t.Fatal(err)
		}
		all = append(all, h)
	}
	return strings.Join(all, ",")
}

func TestDemoReadsChangeNothing(t *testing.T) {
	e := newDemoEnv(t, false)
	key := e.userWithMoney(1, 100_000)
	e.do("POST", "/v1/orders", key, "a", buy(20_000))
	e.settleAll()
	e.do("POST", "/v1/orders", key, "b", buy(20_000)) // left open
	before := e.fingerprint()
	e.listOrders(key)
	e.demoBatches()
	e.do("GET", "/v1/demo/prices", key, "", nil)
	e.do("GET", "/", "", "", nil)
	if after := e.fingerprint(); after != before {
		t.Fatalf("a read changed the database:\n%s\n%s", before, after)
	}
}

func TestDemoReadsAsAppRole(t *testing.T) {
	e := newDemoEnv(t, true)
	key := e.userWithMoney(1, 100_000)
	if code, out := e.do("POST", "/v1/orders", key, "a", buy(20_000)); code != 202 {
		t.Fatalf("%d %s", code, out)
	}
	e.settleAll()
	if got := e.listOrders(key); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	if got := e.demoBatches(); len(got) != 1 || len(got[0].Lines) == 0 {
		t.Fatalf("%+v", got)
	}
}

func TestDemoModeRefusesPublicAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8080"} {
		if err := CheckDemoAddr(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{":8080", "0.0.0.0:8080", "[::]:8080", "192.168.1.5:8080", "example.com:8080", "127.0.0.1", ""} {
		if err := CheckDemoAddr(bad); err == nil {
			t.Errorf("%q accepted: the admin token would be reachable from the network", bad)
		}
	}
}

func TestDemoStaticNoTraversal(t *testing.T) {
	s, err := New(Config{App: &app.App{}, AdminToken: adminToken, Demo: &Demo{Dir: demoSite(t)}})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.URL.Path = path // keep the dots: do not let the test client clean them
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := get("/")
	if rec.Code != 200 || rec.Body.String() != indexHTML {
		t.Fatalf("page: %d %q", rec.Code, rec.Body.String())
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") ||
		strings.Contains(csp, "unsafe") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers: %v", rec.Header())
	}
	if rec := get("/assets/app.js"); rec.Code != 200 {
		t.Fatalf("asset: %d", rec.Code)
	}
	for _, p := range []string{"/../secret.txt", "/assets/../../secret.txt", `/..\secret.txt`, "/assets/", "/assets", "/nope"} {
		rec := get(p)
		body := rec.Body.String()
		if rec.Code == 200 || strings.Contains(body, "TOP-SECRET") || strings.Contains(body, "app.js") {
			t.Errorf("%s: %d %q", p, rec.Code, body)
		}
	}
}

func TestDemoNeedsAFolder(t *testing.T) {
	if _, err := New(Config{App: &app.App{}, AdminToken: adminToken, Demo: &Demo{Dir: filepath.Join(t.TempDir(), "missing")}}); err == nil {
		t.Fatal("demo mode without a built page must fail at start, not serve nothing")
	}
}
