-- 0009_catalog_orders.sql: Between-session catalog storefront & crafting
-- exchange transaction history and stock/per-player limit tracking (#48).
--
-- Append-only and idempotent: every statement uses IF NOT EXISTS because
-- migrations re-run on every boot under a Postgres advisory lock.

CREATE TABLE IF NOT EXISTS catalog_orders (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id       UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    user_id           TEXT NOT NULL,
    external_actor_id TEXT NOT NULL,
    order_kind        TEXT NOT NULL CHECK (order_kind IN ('purchase', 'craft')),
    item_key          TEXT NOT NULL,
    item_name         TEXT NOT NULL,
    quantity          INT NOT NULL DEFAULT 1 CHECK (quantity >= 1),
    currency_key      TEXT NOT NULL DEFAULT '',
    currency_cost     BIGINT NOT NULL DEFAULT 0 CHECK (currency_cost >= 0),
    clock_key         TEXT NOT NULL DEFAULT '',
    clock_cost        BIGINT NOT NULL DEFAULT 0 CHECK (clock_cost >= 0),
    status            TEXT NOT NULL DEFAULT 'completed'
                          CHECK (status IN ('completed', 'pending_review', 'rejected', 'failed')),
    proposal_id       UUID REFERENCES state_proposals(id) ON DELETE SET NULL,
    idempotency_key   TEXT NOT NULL,
    payload           JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_catalog_orders_campaign_idempotency
    ON catalog_orders(campaign_id, idempotency_key);

CREATE INDEX IF NOT EXISTS idx_catalog_orders_stock
    ON catalog_orders(campaign_id, order_kind, item_key, status);

CREATE INDEX IF NOT EXISTS idx_catalog_orders_user_item
    ON catalog_orders(campaign_id, user_id, order_kind, item_key, status);

CREATE INDEX IF NOT EXISTS idx_catalog_orders_campaign_user_created
    ON catalog_orders(campaign_id, user_id, created_at DESC);
