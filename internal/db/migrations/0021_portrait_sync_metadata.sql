-- 0021_portrait_sync_metadata.sql
--
-- Tracks the provenance (manual /portrait set vs automatic VTT avatar sync)
-- and SHA-256 content hash of each stored reference portrait so Foundry avatar
-- syncs can deduplicate unchanged uploads and never overwrite a manual portrait.
--
-- Runs AFTER 0001-0020 on every startup. Strictly additive and idempotent
-- (the migration runner has no applied-version tracking and re-executes each
-- file under an advisory lock).

ALTER TABLE reference_portraits
    ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'manual';

ALTER TABLE reference_portraits
    ADD COLUMN IF NOT EXISTS content_sha256 TEXT NOT NULL DEFAULT '';
