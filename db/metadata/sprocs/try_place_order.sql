-- Checks stock for all items and if sufficient, places the order atomically.
-- Returns TRUE if order was placed, FALSE if any item was out of stock.
-- Rolls back all changes on any unexpected error.

CREATE OR REPLACE FUNCTION try_place_order(
    p_order_id  TEXT,
    p_user_id   INT,
    p_items     order_item_input[]
) RETURNS BOOLEAN AS $$
DECLARE
    v_total      NUMERIC(10,2);
    v_available  BOOLEAN;
    v_skus       TEXT[];
    v_quantities INT[];
    v_prices     NUMERIC(10,2)[];
BEGIN
    SELECT array_agg(sku ORDER BY sku), array_agg(quantity ORDER BY sku)
    INTO v_skus, v_quantities
    FROM unnest(p_items);

    -- Lock rows in consistent SKU order to prevent dead locks, check availability, and compute total
    WITH locked AS (
        SELECT s.sku, s.quantity, s.unit_price, u.qty
        FROM stock s
        JOIN unnest(v_skus, v_quantities) AS u(sku, qty) ON s.sku = u.sku
        ORDER BY s.sku
        FOR UPDATE -- Lock these rows until the end of the transaction
    )
    SELECT
        bool_and(quantity >= qty),
        sum(unit_price * qty),
        array_agg(unit_price ORDER BY sku)
    INTO v_available, v_total, v_prices
    FROM locked;

    IF v_available IS NOT TRUE THEN
        RETURN FALSE;
    END IF;

    UPDATE stock
    SET quantity = quantity - u.qty
    FROM unnest(v_skus, v_quantities) AS u(sku, qty)
    WHERE stock.sku = u.sku;

    INSERT INTO orders (id, user_id, total_amount, submitted_at, updated_at)
    VALUES (p_order_id, p_user_id, v_total, NOW(), NOW());

    INSERT INTO order_items (order_id, sku, quantity, unit_price)
    SELECT p_order_id, u.sku, u.qty, u.price
    FROM unnest(v_skus, v_quantities, v_prices) AS u(sku, qty, price);

    RETURN TRUE;

EXCEPTION
    WHEN OTHERS THEN
        RAISE WARNING 'try_place_order failed for order_id=%: %', p_order_id, SQLERRM;
        RETURN FALSE;
END;
$$ LANGUAGE plpgsql;
