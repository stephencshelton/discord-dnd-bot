-- 0016_vtt_actor_links.sql
--
-- Preserves Foundry actor types on synced snapshots and introduces an explicit
-- bot-owned mapping table (vtt_actor_links) between Foundry actors, Discord
-- users, and optional player_characters records. Keeping links in a dedicated
-- table prevents Foundry snapshot syncs from wiping user bindings and allows
-- deterministic primary-actor selection when a player owns multiple actors
-- (e.g., character + familiar/loot or multiple DCC funnel PCs).
--
-- Runs AFTER 0001-0015 on every startup. Strictly additive and idempotent
-- (the migration runner has no applied-version tracking and re-executes each
-- file under an advisory lock).

ALTER TABLE vtt_character_snapshots
    ADD COLUMN IF NOT EXISTS actor_type TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS vtt_actor_links (
    campaign_id         UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    external_actor_id   TEXT NOT NULL,
    discord_user_id     TEXT NOT NULL,
    player_character_id UUID REFERENCES player_characters(id) ON DELETE SET NULL,
    is_primary          BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (campaign_id, external_actor_id)
);

CREATE INDEX IF NOT EXISTS idx_vtt_actor_links_campaign_user_primary
    ON vtt_actor_links(campaign_id, discord_user_id, is_primary DESC, updated_at DESC);

CREATE UNIQUE INDEX IF NOT EXISTS idx_vtt_actor_links_one_primary
    ON vtt_actor_links(campaign_id, discord_user_id)
    WHERE is_primary;
