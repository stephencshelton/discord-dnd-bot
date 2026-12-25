package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Compile-time guarantees that *Store satisfies vtt.Store and vtt.PortraitStore.
var (
	_ vtt.Store         = (*Store)(nil)
	_ vtt.PortraitStore = (*Store)(nil)
)

// vttDispatchLease is the maximum time a dispatched mutation may remain
// unacknowledged before ClaimPendingMutations reclaims it for redelivery.
// Prevents a crashed or disconnected VTT client from permanently locking
// negative currency reservations in the outbox.
const vttDispatchLease = 5 * time.Minute

const vttBridgeAuthCols = `id, campaign_id, label, token_hash, revoked_at, last_used_at, created_at`

const vttSnapshotCols = `id, campaign_id, external_actor_id, discord_user_id, name, actor_type,
	COALESCE(system_data, '{}'::jsonb), version, synced_at`

const vttActorLinkCols = `campaign_id, external_actor_id, discord_user_id, player_character_id, is_primary, updated_at`

const vttMutationCols = `id, campaign_id, external_actor_id, discord_user_id, kind,
	COALESCE(payload, '{}'::jsonb), currency_key, currency_delta, idempotency_key,
	correlation_id, status, error_message, created_at, dispatched_at, applied_at`

func scanBridgeToken(row pgx.Row) (*vtt.BridgeToken, error) {
	var t vtt.BridgeToken
	if err := row.Scan(
		&t.ID, &t.CampaignID, &t.Label, &t.TokenHash,
		&t.RevokedAt, &t.LastUsedAt, &t.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &t, nil
}

func scanCharacterSnapshot(row pgx.Row) (*vtt.SheetSnapshot, error) {
	var (
		snap       vtt.SheetSnapshot
		systemJSON []byte
	)
	if err := row.Scan(
		&snap.ID, &snap.CampaignID, &snap.ExternalActorID,
		&snap.DiscordUserID, &snap.Name, &snap.ActorType, &systemJSON,
		&snap.Version, &snap.SyncedAt,
	); err != nil {
		return nil, err
	}
	if len(systemJSON) > 0 {
		var data vtt.SystemData
		if err := json.Unmarshal(systemJSON, &data); err != nil {
			return nil, fmt.Errorf("unmarshal snapshot system_data: %w", err)
		}
		snap.Stats = data.Stats
		snap.Currencies = data.Currencies
		snap.Inventory = data.Inventory
		snap.Meters = data.Meters
		snap.Statuses = data.Statuses
	}
	return &snap, nil
}

func scanActorLink(row pgx.Row) (*vtt.ActorLink, error) {
	var l vtt.ActorLink
	if err := row.Scan(
		&l.CampaignID, &l.ExternalActorID, &l.DiscordUserID,
		&l.PlayerCharacterID, &l.IsPrimary, &l.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &l, nil
}

func scanMutation(row pgx.Row) (*vtt.Mutation, error) {
	var (
		m           vtt.Mutation
		kind        string
		status      string
		payloadJSON []byte
	)
	if err := row.Scan(
		&m.ID, &m.CampaignID, &m.ExternalActorID, &m.DiscordUserID,
		&kind, &payloadJSON, &m.CurrencyKey, &m.CurrencyDelta,
		&m.IdempotencyKey, &m.CorrelationID, &status, &m.ErrorMessage,
		&m.CreatedAt, &m.DispatchedAt, &m.AppliedAt,
	); err != nil {
		return nil, err
	}
	m.Kind = vtt.MutationKind(kind)
	m.Status = vtt.MutationStatus(status)
	m.Payload = unmarshalMetadata(payloadJSON)
	return &m, nil
}

// CreateBridgeToken persists a new campaign-scoped VTT bridge token hash.
func (s *Store) CreateBridgeToken(ctx context.Context, campaignID uuid.UUID, label, tokenHash string) (*vtt.BridgeToken, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return nil, fmt.Errorf("%w: token_hash is required", vtt.ErrInvalidInput)
	}
	tok, err := scanBridgeToken(s.db.Pool.QueryRow(ctx,
		`INSERT INTO vtt_bridge_tokens (campaign_id, label, token_hash)
		 VALUES ($1, $2, $3)
		 RETURNING `+vttBridgeAuthCols,
		campaignID, strings.TrimSpace(label), tokenHash))
	if err != nil {
		return nil, fmt.Errorf("create vtt bridge token: %w", err)
	}
	return tok, nil
}

// RevokeBridgeToken marks an active bridge token revoked. Returns vtt.ErrNotFound
// if the token does not exist, belongs to another campaign, or is already revoked.
func (s *Store) RevokeBridgeToken(ctx context.Context, campaignID, tokenID uuid.UUID) error {
	tag, err := s.db.Pool.Exec(ctx,
		`UPDATE vtt_bridge_tokens
		 SET revoked_at = now()
		 WHERE id = $1 AND campaign_id = $2 AND revoked_at IS NULL`,
		tokenID, campaignID)
	if err != nil {
		return fmt.Errorf("revoke vtt bridge token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return vtt.ErrNotFound
	}
	return nil
}

// LookupActiveBridgeToken finds a non-revoked token by its SHA-256 hex digest
// and updates last_used_at. Returns vtt.ErrNotFound if unknown or revoked.
func (s *Store) LookupActiveBridgeToken(ctx context.Context, tokenHash string) (*vtt.BridgeToken, error) {
	tok, err := scanBridgeToken(s.db.Pool.QueryRow(ctx,
		`UPDATE vtt_bridge_tokens
		 SET last_used_at = now()
		 WHERE token_hash = $1 AND revoked_at IS NULL
		 RETURNING `+vttBridgeAuthCols,
		tokenHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, vtt.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup active vtt bridge token: %w", err)
	}
	return tok, nil
}

// ListBridgeTokens returns metadata for all bridge tokens belonging to a
// campaign (active tokens first, newest first). Callers must never expose
// TokenHash to end users.
func (s *Store) ListBridgeTokens(ctx context.Context, campaignID uuid.UUID) ([]vtt.BridgeToken, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+vttBridgeAuthCols+`
		 FROM vtt_bridge_tokens
		 WHERE campaign_id = $1
		 ORDER BY (revoked_at IS NOT NULL) ASC, created_at DESC, id ASC`,
		campaignID)
	if err != nil {
		return nil, fmt.Errorf("list vtt bridge tokens: %w", err)
	}
	defer rows.Close()

	var out []vtt.BridgeToken
	for rows.Next() {
		tok, err := scanBridgeToken(rows)
		if err != nil {
			return nil, fmt.Errorf("scan vtt bridge token: %w", err)
		}
		out = append(out, *tok)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vtt bridge tokens: %w", err)
	}
	return out, nil
}

// UpsertCharacterSnapshot inserts or updates a character sheet snapshot keyed by
// (campaign_id, external_actor_id), incrementing version and refreshing synced_at.
// An empty incoming discord_user_id (or actor_type) never overwrites an existing
// non-empty value so routine Foundry syncs cannot wipe bot-side user bindings.
func (s *Store) UpsertCharacterSnapshot(ctx context.Context, snap vtt.SheetSnapshot) (*vtt.SheetSnapshot, error) {
	if err := vtt.ValidateSnapshot(snap); err != nil {
		return nil, err
	}
	snap.DiscordUserID = strings.TrimSpace(snap.DiscordUserID)
	snap.ActorType = strings.TrimSpace(snap.ActorType)
	systemJSON, err := json.Marshal(snap.SystemDataPayload())
	if err != nil {
		return nil, fmt.Errorf("marshal snapshot system_data: %w", err)
	}
	saved, err := scanCharacterSnapshot(s.db.Pool.QueryRow(ctx,
		`INSERT INTO vtt_character_snapshots
		   (campaign_id, external_actor_id, discord_user_id, name, actor_type, system_data)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (campaign_id, external_actor_id) DO UPDATE SET
		   discord_user_id = COALESCE(NULLIF(EXCLUDED.discord_user_id, ''), vtt_character_snapshots.discord_user_id),
		   name = EXCLUDED.name,
		   actor_type = COALESCE(NULLIF(EXCLUDED.actor_type, ''), vtt_character_snapshots.actor_type),
		   system_data = EXCLUDED.system_data,
		   version = vtt_character_snapshots.version + 1,
		   synced_at = now()
		 RETURNING `+vttSnapshotCols,
		snap.CampaignID, snap.ExternalActorID, snap.DiscordUserID, snap.Name, snap.ActorType, systemJSON))
	if err != nil {
		return nil, fmt.Errorf("upsert vtt character snapshot: %w", err)
	}
	return saved, nil
}

// GetCharacterSnapshotByActor returns the snapshot for a specific external VTT actor.
func (s *Store) GetCharacterSnapshotByActor(ctx context.Context, campaignID uuid.UUID, externalActorID string) (*vtt.SheetSnapshot, error) {
	snap, err := scanCharacterSnapshot(s.db.Pool.QueryRow(ctx,
		`SELECT `+vttSnapshotCols+`
		 FROM vtt_character_snapshots
		 WHERE campaign_id = $1 AND external_actor_id = $2`,
		campaignID, externalActorID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, vtt.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get vtt character snapshot by actor: %w", err)
	}
	return snap, nil
}

// GetCharacterSnapshotByUser resolves a Discord user's synced character sheet
// deterministically: explicit vtt_actor_links rows take precedence (ordered by
// is_primary DESC, updated_at DESC), falling back to legacy
// vtt_character_snapshots.discord_user_id when no explicit link exists.
func (s *Store) GetCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*vtt.SheetSnapshot, error) {
	snap, err := scanCharacterSnapshot(s.db.Pool.QueryRow(ctx,
		`SELECT s.id, s.campaign_id, s.external_actor_id, l.discord_user_id, s.name, s.actor_type,
		        COALESCE(s.system_data, '{}'::jsonb), s.version, s.synced_at
		 FROM vtt_actor_links l
		 JOIN vtt_character_snapshots s
		   ON s.campaign_id = l.campaign_id
		  AND s.external_actor_id = l.external_actor_id
		 WHERE l.campaign_id = $1 AND l.discord_user_id = $2
		 ORDER BY l.is_primary DESC, l.updated_at DESC, s.synced_at DESC
		 LIMIT 1`,
		campaignID, discordUserID))
	if err == nil {
		return snap, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("get linked vtt character snapshot by user: %w", err)
	}

	snap, err = scanCharacterSnapshot(s.db.Pool.QueryRow(ctx,
		`SELECT `+vttSnapshotCols+`
		 FROM vtt_character_snapshots
		 WHERE campaign_id = $1 AND discord_user_id = $2
		   AND NOT EXISTS (
		     SELECT 1 FROM vtt_actor_links l
		     WHERE l.campaign_id = vtt_character_snapshots.campaign_id
		       AND l.external_actor_id = vtt_character_snapshots.external_actor_id
		   )
		 ORDER BY synced_at DESC
		 LIMIT 1`,
		campaignID, discordUserID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, vtt.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get vtt character snapshot by user: %w", err)
	}
	return snap, nil
}

// UpsertVTTActorLink creates or updates a bot-owned link between an external
// VTT actor and a Discord user. When link.IsPrimary is true, all other links
// for the same (campaign_id, discord_user_id) are demoted inside the same
// transaction so each user has at most one primary actor per campaign.
func (s *Store) UpsertVTTActorLink(ctx context.Context, link vtt.ActorLink) (*vtt.ActorLink, error) {
	link.ExternalActorID = strings.TrimSpace(link.ExternalActorID)
	link.DiscordUserID = strings.TrimSpace(link.DiscordUserID)
	if err := vtt.ValidateActorLink(link); err != nil {
		return nil, err
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin upsert vtt actor link tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if link.IsPrimary {
		if _, err := tx.Exec(ctx,
			`UPDATE vtt_actor_links
			 SET is_primary = FALSE, updated_at = NOW()
			 WHERE campaign_id = $1
			   AND discord_user_id = $2
			   AND external_actor_id <> $3
			   AND is_primary = TRUE`,
			link.CampaignID, link.DiscordUserID, link.ExternalActorID); err != nil {
			return nil, fmt.Errorf("demote prior primary vtt actor links: %w", err)
		}
	}

	saved, err := scanActorLink(tx.QueryRow(ctx,
		`INSERT INTO vtt_actor_links
		   (campaign_id, external_actor_id, discord_user_id, player_character_id, is_primary, updated_at)
		 VALUES ($1, $2, $3, $4, $5, NOW())
		 ON CONFLICT (campaign_id, external_actor_id) DO UPDATE SET
		   discord_user_id = EXCLUDED.discord_user_id,
		   player_character_id = EXCLUDED.player_character_id,
		   is_primary = EXCLUDED.is_primary,
		   updated_at = NOW()
		 RETURNING `+vttActorLinkCols,
		link.CampaignID, link.ExternalActorID, link.DiscordUserID, link.PlayerCharacterID, link.IsPrimary))
	if err != nil {
		return nil, fmt.Errorf("upsert vtt actor link: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit upsert vtt actor link tx: %w", err)
	}
	return saved, nil
}

// DeleteVTTActorLink removes an explicit VTT actor link. Returns vtt.ErrNotFound
// when no link exists for (campaignID, externalActorID).
func (s *Store) DeleteVTTActorLink(ctx context.Context, campaignID uuid.UUID, externalActorID string) error {
	tag, err := s.db.Pool.Exec(ctx,
		`DELETE FROM vtt_actor_links
		 WHERE campaign_id = $1 AND external_actor_id = $2`,
		campaignID, strings.TrimSpace(externalActorID))
	if err != nil {
		return fmt.Errorf("delete vtt actor link: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return vtt.ErrNotFound
	}
	return nil
}

// ListVTTActorLinks returns all explicit actor links configured for a campaign.
func (s *Store) ListVTTActorLinks(ctx context.Context, campaignID uuid.UUID) ([]vtt.ActorLink, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+vttActorLinkCols+`
		 FROM vtt_actor_links
		 WHERE campaign_id = $1
		 ORDER BY discord_user_id ASC, is_primary DESC, updated_at DESC, external_actor_id ASC`,
		campaignID)
	if err != nil {
		return nil, fmt.Errorf("list vtt actor links: %w", err)
	}
	defer rows.Close()

	var out []vtt.ActorLink
	for rows.Next() {
		link, err := scanActorLink(rows)
		if err != nil {
			return nil, fmt.Errorf("scan vtt actor link: %w", err)
		}
		out = append(out, *link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vtt actor links: %w", err)
	}
	return out, nil
}

// ListVTTActorsWithLinks returns every synced character snapshot in a campaign
// paired with its optional explicit vtt_actor_links row.
func (s *Store) ListVTTActorsWithLinks(ctx context.Context, campaignID uuid.UUID) ([]vtt.ActorWithLink, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT s.id, s.campaign_id, s.external_actor_id, s.discord_user_id, s.name, s.actor_type,
		        COALESCE(s.system_data, '{}'::jsonb), s.version, s.synced_at,
		        l.discord_user_id, l.player_character_id, l.is_primary, l.updated_at
		 FROM vtt_character_snapshots s
		 LEFT JOIN vtt_actor_links l
		   ON l.campaign_id = s.campaign_id
		  AND l.external_actor_id = s.external_actor_id
		 WHERE s.campaign_id = $1
		 ORDER BY s.name ASC, s.external_actor_id ASC`,
		campaignID)
	if err != nil {
		return nil, fmt.Errorf("list vtt actors with links: %w", err)
	}
	defer rows.Close()

	var out []vtt.ActorWithLink
	for rows.Next() {
		var (
			snap        vtt.SheetSnapshot
			systemJSON  []byte
			linkUserID  *string
			linkPCID    *uuid.UUID
			linkPrimary *bool
			linkUpdated *time.Time
		)
		if err := rows.Scan(
			&snap.ID, &snap.CampaignID, &snap.ExternalActorID,
			&snap.DiscordUserID, &snap.Name, &snap.ActorType,
			&systemJSON, &snap.Version, &snap.SyncedAt,
			&linkUserID, &linkPCID, &linkPrimary, &linkUpdated,
		); err != nil {
			return nil, fmt.Errorf("scan vtt actor with link: %w", err)
		}
		if len(systemJSON) > 0 {
			var data vtt.SystemData
			if err := json.Unmarshal(systemJSON, &data); err != nil {
				return nil, fmt.Errorf("unmarshal snapshot system_data: %w", err)
			}
			snap.Stats = data.Stats
			snap.Currencies = data.Currencies
			snap.Inventory = data.Inventory
			snap.Meters = data.Meters
			snap.Statuses = data.Statuses
		}
		entry := vtt.ActorWithLink{Snapshot: snap}
		if linkUserID != nil {
			l := &vtt.ActorLink{
				CampaignID:        snap.CampaignID,
				ExternalActorID:   snap.ExternalActorID,
				DiscordUserID:     *linkUserID,
				PlayerCharacterID: linkPCID,
			}
			if linkPrimary != nil {
				l.IsPrimary = *linkPrimary
			}
			if linkUpdated != nil {
				l.UpdatedAt = *linkUpdated
			}
			entry.Link = l
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vtt actors with links: %w", err)
	}
	return out, nil
}

// ListPendingOutboxByActor returns all unacknowledged (pending or dispatched)
// outbox mutations for a specific actor in FIFO order so read surfaces can
// project immediate read-your-writes state while Foundry sync is pending.
func (s *Store) ListPendingOutboxByActor(ctx context.Context, campaignID uuid.UUID, externalActorID string) ([]vtt.Mutation, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+vttMutationCols+`
		 FROM vtt_mutation_outbox
		 WHERE campaign_id = $1
		   AND external_actor_id = $2
		   AND status IN ('pending', 'dispatched')
		 ORDER BY created_at ASC, id ASC`,
		campaignID, strings.TrimSpace(externalActorID))
	if err != nil {
		return nil, fmt.Errorf("list pending outbox by actor: %w", err)
	}
	defer rows.Close()

	var out []vtt.Mutation
	for rows.Next() {
		m, err := scanMutation(rows)
		if err != nil {
			return nil, fmt.Errorf("scan pending outbox mutation: %w", err)
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending outbox mutations: %w", err)
	}
	return out, nil
}

// GetProjectedCharacterSnapshotByUser loads a user's resolved character
// snapshot together with its unacknowledged outbox mutations and returns the
// unified projected view. Returns vtt.ErrNotFound when no snapshot exists.
func (s *Store) GetProjectedCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*vtt.ProjectedSnapshot, error) {
	snap, err := s.GetCharacterSnapshotByUser(ctx, campaignID, discordUserID)
	if err != nil {
		return nil, err
	}
	pending, err := s.ListPendingOutboxByActor(ctx, campaignID, snap.ExternalActorID)
	if err != nil {
		return nil, err
	}
	return vtt.ProjectSnapshot(snap, pending), nil
}

// ListCharacterSnapshots returns all synced character snapshots for a campaign.
func (s *Store) ListCharacterSnapshots(ctx context.Context, campaignID uuid.UUID) ([]vtt.SheetSnapshot, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT `+vttSnapshotCols+`
		 FROM vtt_character_snapshots
		 WHERE campaign_id = $1
		 ORDER BY name ASC, external_actor_id ASC`,
		campaignID)
	if err != nil {
		return nil, fmt.Errorf("list vtt character snapshots: %w", err)
	}
	defer rows.Close()

	var out []vtt.SheetSnapshot
	for rows.Next() {
		snap, err := scanCharacterSnapshot(rows)
		if err != nil {
			return nil, fmt.Errorf("scan vtt character snapshot: %w", err)
		}
		out = append(out, *snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vtt character snapshots: %w", err)
	}
	return out, nil
}

// EnqueueMutation inserts a pending outbox mutation idempotently on
// (campaign_id, idempotency_key). Retries with the same key return the existing
// persisted mutation without creating duplicates.
func (s *Store) EnqueueMutation(ctx context.Context, m vtt.Mutation) (*vtt.Mutation, error) {
	if err := vtt.ValidateMutation(m); err != nil {
		return nil, err
	}
	payloadJSON, err := marshalMetadata(m.Payload)
	if err != nil {
		return nil, fmt.Errorf("marshal vtt mutation payload: %w", err)
	}
	saved, err := scanMutation(s.db.Pool.QueryRow(ctx,
		`INSERT INTO vtt_mutation_outbox
		   (campaign_id, external_actor_id, discord_user_id, kind, payload,
		    currency_key, currency_delta, idempotency_key, correlation_id, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING
		 RETURNING `+vttMutationCols,
		m.CampaignID, m.ExternalActorID, m.DiscordUserID, string(m.Kind), payloadJSON,
		m.CurrencyKey, m.CurrencyDelta, m.IdempotencyKey, m.CorrelationID, string(vtt.StatusPending)))
	if errors.Is(err, pgx.ErrNoRows) {
		existing, ferr := scanMutation(s.db.Pool.QueryRow(ctx,
			`SELECT `+vttMutationCols+`
			 FROM vtt_mutation_outbox
			 WHERE campaign_id = $1 AND idempotency_key = $2`,
			m.CampaignID, m.IdempotencyKey))
		if ferr != nil {
			return nil, fmt.Errorf("fetch existing vtt mutation: %w", ferr)
		}
		return existing, nil
	}
	if err != nil {
		return nil, fmt.Errorf("enqueue vtt mutation: %w", err)
	}
	return saved, nil
}

// EnqueueCurrencySpend atomically verifies that the actor's synced currency
// balance minus all pending/dispatched debits covers the spend before inserting
// the mutation. Locking the actor's snapshot row with FOR UPDATE serializes
// concurrent spends for the same actor under READ COMMITTED isolation.
func (s *Store) EnqueueCurrencySpend(ctx context.Context, m vtt.Mutation) (*vtt.Mutation, error) {
	if m.Kind != vtt.MutationAdjustCurrency {
		return nil, fmt.Errorf("%w: EnqueueCurrencySpend requires kind %q", vtt.ErrInvalidInput, vtt.MutationAdjustCurrency)
	}
	if m.CurrencyDelta >= 0 {
		return nil, fmt.Errorf("%w: currency spend requires negative currency_delta", vtt.ErrInvalidInput)
	}
	if err := vtt.ValidateMutation(m); err != nil {
		return nil, err
	}

	payloadJSON, err := marshalMetadata(m.Payload)
	if err != nil {
		return nil, fmt.Errorf("marshal vtt spend payload: %w", err)
	}

	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin vtt currency spend tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the character snapshot row FIRST to serialize concurrent spends
	// (including concurrent retries with the same idempotency_key) for the
	// same actor under READ COMMITTED isolation.
	var systemJSON []byte
	err = tx.QueryRow(ctx,
		`SELECT COALESCE(system_data, '{}'::jsonb)
		 FROM vtt_character_snapshots
		 WHERE campaign_id = $1 AND external_actor_id = $2
		 FOR UPDATE`,
		m.CampaignID, m.ExternalActorID).Scan(&systemJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, vtt.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lock vtt character snapshot: %w", err)
	}

	// Idempotency check AFTER acquiring the actor lock: if a concurrent retry
	// with the same idempotency_key just committed, return the existing row
	// instead of falsely rejecting on the post-reservation balance.
	existing, err := scanMutation(tx.QueryRow(ctx,
		`SELECT `+vttMutationCols+`
		 FROM vtt_mutation_outbox
		 WHERE campaign_id = $1 AND idempotency_key = $2`,
		m.CampaignID, m.IdempotencyKey))
	if err == nil {
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, fmt.Errorf("commit idempotent vtt spend tx: %w", cerr)
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("check existing vtt spend mutation: %w", err)
	}

	var data vtt.SystemData
	if len(systemJSON) > 0 {
		if err := json.Unmarshal(systemJSON, &data); err != nil {
			return nil, fmt.Errorf("unmarshal locked snapshot system_data: %w", err)
		}
	}
	snapshotBalance := data.Currencies[m.CurrencyKey]

	// Sum only negative pending/dispatched deltas so unconfirmed credits cannot
	// mask pending debits while the VTT is offline.
	var pendingDebitSum int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(SUM(currency_delta), 0)
		 FROM vtt_mutation_outbox
		 WHERE campaign_id = $1
		   AND external_actor_id = $2
		   AND currency_key = $3
		   AND status IN ('pending', 'dispatched')
		   AND currency_delta < 0`,
		m.CampaignID, m.ExternalActorID, m.CurrencyKey).Scan(&pendingDebitSum); err != nil {
		return nil, fmt.Errorf("sum pending currency debits: %w", err)
	}

	available := vtt.AvailableCurrency(snapshotBalance, pendingDebitSum)
	if available+m.CurrencyDelta < 0 {
		return nil, fmt.Errorf("%w: available %d %s, requested delta %d",
			vtt.ErrInsufficientFunds, available, m.CurrencyKey, m.CurrencyDelta)
	}

	saved, err := scanMutation(tx.QueryRow(ctx,
		`INSERT INTO vtt_mutation_outbox
		   (campaign_id, external_actor_id, discord_user_id, kind, payload,
		    currency_key, currency_delta, idempotency_key, correlation_id, status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		 ON CONFLICT (campaign_id, idempotency_key) DO NOTHING
		 RETURNING `+vttMutationCols,
		m.CampaignID, m.ExternalActorID, m.DiscordUserID, string(m.Kind), payloadJSON,
		m.CurrencyKey, m.CurrencyDelta, m.IdempotencyKey, m.CorrelationID, string(vtt.StatusPending)))
	if errors.Is(err, pgx.ErrNoRows) {
		saved, err = scanMutation(tx.QueryRow(ctx,
			`SELECT `+vttMutationCols+`
			 FROM vtt_mutation_outbox
			 WHERE campaign_id = $1 AND idempotency_key = $2`,
			m.CampaignID, m.IdempotencyKey))
		if err != nil {
			return nil, fmt.Errorf("fetch existing vtt spend mutation after conflict: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("insert vtt spend mutation: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit vtt currency spend tx: %w", err)
	}
	return saved, nil
}

// ClaimPendingMutations atomically claims up to limit pending mutations (or
// stale dispatched mutations whose vttDispatchLease has expired) for a campaign
// using FOR UPDATE SKIP LOCKED, transitioning them to dispatched.
func (s *Store) ClaimPendingMutations(ctx context.Context, campaignID uuid.UUID, limit int) ([]vtt.Mutation, error) {
	if limit <= 0 {
		limit = vtt.DefaultClaimLimit
	}
	if limit > vtt.MaxClaimLimit {
		limit = vtt.MaxClaimLimit
	}

	leaseInterval := fmt.Sprintf("%d seconds", int(vttDispatchLease.Seconds()))
	rows, err := s.db.Pool.Query(ctx,
		`WITH claimed AS (
		   SELECT id
		   FROM vtt_mutation_outbox
		   WHERE campaign_id = $1
		     AND (
		       status = 'pending'
		       OR (status = 'dispatched' AND dispatched_at < now() - $3::interval)
		     )
		   ORDER BY created_at ASC, id ASC
		   LIMIT $2
		   FOR UPDATE SKIP LOCKED
		 )
		 UPDATE vtt_mutation_outbox o
		 SET status = 'dispatched', dispatched_at = now()
		 FROM claimed
		 WHERE o.id = claimed.id
		 RETURNING o.id, o.campaign_id, o.external_actor_id, o.discord_user_id, o.kind,
		   COALESCE(o.payload, '{}'::jsonb), o.currency_key, o.currency_delta,
		   o.idempotency_key, o.correlation_id, o.status, o.error_message,
		   o.created_at, o.dispatched_at, o.applied_at`,
		campaignID, limit, leaseInterval)
	if err != nil {
		return nil, fmt.Errorf("claim pending vtt mutations: %w", err)
	}
	defer rows.Close()

	var out []vtt.Mutation
	for rows.Next() {
		m, err := scanMutation(rows)
		if err != nil {
			return nil, fmt.Errorf("scan claimed vtt mutation: %w", err)
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate claimed vtt mutations: %w", err)
	}

	// PostgreSQL UPDATE ... RETURNING does not preserve CTE order; sort FIFO so
	// VTT clients apply mutations in the order they were enqueued.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	return out, nil
}

// AckMutation marks a mutation applied or failed, strictly scoped to campaignID.
// A duplicate ack with the same terminal status is an idempotent no-op that
// preserves the original applied_at and error_message; attempting to flip a
// terminal mutation to the opposite terminal status returns vtt.ErrMutationConflict.
// Returns vtt.ErrNotFound if the mutation does not exist or belongs to another campaign.
func (s *Store) AckMutation(ctx context.Context, campaignID, mutationID uuid.UUID, status vtt.MutationStatus, errMsg string) (*vtt.Mutation, error) {
	if status != vtt.StatusApplied && status != vtt.StatusFailed {
		return nil, fmt.Errorf("%w: ack status must be applied or failed", vtt.ErrInvalidInput)
	}
	updated, err := scanMutation(s.db.Pool.QueryRow(ctx,
		`UPDATE vtt_mutation_outbox
		 SET status = $3,
		     error_message = CASE
		       WHEN status IN ('applied', 'failed') THEN error_message
		       ELSE $4
		     END,
		     applied_at = CASE
		       WHEN status IN ('applied', 'failed') THEN applied_at
		       WHEN $3 = 'applied' THEN now()
		       ELSE NULL
		     END
		 WHERE id = $1
		   AND campaign_id = $2
		   AND (status NOT IN ('applied', 'failed') OR status = $3)
		 RETURNING `+vttMutationCols,
		mutationID, campaignID, string(status), errMsg))
	if errors.Is(err, pgx.ErrNoRows) {
		var currentStatus string
		serr := s.db.Pool.QueryRow(ctx,
			`SELECT status FROM vtt_mutation_outbox WHERE id = $1 AND campaign_id = $2`,
			mutationID, campaignID).Scan(&currentStatus)
		if errors.Is(serr, pgx.ErrNoRows) {
			return nil, vtt.ErrNotFound
		}
		if serr != nil {
			return nil, fmt.Errorf("check vtt mutation status after ack miss: %w", serr)
		}
		return nil, fmt.Errorf("%w: mutation already %q, cannot transition to %q",
			vtt.ErrMutationConflict, currentStatus, status)
	}
	if err != nil {
		return nil, fmt.Errorf("ack vtt mutation: %w", err)
	}
	return updated, nil
}

// GetVTTPortrait adapts GetReferencePortrait for vtt.PortraitStore, translating
// db.ErrNotFound to vtt.ErrNotFound so internal/vtt stays independent of internal/db.
func (s *Store) GetVTTPortrait(ctx context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) (*vtt.PortraitRecord, error) {
	p, err := s.GetReferencePortrait(ctx, campaignID, subjectKind, subjectKey)
	if errors.Is(err, ErrNotFound) {
		return nil, vtt.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &vtt.PortraitRecord{
		CampaignID:    p.CampaignID,
		SubjectKind:   p.SubjectKind,
		SubjectKey:    p.SubjectKey,
		SubjectName:   p.SubjectName,
		StorageKey:    p.StorageKey,
		ContentType:   p.ContentType,
		SizeBytes:     p.SizeBytes,
		UploadedBy:    p.UploadedBy,
		Source:        p.Source,
		ContentSHA256: p.ContentSHA256,
	}, nil
}

// UpsertSyncedVTTPortrait adapts UpsertSyncedReferencePortrait for vtt.PortraitStore.
func (s *Store) UpsertSyncedVTTPortrait(ctx context.Context, p vtt.PortraitRecord) (bool, error) {
	return s.UpsertSyncedReferencePortrait(ctx, ReferencePortrait{
		CampaignID:    p.CampaignID,
		SubjectKind:   p.SubjectKind,
		SubjectKey:    p.SubjectKey,
		SubjectName:   p.SubjectName,
		StorageKey:    p.StorageKey,
		ContentType:   p.ContentType,
		SizeBytes:     p.SizeBytes,
		UploadedBy:    p.UploadedBy,
		Source:        PortraitSourceVTTSync,
		ContentSHA256: p.ContentSHA256,
	})
}

// GetVTTCharacterName looks up the canonical player_characters.name for a linked
// PC so synced portraits match /art subject matching even when a Foundry actor's
// display name differs slightly. Returns vtt.ErrNotFound if the PC does not exist.
func (s *Store) GetVTTCharacterName(ctx context.Context, campaignID, playerCharacterID uuid.UUID) (string, error) {
	var name string
	err := s.db.Pool.QueryRow(ctx,
		`SELECT name FROM player_characters WHERE id = $1 AND campaign_id = $2`,
		playerCharacterID, campaignID,
	).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", vtt.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("get vtt character name: %w", err)
	}
	return name, nil
}
