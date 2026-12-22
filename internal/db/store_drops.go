package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

// SealedDrop is a persisted sealed container, offer, or private message (#49).
type SealedDrop struct {
	ID              uuid.UUID
	CampaignID      uuid.UUID
	RecipientUserID string
	CharacterID     *uuid.UUID
	Kind            drops.Kind
	Title           string
	PersonaKey      string
	SealedSummary   string
	RevealPayload   drops.RevealPayload
	OptInTag        string
	Status          drops.Status
	DeliveryError   string
	IdempotencyKey  string
	ExpiresAt       *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ClaimedAt       *time.Time
}

// PlayerDropOptIn records a player's per-campaign consent preference for an
// opt-in drop tag.
type PlayerDropOptIn struct {
	CampaignID uuid.UUID
	UserID     string
	OptInTag   string
	Enabled    bool
	UpdatedAt  time.Time
}

// defaultClaimableDropsLimit caps /drops list queries when callers pass a
// non-positive limit, matching Discord's 5-action-row component ceiling while
// still surfacing older pending drops in text.
const defaultClaimableDropsLimit = 10

const (
	// defaultDropHistoryLimit is the default page size for /drops history when
	// callers omit or pass a non-positive limit, balancing recent context
	// against Discord's 4096-rune embed description ceiling.
	defaultDropHistoryLimit = 10

	// maxDropHistoryLimit caps /drops history queries to match the slash
	// command's maximum limit option so a single lookup cannot pull unbounded
	// historical rows.
	maxDropHistoryLimit = 25
)

// ClampDropHistoryLimit normalizes a /drops history limit into
// [1, maxDropHistoryLimit], falling back to defaultDropHistoryLimit for
// non-positive values.
func ClampDropHistoryLimit(limit int) int {
	if limit <= 0 {
		return defaultDropHistoryLimit
	}
	if limit > maxDropHistoryLimit {
		return maxDropHistoryLimit
	}
	return limit
}

const sealedDropCols = `id, campaign_id, recipient_user_id, character_id, kind, title,
	persona_key, sealed_summary, reveal_payload, opt_in_tag, status, delivery_error,
	idempotency_key, expires_at, created_at, updated_at, claimed_at`

func scanSealedDrop(row pgx.Row) (*SealedDrop, error) {
	var (
		d            SealedDrop
		kind         string
		status       string
		payloadBytes []byte
	)
	err := row.Scan(
		&d.ID, &d.CampaignID, &d.RecipientUserID, &d.CharacterID, &kind, &d.Title,
		&d.PersonaKey, &d.SealedSummary, &payloadBytes, &d.OptInTag, &status,
		&d.DeliveryError, &d.IdempotencyKey, &d.ExpiresAt, &d.CreatedAt, &d.UpdatedAt, &d.ClaimedAt,
	)
	if err != nil {
		return nil, err
	}
	d.Kind = drops.Kind(kind)
	d.Status = drops.Status(status)
	if len(payloadBytes) > 0 {
		if err := json.Unmarshal(payloadBytes, &d.RevealPayload); err != nil {
			return nil, fmt.Errorf("unmarshal sealed_drop reveal_payload: %w", err)
		}
	}
	return &d, nil
}

