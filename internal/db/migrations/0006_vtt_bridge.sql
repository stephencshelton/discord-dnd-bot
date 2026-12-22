-- 0006_vtt_bridge.sql
--
-- External VTT bridge tables (#45): campaign-scoped bearer tokens, character
-- sheet snapshots pushed from a VTT (e.g., Foundry VTT), and a transactional
-- mutation outbox for applying bot-originated changes back to the VTT.
--
-- Runs AFTER 0001-0005 on every startup. Strictly additive and idempotent
-- (the migration runner has no applied-version tracking and re-executes each
-- file under an advisory lock).

-- 1) Campaign-scoped bearer tokens for external VTT clients. Only the SHA-256
--    hex digest of the raw token is stored; raw tokens are returned once at
--    creation time and never persisted or logged.
CREATE TABLE IF NOT EXISTS vtt_bridge_tokens (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id  UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    label        TEXT NOT NULL DEFAULT '',
    token_hash   TEXT NOT NULL UNIQUE,
    revoked_at   TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_vtt_bridge_tokens_campaign
    ON vtt_bridge_tokens(campaign_id);

-- 2) System-agnostic character sheet snapshots synced from the external VTT.
--    system_data stores generic stats, currencies, inventory, meters, and
--    statuses so the bridge stays RPG-system-agnostic.
CREATE TABLE IF NOT EXISTS vtt_character_snapshots (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id       UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    external_actor_id TEXT NOT NULL,
    discord_user_id   TEXT NOT NULL DEFAULT '',
    name              TEXT NOT NULL,
    system_data       JSONB NOT NULL DEFAULT '{}'::jsonb,
    version           BIGINT NOT NULL DEFAULT 1,
    synced_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, external_actor_id)
);

CREATE INDEX IF NOT EXISTS idx_vtt_character_snapshots_campaign_user
    ON vtt_character_snapshots(campaign_id, discord_user_id);

-- 3) Transactional outbox for mutations queued by the bot for the external VTT
--    to claim and apply. currency_key and currency_delta are stored as first-
--    class columns so pending debits can be summed atomically to prevent
--    double-spending while the VTT is offline.
CREATE TABLE IF NOT EXISTS vtt_mutation_outbox (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id       UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    external_actor_id TEXT NOT NULL,
    discord_user_id   TEXT NOT NULL DEFAULT '',
    kind              TEXT NOT NULL,
    payload           JSONB NOT NULL DEFAULT '{}'::jsonb,
    currency_key      TEXT NOT NULL DEFAULT '',
    currency_delta    BIGINT NOT NULL DEFAULT 0,
    idempotency_key   TEXT NOT NULL,
    correlation_id    TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'pending',
    error_message     TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    dispatched_at     TIMESTAMPTZ,
    applied_at        TIMESTAMPTZ,
    UNIQUE (campaign_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_vtt_mutation_outbox_campaign_status_created
    ON vtt_mutation_outbox(campaign_id, status, created_at);

CREATE INDEX IF NOT EXISTS idx_vtt_mutation_outbox_campaign_actor_status
    ON vtt_mutation_outbox(campaign_id, external_actor_id, status);
