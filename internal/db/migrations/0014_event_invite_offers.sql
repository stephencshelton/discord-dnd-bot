-- 0014_event_invite_offers.sql: Expand event_invites.status lifecycle to
-- support player-facing Show Offer Cards (offered -> accepted | declined) (#93).
--
-- Append-only and idempotent: migrations re-run on every boot under a Postgres
-- advisory lock, so DROP CONSTRAINT IF EXISTS + ADD CONSTRAINT is safe to
-- execute repeatedly.

ALTER TABLE event_invites
    DROP CONSTRAINT IF EXISTS event_invites_status_check;

ALTER TABLE event_invites
    ADD CONSTRAINT event_invites_status_check
    CHECK (status IN ('pending', 'offered', 'accepted', 'declined', 'dispatched', 'rejected'));
