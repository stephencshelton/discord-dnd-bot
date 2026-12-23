package db

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

const campaignClockCols = `id, campaign_id, key, label, unit, current_value, max_value,
	direction, hard_capped, visibility, COALESCE(metadata, '{}'::jsonb), created_at, updated_at`

const characterTrackerCols = `id, campaign_id, character_id, key, label, value,
	min_value, max_value, vtt_meter_key, created_at, updated_at`

const trackerLedgerCols = `id, campaign_id, target_kind, target_key, character_id,
	actor_user_id, source, delta, resulting_value, reason, idempotency_key, created_at`

func scanClock(row pgx.Row) (*trackers.Clock, error) {
	var (
		c        trackers.Clock
		dir      string
		vis      string
		metaJSON []byte
	)
	if err := row.Scan(
		&c.ID, &c.CampaignID, &c.Key, &c.Label, &c.Unit,
		&c.CurrentValue, &c.MaxValue, &dir, &c.HardCapped, &vis,
		&metaJSON, &c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return nil, err
	}
	c.Direction = trackers.Direction(dir)
	c.Visibility = trackers.Visibility(vis)
	c.Metadata = unmarshalMetadata(metaJSON)
	return &c, nil
}

func scanCharacterTracker(row pgx.Row) (*trackers.CharacterTracker, error) {
	var t trackers.CharacterTracker
	if err := row.Scan(
		&t.ID, &t.CampaignID, &t.CharacterID, &t.Key, &t.Label,
		&t.Value, &t.MinValue, &t.MaxValue, &t.VTTMeterKey,
		&t.CreatedAt, &t.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &t, nil
}

func scanTrackerLedgerEntry(row pgx.Row) (*trackers.LedgerEntry, error) {
	var (
		e    trackers.LedgerEntry
		kind string
	)
	if err := row.Scan(
		&e.ID, &e.CampaignID, &kind, &e.TargetKey, &e.CharacterID,
		&e.ActorUserID, &e.Source, &e.Delta, &e.ResultingValue,
		&e.Reason, &e.IdempotencyKey, &e.CreatedAt,
	); err != nil {
		return nil, err
	}
	e.TargetKind = trackers.TargetKind(kind)
	return &e, nil
}

func trimReason(reason string) string {
	r := strings.TrimSpace(reason)
	runes := []rune(r)
	if len(runes) > trackers.MaxReasonLen {
		return string(runes[:trackers.MaxReasonLen])
	}
	return r
}

// UpsertClock inserts or updates a campaign clock keyed by (campaign_id, key).
func (s *Store) UpsertClock(ctx context.Context, c trackers.Clock) (*trackers.Clock, error) {
	c.Key = strings.TrimSpace(c.Key)
	c.Label = strings.TrimSpace(c.Label)
	c.Unit = strings.TrimSpace(c.Unit)
	if c.Unit == "" {
		c.Unit = trackers.DefaultClockUnit
	}
	if c.Direction == "" {
		c.Direction = trackers.DirectionCountDown
	}
	if c.Visibility == "" {
		c.Visibility = trackers.VisibilityPublic
	}
	if err := trackers.ValidateClock(c); err != nil {
		return nil, err
	}
	metaJSON, err := marshalMetadata(c.Metadata)
	if err != nil {
		return nil, fmt.Errorf("marshal clock metadata: %w", err)
	}
	saved, err := scanClock(s.db.Pool.QueryRow(ctx,
		`INSERT INTO campaign_clocks
		   (campaign_id, key, label, unit, current_value, max_value,
		    direction, hard_capped, visibility, metadata)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 ON CONFLICT (campaign_id, key) DO UPDATE SET
		   label = EXCLUDED.label,
		   unit = EXCLUDED.unit,
		   current_value = EXCLUDED.current_value,
		   max_value = EXCLUDED.max_value,
		   direction = EXCLUDED.direction,
		   hard_capped = EXCLUDED.hard_capped,
		   visibility = EXCLUDED.visibility,
		   metadata = EXCLUDED.metadata,
		   updated_at = now()
		 RETURNING `+campaignClockCols,
		c.CampaignID, c.Key, c.Label, c.Unit, c.CurrentValue, c.MaxValue,
		string(c.Direction), c.HardCapped, string(c.Visibility), metaJSON))
	if err != nil {
		return nil, fmt.Errorf("upsert campaign clock: %w", err)
	}
	return saved, nil
}

// GetClock fetches a single campaign clock by key. Returns trackers.ErrNotFound
// if no matching clock exists.
func (s *Store) GetClock(ctx context.Context, campaignID uuid.UUID, key string) (*trackers.Clock, error) {
	clock, err := scanClock(s.db.Pool.QueryRow(ctx,
		`SELECT `+campaignClockCols+`
		 FROM campaign_clocks
		 WHERE campaign_id = $1 AND key = $2`,
		campaignID, strings.TrimSpace(key)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, trackers.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get campaign clock: %w", err)
	}
	return clock, nil
}

// ListClocks returns all clocks for a campaign ordered by key. When
// includeDMOnly is false, clocks with visibility='dm_only' are excluded.
func (s *Store) ListClocks(ctx context.Context, campaignID uuid.UUID, includeDMOnly bool) ([]trackers.Clock, error) {
	query := `SELECT ` + campaignClockCols + `
		 FROM campaign_clocks
		 WHERE campaign_id = $1`
	if !includeDMOnly {
		query += ` AND visibility = 'public'`
	}
	query += ` ORDER BY key ASC`

	rows, err := s.db.Pool.Query(ctx, query, campaignID)
	if err != nil {
		return nil, fmt.Errorf("list campaign clocks: %w", err)
	}
	defer rows.Close()

	var out []trackers.Clock
	for rows.Next() {
		c, err := scanClock(rows)
		if err != nil {
			return nil, fmt.Errorf("scan campaign clock: %w", err)
		}
		out = append(out, *c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate campaign clocks: %w", err)
	}
	return out, nil
}

// TickClock atomically applies delta to a campaign clock and appends an
// idempotent tracker_ledger entry. Locking the clock row with FOR UPDATE before
// checking tracker_ledger serializes concurrent mutations and concurrent
// idempotent retries under READ COMMITTED isolation.
func (s *Store) TickClock(
	ctx context.Context,
	campaignID uuid.UUID,
	key string,
	delta int64,
	actorUserID, source, reason, idempotencyKey string,
) (*trackers.Clock, *trackers.LedgerEntry, error) {
	key = strings.TrimSpace(key)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if key == "" {
		return nil, nil, fmt.Errorf("%w: clock key is required", trackers.ErrInvalidInput)
	}
	if idempotencyKey == "" {
		return nil, nil, fmt.Errorf("%w: idempotency_key is required", trackers.ErrInvalidInput)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin tick clock tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the clock row FIRST so concurrent ticks and concurrent retries with
	// the same idempotency_key serialize cleanly.
	clock, err := scanClock(tx.QueryRow(ctx,
		`SELECT `+campaignClockCols+`
		 FROM campaign_clocks
		 WHERE campaign_id = $1 AND key = $2
		 FOR UPDATE`,
		campaignID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, trackers.ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock campaign clock: %w", err)
	}

	// Idempotency check AFTER acquiring the row lock.
	existing, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+trackerLedgerCols+`
		 FROM tracker_ledger
		 WHERE campaign_id = $1 AND idempotency_key = $2`,
		campaignID, idempotencyKey))
	if err == nil {
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, nil, fmt.Errorf("commit idempotent tick clock tx: %w", cerr)
		}
		return clock, existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("check existing clock ledger entry: %w", err)
	}

	nextVal, err := trackers.ApplyClockDelta(*clock, delta)
	if err != nil {
		return nil, nil, err
	}

	updated, err := scanClock(tx.QueryRow(ctx,
		`UPDATE campaign_clocks
		 SET current_value = $1, updated_at = now()
		 WHERE id = $2
		 RETURNING `+campaignClockCols,
		nextVal, clock.ID))
	if err != nil {
		return nil, nil, fmt.Errorf("update campaign clock value: %w", err)
	}

	entry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`INSERT INTO tracker_ledger
		   (campaign_id, target_kind, target_key, character_id, actor_user_id,
		    source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, NULL, $4, $5, $6, $7, $8, $9)
		 RETURNING `+trackerLedgerCols,
		campaignID, string(trackers.TargetKindClock), key,
		strings.TrimSpace(actorUserID), strings.TrimSpace(source),
		delta, nextVal, trimReason(reason), idempotencyKey))
	if err != nil {
		return nil, nil, fmt.Errorf("insert clock ledger entry: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit tick clock tx: %w", err)
	}
	return updated, entry, nil
}

