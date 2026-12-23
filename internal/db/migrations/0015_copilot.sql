-- 0015_copilot.sql: Dual-mode /copilot sessions, bounded turn history, and
-- two-phase staged execution plans (#104).
--
-- Append-only and idempotent: every statement uses IF NOT EXISTS because
-- migrations re-run on every boot under a Postgres advisory lock.

CREATE TABLE IF NOT EXISTS copilot_sessions (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id       UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    guild_id          TEXT NOT NULL,
    channel_id        TEXT NOT NULL,
    user_id           TEXT NOT NULL,
    role              TEXT NOT NULL CHECK (role IN ('dm', 'player')),
    persona_key       TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'active'
                          CHECK (status IN ('active', 'closed')),
    turn_seq          INT NOT NULL DEFAULT 0,
    context_reset_seq INT NOT NULL DEFAULT 0,
    last_activity_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- At most one active copilot session per Discord channel/thread so incoming
-- thread messages resolve unambiguously to one session.
CREATE UNIQUE INDEX IF NOT EXISTS idx_copilot_sessions_active_channel
    ON copilot_sessions(channel_id)
    WHERE status = 'active';

CREATE TABLE IF NOT EXISTS copilot_turns (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id UUID NOT NULL REFERENCES copilot_sessions(id) ON DELETE CASCADE,
    turn_seq   INT NOT NULL,
    role       TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'system_receipt')),
    content    TEXT NOT NULL,
    metadata   JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (session_id, turn_seq, role)
);

CREATE TABLE IF NOT EXISTS copilot_plans (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id    UUID NOT NULL REFERENCES copilot_sessions(id) ON DELETE CASCADE,
    campaign_id   UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    guild_id      TEXT NOT NULL,
    actor_user_id TEXT NOT NULL,
    role          TEXT NOT NULL CHECK (role IN ('dm', 'player')),
    summary       TEXT NOT NULL,
    actions       JSONB NOT NULL DEFAULT '[]'::jsonb,
    config_hash   TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'executing', 'executed', 'failed', 'cancelled', 'expired')),
    result        JSONB NOT NULL DEFAULT '{}'::jsonb,
    expires_at    TIMESTAMPTZ NOT NULL,
    decided_by    TEXT NOT NULL DEFAULT '',
    decided_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_copilot_plans_session_status
    ON copilot_plans(session_id, status);
