package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
)

func counterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather prometheus metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if len(m.GetLabel()) != len(labels) {
				continue
			}
			matched := true
			for _, lp := range m.GetLabel() {
				if labels[lp.GetName()] != lp.GetValue() {
					matched = false
					break
				}
			}
			if matched {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func makeButtonEvent(t *testing.T, customID string) *events.ComponentInteractionCreate {
	t.Helper()
	var data discord.ButtonInteractionData
	raw, err := json.Marshal(map[string]any{"custom_id": customID, "component_type": discord.ComponentTypeButton})
	if err != nil {
		t.Fatalf("marshal button data: %v", err)
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("unmarshal button data: %v", err)
	}
	return &events.ComponentInteractionCreate{
		ComponentInteraction: discord.ComponentInteraction{Data: data},
	}
}

func makeStringSelectEvent(t *testing.T, customID string, values []string) *events.ComponentInteractionCreate {
	t.Helper()
	var data discord.StringSelectMenuInteractionData
	raw, err := json.Marshal(map[string]any{
		"custom_id":      customID,
		"component_type": discord.ComponentTypeStringSelectMenu,
		"values":         values,
	})
	if err != nil {
		t.Fatalf("marshal select data: %v", err)
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("unmarshal select data: %v", err)
	}
	return &events.ComponentInteractionCreate{
		ComponentInteraction: discord.ComponentInteraction{Data: data},
	}
}

func makeModalEvent(customID string) *events.ModalSubmitInteractionCreate {
	return &events.ModalSubmitInteractionCreate{
		ModalSubmitInteraction: discord.ModalSubmitInteraction{
			Data: discord.ModalSubmitInteractionData{CustomID: customID},
		},
	}
}

// TestRouterButtonDispatch verifies button custom-ID routing, correlation-ID
// propagation, and the interactionTimeout deadline on the handler context.
func TestRouterButtonDispatch(t *testing.T) {
	r := newEventRouter()
	var gotID, gotCorr string
	var hasDeadline bool
	var remaining time.Duration

	r.RegisterButton(PrefixCustomID("demo"), func(ctx context.Context, _ *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
		gotID = data.CustomID()
		gotCorr = logging.CorrelationIDFromContext(ctx)
		if dl, ok := ctx.Deadline(); ok {
			hasDeadline = true
			remaining = time.Until(dl)
		}
	})

	r.dispatchComponent(discardLogger(), makeButtonEvent(t, "demo:click:42"))

	if gotID != "demo:click:42" {
		t.Fatalf("got customID %q, want %q", gotID, "demo:click:42")
	}
	if gotCorr == "" {
		t.Error("expected non-empty correlation ID in button handler context")
	}
	if !hasDeadline || remaining <= 0 || remaining > interactionTimeout+time.Second {
		t.Errorf("expected interactionTimeout deadline (~%v), got hasDeadline=%v remaining=%v", interactionTimeout, hasDeadline, remaining)
	}
}

// TestRouterSelectMenuDispatch verifies StringSelectMenuInteractionData routes
// through SelectMenuInteractionData handlers with values, correlation ID, and
// interactionTimeout preserved.
func TestRouterSelectMenuDispatch(t *testing.T) {
	r := newEventRouter()
	var gotID, gotCorr string
	var gotValues []string
	var hasDeadline bool

	r.RegisterSelectMenu(PrefixCustomID("pick"), func(ctx context.Context, _ *events.ComponentInteractionCreate, data discord.SelectMenuInteractionData) {
		gotID = data.CustomID()
		gotCorr = logging.CorrelationIDFromContext(ctx)
		_, hasDeadline = ctx.Deadline()
		if strData, ok := data.(discord.StringSelectMenuInteractionData); ok {
			gotValues = strData.Values
		}
	})

	r.dispatchComponent(discardLogger(), makeStringSelectEvent(t, "pick:persona", []string{"barkeep", "wizard"}))

	if gotID != "pick:persona" {
		t.Fatalf("got customID %q, want %q", gotID, "pick:persona")
	}
	if len(gotValues) != 2 || gotValues[0] != "barkeep" || gotValues[1] != "wizard" {
		t.Fatalf("got values %v, want [barkeep wizard]", gotValues)
	}
	if gotCorr == "" {
		t.Error("expected non-empty correlation ID in select-menu handler context")
	}
	if !hasDeadline {
		t.Error("expected interactionTimeout deadline in select-menu handler context")
	}
}

// TestRouterModalDispatch verifies modal custom-ID routing (prefix and exact),
// correlation-ID propagation, and the interactionTimeout deadline.
func TestRouterModalDispatch(t *testing.T) {
	r := newEventRouter()
	var calls []string
	var gotCorr string
	var hasDeadline bool

	r.RegisterModal(PrefixCustomID("wa"), func(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
		calls = append(calls, "wa:"+e.Data.CustomID)
		gotCorr = logging.CorrelationIDFromContext(ctx)
		_, hasDeadline = ctx.Deadline()
	})
	r.RegisterModal(ExactCustomID("ca"), func(_ context.Context, e *events.ModalSubmitInteractionCreate) {
		calls = append(calls, "ca:"+e.Data.CustomID)
	})

	r.dispatchModal(discardLogger(), makeModalEvent("wa:npc"))
	r.dispatchModal(discardLogger(), makeModalEvent("ca"))

	if len(calls) != 2 || calls[0] != "wa:wa:npc" || calls[1] != "ca:ca" {
		t.Fatalf("modal dispatch calls = %v, want [wa:wa:npc ca:ca]", calls)
	}
	if gotCorr == "" {
		t.Error("expected non-empty correlation ID in modal handler context")
	}
	if !hasDeadline {
		t.Error("expected interactionTimeout deadline in modal handler context")
	}
}

// TestRouterUnknownCustomIDIsNoOp ensures unrecognized button, select-menu, and
// modal custom IDs do not invoke any handler or panic.
func TestRouterUnknownCustomIDIsNoOp(t *testing.T) {
	r := newEventRouter()
	called := false
	r.RegisterButton(PrefixCustomID("known"), func(_ context.Context, _ *events.ComponentInteractionCreate, _ discord.ButtonInteractionData) {
		called = true
	})
	r.RegisterSelectMenu(PrefixCustomID("known"), func(_ context.Context, _ *events.ComponentInteractionCreate, _ discord.SelectMenuInteractionData) {
		called = true
	})
	r.RegisterModal(PrefixCustomID("known"), func(_ context.Context, _ *events.ModalSubmitInteractionCreate) {
		called = true
	})

	r.dispatchComponent(discardLogger(), makeButtonEvent(t, "unknown:1"))
	r.dispatchComponent(discardLogger(), makeStringSelectEvent(t, "unknown:2", []string{"x"}))
	r.dispatchModal(discardLogger(), makeModalEvent("unknown:3"))

	if called {
		t.Fatal("unknown custom ID should be a no-op, but a handler was invoked")
	}
}

// TestRouterPanicRecovery ensures panics in button, select-menu, and modal
// handlers are caught and counted via metrics.PanicsRecovered("interaction")
// rather than crashing the gateway goroutine.
func TestRouterPanicRecovery(t *testing.T) {
	r := newEventRouter()
	r.RegisterButton(ExactCustomID("boom:btn"), func(_ context.Context, _ *events.ComponentInteractionCreate, _ discord.ButtonInteractionData) {
		panic("button exploded")
	})
	r.RegisterSelectMenu(ExactCustomID("boom:sel"), func(_ context.Context, _ *events.ComponentInteractionCreate, _ discord.SelectMenuInteractionData) {
		panic("select exploded")
	})
	r.RegisterModal(ExactCustomID("boom:mod"), func(_ context.Context, _ *events.ModalSubmitInteractionCreate) {
		panic("modal exploded")
	})

	// Ensure the label series exists before reading baseline.
	_ = metrics.PanicsRecovered.WithLabelValues("interaction")
	before := counterValue(t, "discord_dnd_bot_panics_recovered_total", map[string]string{"site": "interaction"})

	r.dispatchComponent(discardLogger(), makeButtonEvent(t, "boom:btn"))
	r.dispatchComponent(discardLogger(), makeStringSelectEvent(t, "boom:sel", []string{"a"}))
	r.dispatchModal(discardLogger(), makeModalEvent("boom:mod"))

	after := counterValue(t, "discord_dnd_bot_panics_recovered_total", map[string]string{"site": "interaction"})
	if delta := after - before; delta != 3 {
		t.Fatalf("PanicsRecovered(interaction) delta = %v, want 3", delta)
	}
}

// TestRegisterDefaultRoutesCoversExistingFlows guards that all pre-existing
// review-session buttons, review-session edit modals, /world add/edit modals,
// and /character add modals are explicitly registered on the router, while
// unknown/malformed IDs do not match.
func TestRegisterDefaultRoutesCoversExistingFlows(t *testing.T) {
	g := &Gateway{log: discardLogger(), router: newEventRouter()}
	g.registerDefaultRoutes()

	pid := uuid.New()
	for _, verb := range []string{reviewApprove, reviewReject, reviewEdit, reviewSkip} {
		cid := reviewCustomID(verb, pid)
		if g.router.matchButton(cid) == nil {
			t.Errorf("default button route missing for %q", cid)
		}
	}
	if g.router.matchButton("rs:approve:not-a-uuid") != nil {
		t.Error("malformed review button custom ID should not match")
	}
	if g.router.matchButton("unrelated:button") != nil {
		t.Error("unrelated button custom ID should not match")
	}

	wantModals := []string{
		worldAddModalPrefix + ":npc",
		worldEditModalPrefix + ":location",
		characterAddModalID,
		reviewCustomID(reviewModal, pid),
		configEditModalPersonaNewID,
		configEditModalPersonaPrefix + "guide",
		configEditModalPromptsID,
		configEditModalBroadcastID,
		configEditModalEventBasicPrefix + "tavern_rumors",
		configEditModalEventOutcomesPrefix + "tavern_rumors",
	}
	for _, cid := range wantModals {
		if g.router.matchModal(cid) == nil {
			t.Errorf("default modal route missing for %q", cid)
		}
	}
	// Non-editmodal review IDs and foreign IDs must not match any modal route.
	for _, reject := range []string{
		reviewCustomID(reviewApprove, pid),
		"rs:editmodal:not-a-uuid",
		"unrelated:modal",
	} {
		if g.router.matchModal(reject) != nil {
			t.Errorf("unexpected modal match for %q", reject)
		}
	}
}

// TestThreadMessageInterceptionAndFallback verifies that a thread-message
// handler can claim a guild message (short-circuiting both later thread
// handlers and normal @mention handling), and that returning handled=false
// falls through to subsequent handlers and normal message handling.
func TestThreadMessageInterceptionAndFallback(t *testing.T) {
	r := newEventRouter()
	var order []string
	claimChannel := snowflake.ID(999)

	r.RegisterThreadMessage(func(_ context.Context, guildID string, e *events.MessageCreate) bool {
		order = append(order, "first:"+guildID)
		return e.ChannelID == claimChannel
	})
	r.RegisterThreadMessage(func(_ context.Context, guildID string, _ *events.MessageCreate) bool {
		order = append(order, "second:"+guildID)
		return false
	})

	guildID := snowflake.ID(12345)

	// Claimed message: first handler claims it, second handler is not called.
	claimedEvt := &events.MessageCreate{
		GenericMessage: &events.GenericMessage{
			ChannelID: claimChannel,
			GuildID:   &guildID,
			Message: discord.Message{
				ChannelID: claimChannel,
				Author:    discord.User{ID: snowflake.ID(777)},
				Content:   "hello persona",
			},
		},
	}
	if !r.dispatchThreadMessage(context.Background(), guildID.String(), claimedEvt) {
		t.Fatal("expected claimed thread message to return handled=true")
	}
	if len(order) != 1 || order[0] != "first:12345" {
		t.Fatalf("claimed handler order = %v, want [first:12345]", order)
	}

	// End-to-end through handleMessageCreate: because the thread handler claims
	// the message, handleMessageCreate returns before reaching e.Client()
	// (which is nil here and would otherwise panic if fallthrough occurred).
	order = nil
	g := &Gateway{
		log:           discardLogger(),
		router:        r,
		allowedGuilds: map[string]struct{}{guildID.String(): {}},
	}
	g.handleMessageCreate(claimedEvt)
	if len(order) != 1 || order[0] != "first:12345" {
		t.Fatalf("handleMessageCreate thread interception order = %v, want [first:12345]", order)
	}

	// Unclaimed message: both handlers run and dispatchThreadMessage returns
	// false so normal mention/DM handling would proceed.
	order = nil
	unclaimedEvt := &events.MessageCreate{
		GenericMessage: &events.GenericMessage{
			ChannelID: snowflake.ID(888),
			GuildID:   &guildID,
			Message: discord.Message{
				ChannelID: snowflake.ID(888),
				Author:    discord.User{ID: snowflake.ID(777)},
				Content:   "regular channel message",
			},
		},
	}
	if r.dispatchThreadMessage(context.Background(), guildID.String(), unclaimedEvt) {
		t.Fatal("expected unclaimed message to return handled=false")
	}
	if len(order) != 2 || order[0] != "first:12345" || order[1] != "second:12345" {
		t.Fatalf("unclaimed handler order = %v, want [first:12345 second:12345]", order)
	}

	// Bot messages and unconfigured guilds must never reach thread handlers.
	order = nil
	botEvt := &events.MessageCreate{
		GenericMessage: &events.GenericMessage{
			ChannelID: claimChannel,
			GuildID:   &guildID,
			Message: discord.Message{
				ChannelID: claimChannel,
				Author:    discord.User{ID: snowflake.ID(1), Bot: true},
			},
		},
	}
	g.handleMessageCreate(botEvt)
	otherGuild := snowflake.ID(54321)
	unconfiguredEvt := &events.MessageCreate{
		GenericMessage: &events.GenericMessage{
			ChannelID: claimChannel,
			GuildID:   &otherGuild,
			Message: discord.Message{
				ChannelID: claimChannel,
				Author:    discord.User{ID: snowflake.ID(777)},
			},
		},
	}
	g.handleMessageCreate(unconfiguredEvt)
	if len(order) != 0 {
		t.Fatalf("bot/unconfigured-guild messages should not reach thread handlers, got %v", order)
	}
}