// SpendClock atomically subtracts a positive amount from a campaign clock.
// It is a convenience wrapper around TickClock with delta = -amount.
func (s *Store) SpendClock(
	ctx context.Context,
	campaignID uuid.UUID,
	key string,
	amount int64,
	actorUserID, source, reason, idempotencyKey string,
) (*trackers.Clock, *trackers.LedgerEntry, error) {
	if amount <= 0 {
		return nil, nil, fmt.Errorf("%w: spend amount must be positive (got %d)", trackers.ErrInvalidInput, amount)
	}
	return s.TickClock(ctx, campaignID, key, -amount, actorUserID, source, reason, idempotencyKey)
}

// ResetClock atomically resets a campaign clock to its direction's starting
// value (max_value for count_down, 0 for count_up) and records a tracker_ledger
// entry.
func (s *Store) ResetClock(
	ctx context.Context,
	campaignID uuid.UUID,
	key string,
	actorUserID, source, reason, idempotencyKey string,
) (*trackers.Clock, *trackers.LedgerEntry, error) {
	key = strings.TrimSpace(key)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if key == "" {
		return nil, nil, fmt.Errorf("%w: clock key is required", trackers.ErrInvalidInput)
	}
	if idempotencyKey == "" {
		return nil, nil, fmt.Errorf("%w: idempotency_key is required", trackers.ErrInvalidInput)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin reset clock tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	clock, err := scanClock(tx.QueryRow(ctx,
		`SELECT `+campaignClockCols+`
		 FROM campaign_clocks
		 WHERE campaign_id = $1 AND key = $2
		 FOR UPDATE`,
		campaignID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, trackers.ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock campaign clock for reset: %w", err)
	}

	// Idempotency check AFTER acquiring the row lock.
	existing, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+trackerLedgerCols+`
		 FROM tracker_ledger
		 WHERE campaign_id = $1 AND idempotency_key = $2`,
		campaignID, idempotencyKey))
	if err == nil {
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, nil, fmt.Errorf("commit idempotent reset clock tx: %w", cerr)
		}
		return clock, existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("check existing reset clock ledger entry: %w", err)
	}

	target := trackers.ResetTargetValue(*clock)
	delta, err := trackers.CheckedSubInt64(target, clock.CurrentValue)
	if err != nil {
		return nil, nil, err
	}

	updated, err := scanClock(tx.QueryRow(ctx,
		`UPDATE campaign_clocks
		 SET current_value = $1, updated_at = now()
		 WHERE id = $2
		 RETURNING `+campaignClockCols,
		target, clock.ID))
	if err != nil {
		return nil, nil, fmt.Errorf("reset campaign clock value: %w", err)
	}

	entry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`INSERT INTO tracker_ledger
		   (campaign_id, target_kind, target_key, character_id, actor_user_id,
		    source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, NULL, $4, $5, $6, $7, $8, $9)
		 RETURNING `+trackerLedgerCols,
		campaignID, string(trackers.TargetKindClock), key,
		strings.TrimSpace(actorUserID), strings.TrimSpace(source),
		delta, target, trimReason(reason), idempotencyKey))
	if err != nil {
		return nil, nil, fmt.Errorf("insert reset clock ledger entry: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit reset clock tx: %w", err)
	}
	return updated, entry, nil
}

