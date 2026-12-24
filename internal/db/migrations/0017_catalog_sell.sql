-- 0017_catalog_sell.sql: Expand catalog_orders.order_kind to support
-- storefront item sales ('sell') alongside purchases and crafts (#113).
--
-- Append-only and idempotent: migrations re-run on every boot under a Postgres
-- advisory lock, so DROP CONSTRAINT IF EXISTS + ADD CONSTRAINT is safe to
-- execute repeatedly.

ALTER TABLE catalog_orders
    DROP CONSTRAINT IF EXISTS catalog_orders_order_kind_check;

ALTER TABLE catalog_orders
    ADD CONSTRAINT catalog_orders_order_kind_check
    CHECK (order_kind IN ('purchase', 'craft', 'sell'));
