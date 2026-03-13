CREATE OR REPLACE FUNCTION fn_track_stock_levels()
RETURNS TRIGGER AS $$
BEGIN
    IF OLD.quantity > 0 AND NEW.quantity = 0 THEN
        INSERT INTO out_of_stock (sku) VALUES (NEW.sku)
        ON CONFLICT (sku) DO NOTHING;
    ELSIF OLD.quantity = 0 AND NEW.quantity > 0 THEN
        DELETE FROM out_of_stock WHERE sku = NEW.sku;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER track_stock_levels
AFTER UPDATE ON stock
FOR EACH ROW
EXECUTE FUNCTION fn_track_stock_levels();
