package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// tour drives the running API like a customer would and checks each answer.
// It uses fresh user ids based on the clock, so it can run against a database
// that already has data.
func tour(ctx context.Context, base, admin string, w io.Writer) error {
	if len(admin) < 32 {
		return fmt.Errorf("ADMIN_TOKEN is not set")
	}
	// The admin token travels in a header: never send it in clear text off
	// this machine.
	u, err := url.Parse(base)
	if err != nil {
		return err
	}
	if h := u.Hostname(); u.Scheme != "https" && h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return fmt.Errorf("refusing to send the admin token over %s to %s; use https or localhost", u.Scheme, h)
	}
	c := &http.Client{Timeout: 10 * time.Second}
	failures := 0
	step := func(name string, ok bool, detail string) {
		mark := "PASS"
		if !ok {
			mark = "FAIL"
			failures++
		}
		fmt.Fprintf(w, "%s  %-58s %s\n", mark, name, detail)
	}
	call := func(method, path, token, idem string, body any) (int, []byte) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, base+path, rd)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.Do(req)
		if err != nil {
			return 0, []byte(err.Error())
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, out
	}

	run := time.Now().UnixNano()
	// Fresh users each run: ids far above any test data, from the clock.
	alice, bob := 1_000_000_000+run%1_000_000_000, 2_000_000_000+run%1_000_000_000
	code, _ := call("GET", "/healthz", "", "", nil)
	step("health check", code == 200, fmt.Sprint(code))

	keys := map[int64]string{}
	for _, u := range []int64{alice, bob} {
		code, body := call("POST", fmt.Sprintf("/v1/admin/users/%d/keys", u), admin, "", nil)
		var k struct{ Key string }
		_ = json.Unmarshal(body, &k)
		keys[u] = k.Key
		step(fmt.Sprintf("admin creates a key for user %d", u), code == 201 && k.Key != "", fmt.Sprint(code))
	}
	code, _ = call("POST", "/v1/admin/users/1/keys", "wrong-token-wrong-token-wrong-token", "", nil)
	step("a wrong admin token is refused", code == 401 || code == 403, fmt.Sprint(code))

	const deposit = 50_000_00
	for _, u := range []int64{alice, bob} {
		key := fmt.Sprintf("tour-%d", run)
		code, _ := call("POST", "/v1/admin/deposits", admin, key, map[string]int64{"user_id": u, "amount_piastres": deposit})
		again, _ := call("POST", "/v1/admin/deposits", admin, key, map[string]int64{"user_id": u, "amount_piastres": deposit})
		step(fmt.Sprintf("deposit 50,000 EGP for %d, then the same deposit again", u), code == 201 && again == 201, fmt.Sprintf("%d then %d", code, again))
	}
	cash := func(u int64) (avail, reserved int64, units map[string]int64) {
		_, body := call("GET", "/v1/balances", keys[u], "", nil)
		var rows []struct {
			Asset     string
			Available int64
			Reserved  int64
		}
		_ = json.Unmarshal(body, &rows)
		units = map[string]int64{}
		for _, r := range rows {
			if r.Asset == "EGP" {
				avail, reserved = r.Available, r.Reserved
			} else {
				units[r.Asset] = r.Available + r.Reserved
			}
		}
		return
	}
	a0, r0, _ := cash(alice)
	step("the retried deposit counted once", a0+r0 == deposit, fmt.Sprintf("available %d reserved %d", a0, r0))

	order := map[string]any{"side": "buy", "ticker": "COMI", "amount_piastres": 12_345_67}
	code, body := call("POST", "/v1/orders", keys[alice], fmt.Sprintf("tour-%d-buy-1", run), order)
	var first struct {
		ID     int64
		Status string
	}
	_ = json.Unmarshal(body, &first)
	step("alice buys COMI for 12,345.67 EGP", code == 202 && first.ID > 0, fmt.Sprintf("%d order %d", code, first.ID))
	code, body = call("POST", "/v1/orders", keys[alice], fmt.Sprintf("tour-%d-buy-1", run), order)
	var second struct{ ID int64 }
	_ = json.Unmarshal(body, &second)
	step("the same request again returns the same order", code == 202 && second.ID == first.ID, fmt.Sprintf("%d order %d", code, second.ID))
	changed := map[string]any{"side": "buy", "ticker": "COMI", "amount_piastres": 99_00}
	code, _ = call("POST", "/v1/orders", keys[alice], fmt.Sprintf("tour-%d-buy-1", run), changed)
	step("the same key with other data is a conflict", code == 409, fmt.Sprint(code))
	a1, r1, _ := cash(alice)
	step("money reserved once", r1 == 12_345_67 && a1 == deposit-12_345_67, fmt.Sprintf("available %d reserved %d", a1, r1))
	code, _ = call("POST", "/v1/orders", "", fmt.Sprintf("tour-%d-x", run), order)
	step("no key: refused", code == 401, fmt.Sprint(code))
	code, _ = call("GET", fmt.Sprintf("/v1/orders/%d", first.ID), keys[bob], "", nil)
	step("bob cannot see alice's order", code == 404, fmt.Sprint(code))
	code, _ = call("POST", "/v1/orders", keys[bob], fmt.Sprintf("tour-%d-big", run), map[string]any{"side": "buy", "ticker": "COMI", "amount_piastres": deposit + 1})
	step("buying with more than the balance is refused", code == 422, fmt.Sprint(code))
	code, _ = call("POST", "/v1/orders", keys[bob], fmt.Sprintf("tour-%d-bad", run), map[string]any{"side": "buy", "ticker": "NOPE1", "amount_piastres": 100})
	step("unknown ticker is refused", code == 422, fmt.Sprint(code))
	code, _ = call("POST", "/v1/orders", keys[bob], fmt.Sprintf("tour-%d-extra", run), map[string]any{"side": "buy", "ticker": "COMI", "amount_piastres": 100, "user_id": alice})
	step("a body naming another user is refused", code == 400, fmt.Sprint(code))
	code, _ = call("POST", "/v1/orders", keys[bob], fmt.Sprintf("tour-%d-bob-1", run), map[string]any{"side": "buy", "ticker": "FWRY", "amount_piastres": 7_777_77})
	step("bob buys FWRY for 7,777.77 EGP", code == 202, fmt.Sprint(code))

	// Wait for the worker to batch and settle both orders.
	var final struct {
		Status      string
		FilledUnits *int64 `json:"filled_units"`
		Cash        *int64
	}
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		_, body := call("GET", fmt.Sprintf("/v1/orders/%d", first.ID), keys[alice], "", nil)
		_ = json.Unmarshal(body, &final)
		if final.Status != "open" && final.Status != "batched" && final.Status != "" {
			break
		}
		time.Sleep(time.Second)
	}
	settled := final.Status == "filled" || final.Status == "partially_filled" || final.Status == "unfilled"
	step("alice's order is settled by the worker", settled, final.Status)
	if settled && final.Cash != nil && final.FilledUnits != nil {
		a2, r2, units := cash(alice)
		step("alice paid at most what she reserved", *final.Cash <= 12_345_67, fmt.Sprintf("paid %d", *final.Cash))
		step("alice's cash = deposit - paid, nothing left reserved", a2 == deposit-*final.Cash && r2 == 0, fmt.Sprintf("available %d reserved %d", a2, r2))
		step("alice's COMI units = filled units", units["COMI"] == *final.FilledUnits, fmt.Sprintf("%d units", units["COMI"]))
	}
	code, body = call("GET", "/v1/admin/halts", admin, "", nil)
	halts := string(bytes.TrimSpace(body))
	step("no asset is halted by reconciliation", code == 200 && (halts == "[]" || halts == "null"), halts)

	fmt.Fprintf(w, "\n%d failures\n", failures)
	if failures > 0 {
		return fmt.Errorf("%d tour steps failed", failures)
	}
	return nil
}
