-- 0013_event_invites.sql: Post-session weighted random event invite queue
-- awaiting DM Dispatch or Reject review (#89).
--
-- Append-only and idempotent: every statement uses IF NOT EXISTS because
-- migrations re-run on every boot under a Postgres advisory lock.

CREATE TABLE IF NOT EXISTS event_invites (
    id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id         UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    session_id          UUID REFERENCES sessions(id) ON DELETE SET NULL,
    event_type_key      TEXT NOT NULL,
    target_user_id      TEXT NOT NULL,
    character_id        UUID REFERENCES player_characters(id) ON DELETE SET NULL,
    character_name      TEXT NOT NULL DEFAULT '',
    hook_note           TEXT NOT NULL DEFAULT '',
    status              TEXT NOT NULL DEFAULT 'pending'
                            CHECK (status IN ('pending', 'dispatched', 'rejected')),
    dispatched_event_id UUID REFERENCES async_events(id) ON DELETE SET NULL,
    idempotency_key     TEXT NOT NULL UNIQUE,
    decided_by          TEXT NOT NULL DEFAULT '',
    decided_at          TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_event_invites_campaign_status
    ON event_invites(campaign_id, status, created_at DESC);
