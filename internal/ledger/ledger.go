// Package ledger: append-only double-entry ledger and balances.
//
// Every movement of money or shares is one journal entry made of lines whose
// amounts sum to zero per asset. Balances are a cache of the journal that the
// database keeps in step inside the same transaction.
package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"kusoor/internal/db"
)

const (
	OwnerUser   = "user"
	OwnerHouse  = "house"
	OwnerBroker = "broker" // the outside world: the broker holds cash and shares for us
	Cash        = "EGP"
)

var (
	ErrInsufficient = errors.New("ledger: insufficient available balance")
	ErrDuplicate    = errors.New("ledger: entry already posted")
	ErrUnbalanced   = errors.New("ledger: entry does not balance")
)

// Account returns the id of the owner's account for an asset, creating it
// (and its balance row) the first time.
func Account(ctx context.Context, q *db.Queries, owner string, userID *int64, asset string) (int64, error) {
	id, err := q.EnsureAccount(ctx, db.EnsureAccountParams{OwnerType: owner, UserID: userID, Asset: asset})
	if err != nil {
		return 0, fmt.Errorf("ensure account: %w", err)
	}
	if err := q.EnsureBalance(ctx, db.EnsureBalanceParams{AccountID: id, OwnerType: owner}); err != nil {
		return 0, fmt.Errorf("ensure balance: %w", err)
	}
	return id, nil
}

// Line is one movement. Amount is signed (+ in, - out). Used is how much of
// the account's reservation this line consumes: the reservation shrinks by
// Used and available changes by Used + Amount.
type Line struct {
	AccountID int64
	Asset     string
	Amount    int64
	Used      int64
}

// Entry is one atomic, idempotent posting.
type Entry struct {
	Kind    string
	Key     string // idempotency key: the same key is never posted twice
	BatchID *int64
	Lines   []Line
}

// Post writes the entry and updates balances. It must run inside a
// transaction. A repeated key returns ErrDuplicate and changes nothing.
func Post(ctx context.Context, tx pgx.Tx, e Entry) (int64, error) {
	sums := map[string]int64{}
	for _, l := range e.Lines {
		sums[l.Asset] += l.Amount
	}
	for asset, s := range sums {
		if s != 0 {
			return 0, fmt.Errorf("%w: %s off by %d", ErrUnbalanced, asset, s)
		}
	}

	q := db.New(tx)
	id, err := q.InsertEntry(ctx, db.InsertEntryParams{Kind: e.Kind, IdempotencyKey: e.Key, BatchID: e.BatchID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrDuplicate
	}
	if err != nil {
		return 0, fmt.Errorf("insert entry: %w", err)
	}
	for _, l := range e.Lines {
		if l.Amount != 0 {
			if err := q.InsertLine(ctx, db.InsertLineParams{EntryID: id, AccountID: l.AccountID, Asset: l.Asset, Amount: l.Amount}); err != nil {
				return 0, fmt.Errorf("insert line: %w", err)
			}
		}
		n, err := q.ApplyLine(ctx, db.ApplyLineParams{AccountID: l.AccountID, Used: l.Used, Amount: l.Amount})
		if err != nil {
			return 0, fmt.Errorf("apply line to account %d: %w", l.AccountID, err)
		}
		if n != 1 {
			return 0, fmt.Errorf("apply line to account %d: reservation smaller than %d", l.AccountID, l.Used)
		}
	}
	return id, nil
}

// Reserve holds an amount so it cannot be spent twice. It is one conditional
// UPDATE: if two requests race, the database lets only the ones that fit win.
func Reserve(ctx context.Context, q *db.Queries, accountID, amount int64) error {
	n, err := q.Reserve(ctx, db.ReserveParams{AccountID: accountID, Amount: amount})
	if err != nil {
		return fmt.Errorf("reserve: %w", err)
	}
	if n != 1 {
		return ErrInsufficient
	}
	return nil
}
