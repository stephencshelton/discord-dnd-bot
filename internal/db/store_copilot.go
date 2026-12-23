package db

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Copilot session, turn, and plan status/role constants matching the CHECK
// constraints in 0015_copilot.sql.
const (
	CopilotRoleDM     = "dm"
	CopilotRolePlayer = "player"

	CopilotSessionActive = "active"
	CopilotSessionClosed = "closed"

	CopilotTurnRoleUser          = "user"
	CopilotTurnRoleAssistant     = "assistant"
	CopilotTurnRoleSystemReceipt = "system_receipt"

	CopilotPlanStatusPending   = "pending"
	CopilotPlanStatusExecuting = "executing"
	CopilotPlanStatusExecuted  = "executed"
	CopilotPlanStatusFailed    = "failed"
	CopilotPlanStatusCancelled = "cancelled"
	CopilotPlanStatusExpired   = "expired"

	// defaultCopilotTurnHistoryLimit caps LoadRecentCopilotTurns when callers
	// pass a non-positive limit so a single query cannot pull unbounded history.
	defaultCopilotTurnHistoryLimit = 16
)

// CopilotSession is a persisted /copilot conversation bound to a Discord
// channel or thread.
type CopilotSession struct {
	ID              uuid.UUID
	CampaignID      uuid.UUID
	GuildID         string
	ChannelID       string
	UserID          string
	Role            string
	PersonaKey      string
	Status          string
	TurnSeq         int
	ContextResetSeq int
	LastActivityAt  time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// CopilotTurn is one persisted user message, assistant reply, or plan execution
// receipt within a CopilotSession.
type CopilotTurn struct {
	ID        uuid.UUID
	SessionID uuid.UUID
	TurnSeq   int
	Role      string
	Content   string
	Metadata  json.RawMessage
	CreatedAt time.Time
}

// CopilotPlan is a staged set of proposed mutations awaiting explicit user
// confirmation via Discord button click.
type CopilotPlan struct {
	ID          uuid.UUID
	SessionID   uuid.UUID
	CampaignID  uuid.UUID
	GuildID     string
	ActorUserID string
	Role        string
	Summary     string
	Actions     json.RawMessage
	ConfigHash  string
	Status      string
	Result      json.RawMessage
	ExpiresAt   time.Time
	DecidedBy   string
	DecidedAt   *time.Time
	CreatedAt   time.Time
}

const copilotSessionCols = `id, campaign_id, guild_id, channel_id, user_id, role, persona_key,
	status, turn_seq, context_reset_seq, last_activity_at, created_at, updated_at`

const copilotTurnCols = `id, session_id, turn_seq, role, content, metadata, created_at`

const copilotPlanCols = `id, session_id, campaign_id, guild_id, actor_user_id, role, summary,
	actions, config_hash, status, result, expires_at, decided_by, decided_at, created_at`

func scanCopilotSession(row pgx.Row) (*CopilotSession, error) {
	var s CopilotSession
	if err := row.Scan(
		&s.ID, &s.CampaignID, &s.GuildID, &s.ChannelID, &s.UserID, &s.Role, &s.PersonaKey,
		&s.Status, &s.TurnSeq, &s.ContextResetSeq, &s.LastActivityAt, &s.CreatedAt, &s.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &s, nil
}

func scanCopilotTurn(row pgx.Row) (*CopilotTurn, error) {
	var (
		t    CopilotTurn
		meta []byte
	)
	if err := row.Scan(&t.ID, &t.SessionID, &t.TurnSeq, &t.Role, &t.Content, &meta, &t.CreatedAt); err != nil {
		return nil, err
	}
	if len(meta) == 0 {
		t.Metadata = json.RawMessage(`{}`)
	} else {
		t.Metadata = json.RawMessage(meta)
	}
	return &t, nil
}

func scanCopilotPlan(row pgx.Row) (*CopilotPlan, error) {
	var (
		p       CopilotPlan
		actions []byte
		result  []byte
	)
	if err := row.Scan(
		&p.ID, &p.SessionID, &p.CampaignID, &p.GuildID, &p.ActorUserID, &p.Role, &p.Summary,
		&actions, &p.ConfigHash, &p.Status, &result, &p.ExpiresAt, &p.DecidedBy, &p.DecidedAt, &p.CreatedAt,
	); err != nil {
		return nil, err
	}
	if len(actions) == 0 {
		p.Actions = json.RawMessage(`[]`)
	} else {
		p.Actions = json.RawMessage(actions)
	}
	if len(result) == 0 {
		p.Result = json.RawMessage(`{}`)
	} else {
		p.Result = json.RawMessage(result)
	}
	return &p, nil
}

// CreateCopilotSession inserts a new active copilot session.
func (s *Store) CreateCopilotSession(ctx context.Context, sess CopilotSession) (*CopilotSession, error) {
	if sess.Status == "" {
		sess.Status = CopilotSessionActive
	}
	row := s.db.Pool.QueryRow(ctx,
		`INSERT INTO copilot_sessions (campaign_id, guild_id, channel_id, user_id, role, persona_key, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 RETURNING `+copilotSessionCols,
		sess.CampaignID, sess.GuildID, sess.ChannelID, sess.UserID, sess.Role, sess.PersonaKey, sess.Status)
	out, err := scanCopilotSession(row)
	if err != nil {
		return nil, fmt.Errorf("create copilot session: %w", err)
	}
	return out, nil
}

// GetCopilotSession fetches a copilot session by ID, returning ErrNotFound when absent.
func (s *Store) GetCopilotSession(ctx context.Context, id uuid.UUID) (*CopilotSession, error) {
	row := s.db.Pool.QueryRow(ctx,
		`SELECT `+copilotSessionCols+` FROM copilot_sessions WHERE id = $1`, id)
	out, err := scanCopilotSession(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get copilot session: %w", err)
	}
	return out, nil
}

// GetActiveCopilotSessionByChannel returns the active copilot session bound to
// channelID, or ErrNotFound if none is active.
func (s *Store) GetActiveCopilotSessionByChannel(ctx context.Context, channelID string) (*CopilotSession, error) {
	row := s.db.Pool.QueryRow(ctx,
		`SELECT `+copilotSessionCols+`
		 FROM copilot_sessions
		 WHERE channel_id = $1 AND status = $2`,
		channelID, CopilotSessionActive)
	out, err := scanCopilotSession(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get active copilot session by channel: %w", err)
	}
	return out, nil
}

// CloseCopilotSession marks a session closed and cancels any pending plans
// belonging to it.
func (s *Store) CloseCopilotSession(ctx context.Context, id uuid.UUID) error {
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin close copilot session: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx,
		`UPDATE copilot_sessions
		 SET status = $2, updated_at = now()
		 WHERE id = $1`,
		id, CopilotSessionClosed)
	if err != nil {
		return fmt.Errorf("close copilot session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx,
		`UPDATE copilot_plans
		 SET status = $2, decided_at = now()
		 WHERE session_id = $1 AND status = $3`,
		id, CopilotPlanStatusCancelled, CopilotPlanStatusPending); err != nil {
		return fmt.Errorf("cancel pending copilot plans on close: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit close copilot session: %w", err)
	}
	return nil
}

// ResetCopilotContext advances context_reset_seq to turn_seq so prior turns are
// excluded from future prompt context, and cancels any pending plans for the
// session.
func (s *Store) ResetCopilotContext(ctx context.Context, sessionID uuid.UUID) (*CopilotSession, error) {
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin reset copilot context: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx,
		`UPDATE copilot_sessions
		 SET context_reset_seq = turn_seq, updated_at = now()
		 WHERE id = $1
		 RETURNING `+copilotSessionCols,
		sessionID)
	out, err := scanCopilotSession(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reset copilot context: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE copilot_plans
		 SET status = $2, decided_at = now()
		 WHERE session_id = $1 AND status = $3`,
		sessionID, CopilotPlanStatusCancelled, CopilotPlanStatusPending); err != nil {
		return nil, fmt.Errorf("cancel pending copilot plans on reset: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit reset copilot context: %w", err)
	}
	return out, nil
}

// ReserveCopilotTurn atomically locks the session row (SELECT ... FOR UPDATE),
// checks whether the session has been idle for at least idleTTL, and allocates
// the next turn_seq. When idleTTL has elapsed, it advances context_reset_seq to
// the previous turn_seq, marks pending plans expired, and returns autoReset=true.
func (s *Store) ReserveCopilotTurn(ctx context.Context, sessionID uuid.UUID, idleTTL time.Duration) (*CopilotSession, int, bool, error) {
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, 0, false, fmt.Errorf("begin reserve copilot turn: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		sess        CopilotSession
		idleExpired bool
	)
	idleSeconds := idleTTL.Seconds()
	err = tx.QueryRow(ctx,
		`SELECT `+copilotSessionCols+`,
		        (EXTRACT(EPOCH FROM (now() - last_activity_at)) >= $2)
		 FROM copilot_sessions
		 WHERE id = $1
		 FOR UPDATE`,
		sessionID, idleSeconds).Scan(
		&sess.ID, &sess.CampaignID, &sess.GuildID, &sess.ChannelID, &sess.UserID, &sess.Role, &sess.PersonaKey,
		&sess.Status, &sess.TurnSeq, &sess.ContextResetSeq, &sess.LastActivityAt, &sess.CreatedAt, &sess.UpdatedAt,
		&idleExpired,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, false, ErrNotFound
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("lock copilot session: %w", err)
	}
	if sess.Status != CopilotSessionActive {
		return nil, 0, false, fmt.Errorf("copilot session %s is %s, not active", sessionID, sess.Status)
	}

	autoReset := idleTTL > 0 && idleExpired
	newResetSeq := sess.ContextResetSeq
	if autoReset {
		newResetSeq = sess.TurnSeq
		if _, err := tx.Exec(ctx,
			`UPDATE copilot_plans
			 SET status = $2, decided_at = now()
			 WHERE session_id = $1 AND status = $3`,
			sessionID, CopilotPlanStatusExpired, CopilotPlanStatusPending); err != nil {
			return nil, 0, false, fmt.Errorf("expire pending copilot plans on idle reset: %w", err)
		}
	}

	nextSeq := sess.TurnSeq + 1
	row := tx.QueryRow(ctx,
		`UPDATE copilot_sessions
		 SET turn_seq = $2, context_reset_seq = $3, last_activity_at = now(), updated_at = now()
		 WHERE id = $1
		 RETURNING `+copilotSessionCols,
		sessionID, nextSeq, newResetSeq)
	updated, err := scanCopilotSession(row)
	if err != nil {
		return nil, 0, false, fmt.Errorf("update copilot session turn_seq: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, false, fmt.Errorf("commit reserve copilot turn: %w", err)
	}
	return updated, nextSeq, autoReset, nil
}

// RecordCopilotTurn persists one turn entry idempotently; duplicate
// (session_id, turn_seq, role) rows are ignored via ON CONFLICT DO NOTHING so
// at-least-once worker retries never fail or duplicate history.
func (s *Store) RecordCopilotTurn(ctx context.Context, turn CopilotTurn) error {
	meta := turn.Metadata
	if len(bytes.TrimSpace(meta)) == 0 {
		meta = json.RawMessage(`{}`)
	}
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO copilot_turns (session_id, turn_seq, role, content, metadata)
		 VALUES ($1, $2, $3, $4, $5::jsonb)
		 ON CONFLICT (session_id, turn_seq, role) DO NOTHING`,
		turn.SessionID, turn.TurnSeq, turn.Role, turn.Content, []byte(meta))
	if err != nil {
		return fmt.Errorf("record copilot turn: %w", err)
	}
	return nil
}

// LoadRecentCopilotTurns returns up to limit turns for sessionID with
// turn_seq > afterResetSeq, ordered chronologically (oldest first) so callers
// can append them directly to a chat prompt.
func (s *Store) LoadRecentCopilotTurns(ctx context.Context, sessionID uuid.UUID, afterResetSeq, limit int) ([]CopilotTurn, error) {
	if limit <= 0 {
		limit = defaultCopilotTurnHistoryLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+copilotTurnCols+`
		 FROM copilot_turns
		 WHERE session_id = $1 AND turn_seq > $2
		 ORDER BY turn_seq DESC, created_at DESC, id DESC
		 LIMIT $3`,
		sessionID, afterResetSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("load recent copilot turns: %w", err)
	}
	defer rows.Close()

	var rev []CopilotTurn
	for rows.Next() {
		t, err := scanCopilotTurn(rows)
		if err != nil {
			return nil, fmt.Errorf("scan copilot turn: %w", err)
		}
		rev = append(rev, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate copilot turns: %w", err)
	}
	// Reverse to chronological order (oldest first).
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

// CreateCopilotPlan persists a validated staged execution plan awaiting user
// confirmation.
func (s *Store) CreateCopilotPlan(ctx context.Context, plan CopilotPlan) (*CopilotPlan, error) {
	if plan.Status == "" {
		plan.Status = CopilotPlanStatusPending
	}
	actions := plan.Actions
	if len(bytes.TrimSpace(actions)) == 0 {
		actions = json.RawMessage(`[]`)
	}
	result := plan.Result
	if len(bytes.TrimSpace(result)) == 0 {
		result = json.RawMessage(`{}`)
	}
	row := s.db.Pool.QueryRow(ctx,
		`INSERT INTO copilot_plans (
			session_id, campaign_id, guild_id, actor_user_id, role,
			summary, actions, config_hash, status, result, expires_at
		 ) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10::jsonb, $11)
		 RETURNING `+copilotPlanCols,
		plan.SessionID, plan.CampaignID, plan.GuildID, plan.ActorUserID, plan.Role,
		plan.Summary, []byte(actions), plan.ConfigHash, plan.Status, []byte(result), plan.ExpiresAt)
	out, err := scanCopilotPlan(row)
	if err != nil {
		return nil, fmt.Errorf("create copilot plan: %w", err)
	}
	return out, nil
}

// GetCopilotPlan fetches a staged plan by ID, returning ErrNotFound when absent.
func (s *Store) GetCopilotPlan(ctx context.Context, id uuid.UUID) (*CopilotPlan, error) {
	row := s.db.Pool.QueryRow(ctx,
		`SELECT `+copilotPlanCols+` FROM copilot_plans WHERE id = $1`, id)
	out, err := scanCopilotPlan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get copilot plan: %w", err)
	}
	return out, nil
}

// ClaimCopilotPlanForExecution atomically transitions a pending, unexpired plan
// to executing so concurrent Discord button clicks cannot execute the same plan
// twice. Returns (plan, true, nil) on claim, or (nil, false, nil) if the plan
// was already claimed, cancelled, expired, or missing.
func (s *Store) ClaimCopilotPlanForExecution(ctx context.Context, planID uuid.UUID, decidedBy string) (*CopilotPlan, bool, error) {
	row := s.db.Pool.QueryRow(ctx,
		`UPDATE copilot_plans
		 SET status = $2, decided_by = $3, decided_at = now()
		 WHERE id = $1 AND status = $4 AND expires_at > now()
		 RETURNING `+copilotPlanCols,
		planID, CopilotPlanStatusExecuting, decidedBy, CopilotPlanStatusPending)
	out, err := scanCopilotPlan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("claim copilot plan: %w", err)
	}
	return out, true, nil
}

// CompleteCopilotPlan records the terminal outcome ('executed' or 'failed') and
// structured result JSON of a claimed plan. Restricting the UPDATE to
// status = 'executing' prevents a stale caller from overwriting an already
// finalized or cancelled plan.
func (s *Store) CompleteCopilotPlan(ctx context.Context, planID uuid.UUID, status string, result json.RawMessage) error {
	if status != CopilotPlanStatusExecuted && status != CopilotPlanStatusFailed {
		return fmt.Errorf("complete copilot plan: invalid terminal status %q", status)
	}
	if len(bytes.TrimSpace(result)) == 0 {
		result = json.RawMessage(`{}`)
	}
	tag, err := s.db.Pool.Exec(ctx,
		`UPDATE copilot_plans
		 SET status = $2, result = $3::jsonb
		 WHERE id = $1 AND status = $4`,
		planID, status, []byte(result), CopilotPlanStatusExecuting)
	if err != nil {
		return fmt.Errorf("complete copilot plan: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CancelCopilotPlan transitions a pending plan to cancelled. Returns true if a
// pending row was cancelled, false if it was already decided or absent.
func (s *Store) CancelCopilotPlan(ctx context.Context, planID uuid.UUID, decidedBy string) (bool, error) {
	tag, err := s.db.Pool.Exec(ctx,
		`UPDATE copilot_plans
		 SET status = $2, decided_by = $3, decided_at = now()
		 WHERE id = $1 AND status = $4`,
		planID, CopilotPlanStatusCancelled, decidedBy, CopilotPlanStatusPending)
	if err != nil {
		return false, fmt.Errorf("cancel copilot plan: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
