-- +goose Up
-- M9.1: invariant 1 used to be checked by a deferred row trigger. Each inserted
-- line re-read every line of its entry at commit, so an entry with N lines
-- cost N*N row reads (10,000 orders in one batch took about 15 minutes).
--
-- Now one check runs per INSERT statement and looks at every entry the
-- statement touched, once. The statement must leave each of those entries
-- balanced, so an entry is written in one statement (ledger.Post does this).
-- That is stricter than before: an unbalanced entry cannot exist even inside
-- a transaction.
--
-- A memo of "entry already checked" kept in a session setting was rejected:
-- the app role could write that setting itself and skip the check.
DROP TRIGGER journal_lines_balanced ON journal_lines;
DROP FUNCTION check_entry_balanced();

-- +goose StatementBegin
CREATE FUNCTION check_entries_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE bad RECORD;
BEGIN
    SELECT l.entry_id, l.asset INTO bad
    FROM journal_lines l
    WHERE l.entry_id IN (SELECT DISTINCT entry_id FROM new_lines)
    GROUP BY l.entry_id, l.asset
    HAVING sum(l.amount) <> 0
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'entry % does not balance for asset %', bad.entry_id, bad.asset;
    END IF;
    -- Older lines were checked when they were written; only new ones here.
    SELECT n.entry_id INTO bad
    FROM new_lines n JOIN accounts a ON a.id = n.account_id
    WHERE a.asset <> n.asset
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'entry % has a line whose asset does not match its account', bad.entry_id;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd

CREATE TRIGGER journal_lines_balanced AFTER INSERT ON journal_lines
    REFERENCING NEW TABLE AS new_lines
    FOR EACH STATEMENT EXECUTE FUNCTION check_entries_balanced();

-- +goose Down
DROP TRIGGER journal_lines_balanced ON journal_lines;
DROP FUNCTION check_entries_balanced();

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
