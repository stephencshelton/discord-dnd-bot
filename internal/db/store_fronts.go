package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
)

// defaultDueFrontsLimit bounds how many due fronts a single scheduler poll
// claims at once so a long downtime burst drains smoothly without starving the
// connection pool.
const defaultDueFrontsLimit = 50

// WorldFront is the persisted state of one off-screen campaign front (#50).
type WorldFront struct {
	ID                    uuid.UUID
	CampaignID            uuid.UUID
	Key                   string
	Name                  string
	Goal                  string
	Progress              int
	MaxProgress           int
	Status                string
	DifficultyFormula     string
	Modifier              int
	StalledTicks          int
	TriggerRules          json.RawMessage
	ScheduleIntervalHours int
	NextTickAt            *time.Time
	LastTickEpoch         int64
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// WorldFrontTick is one append-only tick record in world_front_ticks.
type WorldFrontTick struct {
	ID               uuid.UUID
	FrontID          uuid.UUID
	CampaignID       uuid.UUID
	TickEpoch        int64
	Roll             int
	Modifier         int
	DC               int
	Delta            int
	PreviousProgress int
	NewProgress      int
	PreviousStatus   string
	NewStatus        string
	TriggeredRules   json.RawMessage
	Summary          string
	CreatedAt        time.Time
}

const worldFrontCols = `id, campaign_id, key, name, goal, progress, max_progress, status,
	difficulty_formula, modifier, stalled_ticks, trigger_rules,
	schedule_interval_hours, next_tick_at, last_tick_epoch, created_at, updated_at`

const worldFrontTickCols = `id, front_id, campaign_id, tick_epoch, roll, modifier, dc, delta,
	previous_progress, new_progress, previous_status, new_status, triggered_rules, summary, created_at`

func scanWorldFront(row pgx.Row) (*WorldFront, error) {
	var (
		f     WorldFront
		rules []byte
	)
	if err := row.Scan(
		&f.ID, &f.CampaignID, &f.Key, &f.Name, &f.Goal, &f.Progress, &f.MaxProgress, &f.Status,
		&f.DifficultyFormula, &f.Modifier, &f.StalledTicks, &rules,
		&f.ScheduleIntervalHours, &f.NextTickAt, &f.LastTickEpoch, &f.CreatedAt, &f.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		f.TriggerRules = json.RawMessage(`[]`)
	} else {
		f.TriggerRules = json.RawMessage(rules)
	}
	return &f, nil
}

func collectWorldFronts(rows pgx.Rows) ([]WorldFront, error) {
	var out []WorldFront
	for rows.Next() {
		f, err := scanWorldFront(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *f)
	}
	return out, rows.Err()
}

func scanWorldFrontTick(row pgx.Row) (*WorldFrontTick, error) {
	var (
		t     WorldFrontTick
		rules []byte
	)
	if err := row.Scan(
		&t.ID, &t.FrontID, &t.CampaignID, &t.TickEpoch, &t.Roll, &t.Modifier, &t.DC, &t.Delta,
		&t.PreviousProgress, &t.NewProgress, &t.PreviousStatus, &t.NewStatus, &rules, &t.Summary, &t.CreatedAt,
	); err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		t.TriggeredRules = json.RawMessage(`[]`)
	} else {
		t.TriggeredRules = json.RawMessage(rules)
	}
	return &t, nil
}

func normalizeJSONArray(raw json.RawMessage) []byte {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return []byte("[]")
	}
	return []byte(trimmed)
}

// UpsertWorldFront creates or updates a campaign front's configuration fields
// keyed by (campaign_id, key), returning the persisted row.
func (s *Store) UpsertWorldFront(ctx context.Context, f WorldFront) (*WorldFront, error) {
	if f.MaxProgress < 1 {
		f.MaxProgress = campaignpack.DefaultFrontMaxProgress
	}
	if strings.TrimSpace(f.Status) == "" {
		f.Status = "advancing"
	}
	rules := normalizeJSONArray(f.TriggerRules)
	row := s.db.Pool.QueryRow(ctx,
		`INSERT INTO world_fronts
		   (campaign_id, key, name, goal, progress, max_progress, status,
		    difficulty_formula, modifier, stalled_ticks, trigger_rules,
		    schedule_interval_hours, next_tick_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		 ON CONFLICT (campaign_id, key) DO UPDATE SET
		   name = EXCLUDED.name,
		   goal = EXCLUDED.goal,
		   max_progress = EXCLUDED.max_progress,
		   difficulty_formula = EXCLUDED.difficulty_formula,
		   modifier = EXCLUDED.modifier,
		   trigger_rules = EXCLUDED.trigger_rules,
		   schedule_interval_hours = EXCLUDED.schedule_interval_hours,
		   next_tick_at = COALESCE(world_fronts.next_tick_at, EXCLUDED.next_tick_at),
		   updated_at = now()
		 RETURNING `+worldFrontCols,
		f.CampaignID, f.Key, f.Name, f.Goal, f.Progress, f.MaxProgress, f.Status,
		f.DifficultyFormula, f.Modifier, f.StalledTicks, rules,
		f.ScheduleIntervalHours, f.NextTickAt,
	)
	return scanWorldFront(row)
}

