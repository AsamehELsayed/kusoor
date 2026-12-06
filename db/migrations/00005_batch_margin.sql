-- +goose Up

-- The safety margin the batch was planned with, in basis points (100 = 1%).
-- Stored so the batch can be explained and re-planned exactly as it was.
ALTER TABLE batches
    ADD COLUMN margin_bps BIGINT NOT NULL DEFAULT 0
    CONSTRAINT batches_margin_range CHECK (margin_bps BETWEEN 0 AND 2000);

-- +goose Down
ALTER TABLE batches DROP COLUMN margin_bps;
