package db

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrNotFound is returned when a lookup matches no rows.
var ErrNotFound = errors.New("not found")

// Store exposes typed data access over the pool. All services share it.
type Store struct{ db *DB }

// NewStore wraps a DB in a Store.
func NewStore(d *DB) *Store { return &Store{db: d} }

// --- Guilds ---

// EnsureGuild inserts a guild row if missing and returns the current record.
func (s *Store) EnsureGuild(ctx context.Context, id string) (*Guild, error) {
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO guilds (id) VALUES ($1) ON CONFLICT (id) DO NOTHING`, id)
	if err != nil {
		return nil, err
	}
	return s.GetGuild(ctx, id)
}

// GetGuild fetches a guild by ID.
func (s *Store) GetGuild(ctx context.Context, id string) (*Guild, error) {
	var g Guild
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id, COALESCE(notes_channel_id,''), created_at, updated_at
		 FROM guilds WHERE id=$1`, id).
		Scan(&g.ID, &g.NotesChannelID, &g.CreatedAt, &g.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &g, err
}

// SetNotesChannel records the channel where session notes are posted (/setnotes).
func (s *Store) SetNotesChannel(ctx context.Context, guildID, channelID string) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE guilds SET notes_channel_id=$2, updated_at=now() WHERE id=$1`, guildID, channelID)
	return err
}

// --- Campaigns ---

// CreateCampaign inserts a campaign and returns it.
func (s *Store) CreateCampaign(ctx context.Context, guildID, name, system, premise string) (*Campaign, error) {
	var c Campaign
	err := s.db.Pool.QueryRow(ctx,
		`INSERT INTO campaigns (guild_id, name, system, premise)
		 VALUES ($1,$2,$3,$4)
		 RETURNING id, guild_id, name, COALESCE(system,''), COALESCE(premise,''), COALESCE(config, '{}'::jsonb), COALESCE(notes_channel_id,''), archived, created_at, updated_at`,
		guildID, name, system, premise).
		Scan(&c.ID, &c.GuildID, &c.Name, &c.System, &c.Premise, &c.Config, &c.NotesChannelID, &c.Archived, &c.CreatedAt, &c.UpdatedAt)
	return &c, err
}

// ListCampaigns returns campaigns for a guild, optionally including archived.
func (s *Store) ListCampaigns(ctx context.Context, guildID string, includeArchived bool) ([]Campaign, error) {
	q := `SELECT id, guild_id, name, COALESCE(system,''), COALESCE(premise,''), COALESCE(config, '{}'::jsonb), COALESCE(notes_channel_id,''), archived, created_at, updated_at
	      FROM campaigns WHERE guild_id=$1`
	if !includeArchived {
		q += ` AND NOT archived`
	}
	q += ` ORDER BY created_at`
	rows, err := s.db.Pool.Query(ctx, q, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Campaign
	for rows.Next() {
		var c Campaign
		if err := rows.Scan(&c.ID, &c.GuildID, &c.Name, &c.System, &c.Premise, &c.Config, &c.NotesChannelID, &c.Archived, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCampaign fetches a campaign by ID.
func (s *Store) GetCampaign(ctx context.Context, id uuid.UUID) (*Campaign, error) {
	var c Campaign
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id, guild_id, name, COALESCE(system,''), COALESCE(premise,''), COALESCE(config, '{}'::jsonb), COALESCE(notes_channel_id,''), archived, created_at, updated_at
		 FROM campaigns WHERE id=$1`, id).
		Scan(&c.ID, &c.GuildID, &c.Name, &c.System, &c.Premise, &c.Config, &c.NotesChannelID, &c.Archived, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &c, err
}

// UpdateCampaign edits mutable campaign fields.
func (s *Store) UpdateCampaign(ctx context.Context, id uuid.UUID, name, system, premise string) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE campaigns SET name=$2, system=$3, premise=$4, updated_at=now() WHERE id=$1`,
		id, name, system, premise)
	return err
}

// UpdateCampaignConfig persists a validated JSON campaign configuration pack.
// Empty or nil input is normalized to "{}" so the NOT NULL JSONB column always
// holds a valid JSON object.
func (s *Store) UpdateCampaignConfig(ctx context.Context, id uuid.UUID, raw json.RawMessage) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE campaigns SET config=$2::jsonb, updated_at=now() WHERE id=$1`,
		id, []byte(raw))
	return err
}

// SetCampaignArchived toggles the archived flag.
func (s *Store) SetCampaignArchived(ctx context.Context, id uuid.UUID, archived bool) error {
	_, err := s.db.Pool.Exec(ctx,
		`UPDATE campaigns SET archived=$2, updated_at=now() WHERE id=$1`, id, archived)
	return err
}

// DeleteCampaign permanently removes a campaign and its cascaded data.
func (s *Store) DeleteCampaign(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.Pool.Exec(ctx, `DELETE FROM campaigns WHERE id=$1`, id)
	return err
}