// CreateSealedDrop persists a new sealed drop idempotently on
// (campaign_id, idempotency_key). Returns created=false with the existing row
// when the same idempotency_key was already stored.
func (s *Store) CreateSealedDrop(ctx context.Context, d SealedDrop) (*SealedDrop, bool, error) {
	if err := drops.ValidateDrop(d.RecipientUserID, d.Kind, d.Title, d.SealedSummary, d.OptInTag, d.RevealPayload); err != nil {
		return nil, false, err
	}
	idem := strings.TrimSpace(d.IdempotencyKey)
	if idem == "" {
		return nil, false, fmt.Errorf("%w: idempotency_key is required", drops.ErrInvalidInput)
	}
	if d.ID == uuid.Nil {
		d.ID = uuid.New()
	}
	payloadJSON, err := json.Marshal(d.RevealPayload)
	if err != nil {
		return nil, false, fmt.Errorf("marshal sealed drop reveal_payload: %w", err)
	}

	inserted, err := scanSealedDrop(s.db.Pool.QueryRow(ctx,
		`INSERT INTO sealed_drops
			(id, campaign_id, recipient_user_id, character_id, kind, title, persona_key,
			 sealed_summary, reveal_payload, opt_in_tag, status, idempotency_key, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'queued', $11, $12)
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING
		 RETURNING `+sealedDropCols,
		d.ID, d.CampaignID, strings.TrimSpace(d.RecipientUserID), d.CharacterID,
		string(d.Kind), strings.TrimSpace(d.Title), strings.TrimSpace(d.PersonaKey),
		strings.TrimSpace(d.SealedSummary), payloadJSON, strings.TrimSpace(d.OptInTag),
		idem, d.ExpiresAt,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		existing, ferr := scanSealedDrop(s.db.Pool.QueryRow(ctx,
			`SELECT `+sealedDropCols+`
			 FROM sealed_drops
			 WHERE campaign_id = $1 AND idempotency_key = $2`,
			d.CampaignID, idem,
		))
		if ferr != nil {
			return nil, false, fmt.Errorf("fetch existing sealed drop: %w", ferr)
		}
		return existing, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("create sealed drop: %w", err)
	}
	return inserted, true, nil
}

// GetSealedDrop fetches a sealed drop by ID. Returns drops.ErrNotFound if absent.
func (s *Store) GetSealedDrop(ctx context.Context, dropID uuid.UUID) (*SealedDrop, error) {
	d, err := scanSealedDrop(s.db.Pool.QueryRow(ctx,
		`SELECT `+sealedDropCols+` FROM sealed_drops WHERE id = $1`, dropID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, drops.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get sealed drop %s: %w", dropID, err)
	}
	return d, nil
}

// ListClaimableDropsForUser returns unexpired drops in queued, delivered, or
// delivery_failed status for a recipient in a campaign. This powers the
// `/drops list` fallback when DMs are disabled.
func (s *Store) ListClaimableDropsForUser(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]SealedDrop, error) {
	if limit <= 0 {
		limit = defaultClaimableDropsLimit
	}
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+sealedDropCols+`
		 FROM sealed_drops
		 WHERE campaign_id = $1
		   AND recipient_user_id = $2
		   AND status IN ('queued', 'delivered', 'delivery_failed')
		   AND (expires_at IS NULL OR expires_at > now())
		 ORDER BY created_at DESC
		 LIMIT $3`,
		campaignID, strings.TrimSpace(userID), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list claimable drops: %w", err)
	}
	defer rows.Close()

	var out []SealedDrop
	for rows.Next() {
		d, err := scanSealedDrop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// ListDropHistoryForUser returns recent terminal sealed drops (opened,
// accepted, declined, or expired) for recipientUserID in campaignID, ordered
// most-recently-resolved first.
func (s *Store) ListDropHistoryForUser(ctx context.Context, campaignID uuid.UUID, recipientUserID string, limit int) ([]SealedDrop, error) {
	limit = ClampDropHistoryLimit(limit)
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+sealedDropCols+`
		 FROM sealed_drops
		 WHERE campaign_id = $1
		   AND recipient_user_id = $2
		   AND status IN ('opened', 'accepted', 'declined', 'expired')
		 ORDER BY COALESCE(claimed_at, updated_at) DESC, created_at DESC
		 LIMIT $3`,
		campaignID, strings.TrimSpace(recipientUserID), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list drop history: %w", err)
	}
	defer rows.Close()

	var out []SealedDrop
	for rows.Next() {
		d, err := scanSealedDrop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// MarkDropDelivered transitions a queued or delivery_failed drop to delivered.
// Already-claimed or expired drops are untouched so a delayed DM confirmation
// can never revert a claim.
func (s *Store) MarkDropDelivered(ctx context.Context, dropID uuid.UUID) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE sealed_drops
		 SET status = 'delivered', delivery_error = '', updated_at = now()
		 WHERE id = $1 AND status IN ('queued', 'delivery_failed')`,
		dropID,
	)
	if err != nil {
		return fmt.Errorf("mark drop delivered %s: %w", dropID, err)
	}
	return nil
}

// MarkDropDeliveryFailed records a DM delivery error on a queued drop while
// keeping it claimable via `/drops list`.
func (s *Store) MarkDropDeliveryFailed(ctx context.Context, dropID uuid.UUID, deliveryErr string) error {
	msg := strings.TrimSpace(deliveryErr)
	if runes := []rune(msg); len(runes) > drops.MaxDeliveryErrorLen {
		msg = string(runes[:drops.MaxDeliveryErrorLen])
	}
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE sealed_drops
		 SET status = 'delivery_failed', delivery_error = $2, updated_at = now()
		 WHERE id = $1 AND status = 'queued'`,
		dropID, msg,
	)
	if err != nil {
		return fmt.Errorf("mark drop delivery failed %s: %w", dropID, err)
	}
	return nil
}

// SetPlayerDropOptIn upserts a player's opt-in consent preference for a tag in
// a campaign.
func (s *Store) SetPlayerDropOptIn(ctx context.Context, campaignID uuid.UUID, userID, optInTag string, enabled bool) (*PlayerDropOptIn, error) {
	if err := drops.ValidateOptInTag(optInTag); err != nil {
		return nil, err
	}
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, fmt.Errorf("%w: user_id is required", drops.ErrInvalidInput)
	}
	tag := strings.TrimSpace(optInTag)
	var pref PlayerDropOptIn
	err := s.db.Pool.QueryRow(ctx,
		`INSERT INTO player_drop_opt_ins (campaign_id, user_id, opt_in_tag, enabled)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (campaign_id, user_id, opt_in_tag) DO UPDATE SET
		   enabled = EXCLUDED.enabled,
		   updated_at = now()
		 RETURNING campaign_id, user_id, opt_in_tag, enabled, updated_at`,
		campaignID, uid, tag, enabled,
	).Scan(&pref.CampaignID, &pref.UserID, &pref.OptInTag, &pref.Enabled, &pref.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("set player drop opt-in: %w", err)
	}
	return &pref, nil
}

