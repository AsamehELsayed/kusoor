-- +goose Up

-- One account per owner per asset. "broker" is the outside world: its balance
-- is what we owe or are owed by the broker, so it may go negative.
CREATE TABLE accounts (
    id          BIGSERIAL PRIMARY KEY,
    owner_type  TEXT   NOT NULL CHECK (owner_type IN ('user', 'house', 'broker')),
    user_id     BIGINT,
    asset       TEXT   NOT NULL CHECK (asset ~ '^[A-Z0-9]{2,12}$'),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((owner_type = 'user') = (user_id IS NOT NULL)),
    UNIQUE NULLS NOT DISTINCT (owner_type, user_id, asset)
);

-- Cached balance per account. total = available + reserved always equals the
-- sum of the account's journal lines (checked by reconciliation and tests).
CREATE TABLE balances (
    account_id  BIGINT PRIMARY KEY REFERENCES accounts (id),
    owner_type  TEXT   NOT NULL,
    available   BIGINT NOT NULL DEFAULT 0,
    reserved    BIGINT NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    version     BIGINT NOT NULL DEFAULT 0,
    -- Invariant 3: users and the house can never go below zero.
    CHECK (owner_type = 'broker' OR available >= 0)
);

CREATE TABLE journal_entries (
    id               BIGSERIAL PRIMARY KEY,
    kind             TEXT NOT NULL,
    idempotency_key  TEXT NOT NULL UNIQUE,  -- Invariant 4
    batch_id         BIGINT,
    reverses_id      BIGINT REFERENCES journal_entries (id),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE journal_lines (
    id          BIGSERIAL PRIMARY KEY,
    entry_id    BIGINT NOT NULL REFERENCES journal_entries (id),
    account_id  BIGINT NOT NULL REFERENCES accounts (id),
    asset       TEXT   NOT NULL,
    amount      BIGINT NOT NULL CHECK (amount <> 0)
);
CREATE INDEX journal_lines_entry ON journal_lines (entry_id);
CREATE INDEX journal_lines_account ON journal_lines (account_id);

-- Invariant 2: the journal is append-only.
-- +goose StatementBegin
CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'journal is append-only: % on % is not allowed', TG_OP, TG_TABLE_NAME;
END $$;
-- +goose StatementEnd
CREATE TRIGGER journal_entries_append_only BEFORE UPDATE OR DELETE ON journal_entries
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER journal_lines_append_only BEFORE UPDATE OR DELETE ON journal_lines
    FOR EACH ROW EXECUTE FUNCTION forbid_change();

-- Invariant 1: each entry sums to zero per asset, and a line's asset matches
-- its account. Checked at commit, after all lines of the entry exist.
-- +goose StatementBegin
CREATE FUNCTION check_entry_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE bad TEXT;
BEGIN
    SELECT l.asset INTO bad
    FROM journal_lines l
    WHERE l.entry_id = NEW.entry_id
    GROUP BY l.asset
    HAVING sum(l.amount) <> 0
    LIMIT 1;
    IF bad IS NOT NULL THEN
        RAISE EXCEPTION 'entry % does not balance for asset %', NEW.entry_id, bad;
    END IF;
    IF EXISTS (SELECT 1 FROM journal_lines l JOIN accounts a ON a.id = l.account_id
               WHERE l.entry_id = NEW.entry_id AND a.asset <> l.asset) THEN
        RAISE EXCEPTION 'entry % has a line whose asset does not match its account', NEW.entry_id;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER journal_lines_balanced AFTER INSERT ON journal_lines
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION check_entry_balanced();

-- +goose Down
DROP TABLE journal_lines;
DROP TABLE journal_entries;
DROP TABLE balances;
DROP TABLE accounts;
DROP FUNCTION check_entry_balanced();
DROP FUNCTION forbid_change();
