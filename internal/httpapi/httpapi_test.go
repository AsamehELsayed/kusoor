package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/testdb"
)

const adminToken = "admin-token-for-tests-0123456789abcdef"

type env struct {
	t    *testing.T
	srv  *httptest.Server
	a    *app.App
	fake *broker.Fake
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := testdb.Pool(t)
	fake := broker.NewFake(1, broker.Faults{}, map[string]int64{"COMI": 8015, "FWRY": 1250})
	a := &app.App{Pool: pool, Broker: fake, Prices: fake.Price, MarginBps: 100}
	s, err := New(Config{App: a, AdminToken: adminToken, Broker: fake, MaxBody: 4096})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &env{t: t, srv: ts, a: a, fake: fake}
}

func (e *env) do(method, path, token, idem string, body any) (int, []byte) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// userWithMoney makes a user, a key and a confirmed deposit.
func (e *env) userWithMoney(user, piastres int64) string {
	e.t.Helper()
	code, out := e.do("POST", "/v1/admin/users/"+itoa(user)+"/keys", adminToken, "", nil)
	if code != 201 {
		e.t.Fatalf("create key: %d %s", code, out)
	}
	var k struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(out, &k)
	if code, out := e.do("POST", "/v1/admin/deposits", adminToken, "dep-"+itoa(user),
		map[string]any{"user_id": user, "amount_piastres": piastres}); code != 201 {
		e.t.Fatalf("deposit: %d %s", code, out)
	}
	return k.Key
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func buy(amount int64) map[string]any {
	return map[string]any{"side": "buy", "ticker": "COMI", "amount_piastres": amount}
}

func TestOrdersNeedAValidKey(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	if code, _ := e.do("POST", "/v1/orders", "", "k1", buy(1000)); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	if code, _ := e.do("POST", "/v1/orders", "ksr_"+strings.Repeat("A", 43), "k1", buy(1000)); code != 401 {
		t.Fatalf("wrong key: %d", code)
	}
	if code, out := e.do("POST", "/v1/orders", key, "k1", buy(1000)); code != 202 {
		t.Fatalf("good key: %d %s", code, out)
	}
	if code, _ := e.do("POST", "/v1/admin/users/1/keys", "", "", nil); code != 401 {
		t.Fatalf("admin without credentials: %d", code)
	}
}

func TestRevokedKeyStopsWorking(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	if code, _ := e.do("DELETE", "/v1/admin/keys/1", adminToken, "", nil); code != 204 {
		t.Fatalf("revoke: %d", code)
	}
	if code, _ := e.do("GET", "/v1/balances", key, "", nil); code != 401 {
		t.Fatalf("revoked key: %d", code)
	}
	if code, _ := e.do("DELETE", "/v1/admin/keys/1", adminToken, "", nil); code != 404 {
		t.Fatalf("second revoke: %d", code)
	}
}

func TestNobodyCanActAsAnotherUser(t *testing.T) {
	e := newEnv(t)
	k1 := e.userWithMoney(1, 100_000)
	k2 := e.userWithMoney(2, 100_000)
	code, out := e.do("POST", "/v1/orders", k1, "o1", buy(5000))
	if code != 202 {
		t.Fatalf("%d %s", code, out)
	}
	var o struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(out, &o)
	path := "/v1/orders/" + itoa(o.ID)
	if code, _ := e.do("GET", path, k1, "", nil); code != 200 {
		t.Fatalf("own order: %d", code)
	}
	if code, _ := e.do("GET", path, k2, "", nil); code != 404 {
		t.Fatalf("someone else's order must look missing, got %d", code)
	}
	// A user_id in the body is not accepted at all.
	body := `{"user_id":2,"side":"buy","ticker":"COMI","amount_piastres":1000}`
	if code, _ := e.do("POST", "/v1/orders", k1, "o2", body); code != 400 {
		t.Fatalf("user_id in body: %d", code)
	}
}

func TestAdminRoutesRefuseUserKeysAndTheFundingRouteCreatesNothingForThem(t *testing.T) {
	e := newEnv(t)
	k1 := e.userWithMoney(1, 100_000)
	for _, r := range [][2]string{{"POST", "/v1/admin/deposits"}, {"GET", "/v1/admin/halts"}, {"POST", "/v1/admin/users/1/keys"}, {"DELETE", "/v1/admin/keys/1"}, {"POST", "/v1/admin/halts/COMI/resolve"}} {
		if code, _ := e.do(r[0], r[1], k1, "x", map[string]any{"user_id": 1, "amount_piastres": 999, "note": "n"}); code != 403 {
			t.Errorf("%s %s with a user key: %d, want 403", r[0], r[1], code)
		}
	}
	var n int
	_ = e.a.Pool.QueryRow(context.Background(), `SELECT count(*) FROM journal_entries WHERE kind = 'deposit'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d deposits, want only the one made by the admin", n)
	}
}

func TestInputIsChecked(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	cases := []struct {
		name string
		path string
		idem string
		body any
		want int
	}{
		{"missing idempotency key", "/v1/orders", "", buy(1000), 400},
		{"key too long", "/v1/orders", strings.Repeat("k", 101), buy(1000), 400},
		{"unknown field", "/v1/orders", "a", `{"side":"buy","ticker":"COMI","amount_piastres":1000,"x":1}`, 400},
		{"two json values", "/v1/orders", "b", `{"side":"buy","ticker":"COMI","amount_piastres":1000}{}`, 400},
		{"not json", "/v1/orders", "c", `nope`, 400},
		{"negative amount", "/v1/orders", "d", buy(-5), 400},
		{"unknown ticker", "/v1/orders", "e", map[string]any{"side": "buy", "ticker": "NOPE", "amount_piastres": 1000}, 422},
		{"too big a body", "/v1/orders", "f", `{"side":"buy","ticker":"COMI","pad":"` + strings.Repeat("a", 5000) + `"}`, 413},
		{"insufficient balance", "/v1/orders", "g", buy(10_000_000), 422},
	}
	for _, c := range cases {
		if code, out := e.do("POST", c.path, key, c.idem, c.body); code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, code, out, c.want)
		}
	}
	if code, _ := e.do("GET", "/v1/orders/abc", key, "", nil); code != 400 {
		t.Errorf("non-numeric id: %d", code)
	}
	if code, _ := e.do("GET", "/v1/orders/999999", key, "", nil); code != 404 {
		t.Errorf("missing order: %d", code)
	}
}

func TestRetriedOrderIsOneOrderAndAConflictIs409(t *testing.T) {
	e := newEnv(t)
	key := e.userWithMoney(1, 100_000)
	c1, o1 := e.do("POST", "/v1/orders", key, "same", buy(20_000))
	c2, o2 := e.do("POST", "/v1/orders", key, "same", buy(20_000))
	if c1 != 202 || c2 != 202 || !bytes.Equal(o1, o2) {
		t.Fatalf("retry: %d %d\n%s\n%s", c1, c2, o1, o2)
	}
	if code, _ := e.do("POST", "/v1/orders", key, "same", buy(30_000)); code != 409 {
		t.Fatalf("same key other data: %d", code)
	}
	code, out := e.do("GET", "/v1/balances", key, "", nil)
	if code != 200 || !strings.Contains(string(out), `"reserved":20000`) {
		t.Fatalf("balances %d %s", code, out)
	}
}

// A repeated confirmation must not credit the broker twice, or reconciliation
// would find a difference and halt everything.
func TestDepositRetryDoesNotDoubleCountAndReconciles(t *testing.T) {
	e := newEnv(t)
	e.userWithMoney(1, 100_000)
	for i := 0; i < 2; i++ {
		if code, _ := e.do("POST", "/v1/admin/deposits", adminToken, "dep-1", map[string]any{"user_id": 1, "amount_piastres": 100_000}); code != 201 {
			t.Fatalf("retry %d: %d", i, code)
		}
	}
	if code, _ := e.do("POST", "/v1/admin/deposits", adminToken, "dep-1", map[string]any{"user_id": 1, "amount_piastres": 100_001}); code != 409 {
		t.Fatalf("other amount: %d", code)
	}
	res, err := e.a.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Rows {
		if r.Status != "match" {
			t.Fatalf("%s is %s: ours %d broker %d", r.Asset, r.Status, r.OurTotal, r.BrokerTotal)
		}
	}
	if code, _ := e.do("POST", "/v1/admin/deposits", adminToken, "z", map[string]any{"user_id": 1, "amount_piastres": 0}); code != 400 {
		t.Fatalf("zero deposit: %d", code)
	}
}

func TestHaltsCanBeListedAndResolvedWithANote(t *testing.T) {
	e := newEnv(t)
	e.userWithMoney(1, 100_000)
	e.fake.Hold("COMI", 1_000_000)
	if _, err := e.a.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	code, out := e.do("GET", "/v1/admin/halts", adminToken, "", nil)
	if code != 200 || !strings.Contains(string(out), "COMI") {
		t.Fatalf("list: %d %s", code, out)
	}
	if code, _ := e.do("POST", "/v1/admin/halts/COMI/resolve", adminToken, "", map[string]any{"note": " "}); code != 400 {
		t.Fatalf("no note: %d", code)
	}
	if code, _ := e.do("POST", "/v1/admin/halts/FWRY/resolve", adminToken, "", map[string]any{"note": "x"}); code != 404 {
		t.Fatalf("not halted: %d", code)
	}
	if code, _ := e.do("POST", "/v1/admin/halts/COMI/resolve", adminToken, "", map[string]any{"note": "test fill"}); code != 204 {
		t.Fatalf("resolve: %d", code)
	}
}

func TestPanicIsAnErrorNotACrashAndHeadersAreSet(t *testing.T) {
	a := &app.App{}
	s, err := New(Config{App: a, AdminToken: adminToken, MaxBody: 100})
	if err != nil {
		t.Fatal(err)
	}
	h := s.recoverMW(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("panic response: %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Code != 200 {
		t.Fatalf("healthz: %d %v", rec.Code, rec.Header())
	}
}

func TestConfigIsSafeByDefault(t *testing.T) {
	if _, err := New(Config{App: &app.App{}, AdminToken: "short"}); err == nil {
		t.Fatal("a short admin token must be refused")
	}
	s, _ := New(Config{App: &app.App{}, AdminToken: adminToken})
	srv := s.HTTPServer(":0")
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 {
		t.Fatalf("missing server limits: %+v", srv)
	}
	if !adminEqual("abc", "abc") || adminEqual("abc", "abd") || adminEqual("", "") {
		t.Fatal("adminEqual is wrong")
	}
	_ = time.Second
}