// IsPlayerOptedIn reports whether userID has explicitly enabled optInTag in
// campaignID. Missing rows default to false.
func (s *Store) IsPlayerOptedIn(ctx context.Context, campaignID uuid.UUID, userID, optInTag string) (bool, error) {
	var enabled bool
	err := s.db.Pool.QueryRow(ctx,
		`SELECT enabled
		 FROM player_drop_opt_ins
		 WHERE campaign_id = $1 AND user_id = $2 AND opt_in_tag = $3`,
		campaignID, strings.TrimSpace(userID), strings.TrimSpace(optInTag),
	).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check player drop opt-in: %w", err)
	}
	return enabled, nil
}

// ListPlayerDropOptIns returns all recorded opt-in tags for userID in campaignID.
func (s *Store) ListPlayerDropOptIns(ctx context.Context, campaignID uuid.UUID, userID string) ([]PlayerDropOptIn, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT campaign_id, user_id, opt_in_tag, enabled, updated_at
		 FROM player_drop_opt_ins
		 WHERE campaign_id = $1 AND user_id = $2
		 ORDER BY opt_in_tag ASC`,
		campaignID, strings.TrimSpace(userID),
	)
	if err != nil {
		return nil, fmt.Errorf("list player drop opt-ins: %w", err)
	}
	defer rows.Close()

	var out []PlayerDropOptIn
	for rows.Next() {
		var p PlayerDropOptIn
		if err := rows.Scan(&p.CampaignID, &p.UserID, &p.OptInTag, &p.Enabled, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FindPlayerCharacterByUser returns the first player_characters ID linked to
// discordUserID in campaignID, or nil if none is linked.
func (s *Store) FindPlayerCharacterByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*uuid.UUID, error) {
	var id uuid.UUID
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id FROM player_characters
		 WHERE campaign_id = $1 AND discord_user_id = $2
		 ORDER BY created_at ASC
		 LIMIT 1`,
		campaignID, strings.TrimSpace(discordUserID),
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find player character for user %s: %w", discordUserID, err)
	}
	return &id, nil
}

