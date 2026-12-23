package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// AsyncEvent is the persisted state of one between-session async event (#47).
type AsyncEvent struct {
	ID             uuid.UUID
	CampaignID     uuid.UUID
	CharacterID    *uuid.UUID
	UserID         string
	EventTypeKey   string
	Mode           string
	Status         string
	ThreadID       string
	ChannelID      string
	TurnCount      int
	MaxTurns       int
	NextTurnSeq    int
	State          map[string]any
	IdempotencyKey string
	ExpiresAt      time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	CompletedAt    *time.Time
}

// AsyncEventTurn is one persisted turn entry in async_event_turns.
type AsyncEventTurn struct {
	ID         uuid.UUID
	EventID    uuid.UUID
	TurnNumber int
	Role       string
	Content    string
	Metadata   map[string]any
	CreatedAt  time.Time
}

const asyncEventCols = `id, campaign_id, character_id, user_id, event_type_key, mode, status,
	COALESCE(thread_id, ''), channel_id, turn_count, max_turns, next_turn_seq, state, idempotency_key,
	expires_at, created_at, updated_at, completed_at`

const asyncEventTurnCols = `id, event_id, turn_number, role, content, metadata, created_at`

func scanAsyncEvent(row pgx.Row) (*AsyncEvent, error) {
	var e AsyncEvent
	var stateBytes []byte
	err := row.Scan(
		&e.ID, &e.CampaignID, &e.CharacterID, &e.UserID, &e.EventTypeKey, &e.Mode, &e.Status,
		&e.ThreadID, &e.ChannelID, &e.TurnCount, &e.MaxTurns, &e.NextTurnSeq, &stateBytes, &e.IdempotencyKey,
		&e.ExpiresAt, &e.CreatedAt, &e.UpdatedAt, &e.CompletedAt,
	)
	if err != nil {
		return nil, err
	}
	if len(stateBytes) > 0 {
		if err := json.Unmarshal(stateBytes, &e.State); err != nil {
			return nil, fmt.Errorf("unmarshal async_event state: %w", err)
		}
	}
	if e.State == nil {
		e.State = map[string]any{}
	}
	return &e, nil
}

func scanAsyncEventTurn(row pgx.Row) (*AsyncEventTurn, error) {
	var t AsyncEventTurn
	var metaBytes []byte
	err := row.Scan(&t.ID, &t.EventID, &t.TurnNumber, &t.Role, &t.Content, &metaBytes, &t.CreatedAt)
	if err != nil {
		return nil, err
	}
	if len(metaBytes) > 0 {
		if err := json.Unmarshal(metaBytes, &t.Metadata); err != nil {
			return nil, fmt.Errorf("unmarshal async_event_turn metadata: %w", err)
		}
	}
	if t.Metadata == nil {
		t.Metadata = map[string]any{}
	}
	return &t, nil
}

// CreateAsyncEvent inserts a new async event idempotently on
// (campaign_id, idempotency_key). On duplicate idempotency_key it returns the
// existing row with created=false.
func (s *Store) CreateAsyncEvent(ctx context.Context, ev AsyncEvent) (*AsyncEvent, bool, error) {
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}
	if ev.Status == "" {
		ev.Status = "pending"
	}
	if ev.MaxTurns < 1 {
		ev.MaxTurns = 1
	}
	stateJSON, err := marshalJSONObject(ev.State)
	if err != nil {
		return nil, false, fmt.Errorf("marshal async event state: %w", err)
	}
	var threadID any
	if ev.ThreadID != "" {
		threadID = ev.ThreadID
	}

	inserted, err := scanAsyncEvent(s.db.Pool.QueryRow(ctx,
		`INSERT INTO async_events
			(id, campaign_id, character_id, user_id, event_type_key, mode, status,
			 thread_id, channel_id, turn_count, max_turns, state, idempotency_key, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING
		 RETURNING `+asyncEventCols,
		ev.ID, ev.CampaignID, ev.CharacterID, ev.UserID, ev.EventTypeKey, ev.Mode, ev.Status,
		threadID, ev.ChannelID, ev.TurnCount, ev.MaxTurns, stateJSON, ev.IdempotencyKey, ev.ExpiresAt,
	))
	if err == nil {
		return inserted, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("insert async event: %w", err)
	}

	existing, ferr := scanAsyncEvent(s.db.Pool.QueryRow(ctx,
		`SELECT `+asyncEventCols+` FROM async_events WHERE campaign_id=$1 AND idempotency_key=$2`,
		ev.CampaignID, ev.IdempotencyKey,
	))
	if ferr != nil {
		return nil, false, fmt.Errorf("fetch existing async event: %w", ferr)
	}
	return existing, false, nil
}

