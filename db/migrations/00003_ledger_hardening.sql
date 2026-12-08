-- +goose Up

-- Invariant 2: an entry can be reversed once. A reversal is itself an entry, so
-- it can be reversed too (which puts the original effect back).
CREATE UNIQUE INDEX journal_entries_reverses_once ON journal_entries (reverses_id)
    WHERE reverses_id IS NOT NULL;

-- Invariant 2: TRUNCATE does not fire row triggers, so it needs its own guard.
-- +goose StatementBegin
CREATE FUNCTION forbid_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'journal is append-only: TRUNCATE on % is not allowed', TG_TABLE_NAME;
END $$;
-- +goose StatementEnd
CREATE TRIGGER journal_entries_no_truncate BEFORE TRUNCATE ON journal_entries
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_truncate();
CREATE TRIGGER journal_lines_no_truncate BEFORE TRUNCATE ON journal_lines
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_truncate();

-- +goose Down
DROP TRIGGER journal_lines_no_truncate ON journal_lines;
DROP TRIGGER journal_entries_no_truncate ON journal_entries;
DROP FUNCTION forbid_truncate();
DROP INDEX journal_entries_reverses_once;
