-- 0005_proposal_kinds_ledger.sql
--
-- Pluggable proposal kinds and append-only campaign ledger (#35).
--
-- Runs AFTER 0001-0004 on every startup. Strictly additive and idempotent
-- (the migration runner has no applied-version tracking and re-executes each
-- file under an advisory lock).
--
-- 1) Discriminate proposals by kind (default 'world_state' so existing rows
--    require zero backfill) and index (campaign_id, proposal_kind, status) for
--    kind-filtered /review-session queues.
ALTER TABLE state_proposals
    ADD COLUMN IF NOT EXISTS proposal_kind TEXT NOT NULL DEFAULT 'world_state';

CREATE INDEX IF NOT EXISTS idx_state_proposals_campaign_kind_status
    ON state_proposals(campaign_id, proposal_kind, status);

-- 2) Append-only campaign_ledger table. Every approved proposal records an
--    idempotent ledger entry (keyed by proposal_id when derived from a
--    proposal), serving both as an audit trail for world_state approvals and
--    as the default persistence target for ledger-only proposal kinds.
CREATE TABLE IF NOT EXISTS campaign_ledger (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    session_id  UUID REFERENCES sessions(id) ON DELETE SET NULL,
    proposal_id UUID REFERENCES state_proposals(id) ON DELETE SET NULL,
    kind        TEXT NOT NULL,
    title       TEXT NOT NULL,
    summary     TEXT NOT NULL DEFAULT '',
    evidence    TEXT NOT NULL DEFAULT '',
    payload     JSONB NOT NULL DEFAULT '{}'::jsonb,
    approved_by TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Guarantees idempotent ledger writes when a proposal approval is retried or
-- double-clicked, while still allowing direct ledger entries with NULL
-- proposal_id.
CREATE UNIQUE INDEX IF NOT EXISTS uq_campaign_ledger_proposal
    ON campaign_ledger(proposal_id) WHERE proposal_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_campaign_ledger_campaign_kind_created
    ON campaign_ledger(campaign_id, kind, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_campaign_ledger_campaign_created
    ON campaign_ledger(campaign_id, created_at DESC);
