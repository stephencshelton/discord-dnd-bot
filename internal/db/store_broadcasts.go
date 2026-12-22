package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
)

const (
	// defaultDueBroadcastsLimit bounds how many due broadcast schedules a single
	// scheduler poll claims at once so bursts drain smoothly.
	defaultDueBroadcastsLimit = 50

	// defaultBroadcastFrontTicksLimit bounds front tick lookups when the caller
	// omits or passes a non-positive limit.
	defaultBroadcastFrontTicksLimit = 20

	// maxBroadcastWebhookErrorRunes caps stored webhook_error strings on
	// broadcasts rows using UTF-8 rune boundaries.
	maxBroadcastWebhookErrorRunes = 500
)

// Broadcast is one persisted in-world broadcast row in broadcasts (#51).
type Broadcast struct {
	ID               uuid.UUID
	CampaignID       uuid.UUID
	WindowKey        string
	PersonaKey       string
	Title            string
	Content          string
	Status           string
	ProposalID       *uuid.UUID
	DiscordChannelID string
	DiscordMessageID string
	WebhookStatus    string
	WebhookError     string
	WindowSince      *time.Time
	PublishedAt      *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// BroadcastSchedule tracks a campaign's recurring broadcast cadence and
// monotonic window epoch counter in broadcast_schedules.
type BroadcastSchedule struct {
	CampaignID      uuid.UUID
	IntervalHours   int
	NextRunAt       *time.Time
	LastWindowEpoch int64
	UpdatedAt       time.Time
}

const broadcastCols = `id, campaign_id, window_key, persona_key, title, content, status,
	proposal_id, discord_channel_id, discord_message_id, webhook_status, webhook_error,
	window_since, published_at, created_at, updated_at`

const broadcastScheduleCols = `campaign_id, interval_hours, next_run_at, last_window_epoch, updated_at`

func scanBroadcast(row pgx.Row) (*Broadcast, error) {
	var b Broadcast
	if err := row.Scan(
		&b.ID, &b.CampaignID, &b.WindowKey, &b.PersonaKey, &b.Title, &b.Content, &b.Status,
		&b.ProposalID, &b.DiscordChannelID, &b.DiscordMessageID, &b.WebhookStatus, &b.WebhookError,
		&b.WindowSince, &b.PublishedAt, &b.CreatedAt, &b.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &b, nil
}

func scanBroadcastSchedule(row pgx.Row) (*BroadcastSchedule, error) {
	var s BroadcastSchedule
	if err := row.Scan(
		&s.CampaignID, &s.IntervalHours, &s.NextRunAt, &s.LastWindowEpoch, &s.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &s, nil
}

func collectBroadcastSchedules(rows pgx.Rows) ([]BroadcastSchedule, error) {
	var out []BroadcastSchedule
	for rows.Next() {
		s, err := scanBroadcastSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// GetBroadcastByWindow fetches a broadcast by its idempotency key
// (campaign_id, window_key). Returns ErrNotFound if not yet recorded.
func (s *Store) GetBroadcastByWindow(ctx context.Context, campaignID uuid.UUID, windowKey string) (*Broadcast, error) {
	row := s.db.Pool.QueryRow(ctx,
		`SELECT `+broadcastCols+` FROM broadcasts WHERE campaign_id=$1 AND window_key=$2`,
		campaignID, windowKey)
	b, err := scanBroadcast(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

// LatestPublishedBroadcastTime returns the most recent published_at timestamp
// for a campaign, or (nil, nil) when no broadcast has been published yet.
func (s *Store) LatestPublishedBroadcastTime(ctx context.Context, campaignID uuid.UUID) (*time.Time, error) {
	var publishedAt *time.Time
	err := s.db.Pool.QueryRow(ctx,
		`SELECT MAX(published_at) FROM broadcasts
		 WHERE campaign_id=$1 AND status='published' AND published_at IS NOT NULL`,
		campaignID).Scan(&publishedAt)
	if err != nil {
		return nil, fmt.Errorf("latest published broadcast time: %w", err)
	}
	return publishedAt, nil
}

// UpsertBroadcastSchedule creates or updates a campaign's recurring broadcast
// schedule. When intervalHours <= 0, automatic scheduling is disabled
// (next_run_at = NULL) while preserving last_window_epoch. When intervalHours
// > 0, an existing next_run_at is preserved unless previously unset.
func (s *Store) UpsertBroadcastSchedule(ctx context.Context, campaignID uuid.UUID, intervalHours int, now time.Time) (*BroadcastSchedule, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if intervalHours < 0 {
		intervalHours = 0
	}
	var nextRun *time.Time
	if intervalHours > 0 {
		t := now.Add(time.Duration(intervalHours) * time.Hour)
		nextRun = &t
	}
	row := s.db.Pool.QueryRow(ctx,
		`INSERT INTO broadcast_schedules (campaign_id, interval_hours, next_run_at, last_window_epoch, updated_at)
		 VALUES ($1, $2, $3, 0, $4)
		 ON CONFLICT (campaign_id) DO UPDATE SET
		   interval_hours = EXCLUDED.interval_hours,
		   next_run_at = CASE
		     WHEN EXCLUDED.interval_hours <= 0 THEN NULL
		     WHEN broadcast_schedules.next_run_at IS NULL THEN EXCLUDED.next_run_at
		     ELSE broadcast_schedules.next_run_at
		   END,
		   updated_at = EXCLUDED.updated_at
		 RETURNING `+broadcastScheduleCols,
		campaignID, intervalHours, nextRun, now)
	return scanBroadcastSchedule(row)
}

// SyncBroadcastSchedule synchronizes a campaign's broadcast_schedules row from
// pack.Broadcast (setting interval_hours=0 when pack.Broadcast is nil or
// disabled).
func (s *Store) SyncBroadcastSchedule(ctx context.Context, campaignID uuid.UUID, pack *campaignpack.Pack, now time.Time) error {
	interval := 0
	if pack != nil && pack.Broadcast != nil && pack.Broadcast.ScheduleIntervalHours > 0 {
		interval = pack.Broadcast.ScheduleIntervalHours
	}
	_, err := s.UpsertBroadcastSchedule(ctx, campaignID, interval, now)
	return err
}

// ClaimDueBroadcasts atomically claims up to limit scheduled campaigns whose
// next_run_at <= now, advancing next_run_at by interval_hours and incrementing
// last_window_epoch under FOR UPDATE SKIP LOCKED so restarts or concurrent
// scheduler replicas never double-enqueue the same window.
func (s *Store) ClaimDueBroadcasts(ctx context.Context, now time.Time, limit int) ([]BroadcastSchedule, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = defaultDueBroadcastsLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`UPDATE broadcast_schedules
		 SET next_run_at = $1 + make_interval(hours => interval_hours),
		     last_window_epoch = last_window_epoch + 1,
		     updated_at = $1
		 WHERE campaign_id IN (
		     SELECT campaign_id FROM broadcast_schedules
		     WHERE next_run_at IS NOT NULL
		       AND next_run_at <= $1
		       AND interval_hours > 0
		     ORDER BY next_run_at ASC, campaign_id ASC
		     LIMIT $2
		     FOR UPDATE SKIP LOCKED
		 )
		 RETURNING `+broadcastScheduleCols, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim due broadcasts: %w", err)
	}
	defer rows.Close()
	return collectBroadcastSchedules(rows)
}

// AllocateManualBroadcastWindow atomically increments last_window_epoch for
// campaignID (inserting a manual-only schedule row if none exists yet) and
// returns the updated BroadcastSchedule for /broadcast run.
func (s *Store) AllocateManualBroadcastWindow(ctx context.Context, campaignID uuid.UUID) (*BroadcastSchedule, error) {
	row := s.db.Pool.QueryRow(ctx,
		`INSERT INTO broadcast_schedules (campaign_id, interval_hours, next_run_at, last_window_epoch, updated_at)
		 VALUES ($1, 0, NULL, 1, now())
		 ON CONFLICT (campaign_id) DO UPDATE SET
		   last_window_epoch = broadcast_schedules.last_window_epoch + 1,
		   updated_at = now()
		 RETURNING `+broadcastScheduleCols, campaignID)
	sched, err := scanBroadcastSchedule(row)
	if err != nil {
		return nil, fmt.Errorf("allocate manual broadcast window: %w", err)
	}
	return sched, nil
}

// RecordBroadcastResult atomically records a generated broadcast row (and,
// when proposal != nil, its paired state_proposals row) inside a single
// Postgres transaction. UNIQUE (campaign_id, window_key) with ON CONFLICT DO
// NOTHING guarantees idempotent replay under at-least-once Redis delivery:
// state_proposals is written ONLY when the broadcast row is newly inserted.
// Returns (nil, false, nil) when (campaign_id, window_key) was already committed.
func (s *Store) RecordBroadcastResult(ctx context.Context, b Broadcast, proposal *StateProposal) (*Broadcast, bool, error) {
	if strings.TrimSpace(b.Status) == "" {
		b.Status = "pending"
	}
	if strings.TrimSpace(b.WebhookStatus) == "" {
		b.WebhookStatus = "skipped"
	}
	b.WebhookError = truncateRunesDB(b.WebhookError, maxBroadcastWebhookErrorRunes)

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	inserted, err := scanBroadcast(tx.QueryRow(ctx,
		`INSERT INTO broadcasts
		   (campaign_id, window_key, persona_key, title, content, status,
		    proposal_id, discord_channel_id, discord_message_id,
		    webhook_status, webhook_error, window_since, published_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		 ON CONFLICT (campaign_id, window_key) DO NOTHING
		 RETURNING `+broadcastCols,
		b.CampaignID, b.WindowKey, b.PersonaKey, b.Title, b.Content, b.Status,
		b.ProposalID, b.DiscordChannelID, b.DiscordMessageID,
		b.WebhookStatus, b.WebhookError, b.WindowSince, b.PublishedAt,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("insert broadcast: %w", err)
	}

	if proposal != nil {
		p := *proposal
		patch, merr := marshalMetadata(p.Patch)
		if merr != nil {
			return nil, false, fmt.Errorf("marshal broadcast proposal patch: %w", merr)
		}
		if p.Status == "" {
			p.Status = ProposalPending
		}
		p.ProposalKind = proposalKindOrDefault(p.ProposalKind)
		var propID uuid.UUID
		if err := tx.QueryRow(ctx,
			`INSERT INTO state_proposals
			   (campaign_id, session_id, proposal_kind, action, entity_kind, entity_id, entity_name,
			    patch, explanation, evidence, confidence, status)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			 RETURNING id`,
			p.CampaignID, p.SessionID, p.ProposalKind, string(p.Action), string(p.EntityKind), p.EntityID,
			p.EntityName, patch, p.Explanation, p.Evidence, p.Confidence, p.Status,
		).Scan(&propID); err != nil {
			return nil, false, fmt.Errorf("insert broadcast proposal: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE broadcasts SET proposal_id=$2, updated_at=now() WHERE id=$1`,
			inserted.ID, propID,
		); err != nil {
			return nil, false, fmt.Errorf("link broadcast proposal: %w", err)
		}
		inserted.ProposalID = &propID
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return inserted, true, nil
}

// UpdateBroadcastWebhookStatus records the outcome of an outbound webhook
// delivery attempt with UTF-8 rune-safe truncation on errMsg.
func (s *Store) UpdateBroadcastWebhookStatus(ctx context.Context, id uuid.UUID, status, errMsg string) error {
	cleanErr := truncateRunesDB(strings.TrimSpace(errMsg), maxBroadcastWebhookErrorRunes)
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE broadcasts
		 SET webhook_status=$2, webhook_error=$3, updated_at=now()
		 WHERE id=$1`,
		id, status, cleanErr)
	if err != nil {
		return fmt.Errorf("update broadcast webhook status: %w", err)
	}
	return nil
}

// ListWorldFrontTicksSince returns recent world_front_ticks for campaignID
// created at or after since (or the most recent limit ticks when since is
// zero), newest first.
func (s *Store) ListWorldFrontTicksSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]WorldFrontTick, error) {
	if limit <= 0 {
		limit = defaultBroadcastFrontTicksLimit
	}
	var (
		rows pgx.Rows
		err  error
	)
	if since.IsZero() {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+worldFrontTickCols+` FROM world_front_ticks
			 WHERE campaign_id=$1
			 ORDER BY created_at DESC, id DESC
			 LIMIT $2`, campaignID, limit)
	} else {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+worldFrontTickCols+` FROM world_front_ticks
			 WHERE campaign_id=$1 AND created_at >= $2
			 ORDER BY created_at DESC, id DESC
			 LIMIT $3`, campaignID, since, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list world front ticks since: %w", err)
	}
	defer rows.Close()
	var out []WorldFrontTick
	for rows.Next() {
		t, serr := scanWorldFrontTick(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// RecentCompletedNotesSince returns up to limit completed session notes for
// campaignID started at or after since (or falls back to RecentCompletedNotes
// when since is zero), ordered chronologically (oldest first).
func (s *Store) RecentCompletedNotesSince(ctx context.Context, campaignID uuid.UUID, since time.Time, limit int) ([]string, error) {
	if since.IsZero() {
		return s.RecentCompletedNotes(ctx, campaignID, limit)
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT COALESCE(notes,'') FROM sessions
		 WHERE campaign_id=$1 AND status='complete' AND notes <> '' AND started_at >= $2
		 ORDER BY started_at DESC LIMIT $3`, campaignID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		notes = append(notes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(notes)-1; i < j; i, j = i+1, j-1 {
		notes[i], notes[j] = notes[j], notes[i]
	}
	return notes, nil
}

func truncateRunesDB(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}