// UpsertCharacterTracker inserts or updates a per-character numeric tracker
// keyed by (campaign_id, character_id, key).
func (s *Store) UpsertCharacterTracker(ctx context.Context, t trackers.CharacterTracker) (*trackers.CharacterTracker, error) {
	t.Key = strings.TrimSpace(t.Key)
	t.Label = strings.TrimSpace(t.Label)
	t.VTTMeterKey = strings.TrimSpace(t.VTTMeterKey)
	if err := trackers.ValidateCharacterTracker(t); err != nil {
		return nil, err
	}
	saved, err := scanCharacterTracker(s.db.Pool.QueryRow(ctx,
		`INSERT INTO character_trackers
		   (campaign_id, character_id, key, label, value, min_value, max_value, vtt_meter_key)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 ON CONFLICT (campaign_id, character_id, key) DO UPDATE SET
		   label = EXCLUDED.label,
		   value = EXCLUDED.value,
		   min_value = EXCLUDED.min_value,
		   max_value = EXCLUDED.max_value,
		   vtt_meter_key = EXCLUDED.vtt_meter_key,
		   updated_at = now()
		 RETURNING `+characterTrackerCols,
		t.CampaignID, t.CharacterID, t.Key, t.Label, t.Value,
		t.MinValue, t.MaxValue, t.VTTMeterKey))
	if err != nil {
		return nil, fmt.Errorf("upsert character tracker: %w", err)
	}
	return saved, nil
}

// GetCharacterTracker fetches a single tracker for a character. Returns
// trackers.ErrNotFound if it does not exist.
func (s *Store) GetCharacterTracker(ctx context.Context, campaignID, characterID uuid.UUID, key string) (*trackers.CharacterTracker, error) {
	tr, err := scanCharacterTracker(s.db.Pool.QueryRow(ctx,
		`SELECT `+characterTrackerCols+`
		 FROM character_trackers
		 WHERE campaign_id = $1 AND character_id = $2 AND key = $3`,
		campaignID, characterID, strings.TrimSpace(key)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, trackers.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get character tracker: %w", err)
	}
	return tr, nil
}

// ListCharacterTrackers returns trackers for a campaign, optionally filtered to
// a single character when characterID is non-nil.
func (s *Store) ListCharacterTrackers(ctx context.Context, campaignID uuid.UUID, characterID *uuid.UUID) ([]trackers.CharacterTracker, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if characterID != nil {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+characterTrackerCols+`
			 FROM character_trackers
			 WHERE campaign_id = $1 AND character_id = $2
			 ORDER BY key ASC`,
			campaignID, *characterID)
	} else {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+characterTrackerCols+`
			 FROM character_trackers
			 WHERE campaign_id = $1
			 ORDER BY character_id ASC, key ASC`,
			campaignID)
	}
	if err != nil {
		return nil, fmt.Errorf("list character trackers: %w", err)
	}
	defer rows.Close()

	var out []trackers.CharacterTracker
	for rows.Next() {
		tr, err := scanCharacterTracker(rows)
		if err != nil {
			return nil, fmt.Errorf("scan character tracker: %w", err)
		}
		out = append(out, *tr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate character trackers: %w", err)
	}
	return out, nil
}

