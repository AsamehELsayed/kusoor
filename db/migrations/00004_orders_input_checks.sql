-- +goose Up

-- The application validates orders before writing them. These checks keep the
-- same rules in the database, so a bug or a manual insert cannot store an
-- order the batch code cannot handle.
ALTER TABLE orders
    ADD CONSTRAINT orders_user_positive CHECK (user_id > 0),
    ADD CONSTRAINT orders_client_id_length CHECK (char_length(client_order_id) BETWEEN 1 AND 100),
    ADD CONSTRAINT orders_ticker_format CHECK (ticker ~ '^[A-Z0-9]{2,12}$' AND ticker <> 'EGP');

-- +goose Down
ALTER TABLE orders
    DROP CONSTRAINT orders_ticker_format,
    DROP CONSTRAINT orders_client_id_length,
    DROP CONSTRAINT orders_user_positive;
