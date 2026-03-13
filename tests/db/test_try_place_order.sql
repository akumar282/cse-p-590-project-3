BEGIN;

SELECT plan(16);


-- single item, sufficient stock
SELECT ok(
    try_place_order('test-001', 1, ARRAY[ROW('SKU-001', 2)::order_item_input]),
    'returns TRUE when stock is sufficient (single item)'
);
SELECT ok(
    EXISTS(SELECT 1 FROM orders WHERE id = 'test-001'),
    'order record created'
);
SELECT is(
    (SELECT quantity FROM stock WHERE sku = 'SKU-001'),
    498,
    'stock decremented correctly'
);
SELECT ok(
    EXISTS(SELECT 1 FROM order_items WHERE order_id = 'test-001' AND sku = 'SKU-001' AND quantity = 2),
    'order_items record created'
);
SELECT is(
    (SELECT total_amount FROM orders WHERE id = 'test-001'),
    5.98::NUMERIC(10,2),
    'total_amount calculated correctly'
);


-- multiple items
SELECT ok(
    try_place_order('test-002', 2, ARRAY[ROW('SKU-002', 1)::order_item_input, ROW('SKU-003', 1)::order_item_input]),
    'returns TRUE for multiple items with sufficient stock'
);
SELECT is(
    (SELECT count(*) FROM order_items WHERE order_id = 'test-002'),
    2::BIGINT,
    'order_items created for all items'
);


-- exact stock match triggers out_of_stock entry
SELECT ok(
    try_place_order('test-003', 1, ARRAY[ROW('SKU-004', 400)::order_item_input]),
    'returns TRUE when requested quantity equals available stock'
);
SELECT is(
    (SELECT quantity FROM stock WHERE sku = 'SKU-004'),
    0,
    'stock decremented to zero'
);
SELECT ok(
    EXISTS(SELECT 1 FROM out_of_stock WHERE sku = 'SKU-004'),
    'SKU added to out_of_stock when stock hits zero'
);


-- restocking removes from out_of_stock
UPDATE stock SET quantity = 100 WHERE sku = 'SKU-004';
SELECT ok(
    NOT EXISTS(SELECT 1 FROM out_of_stock WHERE sku = 'SKU-004'),
    'SKU removed from out_of_stock when stock goes positive'
);


-- Insufficient stock single item
SELECT is(
    try_place_order('test-004', 1, ARRAY[ROW('SKU-001', 9999)::order_item_input]),
    FALSE,
    'returns FALSE when stock is insufficient'
);
SELECT ok(
    NOT EXISTS(SELECT 1 FROM orders WHERE id = 'test-004'),
    'no order created when stock is insufficient'
);


-- Insufficient stock multiple items
SELECT is(
    try_place_order('test-005', 1, ARRAY[ROW('SKU-001', 1)::order_item_input, ROW('SKU-002', 9999)::order_item_input]),
    FALSE,
    'returns FALSE when one of multiple items is insufficient'
);
SELECT ok(
    NOT EXISTS(SELECT 1 FROM orders WHERE id = 'test-005'),
    'no partial order created when one item is insufficient'
);


-- SKU does not exist
SELECT is(
    try_place_order('test-006', 1, ARRAY[ROW('SKU-INVALID', 1)::order_item_input]),
    FALSE,
    'returns FALSE for unknown SKU'
);

SELECT * FROM finish();

ROLLBACK;