// AdjustCharacterTracker atomically applies delta to a character tracker,
// writes an idempotent tracker_ledger entry, and — when vtt_meter_key is set
// and a synced VTT character snapshot exists for the character's Discord user —
// enqueues an idempotent vtt.MutationAdjustMeter in vtt_mutation_outbox inside
// the same transaction.
func (s *Store) AdjustCharacterTracker(
	ctx context.Context,
	campaignID, characterID uuid.UUID,
	key string,
	delta int64,
	actorUserID, source, reason, idempotencyKey, correlationID string,
) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	key = strings.TrimSpace(key)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if key == "" {
		return nil, nil, fmt.Errorf("%w: tracker key is required", trackers.ErrInvalidInput)
	}
	if idempotencyKey == "" {
		return nil, nil, fmt.Errorf("%w: idempotency_key is required", trackers.ErrInvalidInput)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin adjust character tracker tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the tracker row FIRST to serialize concurrent adjustments and
	// concurrent retries with the same idempotency_key.
	tr, err := scanCharacterTracker(tx.QueryRow(ctx,
		`SELECT `+characterTrackerCols+`
		 FROM character_trackers
		 WHERE campaign_id = $1 AND character_id = $2 AND key = $3
		 FOR UPDATE`,
		campaignID, characterID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, trackers.ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock character tracker: %w", err)
	}

	// Idempotency check AFTER acquiring the row lock.
	existing, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+trackerLedgerCols+`
		 FROM tracker_ledger
		 WHERE campaign_id = $1 AND idempotency_key = $2`,
		campaignID, idempotencyKey))
	if err == nil {
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, nil, fmt.Errorf("commit idempotent adjust tracker tx: %w", cerr)
		}
		return tr, existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("check existing tracker ledger entry: %w", err)
	}

	nextVal, err := trackers.ApplyTrackerDelta(*tr, delta)
	if err != nil {
		return nil, nil, err
	}

	updated, err := scanCharacterTracker(tx.QueryRow(ctx,
		`UPDATE character_trackers
		 SET value = $1, updated_at = now()
		 WHERE id = $2
		 RETURNING `+characterTrackerCols,
		nextVal, tr.ID))
	if err != nil {
		return nil, nil, fmt.Errorf("update character tracker value: %w", err)
	}

	cleanReason := trimReason(reason)
	entry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`INSERT INTO tracker_ledger
		   (campaign_id, target_kind, target_key, character_id, actor_user_id,
		    source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING `+trackerLedgerCols,
		campaignID, string(trackers.TargetKindCharacterTracker), key, characterID,
		strings.TrimSpace(actorUserID), strings.TrimSpace(source),
		delta, nextVal, cleanReason, idempotencyKey))
	if err != nil {
		return nil, nil, fmt.Errorf("insert character tracker ledger entry: %w", err)
	}

	if vttMeter := strings.TrimSpace(updated.VTTMeterKey); vttMeter != "" {
		if err := enqueueTrackerVTTMeterTx(ctx, tx, campaignID, characterID, vttMeter, delta, nextVal, cleanReason, idempotencyKey, correlationID); err != nil {
			return nil, nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit adjust character tracker tx: %w", err)
	}
	return updated, entry, nil
}

// TrackerUpsertAdjustParams describes an atomic create-or-update adjustment to
// a character tracker. Optional metadata/bound fields (Label, MinValue,
// MaxValue, VTTMeterKey) are applied on creation or merged onto an existing
// tracker when non-empty/non-nil.
type TrackerUpsertAdjustParams struct {
	CampaignID     uuid.UUID
	CharacterID    uuid.UUID
	Key            string
	Label          string
	MinValue       *int64
	MaxValue       *int64
	VTTMeterKey    string
	Delta          int64
	ActorUserID    string
	Source         string
	Reason         string
	IdempotencyKey string
	CorrelationID  string
}

