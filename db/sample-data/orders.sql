INSERT INTO orders (id, user_id, total_amount, submitted_at, updated_at) VALUES
    ('order-001', 6, 10.97, NOW() - INTERVAL '1 day', NOW() - INTERVAL '1 day'); -- 2x Skittles (2.99) + 1x Rice (4.99) = 10.97
