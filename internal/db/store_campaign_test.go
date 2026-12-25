package db

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type fakeNotesChannelReader struct {
	campaigns map[uuid.UUID]*Campaign
	guilds    map[string]*Guild
	campErr   error
	guildErr  error
}

func (f *fakeNotesChannelReader) GetCampaign(_ context.Context, id uuid.UUID) (*Campaign, error) {
	if f.campErr != nil {
		return nil, f.campErr
	}
	c, ok := f.campaigns[id]
	if !ok {
		return nil, ErrNotFound
	}
	return c, nil
}

func (f *fakeNotesChannelReader) GetGuild(_ context.Context, id string) (*Guild, error) {
	if f.guildErr != nil {
		return nil, f.guildErr
	}
	g, ok := f.guilds[id]
	if !ok {
		return nil, ErrNotFound
	}
	return g, nil
}

// TestResolveNotesChannelPrecedence guards the per-campaign notes channel
// override invariant: campaigns.notes_channel_id wins when set, otherwise
// guilds.notes_channel_id is used as fallback, and non-ErrNotFound errors
// propagate rather than silently dropping the configured channel.
func TestResolveNotesChannelPrecedence(t *testing.T) {
	campWithNotes := uuid.New()
	campWithoutNotes := uuid.New()
	campG2WithoutNotes := uuid.New()
	campForeignNotes := uuid.New()
	missingCamp := uuid.New()

	reader := &fakeNotesChannelReader{
		campaigns: map[uuid.UUID]*Campaign{
			campWithNotes:      {ID: campWithNotes, GuildID: "g1", NotesChannelID: "ch-camp-notes"},
			campWithoutNotes:   {ID: campWithoutNotes, GuildID: "g1", NotesChannelID: ""},
			campG2WithoutNotes: {ID: campG2WithoutNotes, GuildID: "g2", NotesChannelID: ""},
			campForeignNotes:   {ID: campForeignNotes, GuildID: "g-other", NotesChannelID: "ch-foreign-notes"},
		},
		guilds: map[string]*Guild{
			"g1": {ID: "g1", NotesChannelID: "ch-guild-notes"},
			"g2": {ID: "g2", NotesChannelID: ""},
		},
	}

	t.Run("campaign notes channel overrides guild default", func(t *testing.T) {
		ch, err := resolveNotesChannel(context.Background(), reader, "g1", campWithNotes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ch != "ch-camp-notes" {
			t.Errorf("got %q, want %q", ch, "ch-camp-notes")
		}
	})

	t.Run("foreign-guild campaign notes channel is ignored and falls back to guild default", func(t *testing.T) {
		ch, err := resolveNotesChannel(context.Background(), reader, "g1", campForeignNotes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ch != "ch-guild-notes" {
			t.Errorf("got %q, want %q (must not leak foreign guild notes channel)", ch, "ch-guild-notes")
		}
	})

	t.Run("empty campaign notes channel falls back to guild default", func(t *testing.T) {
		ch, err := resolveNotesChannel(context.Background(), reader, "g1", campWithoutNotes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ch != "ch-guild-notes" {
			t.Errorf("got %q, want %q", ch, "ch-guild-notes")
		}
	})

	t.Run("missing campaign falls back to guild default", func(t *testing.T) {
		ch, err := resolveNotesChannel(context.Background(), reader, "g1", missingCamp)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ch != "ch-guild-notes" {
			t.Errorf("got %q, want %q", ch, "ch-guild-notes")
		}
	})

	t.Run("nil campaign ID falls back to guild default", func(t *testing.T) {
		ch, err := resolveNotesChannel(context.Background(), reader, "g1", uuid.Nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ch != "ch-guild-notes" {
			t.Errorf("got %q, want %q", ch, "ch-guild-notes")
		}
	})

	t.Run("neither set returns empty string without error", func(t *testing.T) {
		ch, err := resolveNotesChannel(context.Background(), reader, "g2", campG2WithoutNotes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ch != "" {
			t.Errorf("got %q, want empty", ch)
		}
	})

	t.Run("unexpected campaign query error propagates", func(t *testing.T) {
		boom := errors.New("db unavailable")
		failing := &fakeNotesChannelReader{campErr: boom, guilds: reader.guilds}
		_, err := resolveNotesChannel(context.Background(), failing, "g1", campWithNotes)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
	})
}

// TestMigration0020ChannelCampaignBindingsEmbedded verifies that migration 0020
// is embedded and uses idempotent DDL so repeated boot runs stay safe.
func TestMigration0020ChannelCampaignBindingsEmbedded(t *testing.T) {
	raw, err := migrationsFS.ReadFile("migrations/0020_channel_campaign_bindings.sql")
	if err != nil {
		t.Fatalf("read embedded 0020 migration: %v", err)
	}
	sql := string(raw)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS channel_campaigns",
		"CREATE INDEX IF NOT EXISTS idx_channel_campaigns_guild",
		"ALTER TABLE campaigns ADD COLUMN IF NOT EXISTS notes_channel_id TEXT",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("0020 migration missing %q", want)
		}
	}
}