// UpsertAndAdjustCharacterTracker atomically creates (if absent) or updates a
// character tracker, applies delta, writes an idempotent tracker_ledger entry,
// and — when vtt_meter_key is set and the character has a synced VTT snapshot —
// enqueues an idempotent vtt.MutationAdjustMeter inside the same transaction.
//
// Locking the parent player_characters row FOR UPDATE serializes concurrent
// first-time creations, adjustments, and idempotent retries for the character
// under READ COMMITTED isolation without ever overwriting a concurrent value or
// leaving an orphaned row when bounds validation fails.
func (s *Store) UpsertAndAdjustCharacterTracker(
	ctx context.Context,
	p TrackerUpsertAdjustParams,
) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	key := strings.TrimSpace(p.Key)
	idempotencyKey := strings.TrimSpace(p.IdempotencyKey)
	if key == "" {
		return nil, nil, fmt.Errorf("%w: tracker key is required", trackers.ErrInvalidInput)
	}
	if idempotencyKey == "" {
		return nil, nil, fmt.Errorf("%w: idempotency_key is required", trackers.ErrInvalidInput)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin upsert and adjust tracker tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the parent character row FIRST to serialize concurrent creates,
	// updates, and retries with the same idempotency_key.
	var discordUserID string
	err = tx.QueryRow(ctx,
		`SELECT COALESCE(discord_user_id, '')
		 FROM player_characters
		 WHERE id = $1 AND campaign_id = $2
		 FOR UPDATE`,
		p.CharacterID, p.CampaignID).Scan(&discordUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, trackers.ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock character for tracker adjust: %w", err)
	}

	// Idempotency check AFTER acquiring the character lock.
	existingEntry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+trackerLedgerCols+`
		 FROM tracker_ledger
		 WHERE campaign_id = $1 AND idempotency_key = $2`,
		p.CampaignID, idempotencyKey))
	if err == nil {
		cur, ferr := scanCharacterTracker(tx.QueryRow(ctx,
			`SELECT `+characterTrackerCols+`
			 FROM character_trackers
			 WHERE campaign_id = $1 AND character_id = $2 AND key = $3`,
			p.CampaignID, p.CharacterID, key))
		if ferr != nil {
			return nil, nil, fmt.Errorf("fetch tracker for idempotent replay: %w", ferr)
		}
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, nil, fmt.Errorf("commit idempotent upsert adjust tracker tx: %w", cerr)
		}
		return cur, existingEntry, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("check existing tracker ledger entry: %w", err)
	}

	existingTr, err := scanCharacterTracker(tx.QueryRow(ctx,
		`SELECT `+characterTrackerCols+`
		 FROM character_trackers
		 WHERE campaign_id = $1 AND character_id = $2 AND key = $3
		 FOR UPDATE`,
		p.CampaignID, p.CharacterID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		existingTr = nil
	} else if err != nil {
		return nil, nil, fmt.Errorf("lock existing character tracker: %w", err)
	}

	base := trackers.CharacterTracker{
		CampaignID:  p.CampaignID,
		CharacterID: p.CharacterID,
		Key:         key,
		Label:       p.Label,
		MinValue:    p.MinValue,
		MaxValue:    p.MaxValue,
		VTTMeterKey: p.VTTMeterKey,
	}
	candidate, err := trackers.PrepareTrackerAdjustment(existingTr, base, p.Delta)
	if err != nil {
		return nil, nil, err
	}

	var updated *trackers.CharacterTracker
	if existingTr == nil {
		updated, err = scanCharacterTracker(tx.QueryRow(ctx,
			`INSERT INTO character_trackers
			   (campaign_id, character_id, key, label, value, min_value, max_value, vtt_meter_key)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			 RETURNING `+characterTrackerCols,
			candidate.CampaignID, candidate.CharacterID, candidate.Key, candidate.Label,
			candidate.Value, candidate.MinValue, candidate.MaxValue, candidate.VTTMeterKey))
		if err != nil {
			return nil, nil, fmt.Errorf("insert character tracker: %w", err)
		}
	} else {
		updated, err = scanCharacterTracker(tx.QueryRow(ctx,
			`UPDATE character_trackers
			 SET label = $1,
			     value = $2,
			     min_value = $3,
			     max_value = $4,
			     vtt_meter_key = $5,
			     updated_at = now()
			 WHERE id = $6
			 RETURNING `+characterTrackerCols,
			candidate.Label, candidate.Value, candidate.MinValue, candidate.MaxValue,
			candidate.VTTMeterKey, existingTr.ID))
		if err != nil {
			return nil, nil, fmt.Errorf("update character tracker: %w", err)
		}
	}

	cleanReason := trimReason(p.Reason)
	entry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`INSERT INTO tracker_ledger
		   (campaign_id, target_kind, target_key, character_id, actor_user_id,
		    source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING `+trackerLedgerCols,
		p.CampaignID, string(trackers.TargetKindCharacterTracker), key, p.CharacterID,
		strings.TrimSpace(p.ActorUserID), strings.TrimSpace(p.Source),
		p.Delta, updated.Value, cleanReason, idempotencyKey))
	if err != nil {
		return nil, nil, fmt.Errorf("insert character tracker ledger entry: %w", err)
	}

	if vttMeter := strings.TrimSpace(updated.VTTMeterKey); vttMeter != "" && strings.TrimSpace(discordUserID) != "" {
		if err := enqueueTrackerVTTMeterForUserTx(ctx, tx, p.CampaignID, discordUserID, vttMeter, p.Delta, updated.Value, cleanReason, idempotencyKey, p.CorrelationID); err != nil {
			return nil, nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit upsert and adjust tracker tx: %w", err)
	}
	return updated, entry, nil
}

