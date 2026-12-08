-- +goose Up

CREATE SEQUENCE reconciliation_runs;

ALTER TABLE reconciliations
    ADD COLUMN run_id BIGINT NOT NULL DEFAULT 0, -- 0 = rows from before runs existed
    DROP CONSTRAINT reconciliations_status_check,
    ADD CONSTRAINT reconciliations_status_check
        CHECK (status IN ('match', 'mismatch', 'in_flight', 'stale'));

ALTER TABLE reconciliations ALTER COLUMN run_id DROP DEFAULT;

-- Invariant 2 applies to the reconciliation record as well.
CREATE TRIGGER reconciliations_append_only BEFORE UPDATE OR DELETE ON reconciliations
    FOR EACH ROW EXECUTE FUNCTION forbid_change();

-- An asset that failed a confirmed reconciliation. Batching skips it until a
-- person resolves it. 'EGP' halts every batch.
CREATE TABLE halted_assets (
    id                 BIGSERIAL PRIMARY KEY,
    asset              TEXT NOT NULL,
    reconciliation_id  BIGINT NOT NULL REFERENCES reconciliations (id),
    halted_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at        TIMESTAMPTZ,
    note               TEXT,
    CHECK ((resolved_at IS NULL) = (note IS NULL))
);
CREATE UNIQUE INDEX halted_assets_open ON halted_assets (asset) WHERE resolved_at IS NULL;

-- +goose Down
DROP TABLE halted_assets;
DROP TRIGGER reconciliations_append_only ON reconciliations;
ALTER TABLE reconciliations DROP CONSTRAINT reconciliations_status_check,
    ADD CONSTRAINT reconciliations_status_check CHECK (status IN ('match', 'mismatch')),
    DROP COLUMN run_id;
DROP SEQUENCE reconciliation_runs;
