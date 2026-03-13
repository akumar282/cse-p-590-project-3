CREATE TABLE IF NOT EXISTS stock (
    sku        TEXT PRIMARY KEY,
    name       TEXT           NOT NULL,
    quantity   INT            NOT NULL CHECK (quantity >= 0),
    unit_price NUMERIC(10, 2) NOT NULL
);
