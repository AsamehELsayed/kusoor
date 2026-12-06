-- +goose Up

CREATE TABLE batches (
    id              BIGSERIAL PRIMARY KEY,
    ticker          TEXT   NOT NULL,
    status          TEXT   NOT NULL DEFAULT 'open'
                    CHECK (status IN ('open', 'sent', 'settled', 'failed')),
    ref_price       BIGINT NOT NULL CHECK (ref_price > 0),  -- piastres per share
    buy_units       BIGINT NOT NULL DEFAULT 0,
    sell_units      BIGINT NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    settled_at      TIMESTAMPTZ
);

CREATE TABLE orders (
    id               BIGSERIAL PRIMARY KEY,
    user_id          BIGINT NOT NULL,
    client_order_id  TEXT   NOT NULL,
    side             TEXT   NOT NULL CHECK (side IN ('buy', 'sell')),
    ticker           TEXT   NOT NULL,
    amount           BIGINT CHECK (amount > 0),     -- buy: piastres reserved
    qty              BIGINT CHECK (qty > 0),        -- sell: units reserved
    status           TEXT   NOT NULL DEFAULT 'open'
                     CHECK (status IN ('open', 'batched', 'filled', 'partially_filled', 'unfilled')),
    batch_id         BIGINT REFERENCES batches (id),
    filled_units     BIGINT,
    cash             BIGINT,  -- buy: paid, sell: received
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, client_order_id),  -- Invariant 4: one order per client key
    CHECK ((side = 'buy') = (amount IS NOT NULL) AND (side = 'sell') = (qty IS NOT NULL))
);
CREATE INDEX orders_open ON orders (ticker, id) WHERE status = 'open';

CREATE TABLE broker_orders (
    id            BIGSERIAL PRIMARY KEY,
    batch_id      BIGINT NOT NULL UNIQUE REFERENCES batches (id),
    side          TEXT   NOT NULL CHECK (side IN ('buy', 'sell')),
    whole_shares  BIGINT NOT NULL CHECK (whole_shares > 0),
    status        TEXT   NOT NULL DEFAULT 'pending'
                  CHECK (status IN ('pending', 'sent', 'done', 'rejected')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE executions (
    id               BIGSERIAL PRIMARY KEY,
    broker_order_id  BIGINT NOT NULL REFERENCES broker_orders (id),
    broker_exec_id   TEXT   NOT NULL UNIQUE,  -- Invariant 4: a report is counted once
    units            BIGINT NOT NULL CHECK (units > 0),
    cost             BIGINT NOT NULL CHECK (cost > 0),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Written in the same transaction as the broker order, sent later by the relay.
CREATE TABLE outbox (
    id            BIGSERIAL PRIMARY KEY,
    topic         TEXT  NOT NULL,
    payload       JSONB NOT NULL,
    attempts      INT   NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at  TIMESTAMPTZ
);
CREATE INDEX outbox_pending ON outbox (id) WHERE published_at IS NULL;

CREATE TABLE reconciliations (
    id            BIGSERIAL PRIMARY KEY,
    run_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    asset         TEXT   NOT NULL,
    our_total     BIGINT NOT NULL,
    broker_total  BIGINT NOT NULL,
    diff          BIGINT NOT NULL,
    status        TEXT   NOT NULL CHECK (status IN ('match', 'mismatch'))
);

-- +goose Down
DROP TABLE reconciliations;
DROP TABLE outbox;
DROP TABLE executions;
DROP TABLE broker_orders;
DROP TABLE orders;
DROP TABLE batches;
