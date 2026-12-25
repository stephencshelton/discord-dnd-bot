-- 0018_catalog_use.sql: Expand catalog_orders.order_kind to support
-- consumable item usage ('use') alongside purchases, crafts, and sales (#114).
--
-- Non-narrowing and idempotent: only updates catalog_orders_order_kind_check
-- when 'use' is not already permitted, so manual re-runs after future
-- migrations add additional order kinds will never narrow the constraint.

DO $$
DECLARE
    def TEXT;
BEGIN
    SELECT pg_get_constraintdef(c.oid)
      INTO def
      FROM pg_constraint c
      JOIN pg_class t ON t.oid = c.conrelid
     WHERE t.relname = 'catalog_orders'
       AND c.conname = 'catalog_orders_order_kind_check';

    IF def IS NULL OR def NOT LIKE '%''use''%' THEN
        ALTER TABLE catalog_orders
            DROP CONSTRAINT IF EXISTS catalog_orders_order_kind_check;
        ALTER TABLE catalog_orders
            ADD CONSTRAINT catalog_orders_order_kind_check
            CHECK (order_kind IN ('purchase', 'craft', 'sell', 'use'));
    END IF;
END
$$;
