-- 0004_campaign_config.sql
--
-- Store an optional declarative JSON campaign configuration pack on each
-- campaign (feature module toggles, personas, channel bindings, named DC
-- formulas, and per-kind approval policies). Runs AFTER 0001-0003 on every
-- startup; strictly additive and idempotent (the migration runner has no
-- applied-version tracking and re-executes each file under an advisory lock).
--
-- Existing campaigns default to '{}' (all optional modules off, default
-- dm_review approval policy), so upgrading requires zero backfill.
ALTER TABLE campaigns
    ADD COLUMN IF NOT EXISTS config JSONB NOT NULL DEFAULT '{}'::jsonb;
