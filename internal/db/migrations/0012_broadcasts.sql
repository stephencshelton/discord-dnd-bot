-- 0012_broadcasts.sql
--
-- Scheduled in-world broadcast generator with optional outbound webhook seam (#51).
--
-- Runs AFTER 0001-0011 on every startup. Strictly additive and idempotent
-- (the migration runner has no applied-version tracking and re-executes each
-- file under an advisory lock).

-- 1) Persisted in-world broadcasts per campaign window. UNIQUE (campaign_id, window_key)
--    enforces idempotent worker execution under at-least-once Redis job delivery so
--    retries never double-post to Discord or double-fire outbound webhooks.
CREATE TABLE IF NOT EXISTS broadcasts (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id        UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    window_key         TEXT NOT NULL,
    persona_key        TEXT NOT NULL DEFAULT '',
    title              TEXT NOT NULL DEFAULT '',
    content            TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'pending'
                           CHECK (status IN ('pending', 'pending_review', 'published', 'failed', 'rejected')),
    proposal_id        UUID REFERENCES state_proposals(id) ON DELETE SET NULL,
    discord_channel_id TEXT NOT NULL DEFAULT '',
    discord_message_id TEXT NOT NULL DEFAULT '',
    webhook_status     TEXT NOT NULL DEFAULT 'skipped'
                           CHECK (webhook_status IN ('skipped', 'delivered', 'failed')),
    webhook_error      TEXT NOT NULL DEFAULT '',
    window_since       TIMESTAMPTZ,
    published_at       TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (campaign_id, window_key)
);

CREATE INDEX IF NOT EXISTS idx_broadcasts_campaign_published
    ON broadcasts(campaign_id, published_at DESC);

CREATE INDEX IF NOT EXISTS idx_broadcasts_campaign_status
    ON broadcasts(campaign_id, status, created_at DESC);

-- 2) Per-campaign broadcast schedule and monotonic window epoch allocator.
--    ClaimDueBroadcasts uses FOR UPDATE SKIP LOCKED to advance next_run_at and
--    allocate a unique last_window_epoch atomically across restarts/replicas.
CREATE TABLE IF NOT EXISTS broadcast_schedules (
    campaign_id       UUID PRIMARY KEY REFERENCES campaigns(id) ON DELETE CASCADE,
    interval_hours    INT NOT NULL DEFAULT 0 CHECK (interval_hours >= 0),
    next_run_at       TIMESTAMPTZ,
    last_window_epoch BIGINT NOT NULL DEFAULT 0,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_broadcast_schedules_due
    ON broadcast_schedules(next_run_at)
    WHERE next_run_at IS NOT NULL AND interval_hours > 0;