// GetAsyncEvent loads one async event by ID. Returns nil, nil when not found.
func (s *Store) GetAsyncEvent(ctx context.Context, id uuid.UUID) (*AsyncEvent, error) {
	ev, err := scanAsyncEvent(s.db.Pool.QueryRow(ctx,
		`SELECT `+asyncEventCols+` FROM async_events WHERE id=$1`, id,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get async event %s: %w", id, err)
	}
	return ev, nil
}

// GetActiveAsyncEventByThread returns the active/pending/resolving event bound
// to threadID, or nil, nil if none exists.
func (s *Store) GetActiveAsyncEventByThread(ctx context.Context, threadID string) (*AsyncEvent, error) {
	ev, err := scanAsyncEvent(s.db.Pool.QueryRow(ctx,
		`SELECT `+asyncEventCols+`
		 FROM async_events
		 WHERE thread_id=$1 AND status IN ('pending','active','resolving')
		 ORDER BY created_at DESC
		 LIMIT 1`,
		threadID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get active async event for thread %s: %w", threadID, err)
	}
	return ev, nil
}

// ListAsyncEvents returns recent async events for campaignID (optionally
// filtered to a single userID when non-empty).
func (s *Store) ListAsyncEvents(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]AsyncEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	var (
		rows pgx.Rows
		err  error
	)
	if userID != "" {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+asyncEventCols+`
			 FROM async_events
			 WHERE campaign_id=$1 AND user_id=$2
			 ORDER BY created_at DESC
			 LIMIT $3`,
			campaignID, userID, limit,
		)
	} else {
		rows, err = s.db.Pool.Query(ctx,
			`SELECT `+asyncEventCols+`
			 FROM async_events
			 WHERE campaign_id=$1
			 ORDER BY created_at DESC
			 LIMIT $2`,
			campaignID, limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list async events: %w", err)
	}
	defer rows.Close()

	var out []AsyncEvent
	for rows.Next() {
		ev, err := scanAsyncEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ev)
	}
	return out, rows.Err()
}

