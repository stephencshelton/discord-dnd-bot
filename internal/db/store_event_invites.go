package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Event invite status constants matching the CHECK constraint in
// 0013_event_invites.sql and 0014_event_invite_offers.sql.
const (
	EventInviteStatusPending    = "pending"
	EventInviteStatusOffered    = "offered"
	EventInviteStatusAccepted   = "accepted"
	EventInviteStatusDeclined   = "declined"
	EventInviteStatusDispatched = "dispatched"
	EventInviteStatusRejected   = "rejected"

	// defaultPendingEventInvitesLimit bounds ListPendingEventInvites when callers
	// pass a non-positive limit.
	defaultPendingEventInvitesLimit = 20

	// defaultOfferedEventInvitesLimit bounds ListOfferedEventInvitesForUser when
	// callers pass a non-positive limit.
	defaultOfferedEventInvitesLimit = 5
)

// EventInvite is one rolled post-session dm_only event invite candidate
// awaiting DM review (Dispatch or Reject) (#89).
type EventInvite struct {
	ID                uuid.UUID
	CampaignID        uuid.UUID
	SessionID         *uuid.UUID
	EventTypeKey      string
	TargetUserID      string
	CharacterID       *uuid.UUID
	CharacterName     string
	HookNote          string
	Status            string
	DispatchedEventID *uuid.UUID
	IdempotencyKey    string
	DecidedBy         string
	DecidedAt         *time.Time
	CreatedAt         time.Time
}

const eventInviteCols = `id, campaign_id, session_id, event_type_key, target_user_id,
	character_id, character_name, hook_note, status, dispatched_event_id,
	idempotency_key, decided_by, decided_at, created_at`

func scanEventInvite(row pgx.Row) (*EventInvite, error) {
	var inv EventInvite
	err := row.Scan(
		&inv.ID, &inv.CampaignID, &inv.SessionID, &inv.EventTypeKey, &inv.TargetUserID,
		&inv.CharacterID, &inv.CharacterName, &inv.HookNote, &inv.Status, &inv.DispatchedEventID,
		&inv.IdempotencyKey, &inv.DecidedBy, &inv.DecidedAt, &inv.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &inv, nil
}

// CreateEventInvite inserts a rolled event invite idempotently on
// idempotency_key. On duplicate idempotency_key it returns the existing row
// with created=false so at-least-once worker retries never duplicate invites.
func (s *Store) CreateEventInvite(ctx context.Context, inv EventInvite) (*EventInvite, bool, error) {
	if inv.ID == uuid.Nil {
		inv.ID = uuid.New()
	}
	if inv.Status == "" {
		inv.Status = EventInviteStatusPending
	}

	inserted, err := scanEventInvite(s.db.Pool.QueryRow(ctx,
		`INSERT INTO event_invites
			(id, campaign_id, session_id, event_type_key, target_user_id,
			 character_id, character_name, hook_note, status, dispatched_event_id,
			 idempotency_key, decided_by, decided_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (idempotency_key) DO NOTHING
		 RETURNING `+eventInviteCols,
		inv.ID, inv.CampaignID, inv.SessionID, inv.EventTypeKey, inv.TargetUserID,
		inv.CharacterID, inv.CharacterName, inv.HookNote, inv.Status, inv.DispatchedEventID,
		inv.IdempotencyKey, inv.DecidedBy, inv.DecidedAt,
	))
	if err == nil {
		return inserted, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("insert event invite: %w", err)
	}

	existing, ferr := scanEventInvite(s.db.Pool.QueryRow(ctx,
		`SELECT `+eventInviteCols+` FROM event_invites WHERE idempotency_key=$1`,
		inv.IdempotencyKey,
	))
	if ferr != nil {
		return nil, false, fmt.Errorf("fetch existing event invite: %w", ferr)
	}
	return existing, false, nil
}

// GetEventInvite loads one event invite by ID. Returns nil, nil when not found.
func (s *Store) GetEventInvite(ctx context.Context, id uuid.UUID) (*EventInvite, error) {
	inv, err := scanEventInvite(s.db.Pool.QueryRow(ctx,
		`SELECT `+eventInviteCols+` FROM event_invites WHERE id=$1`, id,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get event invite %s: %w", id, err)
	}
	return inv, nil
}

// ListPendingEventInvites returns pending event invites for campaignID ordered
// newest first.
func (s *Store) ListPendingEventInvites(ctx context.Context, campaignID uuid.UUID, limit int) ([]EventInvite, error) {
	if limit <= 0 {
		limit = defaultPendingEventInvitesLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+eventInviteCols+`
		 FROM event_invites
		 WHERE campaign_id=$1 AND status=$2
		 ORDER BY created_at DESC
		 LIMIT $3`,
		campaignID, EventInviteStatusPending, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending event invites: %w", err)
	}
	defer rows.Close()

	var out []EventInvite
	for rows.Next() {
		inv, err := scanEventInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *inv)
	}
	return out, rows.Err()
}

// ListOfferedEventInvitesForUser returns offered dm_only event invites awaiting
// userID's Accept/Decline response in campaignID, ordered newest first.
func (s *Store) ListOfferedEventInvitesForUser(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]EventInvite, error) {
	if limit <= 0 {
		limit = defaultOfferedEventInvitesLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+eventInviteCols+`
		 FROM event_invites
		 WHERE campaign_id=$1 AND target_user_id=$2 AND status=$3
		 ORDER BY created_at DESC
		 LIMIT $4`,
		campaignID, userID, EventInviteStatusOffered, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list offered event invites for user: %w", err)
	}
	defer rows.Close()

	var out []EventInvite
	for rows.Next() {
		inv, err := scanEventInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *inv)
	}
	return out, rows.Err()
}

// TransitionEventInviteStatus atomically transitions an event invite from
// fromStatus to toStatus (WHERE id=$1 AND status=$2). Returns transitioned=false
// when the invite was no longer in fromStatus, preventing concurrent button
// clicks from double-dispatching or double-deciding the same invite.
//
// When transitioning back to pending (e.g. reverting a claim after a failed
// launch before event creation), decided_at is cleared to NULL.
func (s *Store) TransitionEventInviteStatus(
	ctx context.Context,
	id uuid.UUID,
	fromStatus, toStatus, decidedBy string,
	dispatchedEventID *uuid.UUID,
) (*EventInvite, bool, error) {
	inv, err := scanEventInvite(s.db.Pool.QueryRow(ctx,
		`UPDATE event_invites
		 SET status=$3,
		     decided_by=$4,
		     decided_at=CASE WHEN $3 = 'pending' THEN NULL ELSE now() END,
		     dispatched_event_id=$5
		 WHERE id=$1 AND status=$2
		 RETURNING `+eventInviteCols,
		id, fromStatus, toStatus, decidedBy, dispatchedEventID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("transition event invite %s (%s -> %s): %w", id, fromStatus, toStatus, err)
	}
	return inv, true, nil
}

// SetEventInviteDispatchedEvent records the created async_events.id on an
// already-claimed dispatched invite.
func (s *Store) SetEventInviteDispatchedEvent(ctx context.Context, inviteID, eventID uuid.UUID) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE event_invites SET dispatched_event_id=$2 WHERE id=$1`,
		inviteID, eventID,
	)
	if err != nil {
		return fmt.Errorf("set dispatched event on invite %s: %w", inviteID, err)
	}
	return nil
}