// SpendCharacterTracker atomically deducts a positive amount from an existing
// character tracker, enforcing a non-negative (and min_value) floor via
// trackers.ApplyMeterSpend. Returns trackers.ErrInsufficientMeter if the
// tracker does not exist yet or lacks sufficient balance, and replays cleanly
// on duplicate idempotency_key.
func (s *Store) SpendCharacterTracker(
	ctx context.Context,
	campaignID, characterID uuid.UUID,
	key string,
	amount int64,
	actorUserID, source, reason, idempotencyKey, correlationID string,
) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	key = strings.TrimSpace(key)
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if key == "" {
		return nil, nil, fmt.Errorf("%w: tracker key is required", trackers.ErrInvalidInput)
	}
	if idempotencyKey == "" {
		return nil, nil, fmt.Errorf("%w: idempotency_key is required", trackers.ErrInvalidInput)
	}
	if amount <= 0 {
		return nil, nil, fmt.Errorf("%w: spend amount must be positive (got %d)", trackers.ErrInvalidInput, amount)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin spend character tracker tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the tracker row FIRST to serialize concurrent spends and retries.
	tr, err := scanCharacterTracker(tx.QueryRow(ctx,
		`SELECT `+characterTrackerCols+`
		 FROM character_trackers
		 WHERE campaign_id = $1 AND character_id = $2 AND key = $3
		 FOR UPDATE`,
		campaignID, characterID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("%w: meter %q has not been initialized (balance 0, requires %d)",
			trackers.ErrInsufficientMeter, key, amount)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock character tracker for spend: %w", err)
	}

	// Idempotency check AFTER acquiring the row lock.
	existing, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+trackerLedgerCols+`
		 FROM tracker_ledger
		 WHERE campaign_id = $1 AND idempotency_key = $2`,
		campaignID, idempotencyKey))
	if err == nil {
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, nil, fmt.Errorf("commit idempotent spend tracker tx: %w", cerr)
		}
		return tr, existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("check existing spend tracker ledger entry: %w", err)
	}

	nextVal, err := trackers.ApplyMeterSpend(*tr, amount)
	if err != nil {
		return nil, nil, err
	}

	updated, err := scanCharacterTracker(tx.QueryRow(ctx,
		`UPDATE character_trackers
		 SET value = $1, updated_at = now()
		 WHERE id = $2
		 RETURNING `+characterTrackerCols,
		nextVal, tr.ID))
	if err != nil {
		return nil, nil, fmt.Errorf("update character tracker spend value: %w", err)
	}

	cleanReason := trimReason(reason)
	entry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`INSERT INTO tracker_ledger
		   (campaign_id, target_kind, target_key, character_id, actor_user_id,
		    source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING `+trackerLedgerCols,
		campaignID, string(trackers.TargetKindCharacterTracker), key, characterID,
		strings.TrimSpace(actorUserID), strings.TrimSpace(source),
		-amount, nextVal, cleanReason, idempotencyKey))
	if err != nil {
		return nil, nil, fmt.Errorf("insert spend character tracker ledger entry: %w", err)
	}

	if vttMeter := strings.TrimSpace(updated.VTTMeterKey); vttMeter != "" {
		if err := enqueueTrackerVTTMeterTx(ctx, tx, campaignID, characterID, vttMeter, -amount, nextVal, cleanReason, idempotencyKey, correlationID); err != nil {
			return nil, nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit spend character tracker tx: %w", err)
	}
	return updated, entry, nil
}

// TrackerRefillParams describes an atomic, idempotent character meter refill
// (creating the meter on first use, clamping at MaxAmount when MaxAmount > 0).
type TrackerRefillParams struct {
	CampaignID     uuid.UUID
	CharacterID    uuid.UUID
	Key            string
	Label          string
	Amount         int64
	MaxAmount      int64
	ActorUserID    string
	Source         string
	Reason         string
	IdempotencyKey string
	CorrelationID  string
}

