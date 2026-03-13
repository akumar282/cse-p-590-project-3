CREATE TABLE IF NOT EXISTS orders (
    id           TEXT           PRIMARY KEY,
    user_id      INT            NOT NULL REFERENCES users(id),
    total_amount NUMERIC(10, 2) NOT NULL,
    submitted_at TIMESTAMPTZ    NOT NULL,
    updated_at   TIMESTAMPTZ    NOT NULL
);
