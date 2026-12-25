-- Reference portraits for characters, campaign-pack personas, and world entities.
-- Stored as metadata pointing to S3 objects (portraits/<campaign>/<kind>/<key>.<ext>)
-- so multimodal /art generation can attach visual references without storing
-- multi-megabyte image blobs in PostgreSQL.

CREATE TABLE IF NOT EXISTS reference_portraits (
    campaign_id  UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    subject_kind TEXT NOT NULL CHECK (subject_kind IN ('character', 'persona', 'world_entity')),
    subject_key  TEXT NOT NULL,
    subject_name TEXT NOT NULL,
    storage_key  TEXT NOT NULL,
    content_type TEXT NOT NULL DEFAULT 'image/png',
    size_bytes   BIGINT NOT NULL DEFAULT 0,
    uploaded_by  TEXT NOT NULL DEFAULT '',
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (campaign_id, subject_kind, subject_key)
);

CREATE INDEX IF NOT EXISTS idx_reference_portraits_campaign
    ON reference_portraits (campaign_id, subject_kind, subject_name);