// RefillCharacterTracker atomically refills a character meter by Amount up to
// MaxAmount (when MaxAmount > 0), creating the meter with min_value=0 if it
// does not yet exist. Locking the parent player_characters row FOR UPDATE
// serializes concurrent refills and guarantees idempotent replay on duplicate
// idempotency_key (e.g. post-session worker retries).
func (s *Store) RefillCharacterTracker(
	ctx context.Context,
	p TrackerRefillParams,
) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	key := strings.TrimSpace(p.Key)
	idempotencyKey := strings.TrimSpace(p.IdempotencyKey)
	if key == "" {
		return nil, nil, fmt.Errorf("%w: tracker key is required", trackers.ErrInvalidInput)
	}
	if idempotencyKey == "" {
		return nil, nil, fmt.Errorf("%w: idempotency_key is required", trackers.ErrInvalidInput)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("begin refill character tracker tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var discordUserID string
	err = tx.QueryRow(ctx,
		`SELECT COALESCE(discord_user_id, '')
		 FROM player_characters
		 WHERE id = $1 AND campaign_id = $2
		 FOR UPDATE`,
		p.CharacterID, p.CampaignID).Scan(&discordUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, trackers.ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock character for tracker refill: %w", err)
	}

	existingEntry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`SELECT `+trackerLedgerCols+`
		 FROM tracker_ledger
		 WHERE campaign_id = $1 AND idempotency_key = $2`,
		p.CampaignID, idempotencyKey))
	if err == nil {
		cur, ferr := scanCharacterTracker(tx.QueryRow(ctx,
			`SELECT `+characterTrackerCols+`
			 FROM character_trackers
			 WHERE campaign_id = $1 AND character_id = $2 AND key = $3`,
			p.CampaignID, p.CharacterID, key))
		if ferr != nil {
			return nil, nil, fmt.Errorf("fetch tracker for idempotent refill replay: %w", ferr)
		}
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, nil, fmt.Errorf("commit idempotent refill tracker tx: %w", cerr)
		}
		return cur, existingEntry, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, fmt.Errorf("check existing refill tracker ledger entry: %w", err)
	}

	existingTr, err := scanCharacterTracker(tx.QueryRow(ctx,
		`SELECT `+characterTrackerCols+`
		 FROM character_trackers
		 WHERE campaign_id = $1 AND character_id = $2 AND key = $3
		 FOR UPDATE`,
		p.CampaignID, p.CharacterID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		existingTr = nil
	} else if err != nil {
		return nil, nil, fmt.Errorf("lock existing character tracker for refill: %w", err)
	}

	var currentVal int64
	if existingTr != nil {
		currentVal = existingTr.Value
	}
	appliedDelta, nextVal, err := trackers.ComputeMeterRefill(currentVal, p.Amount, p.MaxAmount)
	if err != nil {
		return nil, nil, err
	}

	zero := int64(0)
	var candidate trackers.CharacterTracker
	if existingTr == nil {
		lbl := strings.TrimSpace(p.Label)
		if lbl == "" {
			lbl = key
		}
		candidate = trackers.CharacterTracker{
			CampaignID:  p.CampaignID,
			CharacterID: p.CharacterID,
			Key:         key,
			Label:       lbl,
			Value:       nextVal,
			MinValue:    &zero,
		}
		if p.MaxAmount > 0 && nextVal <= p.MaxAmount {
			maxCopy := p.MaxAmount
			candidate.MaxValue = &maxCopy
		}
	} else {
		candidate = *existingTr
		if lbl := strings.TrimSpace(p.Label); lbl != "" {
			candidate.Label = lbl
		}
		candidate.Value = nextVal
		if candidate.MinValue == nil {
			candidate.MinValue = &zero
		}
		if p.MaxAmount > 0 && nextVal <= p.MaxAmount {
			maxCopy := p.MaxAmount
			candidate.MaxValue = &maxCopy
		}
	}
	if err := trackers.ValidateCharacterTracker(candidate); err != nil {
		return nil, nil, err
	}

	var updated *trackers.CharacterTracker
	if existingTr == nil {
		updated, err = scanCharacterTracker(tx.QueryRow(ctx,
			`INSERT INTO character_trackers
			   (campaign_id, character_id, key, label, value, min_value, max_value, vtt_meter_key)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			 RETURNING `+characterTrackerCols,
			candidate.CampaignID, candidate.CharacterID, candidate.Key, candidate.Label,
			candidate.Value, candidate.MinValue, candidate.MaxValue, candidate.VTTMeterKey))
		if err != nil {
			return nil, nil, fmt.Errorf("insert refilled character tracker: %w", err)
		}
	} else {
		updated, err = scanCharacterTracker(tx.QueryRow(ctx,
			`UPDATE character_trackers
			 SET label = $1,
			     value = $2,
			     min_value = $3,
			     max_value = $4,
			     updated_at = now()
			 WHERE id = $5
			 RETURNING `+characterTrackerCols,
			candidate.Label, candidate.Value, candidate.MinValue, candidate.MaxValue,
			existingTr.ID))
		if err != nil {
			return nil, nil, fmt.Errorf("update refilled character tracker: %w", err)
		}
	}

	cleanReason := trimReason(p.Reason)
	entry, err := scanTrackerLedgerEntry(tx.QueryRow(ctx,
		`INSERT INTO tracker_ledger
		   (campaign_id, target_kind, target_key, character_id, actor_user_id,
		    source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 RETURNING `+trackerLedgerCols,
		p.CampaignID, string(trackers.TargetKindCharacterTracker), key, p.CharacterID,
		strings.TrimSpace(p.ActorUserID), strings.TrimSpace(p.Source),
		appliedDelta, updated.Value, cleanReason, idempotencyKey))
	if err != nil {
		return nil, nil, fmt.Errorf("insert refill tracker ledger entry: %w", err)
	}

	if vttMeter := strings.TrimSpace(updated.VTTMeterKey); vttMeter != "" && appliedDelta != 0 && strings.TrimSpace(discordUserID) != "" {
		if err := enqueueTrackerVTTMeterForUserTx(ctx, tx, p.CampaignID, discordUserID, vttMeter, appliedDelta, updated.Value, cleanReason, idempotencyKey, p.CorrelationID); err != nil {
			return nil, nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, fmt.Errorf("commit refill character tracker tx: %w", err)
	}
	return updated, entry, nil
}

// enqueueTrackerVTTMeterTx enqueues an idempotent VTT adjust_meter outbox
// mutation within the caller's transaction when the character has a linked
// Discord user with a synced VTT character snapshot in this campaign.
func enqueueTrackerVTTMeterTx(
	ctx context.Context,
	tx pgx.Tx,
	campaignID, characterID uuid.UUID,
	vttMeterKey string,
	delta, resultingValue int64,
	reason, idempotencyKey, correlationID string,
) error {
	var discordUserID string
	err := tx.QueryRow(ctx,
		`SELECT COALESCE(discord_user_id, '')
		 FROM player_characters
		 WHERE id = $1 AND campaign_id = $2`,
		characterID, campaignID).Scan(&discordUserID)
	if errors.Is(err, pgx.ErrNoRows) || strings.TrimSpace(discordUserID) == "" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup character discord_user_id for vtt sync: %w", err)
	}
	return enqueueTrackerVTTMeterForUserTx(ctx, tx, campaignID, discordUserID, vttMeterKey, delta, resultingValue, reason, idempotencyKey, correlationID)
}

