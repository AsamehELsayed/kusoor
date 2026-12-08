// Package httpapi is the public face of Kusoor. Users prove who they are with
// a personal key; sensitive operations need the admin token. Nothing a caller
// sends is trusted: bodies are size-limited and parsed strictly, and the user
// of a request always comes from its key, never from its body.
package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"kusoor/internal/app"
	"kusoor/internal/broker"
	"kusoor/internal/engine"
	"kusoor/internal/ledger"
)

// Depositor records that the broker received a customer's money. It is safe to
// call again with the same key.
type Depositor interface {
	DepositOnce(key string, piastres int64) error
}

type Config struct {
	App        *app.App
	AdminToken string    // at least MinAdminToken characters
	Broker     Depositor // where confirmed deposits land first
	MaxBody    int64     // bytes; default 64 KiB
	Demo       *Demo     // nil unless this is a local try-out
}

// MinAdminToken is the shortest admin token the server accepts.
const MinAdminToken = 32

type Server struct {
	cfg Config
}

func New(cfg Config) (*Server, error) {
	if len(cfg.AdminToken) < MinAdminToken {
		return nil, fmt.Errorf("httpapi: the admin token must be at least %d characters", MinAdminToken)
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 64 << 10
	}
	if cfg.Demo != nil {
		if err := checkDemo(cfg.Demo); err != nil {
			return nil, err
		}
	}
	return &Server{cfg: cfg}, nil
}

// HTTPServer wraps the handler with limits against slow or oversized clients.
func (s *Server) HTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("POST /v1/orders", s.user(s.placeOrder))
	mux.HandleFunc("GET /v1/orders", s.user(s.listOrders))
	mux.HandleFunc("GET /v1/orders/{id}", s.user(s.getOrder))
	mux.HandleFunc("GET /v1/balances", s.user(s.balances))
	mux.HandleFunc("POST /v1/admin/users/{id}/keys", s.admin(s.createKey))
	mux.HandleFunc("DELETE /v1/admin/keys/{id}", s.admin(s.revokeKey))
	mux.HandleFunc("POST /v1/admin/deposits", s.admin(s.deposit))
	mux.HandleFunc("GET /v1/admin/halts", s.admin(s.halts))
	mux.HandleFunc("POST /v1/admin/halts/{asset}/resolve", s.admin(s.resolveHalt))
	if s.cfg.Demo != nil {
		s.demoRoutes(mux)
	}
	return s.recoverMW(headers(mux))
}

func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// recoverMW turns a crash inside a handler into a plain 500. Nothing about
// the crash is sent to the caller.
func (s *Server) recoverMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				log.Printf("panic in %s %s: %v", r.Method, r.URL.Path, v)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// adminEqual compares tokens in constant time. An empty token never matches.
func adminEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (s *Server) user(h func(http.ResponseWriter, *http.Request, int64)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := bearer(r)
		if key == "" {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		uid, err := s.cfg.App.Authenticate(r.Context(), key)
		if err != nil {
			s.fail(w, err)
			return
		}
		h(w, r, uid)
	}
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			http.Error(w, "missing credentials", http.StatusUnauthorized)
			return
		}
		if !adminEqual(tok, s.cfg.AdminToken) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

// decode reads exactly one JSON object, refusing big bodies, unknown fields
// and anything after the object.
func (s *Server) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, err2 := dec.Token(); err2 != io.EOF {
			err = errors.New("extra data after the JSON object")
		}
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
		}
		return false
	}
	return true
}

func idemKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	k := r.Header.Get("Idempotency-Key")
	if !app.ValidKey(k) {
		http.Error(w, "need an Idempotency-Key header of 1 to 100 bytes of valid text", http.StatusBadRequest)
		return "", false
	}
	return k, true
}

func pathID(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, app.ErrUnauthorized):
		http.Error(w, "invalid key", http.StatusUnauthorized)
	case errors.Is(err, ledger.ErrInsufficient):
		http.Error(w, "insufficient balance", http.StatusUnprocessableEntity)
	case errors.Is(err, app.ErrUnknownTicker):
		http.Error(w, "unknown ticker", http.StatusUnprocessableEntity)
	case errors.Is(err, app.ErrBadOrder):
		http.Error(w, "invalid request", http.StatusBadRequest)
	case errors.Is(err, app.ErrIdempotencyMismatch), errors.Is(err, broker.ErrDepositMismatch):
		http.Error(w, "idempotency key already used with different data", http.StatusConflict)
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, app.ErrNoKey), errors.Is(err, app.ErrNoHalt):
		http.Error(w, "not found", http.StatusNotFound)
	default:
		log.Printf("error: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *Server) placeOrder(w http.ResponseWriter, r *http.Request, uid int64) {
	var in struct {
		Side   string `json:"side"`
		Ticker string `json:"ticker"`
		Amount int64  `json:"amount_piastres"`
		Qty    int64  `json:"qty_units"`
	}
	key, ok := idemKey(w, r)
	if !ok || !s.decode(w, r, &in) {
		return
	}
	n, other := in.Amount, in.Qty
	if in.Side == "sell" {
		n, other = in.Qty, in.Amount
	}
	if other != 0 {
		http.Error(w, "a buy takes amount_piastres only, a sell takes qty_units only", http.StatusBadRequest)
		return
	}
	o, err := s.cfg.App.PlaceOrder(r.Context(), uid, key, engine.Side(in.Side), in.Ticker, n)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, o)
}

func (s *Server) getOrder(w http.ResponseWriter, r *http.Request, uid int64) {
	id, ok := pathID(w, r, "id")
	if !ok {
		return
	}
	o, err := s.cfg.App.Order(r.Context(), id)
	if err == nil && o.UserID != uid {
		err = pgx.ErrNoRows // someone else's order looks exactly like a missing one
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) listOrders(w http.ResponseWriter, r *http.Request, uid int64) {
	rows, err := s.cfg.App.UserOrders(r.Context(), uid)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) balances(w http.ResponseWriter, r *http.Request, uid int64) {
	rows, err := s.cfg.App.Balances(r.Context(), uid)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	uid, ok := pathID(w, r, "id")
	if !ok {
		return
	}
	id, key, err := s.cfg.App.CreateAPIKey(r.Context(), uid)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "key": key}) // the only time the key is shown
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id")
	if !ok {
		return
	}
	if err := s.cfg.App.RevokeAPIKey(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deposit records money the broker has confirmed. The broker side is written
// first, so the ledger is never ahead of the broker; both sides take the same
// key, so a retry changes nothing.
func (s *Server) deposit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UserID int64 `json:"user_id"`
		Amount int64 `json:"amount_piastres"`
	}
	key, ok := idemKey(w, r)
	if !ok || !s.decode(w, r, &in) {
		return
	}
	if in.UserID <= 0 || in.Amount <= 0 {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if s.cfg.Broker != nil {
		if err := s.cfg.Broker.DepositOnce(fmt.Sprintf("u%d:%s", in.UserID, key), in.Amount); err != nil {
			s.fail(w, err)
			return
		}
	}
	if err := s.cfg.App.Deposit(r.Context(), in.UserID, in.Amount, key); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) halts(w http.ResponseWriter, r *http.Request) {
	rows, err := s.cfg.App.OpenHalts(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) resolveHalt(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Note string `json:"note"`
	}
	if !s.decode(w, r, &in) {
		return
	}
	if err := s.cfg.App.ResolveHalt(r.Context(), r.PathValue("asset"), in.Note); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