// SetActiveCampaign marks the campaign used for recording/worldbuilding.
func (s *Store) SetActiveCampaign(ctx context.Context, guildID string, campaignID uuid.UUID) error {
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO active_campaign (guild_id, campaign_id) VALUES ($1,$2)
		 ON CONFLICT (guild_id) DO UPDATE SET campaign_id=EXCLUDED.campaign_id`,
		guildID, campaignID)
	return err
}

// GetActiveCampaign returns the active campaign for a guild, or ErrNotFound.
func (s *Store) GetActiveCampaign(ctx context.Context, guildID string) (*Campaign, error) {
	var c Campaign
	err := s.db.Pool.QueryRow(ctx,
		`SELECT c.id, c.guild_id, c.name, COALESCE(c.system,''), COALESCE(c.premise,''), COALESCE(c.config, '{}'::jsonb), COALESCE(c.notes_channel_id,''), c.archived, c.created_at, c.updated_at
		 FROM active_campaign a JOIN campaigns c ON c.id=a.campaign_id
		 WHERE a.guild_id=$1`, guildID).
		Scan(&c.ID, &c.GuildID, &c.Name, &c.System, &c.Premise, &c.Config, &c.NotesChannelID, &c.Archived, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &c, err
}

// BindChannelCampaign associates a Discord channel with a campaign in guildID
// so commands and threads in that channel target the bound campaign instead of
// the guild's global active campaign. Returns ErrNotFound if campaignID does
// not belong to guildID.
func (s *Store) BindChannelCampaign(ctx context.Context, channelID, guildID string, campaignID uuid.UUID) error {
	tag, err := s.db.Pool.Exec(ctx,
		`INSERT INTO channel_campaigns (channel_id, guild_id, campaign_id, updated_at)
		 SELECT $1, c.guild_id, c.id, now()
		 FROM campaigns c
		 WHERE c.id = $3 AND c.guild_id = $2
		 ON CONFLICT (channel_id) DO UPDATE
		 SET guild_id=EXCLUDED.guild_id, campaign_id=EXCLUDED.campaign_id, updated_at=now()`,
		channelID, guildID, campaignID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UnbindChannelCampaign removes a channel's campaign binding. It reports
// whether a binding existed and was removed.
func (s *Store) UnbindChannelCampaign(ctx context.Context, channelID, guildID string) (bool, error) {
	tag, err := s.db.Pool.Exec(ctx,
		`DELETE FROM channel_campaigns WHERE channel_id=$1 AND guild_id=$2`,
		channelID, guildID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// GetChannelCampaign returns the campaign bound to channelID in guildID, or
// ErrNotFound when the channel is unbound.
func (s *Store) GetChannelCampaign(ctx context.Context, guildID, channelID string) (*Campaign, error) {
	var c Campaign
	err := s.db.Pool.QueryRow(ctx,
		`SELECT c.id, c.guild_id, c.name, COALESCE(c.system,''), COALESCE(c.premise,''), COALESCE(c.config, '{}'::jsonb), COALESCE(c.notes_channel_id,''), c.archived, c.created_at, c.updated_at
		 FROM channel_campaigns cc JOIN campaigns c ON c.id=cc.campaign_id
		 WHERE cc.guild_id=$1 AND cc.channel_id=$2 AND c.guild_id=$1`,
		guildID, channelID).
		Scan(&c.ID, &c.GuildID, &c.Name, &c.System, &c.Premise, &c.Config, &c.NotesChannelID, &c.Archived, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &c, err
}

// ListChannelCampaignBindings returns every channel-to-campaign binding in a guild.
func (s *Store) ListChannelCampaignBindings(ctx context.Context, guildID string) ([]ChannelCampaignBinding, error) {
	rows, err := s.db.Pool.Query(ctx,
		`SELECT channel_id, guild_id, campaign_id, updated_at
		 FROM channel_campaigns
		 WHERE guild_id=$1
		 ORDER BY updated_at, channel_id`,
		guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChannelCampaignBinding
	for rows.Next() {
		var b ChannelCampaignBinding
		if err := rows.Scan(&b.ChannelID, &b.GuildID, &b.CampaignID, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// SetCampaignNotesChannel records a campaign-specific channel where session
// notes and reminders for that campaign are posted. Scoped to guildID so a
// caller cannot modify a campaign belonging to another guild.
func (s *Store) SetCampaignNotesChannel(ctx context.Context, guildID string, campaignID uuid.UUID, channelID string) error {
	tag, err := s.db.Pool.Exec(ctx,
		`UPDATE campaigns SET notes_channel_id=$3, updated_at=now() WHERE id=$1 AND guild_id=$2`,
		campaignID, guildID, channelID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// notesChannelReader is the narrow slice of Store needed by resolveNotesChannel
// so precedence can be unit-tested without PostgreSQL.
type notesChannelReader interface {
	GetCampaign(ctx context.Context, id uuid.UUID) (*Campaign, error)
	GetGuild(ctx context.Context, id string) (*Guild, error)
}

// ResolveNotesChannel returns the campaign's notes_channel_id if configured,
// falling back to the guild's notes_channel_id, or "" when neither is set.
func (s *Store) ResolveNotesChannel(ctx context.Context, guildID string, campaignID uuid.UUID) (string, error) {
	return resolveNotesChannel(ctx, s, guildID, campaignID)
}

func resolveNotesChannel(ctx context.Context, r notesChannelReader, guildID string, campaignID uuid.UUID) (string, error) {
	if campaignID != uuid.Nil {
		camp, err := r.GetCampaign(ctx, campaignID)
		if err == nil && camp != nil && (guildID == "" || camp.GuildID == guildID) && camp.NotesChannelID != "" {
			return camp.NotesChannelID, nil
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	if guildID != "" {
		g, err := r.GetGuild(ctx, guildID)
		if err == nil && g != nil && g.NotesChannelID != "" {
			return g.NotesChannelID, nil
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	return "", nil
}
