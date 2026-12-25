package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

type fakeCampaignResolverStore struct {
	bindings map[string]*db.Campaign // key: guildID + ":" + channelID
	active   map[string]*db.Campaign // key: guildID
	bindErr  error
	actErr   error
}

func (f *fakeCampaignResolverStore) GetChannelCampaign(_ context.Context, guildID, channelID string) (*db.Campaign, error) {
	if f.bindErr != nil {
		return nil, f.bindErr
	}
	c, ok := f.bindings[guildID+":"+channelID]
	if !ok {
		return nil, db.ErrNotFound
	}
	return c, nil
}

func (f *fakeCampaignResolverStore) GetActiveCampaign(_ context.Context, guildID string) (*db.Campaign, error) {
	if f.actErr != nil {
		return nil, f.actErr
	}
	c, ok := f.active[guildID]
	if !ok {
		return nil, db.ErrNotFound
	}
	return c, nil
}

// TestResolveCampaignForChannelPrecedence protects the channel-binding
// resolution order: direct channel binding -> parent channel binding (threads)
// -> guild active_campaign fallback, and ensures unexpected DB errors are not
// masked by falling back.
func TestResolveCampaignForChannelPrecedence(t *testing.T) {
	campActive := &db.Campaign{ID: uuid.New(), GuildID: "g1", Name: "Active Campaign"}
	campParent := &db.Campaign{ID: uuid.New(), GuildID: "g1", Name: "Spore War"}
	campDirect := &db.Campaign{ID: uuid.New(), GuildID: "g1", Name: "Direct Channel Campaign"}

	st := &fakeCampaignResolverStore{
		bindings: map[string]*db.Campaign{
			"g1:ch-parent": campParent,
			"g1:ch-direct": campDirect,
		},
		active: map[string]*db.Campaign{
			"g1": campActive,
		},
	}

	t.Run("direct channel binding wins over parent and active", func(t *testing.T) {
		got, err := resolveCampaignForChannelStore(context.Background(), st, "g1", "ch-direct", "ch-parent")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != campDirect.ID {
			t.Errorf("got %q, want %q", got.Name, campDirect.Name)
		}
	})

	t.Run("thread inside bound parent inherits parent campaign", func(t *testing.T) {
		got, err := resolveCampaignForChannelStore(context.Background(), st, "g1", "thread-42", "ch-parent")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != campParent.ID {
			t.Errorf("got %q, want %q", got.Name, campParent.Name)
		}
	})

	t.Run("unbound channel and unbound parent fall back to guild active campaign", func(t *testing.T) {
		got, err := resolveCampaignForChannelStore(context.Background(), st, "g1", "ch-other", "ch-other-parent")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != campActive.ID {
			t.Errorf("got %q, want %q", got.Name, campActive.Name)
		}
	})

	t.Run("empty channel ID (DM) falls back directly to guild active campaign", func(t *testing.T) {
		got, err := resolveCampaignForChannelStore(context.Background(), st, "g1", "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != campActive.ID {
			t.Errorf("got %q, want %q", got.Name, campActive.Name)
		}
	})

	t.Run("store error on binding lookup propagates instead of silently falling back", func(t *testing.T) {
		boom := errors.New("connection reset")
		failing := &fakeCampaignResolverStore{bindErr: boom, active: st.active}
		_, err := resolveCampaignForChannelStore(context.Background(), failing, "g1", "ch-direct", "")
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
	})
}

// TestThreadParentChannelID ensures only guild thread channels expose a parent
// channel ID, while regular text channels inside a category return "".
func TestThreadParentChannelID(t *testing.T) {
	parentID := snowflake.ID(123456789)
	categoryID := snowflake.ID(987654321)

	// Unmarshal a public thread with parent_id so unexported fields are populated
	// exactly as disgo receives them from Discord.
	var thread discord.GuildThread
	if err := thread.UnmarshalJSON([]byte(`{"id":"555","type":11,"guild_id":"1","parent_id":"123456789","name":"session-thread"}`)); err != nil {
		t.Fatalf("unmarshal thread: %v", err)
	}
	if got := threadParentChannelID(thread); got != parentID.String() {
		t.Errorf("threadParentChannelID(GuildThread) = %q, want %q", got, parentID.String())
	}

	var textCh discord.GuildTextChannel
	if err := textCh.UnmarshalJSON([]byte(`{"id":"666","type":0,"guild_id":"1","parent_id":"987654321","name":"general"}`)); err != nil {
		t.Fatalf("unmarshal text channel: %v", err)
	}
	if got := threadParentChannelID(textCh); got != "" {
		t.Errorf("threadParentChannelID(GuildTextChannel with category %s) = %q, want empty", categoryID, got)
	}

	if got := threadParentChannelID(nil); got != "" {
		t.Errorf("threadParentChannelID(nil) = %q, want empty", got)
	}
}

