-- 0008_async_events.sql: Pluggable between-session async event & activity
-- engine state machine and per-turn log (#47).
--
-- Append-only and idempotent: every statement uses IF NOT EXISTS because
-- migrations re-run on every boot under a Postgres advisory lock.

CREATE TABLE IF NOT EXISTS async_events (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id     UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    character_id    UUID REFERENCES player_characters(id) ON DELETE SET NULL,
    user_id         TEXT NOT NULL,
    event_type_key  TEXT NOT NULL,
    mode            TEXT NOT NULL CHECK (mode IN ('formula_scene', 'persona_thread')),
    status          TEXT NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending', 'active', 'resolving', 'completed', 'expired', 'cancelled')),
    thread_id       TEXT,
    channel_id      TEXT NOT NULL DEFAULT '',
    turn_count      INT NOT NULL DEFAULT 0 CHECK (turn_count >= 0),
    max_turns       INT NOT NULL DEFAULT 1 CHECK (max_turns >= 1),
    next_turn_seq   INT NOT NULL DEFAULT 1 CHECK (next_turn_seq >= 1),
    state           JSONB NOT NULL DEFAULT '{}'::jsonb,
    idempotency_key TEXT NOT NULL,
    expires_at      TIMESTAMPTZ NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at    TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_async_events_campaign_idempotency
    ON async_events(campaign_id, idempotency_key);

CREATE INDEX IF NOT EXISTS idx_async_events_campaign_status
    ON async_events(campaign_id, status, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_async_events_active_thread
    ON async_events(thread_id)
    WHERE thread_id IS NOT NULL AND status IN ('pending', 'active', 'resolving');

CREATE INDEX IF NOT EXISTS idx_async_events_expires_active
    ON async_events(expires_at)
    WHERE status IN ('pending', 'active', 'resolving');

CREATE TABLE IF NOT EXISTS async_event_turns (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    event_id    UUID NOT NULL REFERENCES async_events(id) ON DELETE CASCADE,
    turn_number INT NOT NULL CHECK (turn_number >= 1),
    role        TEXT NOT NULL CHECK (role IN ('system', 'player', 'persona')),
    content     TEXT NOT NULL,
    metadata    JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (event_id, turn_number)
);

CREATE INDEX IF NOT EXISTS idx_async_event_turns_event_turn
    ON async_event_turns(event_id, turn_number ASC);
