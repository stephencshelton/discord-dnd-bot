-- 0011_world_fronts.sql
--
-- Scheduled off-screen front/group simulator (#50).
--
-- Runs AFTER 0001-0010 on every startup. Strictly additive and idempotent
-- (the migration runner has no applied-version tracking and re-executes each
-- file under an advisory lock).

-- 1) Persistent off-screen fronts/factions/threats per campaign.
CREATE TABLE IF NOT EXISTS world_fronts (
    id                      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id             UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    key                     TEXT NOT NULL,
    name                    TEXT NOT NULL,
    goal                    TEXT NOT NULL DEFAULT '',
    progress                INT NOT NULL DEFAULT 0 CHECK (progress >= 0),
    max_progress            INT NOT NULL DEFAULT 6 CHECK (max_progress >= 1),
    status                  TEXT NOT NULL DEFAULT 'advancing'
                                CHECK (status IN ('advancing', 'stalled', 'crisis', 'completed')),
    difficulty_formula      TEXT NOT NULL DEFAULT '',
    modifier                INT NOT NULL DEFAULT 0,
    stalled_ticks           INT NOT NULL DEFAULT 0 CHECK (stalled_ticks >= 0),
    trigger_rules           JSONB NOT NULL DEFAULT '[]'::jsonb,
    schedule_interval_hours INT NOT NULL DEFAULT 0 CHECK (schedule_interval_hours >= 0),
    next_tick_at            TIMESTAMPTZ,
    last_tick_epoch         BIGINT NOT NULL DEFAULT 0,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, key)
);

CREATE INDEX IF NOT EXISTS idx_world_fronts_due
    ON world_fronts(next_tick_at)
    WHERE next_tick_at IS NOT NULL AND status <> 'completed';

CREATE INDEX IF NOT EXISTS idx_world_fronts_campaign
    ON world_fronts(campaign_id);

-- 2) Append-only tick history per front. UNIQUE (front_id, tick_epoch) enforces
--    idempotent worker execution under at-least-once Redis job delivery.
CREATE TABLE IF NOT EXISTS world_front_ticks (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    front_id          UUID NOT NULL REFERENCES world_fronts(id) ON DELETE CASCADE,
    campaign_id       UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    tick_epoch        BIGINT NOT NULL,
    roll              INT NOT NULL DEFAULT 0,
    modifier          INT NOT NULL DEFAULT 0,
    dc                INT NOT NULL DEFAULT 0,
    delta             INT NOT NULL DEFAULT 0,
    previous_progress INT NOT NULL,
    new_progress      INT NOT NULL,
    previous_status   TEXT NOT NULL,
    new_status        TEXT NOT NULL,
    triggered_rules   JSONB NOT NULL DEFAULT '[]'::jsonb,
    summary           TEXT NOT NULL DEFAULT '',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (front_id, tick_epoch)
);

CREATE INDEX IF NOT EXISTS idx_world_front_ticks_campaign
    ON world_front_ticks(campaign_id, created_at DESC);
