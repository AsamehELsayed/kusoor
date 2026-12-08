-- +goose Up

-- Only a SHA-256 fingerprint of a key is stored, never the key itself.
CREATE TABLE api_keys (
    id          BIGSERIAL PRIMARY KEY,
    user_id     BIGINT NOT NULL CHECK (user_id > 0),
    key_hash    BYTEA  NOT NULL UNIQUE CHECK (length(key_hash) = 32),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ
);

-- The role the running program uses (closes the limit left open in decision 9).
-- It can read and write the tables, but it can never update or delete the
-- journal or the reconciliation record, truncate anything, or change the schema.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'kusoor_app') THEN
        CREATE ROLE kusoor_app NOLOGIN;
    END IF;
    EXECUTE format('GRANT kusoor_app TO %I', current_user);
END $$;
-- +goose StatementEnd
GRANT USAGE ON SCHEMA public TO kusoor_app;
GRANT SELECT, INSERT, UPDATE ON ALL TABLES IN SCHEMA public TO kusoor_app;
REVOKE UPDATE ON journal_entries, journal_lines, reconciliations FROM kusoor_app;
REVOKE UPDATE ON api_keys FROM kusoor_app;
GRANT UPDATE (revoked_at) ON api_keys TO kusoor_app;
REVOKE ALL ON goose_db_version FROM kusoor_app;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO kusoor_app;

-- +goose Down
-- +goose StatementBegin
-- A role belongs to the whole server. Drop its rights here; drop the role
-- itself only if no other database still depends on it.
DO $$
BEGIN
    DROP OWNED BY kusoor_app;
    BEGIN
        DROP ROLE kusoor_app;
    EXCEPTION WHEN dependent_objects_still_exist THEN
        RAISE NOTICE 'role kusoor_app kept: another database still uses it';
    END;
END $$;
-- +goose StatementEnd
DROP TABLE api_keys;
