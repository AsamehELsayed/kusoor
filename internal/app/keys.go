package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"

	"github.com/jackc/pgx/v5"

	"kusoor/internal/db"
)

// ErrUnauthorized: the key is unknown or was revoked.
var ErrUnauthorized = errors.New("app: unknown or revoked key")

// ErrNoKey: there is no active key with that id.
var ErrNoKey = errors.New("app: no active key with this id")

const keyPrefix = "ksr_"

func hashKey(k string) []byte {
	h := sha256.Sum256([]byte(k))
	return h[:]
}

// CreateAPIKey makes a key for a user. The key is returned once and only its
// fingerprint is stored, so a database leak does not leak working keys.
func (a *App) CreateAPIKey(ctx context.Context, userID int64) (id int64, key string, err error) {
	if userID <= 0 {
		return 0, "", ErrBadOrder
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return 0, "", err
	}
	key = keyPrefix + base64.RawURLEncoding.EncodeToString(raw)
	id, err = db.New(a.Pool).InsertAPIKey(ctx, db.InsertAPIKeyParams{UserID: userID, KeyHash: hashKey(key)})
	return id, key, err
}

// Authenticate returns the user a key belongs to. The key is high-entropy
// random, so a plain SHA-256 lookup is safe: there is nothing to guess.
func (a *App) Authenticate(ctx context.Context, key string) (int64, error) {
	if len(key) < len(keyPrefix)+20 || len(key) > 200 {
		return 0, ErrUnauthorized
	}
	uid, err := db.New(a.Pool).UserForKey(ctx, hashKey(key))
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrUnauthorized
	}
	return uid, err
}

// RevokeAPIKey cancels a key at once.
func (a *App) RevokeAPIKey(ctx context.Context, id int64) error {
	n, err := db.New(a.Pool).RevokeAPIKey(ctx, id)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNoKey
	}
	return nil
}

// Balances lists a user's own balances.
func (a *App) Balances(ctx context.Context, userID int64) ([]db.UserBalancesRow, error) {
	return db.New(a.Pool).UserBalances(ctx, &userID)
}

// Order reads one order by id. The caller must check who owns it.
func (a *App) Order(ctx context.Context, id int64) (db.Order, error) {
	return db.New(a.Pool).GetOrder(ctx, id)
}