// ClaimSealedDrop atomically claims or declines a sealed drop inside a single
// Postgres transaction using SELECT ... FOR UPDATE on the sealed_drops row.
//
// Under concurrent double-clicks, the winning transaction transitions the drop
// and commits all mechanical side effects (VTT outbox mutations, character
// meter adjustment via tracker_ledger, and campaign_ledger audit row); every
// subsequent click observes a terminal status and returns (drop, claimed=false, nil)
// with zero side effects.
func (s *Store) ClaimSealedDrop(
	ctx context.Context,
	dropID uuid.UUID,
	userID string,
	targetStatus drops.Status,
	externalActorID string,
	correlationID string,
) (*SealedDrop, bool, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, false, fmt.Errorf("%w: user_id is required", drops.ErrInvalidInput)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin claim sealed drop tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the sealed_drops row first so rapid double-clicks serialize cleanly.
	d, err := scanSealedDrop(tx.QueryRow(ctx,
		`SELECT `+sealedDropCols+` FROM sealed_drops WHERE id = $1 FOR UPDATE`, dropID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, drops.ErrNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("lock sealed drop %s: %w", dropID, err)
	}

	if d.RecipientUserID != uid {
		return nil, false, drops.ErrNotRecipient
	}

	// Duplicate click on an already-claimed or declined drop -> idempotent no-op.
	if !drops.IsClaimableStatus(d.Status) {
		if d.Status == drops.StatusExpired {
			return d, false, drops.ErrExpired
		}
		return d, false, nil
	}

	now := time.Now().UTC()
	if d.ExpiresAt != nil && !now.Before(*d.ExpiresAt) {
		expired, uerr := scanSealedDrop(tx.QueryRow(ctx,
			`UPDATE sealed_drops
			 SET status = 'expired', updated_at = now()
			 WHERE id = $1
			 RETURNING `+sealedDropCols,
			dropID,
		))
		if uerr != nil {
			return nil, false, fmt.Errorf("mark sealed drop expired %s: %w", dropID, uerr)
		}
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, false, fmt.Errorf("commit expired sealed drop %s: %w", dropID, cerr)
		}
		return expired, false, drops.ErrExpired
	}

	if err := drops.CanClaim(d.Kind, d.Status, targetStatus, d.ExpiresAt, now); err != nil {
		return nil, false, err
	}

	updated, err := scanSealedDrop(tx.QueryRow(ctx,
		`UPDATE sealed_drops
		 SET status = $2, claimed_at = now(), updated_at = now()
		 WHERE id = $1 AND status IN ('queued', 'delivered', 'delivery_failed')
		 RETURNING `+sealedDropCols,
		dropID, string(targetStatus),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("update sealed drop status %s: %w", dropID, err)
	}

	// On opened/accepted: apply VTT mutations (when linked to a VTT actor),
	// adjust character meter via tracker_ledger (when linked to a character),
	// and write the campaign_ledger audit row — all inside this transaction.
	if targetStatus == drops.StatusOpened || targetStatus == drops.StatusAccepted {
		if actor := strings.TrimSpace(externalActorID); actor != "" {
			muts, merr := drops.BuildClaimMutations(
				updated.ID, updated.CampaignID, actor, uid, updated.RevealPayload, correlationID,
			)
			if merr != nil {
				return nil, false, merr
			}
			for _, m := range muts {
				if err := insertVTTMutationTx(ctx, tx, m); err != nil {
					return nil, false, err
				}
			}
		}

		if meterKey := strings.TrimSpace(updated.RevealPayload.MeterKey); meterKey != "" &&
			updated.RevealPayload.MeterDelta != 0 && updated.CharacterID != nil {
			if err := adjustDropMeterTx(
				ctx, tx, updated.CampaignID, *updated.CharacterID,
				meterKey, updated.RevealPayload.MeterDelta, uid,
				fmt.Sprintf("sealed drop %s (%s)", updated.Title, targetStatus),
				fmt.Sprintf("drop:%s:meter", updated.ID),
			); err != nil {
				return nil, false, err
			}
		}
	}

	ledgerSummary := strings.TrimSpace(updated.RevealPayload.LedgerSummary)
	if targetStatus == drops.StatusDeclined {
		ledgerSummary = fmt.Sprintf("Recipient <@%s> declined offer %q.", uid, updated.Title)
	} else if ledgerSummary == "" {
		ledgerSummary = fmt.Sprintf("Recipient <@%s> %s %s %q.", uid, targetStatus, updated.Kind, updated.Title)
	}

	ledgerPayload := map[string]any{
		"drop_id":           updated.ID.String(),
		"kind":              string(updated.Kind),
		"status":            string(targetStatus),
		"recipient_user_id": uid,
		"opt_in_tag":        updated.OptInTag,
	}
	if err := insertLedgerEntryTx(ctx, tx, LedgerEntry{
		CampaignID: updated.CampaignID,
		Kind:       drops.LedgerKindDrop,
		Title:      updated.Title,
		Summary:    ledgerSummary,
		Evidence:   fmt.Sprintf("drop_id=%s status=%s", updated.ID, targetStatus),
		Payload:    ledgerPayload,
		ApprovedBy: uid,
	}); err != nil {
		return nil, false, fmt.Errorf("insert sealed drop ledger entry: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, fmt.Errorf("commit claim sealed drop %s: %w", dropID, err)
	}
	return updated, true, nil
}

// adjustDropMeterTx adjusts (or creates) a character_trackers meter and writes
// an idempotent tracker_ledger entry inside an existing claim transaction.
func adjustDropMeterTx(
	ctx context.Context,
	tx pgx.Tx,
	campaignID, characterID uuid.UUID,
	meterKey string,
	delta int64,
	actorUserID, reason, idempotencyKey string,
) error {
	existingTr, err := scanCharacterTracker(tx.QueryRow(ctx,
		`SELECT `+characterTrackerCols+`
		 FROM character_trackers
		 WHERE campaign_id = $1 AND character_id = $2 AND key = $3
		 FOR UPDATE`,
		campaignID, characterID, meterKey,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		existingTr = nil
	} else if err != nil {
		return fmt.Errorf("lock character tracker %q: %w", meterKey, err)
	}

	var nextVal int64
	if existingTr == nil {
		nextVal = delta
		if _, err := tx.Exec(ctx,
			`INSERT INTO character_trackers (campaign_id, character_id, key, label, value)
			 VALUES ($1, $2, $3, $4, $5)`,
			campaignID, characterID, meterKey, meterKey, nextVal,
		); err != nil {
			return fmt.Errorf("insert character tracker %q: %w", meterKey, err)
		}
	} else {
		var derr error
		nextVal, derr = trackers.ApplyTrackerDelta(*existingTr, delta)
		if derr != nil {
			return derr
		}
		if _, err := tx.Exec(ctx,
			`UPDATE character_trackers SET value = $1, updated_at = now() WHERE id = $2`,
			nextVal, existingTr.ID,
		); err != nil {
			return fmt.Errorf("update character tracker %q: %w", meterKey, err)
		}
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO tracker_ledger
			(campaign_id, target_kind, target_key, character_id, actor_user_id,
			 source, delta, resulting_value, reason, idempotency_key)
		 VALUES ($1, $2, $3, $4, $5, 'sealed_drop', $6, $7, $8, $9)
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING`,
		campaignID, string(trackers.TargetKindCharacterTracker), meterKey, characterID,
		actorUserID, delta, nextVal, trimReason(reason), idempotencyKey,
	); err != nil {
		return fmt.Errorf("insert drop tracker ledger entry: %w", err)
	}
	return nil
}
