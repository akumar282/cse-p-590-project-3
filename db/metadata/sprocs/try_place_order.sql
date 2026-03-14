-- Checks stock for all items and if sufficient, places the order atomically.
-- Returns place_order_result:
--   success=TRUE, oos_skus=NULL if order was placed
--   success=FALSE, oos_skus={skus} listing which items were out of stock
-- Rolls back all changes on any unexpected error.

CREATE OR REPLACE FUNCTION try_place_order(
    p_order_id  TEXT,
    p_user_id   INT,
    p_items     order_item_input[]
) RETURNS place_order_result AS $$
DECLARE
    v_total     NUMERIC(10,2);
    v_result    place_order_result;
BEGIN
    -- Lock stock rows in consistent SKU order to prevent deadlocks,
    -- check availability, and compute total in one pass
    WITH locked AS (
        SELECT s.sku, s.quantity AS stock_qty, s.unit_price, u.quantity AS requested_qty
        FROM stock s
        JOIN unnest(p_items) AS u(sku, quantity) ON s.sku = u.sku
        ORDER BY s.sku
        FOR UPDATE
    )
    SELECT
        bool_and(stock_qty >= requested_qty),
        sum(unit_price * requested_qty),
        array_agg(sku) FILTER (WHERE stock_qty < requested_qty)
    INTO v_result.success, v_total, v_result.oos_skus
    FROM locked;

    IF v_result.success IS NOT TRUE THEN
        v_result.success := FALSE;
        RETURN v_result;
    END IF;

    UPDATE stock
    SET quantity = stock.quantity - u.quantity
    FROM unnest(p_items) AS u(sku, quantity)
    WHERE stock.sku = u.sku;

    INSERT INTO orders (id, user_id, total_amount, submitted_at, updated_at)
    VALUES (p_order_id, p_user_id, v_total, NOW(), NOW());

    INSERT INTO order_items (order_id, sku, quantity, unit_price)
    SELECT p_order_id, s.sku, u.quantity, s.unit_price
    FROM unnest(p_items) AS u(sku, quantity)
    JOIN stock s ON s.sku = u.sku;

    RETURN v_result;

EXCEPTION
    WHEN OTHERS THEN
        RAISE WARNING 'try_place_order failed for order_id=%: %', p_order_id, SQLERRM;
        v_result.success := FALSE;
        RETURN v_result;
END;
$$ LANGUAGE plpgsql;