// SetAsyncEventThread binds a created Discord thread ID to an async event.
func (s *Store) SetAsyncEventThread(ctx context.Context, id uuid.UUID, threadID string) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE async_events SET thread_id=$2, updated_at=now() WHERE id=$1`,
		id, threadID,
	)
	if err != nil {
		return fmt.Errorf("set async event thread %s: %w", id, err)
	}
	return nil
}

// ReservedEventTurn reports the atomically allocated sequence numbers from
// ReserveAsyncEventTurn so concurrent player messages and in-flight worker jobs
// can never collide on async_event_turns(event_id, turn_number).
type ReservedEventTurn struct {
	Event       AsyncEvent
	PlayerSeq   int
	WorkerSeq   int
	ShouldClose bool
}

// ReserveAsyncEventTurn locks the parent async_events row FOR UPDATE, verifies
// the event is non-terminal and unexpired, optionally inserts a player turn,
// allocates a strictly disjoint worker turn_number from next_turn_seq, and
// updates turn_count/status inside one Postgres transaction.
//
// Returns reserved=nil, ok=false when the event is no longer eligible (terminal,
// resolving, expired, or at max_turns).
func (s *Store) ReserveAsyncEventTurn(
	ctx context.Context,
	eventID uuid.UUID,
	playerContent string,
	incrementTurnCount bool,
	forceResolve bool,
	now time.Time,
) (*ReservedEventTurn, bool, error) {
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin reserve async event turn: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ev, err := scanAsyncEvent(tx.QueryRow(ctx,
		`SELECT `+asyncEventCols+` FROM async_events WHERE id=$1 FOR UPDATE`, eventID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lock async event %s: %w", eventID, err)
	}

	if ev.Status != "pending" && ev.Status != "active" {
		return nil, false, nil
	}
	if !ev.ExpiresAt.IsZero() && !now.Before(ev.ExpiresAt) {
		_, _ = tx.Exec(ctx,
			`UPDATE async_events SET status='expired', updated_at=now(), completed_at=COALESCE(completed_at, now()) WHERE id=$1`,
			eventID,
		)
		_ = tx.Commit(ctx)
		return nil, false, nil
	}
	if incrementTurnCount && ev.TurnCount >= ev.MaxTurns {
		return nil, false, nil
	}

	seq := ev.NextTurnSeq
	if seq < 1 {
		seq = 1
	}
	playerSeq := 0
	if playerContent != "" {
		playerSeq = seq
		seq++
		if _, err := tx.Exec(ctx,
			`INSERT INTO async_event_turns (id, event_id, turn_number, role, content, metadata)
			 VALUES ($1, $2, $3, 'player', $4, '{}'::jsonb)`,
			uuid.New(), eventID, playerSeq, playerContent,
		); err != nil {
			return nil, false, fmt.Errorf("insert player turn %d: %w", playerSeq, err)
		}
	}
	workerSeq := seq
	seq++

	nextTurnCount := ev.TurnCount
	if incrementTurnCount {
		nextTurnCount++
	}
	shouldClose := forceResolve || nextTurnCount >= ev.MaxTurns
	nextStatus := "active"
	if shouldClose {
		nextStatus = "resolving"
	}

	updated, err := scanAsyncEvent(tx.QueryRow(ctx,
		`UPDATE async_events
		 SET status=$2, turn_count=$3, next_turn_seq=$4, updated_at=now()
		 WHERE id=$1
		 RETURNING `+asyncEventCols,
		eventID, nextStatus, nextTurnCount, seq,
	))
	if err != nil {
		return nil, false, fmt.Errorf("update reserved async event %s: %w", eventID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit reserve async event turn: %w", err)
	}
	return &ReservedEventTurn{
		Event:       *updated,
		PlayerSeq:   playerSeq,
		WorkerSeq:   workerSeq,
		ShouldClose: shouldClose,
	}, true, nil
}

// TransitionAsyncEventStatus conditionally moves an async event from fromStatus
// to toStatus, updating turn_count and state atomically. Returns updated=false
// if the event was no longer in fromStatus (safe under concurrent/duplicate clicks).
func (s *Store) TransitionAsyncEventStatus(
	ctx context.Context,
	id uuid.UUID,
	fromStatus, toStatus string,
	turnCount int,
	state map[string]any,
) (*AsyncEvent, bool, error) {
	stateJSON, err := marshalJSONObject(state)
	if err != nil {
		return nil, false, fmt.Errorf("marshal async event state: %w", err)
	}
	isTerminal := toStatus == "completed" || toStatus == "expired" || toStatus == "cancelled"
	ev, err := scanAsyncEvent(s.db.Pool.QueryRow(ctx,
		`UPDATE async_events
		 SET status=$3,
		     turn_count=$4,
		     state=$5,
		     updated_at=now(),
		     completed_at=CASE WHEN $6 THEN COALESCE(completed_at, now()) ELSE completed_at END
		 WHERE id=$1 AND status=$2
		 RETURNING `+asyncEventCols,
		id, fromStatus, toStatus, turnCount, stateJSON, isTerminal,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("transition async event %s (%s -> %s): %w", id, fromStatus, toStatus, err)
	}
	return ev, true, nil
}

// AppendAsyncEventTurn inserts a turn idempotently on (event_id, turn_number).
// Returns inserted=false if that turn number was already recorded.
func (s *Store) AppendAsyncEventTurn(ctx context.Context, turn AsyncEventTurn) (*AsyncEventTurn, bool, error) {
	if turn.ID == uuid.Nil {
		turn.ID = uuid.New()
	}
	metaJSON, err := marshalJSONObject(turn.Metadata)
	if err != nil {
		return nil, false, fmt.Errorf("marshal async event turn metadata: %w", err)
	}
	inserted, err := scanAsyncEventTurn(s.db.Pool.QueryRow(ctx,
		`INSERT INTO async_event_turns (id, event_id, turn_number, role, content, metadata)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (event_id, turn_number) DO NOTHING
		 RETURNING `+asyncEventTurnCols,
		turn.ID, turn.EventID, turn.TurnNumber, turn.Role, turn.Content, metaJSON,
	))
	if err == nil {
		return inserted, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("insert async event turn: %w", err)
	}
	existing, ferr := scanAsyncEventTurn(s.db.Pool.QueryRow(ctx,
		`SELECT `+asyncEventTurnCols+` FROM async_event_turns WHERE event_id=$1 AND turn_number=$2`,
		turn.EventID, turn.TurnNumber,
	))
	if ferr != nil {
		return nil, false, fmt.Errorf("fetch existing async event turn: %w", ferr)
	}
	return existing, false, nil
}

// ListAsyncEventTurns returns all recorded turns for eventID in turn order.
func (s *Store) ListAsyncEventTurns(ctx context.Context, eventID uuid.UUID) ([]AsyncEventTurn, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+asyncEventTurnCols+`
		 FROM async_event_turns
		 WHERE event_id=$1
		 ORDER BY turn_number ASC`,
		eventID,
	)
	if err != nil {
		return nil, fmt.Errorf("list async event turns: %w", err)
	}
	defer rows.Close()

	var out []AsyncEventTurn
	for rows.Next() {
		t, err := scanAsyncEventTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// ExpireStaleAsyncEvents marks any non-terminal async events past expires_at
// as expired and returns how many rows were updated.
func (s *Store) ExpireStaleAsyncEvents(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.db.Pool.Exec(ctx,
		`UPDATE async_events
		 SET status='expired', updated_at=now(), completed_at=COALESCE(completed_at, now())
		 WHERE status IN ('pending','active','resolving') AND expires_at <= $1`,
		now,
	)
	if err != nil {
		return 0, fmt.Errorf("expire stale async events: %w", err)
	}
	return tag.RowsAffected(), nil
}

// defaultArchivableThreadBatchLimit caps how many terminal event threads one
// reaper sweep fetches when the caller does not specify a positive limit.
const defaultArchivableThreadBatchLimit = 25

// ListArchivableAsyncEventThreads returns terminal async events that still have
// an unarchived Discord thread older than cutoff (updated_at < cutoff), oldest
// first, bounded by limit.
func (s *Store) ListArchivableAsyncEventThreads(ctx context.Context, cutoff time.Time, limit int) ([]AsyncEvent, error) {
	if limit <= 0 {
		limit = defaultArchivableThreadBatchLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+asyncEventCols+`
		 FROM async_events
		 WHERE status IN ('completed','cancelled','expired')
		   AND COALESCE(thread_id, '') <> ''
		   AND updated_at < $1
		   AND COALESCE(state->>'thread_archived', '') <> 'true'
		 ORDER BY updated_at ASC
		 LIMIT $2`,
		cutoff, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list archivable async event threads: %w", err)
	}
	defer rows.Close()

	var out []AsyncEvent
	for rows.Next() {
		ev, err := scanAsyncEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ev)
	}
	return out, rows.Err()
}

// MarkAsyncEventThreadArchived records state.thread_archived=true on an async
// event so the background thread reaper will not attempt to archive it again.
func (s *Store) MarkAsyncEventThreadArchived(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE async_events
		 SET state = jsonb_set(COALESCE(state, '{}'::jsonb), '{thread_archived}', 'true'::jsonb, true)
		 WHERE id = $1`,
		id,
	)
	if err != nil {
		return fmt.Errorf("mark async event thread archived %s: %w", id, err)
	}
	return nil
}

func marshalJSONObject(m map[string]any) ([]byte, error) {
	if len(m) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(m)
}