func enqueueTrackerVTTMeterForUserTx(
	ctx context.Context,
	tx pgx.Tx,
	campaignID uuid.UUID,
	discordUserID, vttMeterKey string,
	delta, resultingValue int64,
	reason, idempotencyKey, correlationID string,
) error {

	var externalActorID string
	err := tx.QueryRow(ctx,
		`SELECT l.external_actor_id
		 FROM vtt_actor_links l
		 JOIN vtt_character_snapshots s
		   ON s.campaign_id = l.campaign_id
		  AND s.external_actor_id = l.external_actor_id
		 WHERE l.campaign_id = $1 AND l.discord_user_id = $2
		 ORDER BY l.is_primary DESC, l.updated_at DESC, s.synced_at DESC
		 LIMIT 1`,
		campaignID, discordUserID).Scan(&externalActorID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx,
			`SELECT external_actor_id
			 FROM vtt_character_snapshots
			 WHERE campaign_id = $1 AND discord_user_id = $2
			   AND NOT EXISTS (
			     SELECT 1 FROM vtt_actor_links l
			     WHERE l.campaign_id = vtt_character_snapshots.campaign_id
			       AND l.external_actor_id = vtt_character_snapshots.external_actor_id
			   )
			 ORDER BY synced_at DESC
			 LIMIT 1`,
			campaignID, discordUserID).Scan(&externalActorID)
	}
	if errors.Is(err, pgx.ErrNoRows) || strings.TrimSpace(externalActorID) == "" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lookup vtt snapshot for character meter sync: %w", err)
	}

	payload := map[string]any{
		"meter":           vttMeterKey,
		"delta":           delta,
		"resulting_value": resultingValue,
	}
	if reason != "" {
		payload["reason"] = reason
	}
	outboxKey := "tracker:" + idempotencyKey
	mut := vtt.Mutation{
		CampaignID:      campaignID,
		ExternalActorID: externalActorID,
		DiscordUserID:   discordUserID,
		Kind:            vtt.MutationAdjustMeter,
		Payload:         payload,
		IdempotencyKey:  outboxKey,
		CorrelationID:   strings.TrimSpace(correlationID),
		Status:          vtt.StatusPending,
	}
	if err := vtt.ValidateMutation(mut); err != nil {
		return fmt.Errorf("validate tracker vtt mutation: %w", err)
	}
	payloadJSON, err := marshalMetadata(mut.Payload)
	if err != nil {
		return fmt.Errorf("marshal tracker vtt mutation payload: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO vtt_mutation_outbox
		   (campaign_id, external_actor_id, discord_user_id, kind, payload,
		    currency_key, currency_delta, idempotency_key, correlation_id, status)
		 VALUES ($1, $2, $3, $4, $5, '', 0, $6, $7, $8)
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING`,
		mut.CampaignID, mut.ExternalActorID, mut.DiscordUserID,
		string(mut.Kind), payloadJSON, mut.IdempotencyKey,
		mut.CorrelationID, string(vtt.StatusPending)); err != nil {
		return fmt.Errorf("enqueue tracker vtt meter mutation: %w", err)
	}
	return nil
}
