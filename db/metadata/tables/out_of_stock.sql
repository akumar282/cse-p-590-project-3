CREATE TABLE IF NOT EXISTS out_of_stock (
    sku         TEXT        PRIMARY KEY REFERENCES stock(sku),
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
