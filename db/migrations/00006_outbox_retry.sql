-- +goose Up

-- Retry state for broker messages: when to try again, why the last try failed,
-- and a flag for messages a person should look at.
ALTER TABLE outbox
    ADD COLUMN next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN last_error      TEXT,
    ADD COLUMN needs_attention BOOLEAN NOT NULL DEFAULT false,
    ADD CONSTRAINT outbox_attempts_nonneg CHECK (attempts >= 0);

DROP INDEX outbox_pending;
CREATE INDEX outbox_pending ON outbox (next_attempt_at, id) WHERE published_at IS NULL;

-- +goose Down
DROP INDEX outbox_pending;
CREATE INDEX outbox_pending ON outbox (id) WHERE published_at IS NULL;
ALTER TABLE outbox
    DROP CONSTRAINT outbox_attempts_nonneg,
    DROP COLUMN needs_attention,
    DROP COLUMN last_error,
    DROP COLUMN next_attempt_at;
