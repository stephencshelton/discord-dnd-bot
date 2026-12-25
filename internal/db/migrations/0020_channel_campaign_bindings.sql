-- Per-channel campaign bindings allow multiple campaigns in the same guild to
-- run concurrently in separate channels (with threads inheriting their parent
-- channel's binding) without fighting over the guild's single active_campaign
-- pointer. Per-campaign notes_channel_id overrides guilds.notes_channel_id so
-- session notes and reminders route to each campaign's own channel.

CREATE TABLE IF NOT EXISTS channel_campaigns (
    channel_id  TEXT PRIMARY KEY,
    guild_id    TEXT NOT NULL,
    campaign_id UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_channel_campaigns_guild
    ON channel_campaigns (guild_id, campaign_id);

ALTER TABLE campaigns ADD COLUMN IF NOT EXISTS notes_channel_id TEXT;