// SyncPackFronts idempotently inserts any fronts declared in pack that do not
// yet exist for campaignID without overwriting live progress, status, or tick
// state on existing fronts. Returns the number of newly inserted fronts.
func (s *Store) SyncPackFronts(ctx context.Context, campaignID uuid.UUID, pack *campaignpack.Pack, now time.Time) (int, error) {
	if pack == nil || len(pack.Fronts) == 0 {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	keys := make([]string, 0, len(pack.Fronts))
	for k := range pack.Fronts {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	inserted := 0
	for _, k := range keys {
		spec := pack.Fronts[k]
		rulesJSON, err := json.Marshal(spec.TriggerRules)
		if err != nil {
			return inserted, fmt.Errorf("marshal front %q trigger rules: %w", k, err)
		}
		if len(spec.TriggerRules) == 0 {
			rulesJSON = []byte("[]")
		}
		var nextTick *time.Time
		if spec.ScheduleIntervalHours > 0 {
			t := now.Add(time.Duration(spec.ScheduleIntervalHours) * time.Hour)
			nextTick = &t
		}
		tag, err := s.db.Pool.Exec(ctx,
			`INSERT INTO world_fronts
			   (campaign_id, key, name, goal, progress, max_progress, status,
			    difficulty_formula, modifier, stalled_ticks, trigger_rules,
			    schedule_interval_hours, next_tick_at)
			 VALUES ($1,$2,$3,$4,0,$5,'advancing',$6,$7,0,$8,$9,$10)
			 ON CONFLICT (campaign_id, key) DO NOTHING`,
			campaignID, k, spec.Name, spec.Goal, spec.EffectiveMaxProgress(),
			spec.DifficultyFormula, spec.Modifier, rulesJSON,
			spec.ScheduleIntervalHours, nextTick,
		)
		if err != nil {
			return inserted, fmt.Errorf("sync pack front %q: %w", k, err)
		}
		if tag.RowsAffected() > 0 {
			inserted++
		}
	}
	return inserted, nil
}

// ListWorldFronts returns all fronts for a campaign ordered by key.
func (s *Store) ListWorldFronts(ctx context.Context, campaignID uuid.UUID) ([]WorldFront, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+worldFrontCols+` FROM world_fronts
		 WHERE campaign_id=$1
		 ORDER BY key ASC`, campaignID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectWorldFronts(rows)
}

// GetWorldFront fetches one front by primary key ID.
func (s *Store) GetWorldFront(ctx context.Context, id uuid.UUID) (*WorldFront, error) {
	row := s.db.Pool.QueryRow(ctx,
		`SELECT `+worldFrontCols+` FROM world_fronts WHERE id=$1`, id)
	f, err := scanWorldFront(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return f, err
}

// GetWorldFrontByKey fetches one front by (campaign_id, key).
func (s *Store) GetWorldFrontByKey(ctx context.Context, campaignID uuid.UUID, key string) (*WorldFront, error) {
	row := s.db.Pool.QueryRow(ctx,
		`SELECT `+worldFrontCols+` FROM world_fronts WHERE campaign_id=$1 AND key=$2`, campaignID, key)
	f, err := scanWorldFront(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return f, err
}

// GetWorldFrontTick fetches a previously committed tick by (front_id, tick_epoch).
// Returns ErrNotFound when the tick has not yet been recorded.
func (s *Store) GetWorldFrontTick(ctx context.Context, frontID uuid.UUID, tickEpoch int64) (*WorldFrontTick, error) {
	row := s.db.Pool.QueryRow(ctx,
		`SELECT `+worldFrontTickCols+` FROM world_front_ticks WHERE front_id=$1 AND tick_epoch=$2`,
		frontID, tickEpoch)
	t, err := scanWorldFrontTick(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// ClaimDueWorldFronts atomically claims up to limit scheduled non-completed
// fronts whose next_tick_at <= now, advancing their next_tick_at by
// schedule_interval_hours and allocating a unique last_tick_epoch in a single
// conditional UPDATE ... FOR UPDATE SKIP LOCKED statement. Restarts or
// concurrent scheduler replicas never double-tick the same schedule slot.
func (s *Store) ClaimDueWorldFronts(ctx context.Context, now time.Time, limit int) ([]WorldFront, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = defaultDueFrontsLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`UPDATE world_fronts
		 SET next_tick_at = $1 + make_interval(hours => schedule_interval_hours),
		     last_tick_epoch = last_tick_epoch + 1,
		     updated_at = $1
		 WHERE id IN (
		     SELECT id FROM world_fronts
		     WHERE next_tick_at IS NOT NULL
		       AND next_tick_at <= $1
		       AND status <> 'completed'
		       AND schedule_interval_hours > 0
		     ORDER BY next_tick_at ASC, id ASC
		     LIMIT $2
		     FOR UPDATE SKIP LOCKED
		 )
		 RETURNING `+worldFrontCols, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim due world fronts: %w", err)
	}
	defer rows.Close()
	return collectWorldFronts(rows)
}

// AllocateManualWorldTick atomically increments last_tick_epoch on active
// non-completed fronts for campaignID (either a single frontKey when non-empty,
// or all active fronts in the campaign) and returns the updated fronts with
// their newly allocated tick_epoch values for /world tick.
func (s *Store) AllocateManualWorldTick(ctx context.Context, campaignID uuid.UUID, frontKey string) ([]WorldFront, error) {
	key := strings.TrimSpace(frontKey)
	var (
		rows pgx.Rows
		err  error
	)
	if key != "" {
		rows, err = s.db.Pool.Query(ctx,
			`UPDATE world_fronts
			 SET last_tick_epoch = last_tick_epoch + 1,
			     updated_at = now()
			 WHERE campaign_id = $1
			   AND key = $2
			   AND status <> 'completed'
			 RETURNING `+worldFrontCols, campaignID, key)
	} else {
		rows, err = s.db.Pool.Query(ctx,
			`UPDATE world_fronts
			 SET last_tick_epoch = last_tick_epoch + 1,
			     updated_at = now()
			 WHERE campaign_id = $1
			   AND status <> 'completed'
			 RETURNING `+worldFrontCols, campaignID)
	}
	if err != nil {
		return nil, fmt.Errorf("allocate manual world tick: %w", err)
	}
	defer rows.Close()
	return collectWorldFronts(rows)
}

// RecordWorldFrontTick commits a tick row, advances world_fronts, and persists
// any triggered hook proposals or auto-approved ledger entries in a single
// Postgres transaction. UNIQUE (front_id, tick_epoch) with ON CONFLICT DO
// NOTHING guarantees idempotent replay under at-least-once Redis delivery:
// world_fronts and hook records are written ONLY when the tick row is newly
// inserted. Returns inserted=false when (front_id, tick_epoch) was already
// committed.
func (s *Store) RecordWorldFrontTick(
	ctx context.Context,
	front WorldFront,
	tick WorldFrontTick,
	proposals []StateProposal,
	ledgers []LedgerEntry,
) (bool, error) {
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	triggered := normalizeJSONArray(tick.TriggeredRules)
	var insertedID uuid.UUID
	err = tx.QueryRow(ctx,
		`INSERT INTO world_front_ticks
		   (front_id, campaign_id, tick_epoch, roll, modifier, dc, delta,
		    previous_progress, new_progress, previous_status, new_status,
		    triggered_rules, summary)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		 ON CONFLICT (front_id, tick_epoch) DO NOTHING
		 RETURNING id`,
		tick.FrontID, tick.CampaignID, tick.TickEpoch, tick.Roll, tick.Modifier, tick.DC, tick.Delta,
		tick.PreviousProgress, tick.NewProgress, tick.PreviousStatus, tick.NewStatus,
		triggered, tick.Summary,
	).Scan(&insertedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("insert world_front_ticks: %w", err)
	}

	if _, err := tx.Exec(ctx,
		`UPDATE world_fronts
		 SET progress = $2,
		     status = $3,
		     stalled_ticks = $4,
		     updated_at = now()
		 WHERE id = $1`,
		front.ID, front.Progress, front.Status, front.StalledTicks,
	); err != nil {
		return false, fmt.Errorf("update world_fronts after tick: %w", err)
	}

	for i := range proposals {
		p := proposals[i]
		patch, err := marshalMetadata(p.Patch)
		if err != nil {
			return false, fmt.Errorf("marshal world_tick proposal patch: %w", err)
		}
		if p.Status == "" {
			p.Status = ProposalPending
		}
		p.ProposalKind = proposalKindOrDefault(p.ProposalKind)
		if _, err := tx.Exec(ctx,
			`INSERT INTO state_proposals
			   (campaign_id, session_id, proposal_kind, action, entity_kind, entity_id, entity_name,
			    patch, explanation, evidence, confidence, status)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
			p.CampaignID, p.SessionID, p.ProposalKind, string(p.Action), string(p.EntityKind), p.EntityID,
			p.EntityName, patch, p.Explanation, p.Evidence, p.Confidence, p.Status,
		); err != nil {
			return false, fmt.Errorf("insert world_tick proposal %q: %w", p.EntityName, err)
		}
	}

	for i := range ledgers {
		if err := insertLedgerEntryTx(ctx, tx, ledgers[i]); err != nil {
			return false, fmt.Errorf("insert world_tick ledger entry %q: %w", ledgers[i].Title, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
