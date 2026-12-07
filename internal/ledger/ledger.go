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
	"math"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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
	// ErrInvalid: the entry or amount is malformed (no lines, negative Used, non-positive reservation).
	ErrInvalid = errors.New("ledger: invalid entry")
	// ErrOverflow: amounts do not fit in int64.
	ErrOverflow = errors.New("ledger: amounts do not fit in int64")
	// ErrNotFound: there is no such entry.
	ErrNotFound = errors.New("ledger: entry not found")
	// ErrAlreadyReversed: the entry already has a reversal.
	ErrAlreadyReversed = errors.New("ledger: entry already reversed")
)

// Constraint names from the migrations that Post translates into errors.
const (
	balanceCheck  = "balances_check"
	reversesOnce  = "journal_entries_reverses_once"
	pgCheckFailed = "23514"
	pgUniqueFail  = "23505"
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
	Kind       string
	Key        string // idempotency key: the same key is never posted twice
	BatchID    *int64
	ReversesID *int64 // set by Reverse: the entry this one undoes
	Lines      []Line
}

// validate checks everything that can be checked without the database: the
// entry has lines, no line consumes a negative reservation, and every asset
// sums to exactly zero. The sums are checked for overflow, because a sum that
// wraps around int64 could look like zero.
func (e Entry) validate() error {
	sums := map[string]int64{}
	var nonZero bool
	for i, l := range e.Lines {
		if l.Used < 0 {
			return fmt.Errorf("%w: line %d uses a negative reservation %d", ErrInvalid, i, l.Used)
		}
		if l.Amount != 0 || l.Used != 0 {
			nonZero = true
		}
		s := sums[l.Asset]
		if (l.Amount > 0 && s > math.MaxInt64-l.Amount) || (l.Amount < 0 && s < math.MinInt64-l.Amount) {
			return fmt.Errorf("%w: %s", ErrOverflow, l.Asset)
		}
		sums[l.Asset] = s + l.Amount
	}
	if !nonZero {
		return fmt.Errorf("%w: no lines move anything", ErrInvalid)
	}
	for asset, s := range sums {
		if s != 0 {
			return fmt.Errorf("%w: %s off by %d", ErrUnbalanced, asset, s)
		}
	}
	return nil
}

// Post writes the entry and updates balances. It must run inside a
// transaction. A repeated key returns ErrDuplicate and changes nothing. If a
// balance would go below zero it returns ErrInsufficient; the caller must roll
// the transaction back.
func Post(ctx context.Context, tx pgx.Tx, e Entry) (int64, error) {
	if err := e.validate(); err != nil {
		return 0, err
	}

	q := db.New(tx)
	// A line that moves nothing is not stored, so the database never sees its
	// asset. Check it here against the account.
	for i, l := range e.Lines {
		if l.Amount != 0 {
			continue
		}
		asset, err := q.AccountAsset(ctx, l.AccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("%w: line %d uses unknown account %d", ErrInvalid, i, l.AccountID)
		}
		if err != nil {
			return 0, fmt.Errorf("account asset: %w", err)
		}
		if asset != l.Asset {
			return 0, fmt.Errorf("%w: line %d says %s but account %d holds %s", ErrInvalid, i, l.Asset, l.AccountID, asset)
		}
	}
	id, err := q.InsertEntry(ctx, db.InsertEntryParams{Kind: e.Kind, IdempotencyKey: e.Key, BatchID: e.BatchID, ReversesID: e.ReversesID})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrDuplicate
	}
	if isConstraint(err, pgUniqueFail, reversesOnce) {
		return 0, ErrAlreadyReversed
	}
	if err != nil {
		return 0, fmt.Errorf("insert entry: %w", err)
	}
	// One statement for all lines: the database checks the entry's balance once
	// per statement, so the whole entry must arrive together.
	ins := db.InsertLinesParams{EntryID: id}
	for _, l := range e.Lines {
		if l.Amount != 0 {
			ins.AccountIds = append(ins.AccountIds, l.AccountID)
			ins.Assets = append(ins.Assets, l.Asset)
			ins.Amounts = append(ins.Amounts, l.Amount)
		}
	}
	if err := q.InsertLines(ctx, ins); err != nil {
		return 0, fmt.Errorf("insert lines: %w", err)
	}
	// Balances are updated in account order. Two entries that touch the same
	// accounts in opposite order would otherwise lock them in opposite order
	// and deadlock.
	lines := append([]Line(nil), e.Lines...)
	sort.SliceStable(lines, func(a, b int) bool { return lines[a].AccountID < lines[b].AccountID })
	for _, l := range lines {
		n, err := q.ApplyLine(ctx, db.ApplyLineParams{AccountID: l.AccountID, Used: l.Used, Amount: l.Amount})
		if isConstraint(err, pgCheckFailed, balanceCheck) {
			return 0, fmt.Errorf("%w: account %d", ErrInsufficient, l.AccountID)
		}
		if err != nil {
			return 0, fmt.Errorf("apply line to account %d: %w", l.AccountID, err)
		}
		if n != 1 {
			return 0, fmt.Errorf("apply line to account %d: reservation smaller than %d", l.AccountID, l.Used)
		}
	}
	return id, nil
}

// Reverse posts a new entry that undoes entryID: the same accounts with the
// amounts negated. The original is never touched (invariant 2). It consumes no
// reservation. It returns ErrNotFound for an unknown entry, ErrAlreadyReversed
// if the entry was reversed before, and ErrInsufficient if undoing it would
// take an account below zero.
func Reverse(ctx context.Context, tx pgx.Tx, entryID int64, key string) (int64, error) {
	q := db.New(tx)
	orig, err := q.GetEntry(ctx, entryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("get entry: %w", err)
	}
	rows, err := q.EntryLines(ctx, entryID)
	if err != nil {
		return 0, fmt.Errorf("entry lines: %w", err)
	}
	lines := make([]Line, len(rows))
	for i, r := range rows {
		if r.Amount == math.MinInt64 {
			return 0, fmt.Errorf("%w: cannot negate %d", ErrOverflow, r.Amount)
		}
		lines[i] = Line{AccountID: r.AccountID, Asset: r.Asset, Amount: -r.Amount}
	}
	return Post(ctx, tx, Entry{Kind: "reversal:" + orig.Kind, Key: key, ReversesID: &entryID, Lines: lines})
}

func isConstraint(err error, code, name string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code && pgErr.ConstraintName == name
}

// Reserve holds an amount so it cannot be spent twice. It is one conditional
// UPDATE: if two requests race, the database lets only the ones that fit win.
// The amount must be positive: a negative one would turn into a release.
func Reserve(ctx context.Context, q *db.Queries, accountID, amount int64) error {
	if amount <= 0 {
		return fmt.Errorf("%w: reservation of %d", ErrInvalid, amount)
	}
	n, err := q.Reserve(ctx, db.ReserveParams{AccountID: accountID, Amount: amount})
	if err != nil {
		return fmt.Errorf("reserve: %w", err)
	}
	if n != 1 {
		return ErrInsufficient
	}
	return nil
}
