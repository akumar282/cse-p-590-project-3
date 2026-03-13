CREATE TABLE IF NOT EXISTS order_items (
    id         SERIAL         PRIMARY KEY,
    order_id   TEXT           NOT NULL REFERENCES orders(id),
    sku        TEXT           NOT NULL REFERENCES stock(sku),
    quantity   INT            NOT NULL,
    unit_price NUMERIC(10, 2) NOT NULL
);
