-- 0010_sealed_drops.sql: Sealed drops (containers, offers, private messages)
-- and per-player opt-in consent preferences (#49).
--
-- Append-only and idempotent: every statement uses IF NOT EXISTS because
-- migrations re-run on every boot under a Postgres advisory lock.

CREATE TABLE IF NOT EXISTS sealed_drops (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id       UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    recipient_user_id TEXT NOT NULL,
    character_id      UUID REFERENCES player_characters(id) ON DELETE SET NULL,
    kind              TEXT NOT NULL CHECK (kind IN ('container', 'offer', 'message')),
    title             TEXT NOT NULL,
    persona_key       TEXT NOT NULL DEFAULT '',
    sealed_summary    TEXT NOT NULL DEFAULT '',
    reveal_payload    JSONB NOT NULL DEFAULT '{}'::jsonb,
    opt_in_tag        TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'queued'
                          CHECK (status IN ('queued', 'delivered', 'delivery_failed', 'opened', 'accepted', 'declined', 'expired')),
    delivery_error    TEXT NOT NULL DEFAULT '',
    idempotency_key   TEXT NOT NULL,
    expires_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    claimed_at        TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_sealed_drops_campaign_idempotency
    ON sealed_drops(campaign_id, idempotency_key);

CREATE INDEX IF NOT EXISTS idx_sealed_drops_recipient_status
    ON sealed_drops(campaign_id, recipient_user_id, status, created_at DESC);

CREATE TABLE IF NOT EXISTS player_drop_opt_ins (
    campaign_id UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    user_id     TEXT NOT NULL,
    opt_in_tag  TEXT NOT NULL,
    enabled     BOOLEAN NOT NULL DEFAULT false,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (campaign_id, user_id, opt_in_tag)
);