// TestCheckCampaignChannelBindAccess protects DM RBAC, server-only, and
// thread-rejection guards for /campaign bind and /campaign unbind.
func TestCheckCampaignChannelBindAccess(t *testing.T) {
	for _, action := range []string{"bind", "unbind"} {
		if msg := checkCampaignChannelBindAccess(action, false, true, false, ""); msg == "" {
			t.Errorf("%s: DM invocation must be rejected", action)
		}
		if msg := checkCampaignChannelBindAccess(action, true, false, false, ""); !strings.Contains(msg, "Manage Server") {
			t.Errorf("%s: non-DM user must be rejected with Manage Server message, got %q", action, msg)
		}
		if msg := checkCampaignChannelBindAccess(action, true, true, true, "111222"); !strings.Contains(msg, "<#111222>") {
			t.Errorf("%s: thread invocation must be rejected with parent channel mention, got %q", action, msg)
		}
		if msg := checkCampaignChannelBindAccess(action, true, true, false, ""); msg != "" {
			t.Errorf("%s: DM in regular guild channel must be allowed, got %q", action, msg)
		}
	}
}

// TestFormatCampaignListShowsBindings verifies /campaign list displays both the
// active marker and any bound channel mentions per campaign.
func TestFormatCampaignListShowsBindings(t *testing.T) {
	c1 := db.Campaign{ID: uuid.New(), Name: "Spore War", System: "PF2e"}
	c2 := db.Campaign{ID: uuid.New(), Name: "Curse of Strahd", System: "D&D 5e"}
	bindings := []db.ChannelCampaignBinding{
		{ChannelID: "1001", CampaignID: c1.ID},
		{ChannelID: "1002", CampaignID: c1.ID},
	}

	out := formatCampaignList([]db.Campaign{c1, c2}, &c2, bindings)
	if !strings.Contains(out, "• **Spore War** *(PF2e)* — bound to <#1001>, <#1002>") {
		t.Errorf("expected Spore War binding line in output, got:\n%s", out)
	}
	if !strings.Contains(out, "▶ **Curse of Strahd** *(D&D 5e)*") {
		t.Errorf("expected active Curse of Strahd line in output, got:\n%s", out)
	}
}

// TestCampaignBindUnbindInHelpAndCommands ensures /campaign bind and unbind are
// registered in allCommandSpecs and surfaced by /help.
func TestCampaignBindUnbindInHelpAndCommands(t *testing.T) {
	e := commandDetailEmbed("campaign")
	var joined strings.Builder
	joined.WriteString(e.Description)
	for _, f := range e.Fields {
		joined.WriteString("\n")
		joined.WriteString(f.Name)
		joined.WriteString("\n")
		joined.WriteString(f.Value)
	}
	text := joined.String()
	for _, sub := range []string{"bind", "unbind"} {
		if !strings.Contains(text, sub) {
			t.Errorf("/help campaign detail missing subcommand %q; got:\n%s", sub, text)
		}
	}
}

// TestBuildArtPayloadSnapshotsCampaignID guards that /art snapshots the
// channel-resolved campaign ID into GenerateArtPayload so the worker uses that
// exact campaign even if the guild's active campaign changes later.
func TestBuildArtPayloadSnapshotsCampaignID(t *testing.T) {
	campBound := &db.Campaign{ID: uuid.New(), GuildID: "g1", Name: "Spore War"}
	campActive := &db.Campaign{ID: uuid.New(), GuildID: "g1", Name: "Other Campaign"}
	st := &fakeCampaignResolverStore{
		bindings: map[string]*db.Campaign{"g1:ch-spore": campBound},
		active:   map[string]*db.Campaign{"g1": campActive},
	}

	p := buildArtPayload(context.Background(), st, "g1", "thread-9", "ch-spore", "u1", "a glowing mushroom cavern")
	if p.CampaignID != campBound.ID.String() {
		t.Errorf("CampaignID = %q, want %q", p.CampaignID, campBound.ID.String())
	}
	if p.GuildID != "g1" || p.ChannelID != "thread-9" || p.UserID != "u1" || p.Prompt != "a glowing mushroom cavern" {
		t.Errorf("unexpected payload fields: %+v", p)
	}

	// No campaign configured -> CampaignID stays empty without error.
	empty := buildArtPayload(context.Background(), &fakeCampaignResolverStore{}, "g2", "ch-1", "", "u1", "a tavern")
	if empty.CampaignID != "" {
		t.Errorf("expected empty CampaignID when guild has no campaign, got %q", empty.CampaignID)
	}
}
