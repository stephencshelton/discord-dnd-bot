package gateway

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

func mustUnmarshalGuildTextChannel(t *testing.T, id, guildID snowflake.ID) discord.GuildTextChannel {
	t.Helper()
	var ch discord.GuildTextChannel
	raw, err := json.Marshal(map[string]any{
		"id":       id.String(),
		"guild_id": guildID.String(),
		"type":     discord.ChannelTypeGuildText,
		"name":     "general",
	})
	if err != nil {
		t.Fatalf("marshal GuildTextChannel: %v", err)
	}
	if err := json.Unmarshal(raw, &ch); err != nil {
		t.Fatalf("unmarshal GuildTextChannel: %v", err)
	}
	return ch
}

func mustUnmarshalGuildThread(t *testing.T, id, guildID snowflake.ID, chType discord.ChannelType) discord.GuildThread {
	t.Helper()
	var ch discord.GuildThread
	raw, err := json.Marshal(map[string]any{
		"id":       id.String(),
		"guild_id": guildID.String(),
		"type":     chType,
		"name":     "copilot-thread",
	})
	if err != nil {
		t.Fatalf("marshal GuildThread: %v", err)
	}
	if err := json.Unmarshal(raw, &ch); err != nil {
		t.Fatalf("unmarshal GuildThread: %v", err)
	}
	return ch
}

// TestHandleMessageCreateChannelTypeGate verifies that non-bot messages in a
// cached guild text channel (e.g. #general) skip thread-message dispatch
// completely (0 event/copilot DB lookups), while guild thread messages,
// uncached channels (safe fail-open), and DMs still dispatch cleanly without
// cross-triggering guild event-thread lookups on DMs.
func TestHandleMessageCreateChannelTypeGate(t *testing.T) {
	guildID := snowflake.ID(100)
	textChID := snowflake.ID(1001)
	pubThreadID := snowflake.ID(1002)
	privThreadID := snowflake.ID(1003)
	uncachedChID := snowflake.ID(1004)
	dmChID := snowflake.ID(2001)

	caches := cache.New(cache.WithCaches(cache.FlagChannels))
	caches.AddChannel(mustUnmarshalGuildTextChannel(t, textChID, guildID))
	caches.AddChannel(mustUnmarshalGuildThread(t, pubThreadID, guildID, discord.ChannelTypeGuildPublicThread))
	caches.AddChannel(mustUnmarshalGuildThread(t, privThreadID, guildID, discord.ChannelTypeGuildPrivateThread))

	client := &bot.Client{Caches: caches}

	var eventLookups, copilotThreadLookups int
	r := newEventRouter()
	r.RegisterThreadMessage(func(_ context.Context, _ string, _ *events.MessageCreate) bool {
		eventLookups++
		return false
	})
	r.RegisterThreadMessage(func(_ context.Context, _ string, e *events.MessageCreate) bool {
		copilotThreadLookups++
		return e.ChannelID == pubThreadID || e.ChannelID == privThreadID
	})

	g := &Gateway{
		log:           discardLogger(),
		router:        r,
		allowedGuilds: map[string]struct{}{guildID.String(): {}},
	}

	makeEvent := func(chID snowflake.ID, gid *snowflake.ID) *events.MessageCreate {
		return &events.MessageCreate{
			GenericMessage: &events.GenericMessage{
				GenericEvent: events.NewGenericEvent(client, 0, 0),
				ChannelID:    chID,
				GuildID:      gid,
				Message: discord.Message{
					ChannelID: chID,
					Author:    discord.User{ID: snowflake.ID(777)},
					Content:   "just chatting",
				},
			},
		}
	}

	// 1. Normal guild text channel (#general): MUST do 0 event/copilot lookups.
	g.handleMessageCreate(makeEvent(textChID, &guildID))
	if eventLookups != 0 || copilotThreadLookups != 0 {
		t.Fatalf("normal guild text channel triggered lookups: event=%d copilot=%d, want 0/0", eventLookups, copilotThreadLookups)
	}

	// 2. Public guild thread: dispatches cleanly to thread handlers.
	g.handleMessageCreate(makeEvent(pubThreadID, &guildID))
	if eventLookups != 1 || copilotThreadLookups != 1 {
		t.Fatalf("public guild thread lookups: event=%d copilot=%d, want 1/1", eventLookups, copilotThreadLookups)
	}

	// 3. Private guild thread: dispatches cleanly to thread handlers.
	g.handleMessageCreate(makeEvent(privThreadID, &guildID))
	if eventLookups != 2 || copilotThreadLookups != 2 {
		t.Fatalf("private guild thread lookups: event=%d copilot=%d, want 2/2", eventLookups, copilotThreadLookups)
	}

	// 4. Cache miss in a guild: fails open so active thread messages are never missed.
	g.handleMessageCreate(makeEvent(uncachedChID, &guildID))
	if eventLookups != 3 || copilotThreadLookups != 3 {
		t.Fatalf("uncached guild channel lookups: event=%d copilot=%d, want 3/3 (fail-open)", eventLookups, copilotThreadLookups)
	}

	// 5. DM (GuildID == nil): MUST NOT invoke guild thread handlers (0 event-thread DB lookups).
	g.handleMessageCreate(makeEvent(dmChID, nil))
	if eventLookups != 3 || copilotThreadLookups != 3 {
		t.Fatalf("DM message should not hit guild thread router: event=%d copilot=%d, want 3/3", eventLookups, copilotThreadLookups)
	}

	// 6. Verify DM copilot dispatch path works cleanly for an active DM session.
	dmStore := newFakeCopilotGatewayStore(&db.CopilotSession{
		ID:         uuid.New(),
		CampaignID: uuid.New(),
		GuildID:    guildID.String(),
		ChannelID:  dmChID.String(),
		UserID:     "777",
		Role:       db.CopilotRolePlayer,
		Status:     db.CopilotSessionActive,
	})
	dmEnq := &fakeCopilotEnqueuer{}
	if !handleCopilotMessageCore(
		context.Background(),
		dmStore,
		dmEnq,
		g.allowsGuild,
		nil,
		dmChID.String(),
		"777",
		false,
		"check my inventory",
		discardLogger(),
	) {
		t.Fatal("expected DM copilot message to be claimed and dispatched")
	}
	if len(dmEnq.jobs) != 1 {
		t.Fatalf("DM copilot enqueued jobs = %d, want 1", len(dmEnq.jobs))
	}
}
