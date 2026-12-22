-- 0007_clocks_and_trackers.sql
--
-- Generic, RPG-system-agnostic campaign clocks, per-character numeric trackers
-- (meters), and an append-only idempotent audit ledger (#46).
--
-- Runs AFTER 0001-0006 on every startup. Strictly additive and idempotent
-- (the migration runner has no applied-version tracking and re-executes each
-- file under an advisory lock).

-- 1) Campaign-scoped clocks (progress clocks, countdown timers, heat/threat
--    tracks, etc.). hard_capped enforces [0, max_value] bounds on every delta.
CREATE TABLE IF NOT EXISTS campaign_clocks (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id   UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    key           TEXT NOT NULL,
    label         TEXT NOT NULL,
    unit          TEXT NOT NULL DEFAULT 'segments',
    current_value BIGINT NOT NULL DEFAULT 0,
    max_value     BIGINT NOT NULL DEFAULT 0,
    direction     TEXT NOT NULL DEFAULT 'count_down',
    hard_capped   BOOLEAN NOT NULL DEFAULT true,
    visibility    TEXT NOT NULL DEFAULT 'public',
    metadata      JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, key)
);

CREATE INDEX IF NOT EXISTS idx_campaign_clocks_campaign
    ON campaign_clocks(campaign_id);

-- 2) Per-character numeric meters/trackers (e.g., stress, luck, mana, ammo).
--    When vtt_meter_key is non-empty and the character has a synced VTT
--    snapshot, adjustments atomically enqueue a VTT adjust_meter mutation.
CREATE TABLE IF NOT EXISTS character_trackers (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id   UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    character_id  UUID NOT NULL REFERENCES player_characters(id) ON DELETE CASCADE,
    key           TEXT NOT NULL,
    label         TEXT NOT NULL,
    value         BIGINT NOT NULL DEFAULT 0,
    min_value     BIGINT,
    max_value     BIGINT,
    vtt_meter_key TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, character_id, key)
);

CREATE INDEX IF NOT EXISTS idx_character_trackers_campaign_key
    ON character_trackers(campaign_id, key);

-- 3) Append-only audit ledger for clock and character-tracker mutations.
--    UNIQUE (campaign_id, idempotency_key) prevents duplicate application on
--    concurrent retries or replays.
CREATE TABLE IF NOT EXISTS tracker_ledger (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id     UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    target_kind     TEXT NOT NULL,
    target_key      TEXT NOT NULL,
    character_id    UUID REFERENCES player_characters(id) ON DELETE SET NULL,
    actor_user_id   TEXT NOT NULL DEFAULT '',
    source          TEXT NOT NULL DEFAULT '',
    delta           BIGINT NOT NULL,
    resulting_value BIGINT NOT NULL,
    reason          TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_tracker_ledger_campaign_created
    ON tracker_ledger(campaign_id, created_at DESC);
