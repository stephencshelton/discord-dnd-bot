package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// fakeStore is an in-memory Store for pure-Go unit tests with zero live DB.
type fakeStore struct {
	campaign       *db.Campaign
	pcs            []db.PlayerCharacter
	snapshots      map[string]*vtt.SheetSnapshot
	pendingOutbox  map[string][]vtt.Mutation
	clocks         []trackers.Clock
	trackers       []trackers.CharacterTracker
	drops          []db.SealedDrop
	optIns         []db.PlayerDropOptIn
	offeredInvites []db.EventInvite
	pendingInvites []db.EventInvite
	asyncEvents    []db.AsyncEvent
	worldEntities  []db.WorldEntity
	worldFronts    []db.WorldFront
	proposals      []db.StateProposal

	// Recorded calls for invariant assertions.
	lastListClocksIncludeDMOnly *bool
	lastDropsUserID             string
	createdPlans                []db.CopilotPlan
}

func (f *fakeStore) GetCampaign(_ context.Context, _ uuid.UUID) (*db.Campaign, error) {
	if f.campaign == nil {
		return nil, db.ErrNotFound
	}
	cp := *f.campaign
	return &cp, nil
}

func (f *fakeStore) ListPCs(_ context.Context, _ uuid.UUID) ([]db.PlayerCharacter, error) {
	return f.pcs, nil
}

func (f *fakeStore) GetCharacterSnapshotByUser(_ context.Context, _ uuid.UUID, discordUserID string) (*vtt.SheetSnapshot, error) {
	if snap, ok := f.snapshots[discordUserID]; ok {
		return snap, nil
	}
	return nil, vtt.ErrNotFound
}

func (f *fakeStore) ListCharacterSnapshots(_ context.Context, _ uuid.UUID) ([]vtt.SheetSnapshot, error) {
	out := make([]vtt.SheetSnapshot, 0, len(f.snapshots))
	for _, s := range f.snapshots {
		out = append(out, *s)
	}
	return out, nil
}

func (f *fakeStore) ListPendingOutboxByActor(_ context.Context, _ uuid.UUID, externalActorID string) ([]vtt.Mutation, error) {
	if f.pendingOutbox == nil {
		return nil, nil
	}
	return f.pendingOutbox[externalActorID], nil
}

func (f *fakeStore) ListClocks(_ context.Context, _ uuid.UUID, includeDMOnly bool) ([]trackers.Clock, error) {
	v := includeDMOnly
	f.lastListClocksIncludeDMOnly = &v
	out := make([]trackers.Clock, 0, len(f.clocks))
	for _, c := range f.clocks {
		if !includeDMOnly && c.Visibility == trackers.VisibilityDMOnly {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeStore) ListCharacterTrackers(_ context.Context, _ uuid.UUID, characterID *uuid.UUID) ([]trackers.CharacterTracker, error) {
	if characterID == nil {
		return f.trackers, nil
	}
	out := make([]trackers.CharacterTracker, 0)
	for _, m := range f.trackers {
		if m.CharacterID == *characterID {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeStore) ListClaimableDropsForUser(_ context.Context, _ uuid.UUID, userID string, _ int) ([]db.SealedDrop, error) {
	f.lastDropsUserID = userID
	out := make([]db.SealedDrop, 0)
	for _, d := range f.drops {
		if d.RecipientUserID == userID {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *fakeStore) ListPlayerDropOptIns(_ context.Context, _ uuid.UUID, userID string) ([]db.PlayerDropOptIn, error) {
	out := make([]db.PlayerDropOptIn, 0)
	for _, o := range f.optIns {
		if o.UserID == userID {
			out = append(out, o)
		}
	}
	return out, nil
}

func (f *fakeStore) ListOfferedEventInvitesForUser(_ context.Context, _ uuid.UUID, userID string, _ int) ([]db.EventInvite, error) {
	out := make([]db.EventInvite, 0)
	for _, inv := range f.offeredInvites {
		if inv.TargetUserID == userID {
			out = append(out, inv)
		}
	}
	return out, nil
}

func (f *fakeStore) ListPendingEventInvites(_ context.Context, _ uuid.UUID, _ int) ([]db.EventInvite, error) {
	return f.pendingInvites, nil
}

func (f *fakeStore) ListAsyncEvents(_ context.Context, _ uuid.UUID, userID string, _ int) ([]db.AsyncEvent, error) {
	if userID == "" {
		return f.asyncEvents, nil
	}
	out := make([]db.AsyncEvent, 0)
	for _, ev := range f.asyncEvents {
		if ev.UserID == userID {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (f *fakeStore) ListAllWorldEntities(_ context.Context, _ uuid.UUID) ([]db.WorldEntity, error) {
	return f.worldEntities, nil
}

func (f *fakeStore) ListWorldFronts(_ context.Context, _ uuid.UUID) ([]db.WorldFront, error) {
	return f.worldFronts, nil
}

func (f *fakeStore) ListPendingProposalsForCampaign(_ context.Context, _ uuid.UUID) ([]db.StateProposal, error) {
	return f.proposals, nil
}

func (f *fakeStore) CreateCopilotPlan(_ context.Context, plan db.CopilotPlan) (*db.CopilotPlan, error) {
	if plan.ID == uuid.Nil {
		plan.ID = uuid.New()
	}
	f.createdPlans = append(f.createdPlans, plan)
	cp := plan
	return &cp, nil
}

func newFixtureStore() (*fakeStore, uuid.UUID, uuid.UUID) {
	campID := uuid.New()
	pcID := uuid.New()
	dropID := uuid.New()
	cfg := json.RawMessage(`{
		"version": 1,
		"modules": {"catalog": true},
		"personas": {
			"broker": {"name": "The Broker", "instructions": "Speak tersely."}
		},
		"events": {
			"patrol": {"label": "Night Patrol", "mode": "formula_scene", "access": "player"},
			"secret_ritual": {"label": "Secret Ritual", "mode": "persona_thread", "access": "dm_only", "persona_key": "broker"}
		},
		"catalog": {
			"items": {
				"medkit": {"name": "Medkit", "category": "gear", "vtt_item_ref": "item-medkit", "currency_key": "credits", "price": 50}
			},
			"recipes": {
				"tonic": {"name": "Tonic", "category": "alchemy", "output_item_ref": "item-tonic"}
			}
		},
		"fronts": {
			"syndicate": {"name": "Syndicate", "goal": "Expand territory"}
		}
	}`)
	st := &fakeStore{
		campaign: &db.Campaign{
			ID:      campID,
			GuildID: "guild-1",
			Name:    "Test Campaign",
			System:  "Generic RPG",
			Config:  cfg,
		},
		pcs: []db.PlayerCharacter{
			{ID: pcID, CampaignID: campID, DiscordUserID: "player-1", Name: "Aria"},
		},
		snapshots: map[string]*vtt.SheetSnapshot{
			"player-1": {CampaignID: campID, DiscordUserID: "player-1", Name: "Aria"},
		},
		clocks: []trackers.Clock{
			{Key: "heat", Label: "Heat", MaxValue: 6, CurrentValue: 2, Visibility: trackers.VisibilityPublic},
			{Key: "gm_doom", Label: "Secret Doom", MaxValue: 8, CurrentValue: 5, Visibility: trackers.VisibilityDMOnly},
		},
		trackers: []trackers.CharacterTracker{
			{CampaignID: campID, CharacterID: pcID, Key: "downtime", Label: "Downtime", Value: 2},
		},
		drops: []db.SealedDrop{
			{
				ID:              dropID,
				CampaignID:      campID,
				RecipientUserID: "player-1",
				Kind:            drops.KindContainer,
				Title:           "Sealed Crate",
				SealedSummary:   "A heavy iron box.",
				RevealPayload:   drops.RevealPayload{RevealText: "TOP_SECRET_SPOILER_TEXT"},
				Status:          drops.StatusDelivered,
			},
		},
		optIns: []db.PlayerDropOptIn{
			{CampaignID: campID, UserID: "player-1", OptInTag: "whispers", Enabled: true},
		},
	}
	return st, campID, dropID
}

// TestToolsForEnforcesRoleVisibility ensures RolePlayer never receives DM-only
// tool definitions while RoleDM receives both shared and DM-only tools.
func TestToolsForEnforcesRoleVisibility(t *testing.T) {
	st, _, _ := newFixtureStore()
	reg := NewRegistry(st, nil)

	playerTools := reg.ToolsFor(RolePlayer)
	dmTools := reg.ToolsFor(RoleDM)

	playerNames := make(map[string]bool)
	for _, tl := range playerTools {
		playerNames[tl.Function.Name] = true
	}
	dmNames := make(map[string]bool)
	for _, tl := range dmTools {
		dmNames[tl.Function.Name] = true
	}

	dmOnly := []string{"get_campaign_config", "list_clocks_and_meters", "list_world_state", "list_invites_and_events"}
	for _, name := range dmOnly {
		if playerNames[name] {
			t.Errorf("RolePlayer received DM-only tool %q", name)
		}
		if !dmNames[name] {
			t.Errorf("RoleDM missing DM-only tool %q", name)
		}
	}

	shared := []string{"get_my_overview", "list_available_events", "list_shop_catalog", "get_my_drops", "propose_plan"}
	for _, name := range shared {
		if !playerNames[name] {
			t.Errorf("RolePlayer missing shared tool %q", name)
		}
		if !dmNames[name] {
			t.Errorf("RoleDM missing shared tool %q", name)
		}
	}
	if got := reg.ToolsFor(Role("unknown")); got != nil {
		t.Errorf("invalid role should return nil tools, got %d", len(got))
	}
}

// TestExecuteRejectsHallucinatedDMToolsForPlayer guards the dispatch-level RBAC
// boundary: even if the model hallucinates a DM-only tool call during a player
// session, Execute must reject it with ErrUnauthorized before invoking the handler.
func TestExecuteRejectsHallucinatedDMToolsForPlayer(t *testing.T) {
	st, campID, _ := newFixtureStore()
	reg := NewRegistry(st, nil)
	playerCtx := ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        RolePlayer,
		SessionID:   uuid.New(),
	}

	for _, name := range []string{"get_campaign_config", "list_clocks_and_meters", "list_world_state", "list_invites_and_events"} {
		_, err := reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
			ID:       "call_1",
			Type:     "function",
			Function: litellm.ToolCallFunction{Name: name, Arguments: "{}"},
		})
		if !errors.Is(err, ErrUnauthorized) {
			t.Errorf("RolePlayer calling %q: err = %v, want ErrUnauthorized", name, err)
		}
	}
}

// TestPlayerReadToolsIsolateSecrets verifies that player read tools:
// 1. hardcode includeDMOnly=false on get_my_overview,
// 2. never leak unclaimed drop reveal_text in get_my_overview or get_my_drops,
// 3. hide dm_only events from RolePlayer in list_available_events while showing them to RoleDM.
func TestPlayerReadToolsIsolateSecrets(t *testing.T) {
	st, campID, _ := newFixtureStore()
	reg := NewRegistry(st, nil)
	playerCtx := ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        RolePlayer,
		SessionID:   uuid.New(),
	}

	overview, err := reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "get_my_overview", Arguments: "{}"},
	})
	if err != nil {
		t.Fatalf("get_my_overview error: %v", err)
	}
	if st.lastListClocksIncludeDMOnly == nil || *st.lastListClocksIncludeDMOnly {
		t.Errorf("get_my_overview must pass includeDMOnly=false, got %v", st.lastListClocksIncludeDMOnly)
	}
	if strings.Contains(overview, "gm_doom") || strings.Contains(overview, "Secret Doom") {
		t.Errorf("get_my_overview leaked dm_only clock: %s", overview)
	}
	if strings.Contains(overview, "TOP_SECRET_SPOILER_TEXT") || strings.Contains(overview, "reveal_text") {
		t.Errorf("get_my_overview leaked unclaimed drop reveal_text: %s", overview)
	}
	if !strings.Contains(overview, "Sealed Crate") {
		t.Errorf("get_my_overview missing sealed drop title: %s", overview)
	}

	dropsOut, err := reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "get_my_drops", Arguments: "{}"},
	})
	if err != nil {
		t.Fatalf("get_my_drops error: %v", err)
	}
	if strings.Contains(dropsOut, "TOP_SECRET_SPOILER_TEXT") || strings.Contains(dropsOut, "reveal_payload") {
		t.Errorf("get_my_drops leaked unclaimed drop reveal content: %s", dropsOut)
	}

	eventsPlayer, err := reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "list_available_events", Arguments: "{}"},
	})
	if err != nil {
		t.Fatalf("list_available_events (player) error: %v", err)
	}
	if strings.Contains(eventsPlayer, "secret_ritual") {
		t.Errorf("list_available_events leaked dm_only event to player: %s", eventsPlayer)
	}
	if !strings.Contains(eventsPlayer, "patrol") {
		t.Errorf("list_available_events missing player event: %s", eventsPlayer)
	}

	dmCtx := playerCtx
	dmCtx.Role = RoleDM
	eventsDM, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "list_available_events", Arguments: "{}"},
	})
	if err != nil {
		t.Fatalf("list_available_events (dm) error: %v", err)
	}
	if !strings.Contains(eventsDM, "secret_ritual") || !strings.Contains(eventsDM, "patrol") {
		t.Errorf("list_available_events for DM should include both events: %s", eventsDM)
	}

	// DM list_clocks_and_meters must request includeDMOnly=true.
	clocksDM, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "list_clocks_and_meters", Arguments: "{}"},
	})
	if err != nil {
		t.Fatalf("list_clocks_and_meters error: %v", err)
	}
	if st.lastListClocksIncludeDMOnly == nil || !*st.lastListClocksIncludeDMOnly {
		t.Errorf("list_clocks_and_meters must pass includeDMOnly=true")
	}
	if !strings.Contains(clocksDM, "gm_doom") {
		t.Errorf("list_clocks_and_meters missing dm_only clock: %s", clocksDM)
	}
}

// TestProposePlanEnforcesRBACAndActionCap ensures:
// - RolePlayer cannot stage DM actions or start dm_only events,
// - RoleDM cannot stage Player actions,
// - plans exceeding MaxPlanActions (5) are rejected without persisting.
func TestProposePlanEnforcesRBACAndActionCap(t *testing.T) {
	st, campID, _ := newFixtureStore()
	reg := NewRegistry(st, nil)
	playerCtx := ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        RolePlayer,
		SessionID:   uuid.New(),
	}

	// 1. Player attempting a DM action.
	_, err := reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{
			Name: "propose_plan",
			Arguments: `{
				"summary": "Sneaky toggle",
				"actions": [{"kind": "toggle_module", "params": {"module": "catalog", "enabled": false}}]
			}`,
		},
	})
	if !errors.Is(err, ErrUnauthorized) {
		t.Errorf("player staging DM action: err = %v, want ErrUnauthorized", err)
	}

	// 2. Player attempting to start a dm_only event.
	_, err = reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{
			Name: "propose_plan",
			Arguments: `{
				"summary": "Start secret ritual",
				"actions": [{"kind": "start_event", "params": {"event_key": "secret_ritual"}}]
			}`,
		},
	})
	if !errors.Is(err, ErrInvalidArguments) || !strings.Contains(err.Error(), "dm_only") {
		t.Errorf("player starting dm_only event: err = %v, want dm_only error", err)
	}

	// 3. Exceeding MaxPlanActions (6 actions).
	_, err = reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{
			Name: "propose_plan",
			Arguments: `{
				"summary": "Too many buys",
				"actions": [
					{"kind": "shop_buy", "params": {"item_key": "medkit"}},
					{"kind": "shop_buy", "params": {"item_key": "medkit"}},
					{"kind": "shop_buy", "params": {"item_key": "medkit"}},
					{"kind": "shop_buy", "params": {"item_key": "medkit"}},
					{"kind": "shop_buy", "params": {"item_key": "medkit"}},
					{"kind": "shop_buy", "params": {"item_key": "medkit"}}
				]
			}`,
		},
	})
	if !errors.Is(err, ErrInvalidArguments) || !strings.Contains(err.Error(), "too many actions") {
		t.Errorf("6 actions: err = %v, want too many actions", err)
	}

	if len(st.createdPlans) != 0 {
		t.Errorf("rejected propose_plan calls persisted %d plans, want 0", len(st.createdPlans))
	}
}

// TestProposePlanDryRunsCampaignPackMutations verifies that campaignpack
// mutations are validated via campaignpack.Parse + Pack.Marshal before
// persisting: invalid pack mutations return the exact validation error without
// persisting, while valid multi-step mutations persist with sha256 config_hash
// and PlanTTL expiry.
func TestProposePlanDryRunsCampaignPackMutations(t *testing.T) {
	st, campID, _ := newFixtureStore()
	fixedNow := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	reg := NewRegistry(st, func() time.Time { return fixedNow })
	dmCtx := ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        RoleDM,
		SessionID:   uuid.New(),
	}

	// Invalid: event references undefined persona_key -> must fail dry-run and NOT persist.
	_, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{
			Name: "propose_plan",
			Arguments: `{
				"summary": "Add broken event",
				"actions": [{
					"kind": "upsert_event",
					"params": {
						"key": "heist",
						"event": {"label": "Heist", "mode": "persona_thread", "persona_key": "nonexistent"}
					}
				}]
			}`,
		},
	})
	if !errors.Is(err, ErrInvalidArguments) || !strings.Contains(err.Error(), "nonexistent") {
		t.Fatalf("invalid pack mutation: err = %v, want nonexistent persona error", err)
	}
	if len(st.createdPlans) != 0 {
		t.Fatalf("invalid pack mutation persisted %d plans, want 0", len(st.createdPlans))
	}

	// Valid multi-step mutation: action 1 adds persona "fixer", action 2 adds
	// event referencing "fixer", action 3 edits prompts.
	out, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{
			Name: "propose_plan",
			Arguments: `{
				"summary": "Add Fixer persona, Heist event, and noir voice",
				"actions": [
					{
						"kind": "upsert_persona",
						"params": {
							"key": "fixer",
							"persona": {"name": "The Fixer", "instructions": "Keep it brief."}
						}
					},
					{
						"kind": "upsert_event",
						"params": {
							"key": "heist",
							"event": {"label": "Heist", "mode": "persona_thread", "persona_key": "fixer"}
						}
					},
					{
						"kind": "edit_prompts",
						"params": {"voice_style": "Crisp noir tone"}
					}
				]
			}`,
		},
	})
	if err != nil {
		t.Fatalf("valid pack mutation failed: %v", err)
	}
	if len(st.createdPlans) != 1 {
		t.Fatalf("created plans = %d, want 1", len(st.createdPlans))
	}
	plan := st.createdPlans[0]
	wantHash := ConfigHash(st.campaign.Config)
	if plan.ConfigHash != wantHash {
		t.Errorf("plan.ConfigHash = %q, want %q", plan.ConfigHash, wantHash)
	}
	if !plan.ExpiresAt.Equal(fixedNow.Add(PlanTTL)) {
		t.Errorf("plan.ExpiresAt = %v, want %v", plan.ExpiresAt, fixedNow.Add(PlanTTL))
	}
	if plan.Status != db.CopilotPlanStatusPending || plan.Role != string(RoleDM) {
		t.Errorf("unexpected plan status/role: %s / %s", plan.Status, plan.Role)
	}
	if !strings.Contains(out, plan.ID.String()) {
		t.Errorf("propose_plan output missing plan_id: %s", out)
	}
}

// TestExecuteTruncatesOversizedToolResults guards the MaxToolResultRunes cap so
// a massive campaign state cannot overflow the model's context window.
func TestExecuteTruncatesOversizedToolResults(t *testing.T) {
	st, campID, _ := newFixtureStore()
	// Add a huge world entity description exceeding MaxToolResultRunes.
	st.worldEntities = []db.WorldEntity{
		{
			ID:          uuid.New(),
			CampaignID:  campID,
			Kind:        db.KindNPC,
			Name:        "Giant Tome",
			Description: strings.Repeat("x", MaxToolResultRunes+2000),
		},
	}
	reg := NewRegistry(st, nil)
	dmCtx := ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        RoleDM,
		SessionID:   uuid.New(),
	}

	out, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "list_world_state", Arguments: "{}"},
	})
	if err != nil {
		t.Fatalf("list_world_state error: %v", err)
	}
	if got := utf8.RuneCountInString(out); got > MaxToolResultRunes {
		t.Errorf("tool output runes = %d, want <= %d", got, MaxToolResultRunes)
	}
	if !strings.HasSuffix(out, "...[truncated]") {
		t.Errorf("oversized tool output should end with truncation marker")
	}
}

// TestProposePlanValidPlayerActions verifies that valid player actions stage
// cleanly with the campaign's config_hash and PlanTTL expiry.
func TestProposePlanValidPlayerActions(t *testing.T) {
	st, campID, dropID := newFixtureStore()
	fixedNow := time.Date(2026, 12, 23, 19, 0, 0, 0, time.UTC)
	reg := NewRegistry(st, func() time.Time { return fixedNow })
	playerCtx := ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        RolePlayer,
		SessionID:   uuid.New(),
	}

	args := `{
		"summary": "Buy medkit, craft tonic, start patrol, open drop, opt in to whispers",
		"actions": [
			{"kind": "shop_buy", "params": {"item_key": "medkit", "quantity": 1}},
			{"kind": "shop_craft", "params": {"recipe_key": "tonic"}},
			{"kind": "start_event", "params": {"event_key": "patrol"}},
			{"kind": "claim_drop", "params": {"drop_id": "` + dropID.String() + `", "decision": "open"}},
			{"kind": "set_drop_opt_in", "params": {"opt_in_tag": "whispers", "enabled": true}}
		]
	}`
	out, err := reg.Execute(context.Background(), playerCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "propose_plan", Arguments: args},
	})
	if err != nil {
		t.Fatalf("valid player propose_plan error: %v", err)
	}
	if len(st.createdPlans) != 1 {
		t.Fatalf("createdPlans = %d, want 1", len(st.createdPlans))
	}
	if !strings.Contains(out, `"action_count":5`) {
		t.Errorf("unexpected propose_plan output: %s", out)
	}
}

// TestDMReadToolsAndCatalogFilter verifies get_campaign_config section
// selection, list_shop_catalog category filtering, and list_invites_and_events.
func TestDMReadToolsAndCatalogFilter(t *testing.T) {
	st, campID, _ := newFixtureStore()
	reg := NewRegistry(st, nil)
	dmCtx := ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        RoleDM,
		SessionID:   uuid.New(),
	}

	cfgOut, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "get_campaign_config", Arguments: `{"section":"personas"}`},
	})
	if err != nil {
		t.Fatalf("get_campaign_config error: %v", err)
	}
	if !strings.Contains(cfgOut, "The Broker") {
		t.Errorf("get_campaign_config(personas) missing broker: %s", cfgOut)
	}

	catOut, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "list_shop_catalog", Arguments: `{"category":"gear"}`},
	})
	if err != nil {
		t.Fatalf("list_shop_catalog error: %v", err)
	}
	if !strings.Contains(catOut, "medkit") || strings.Contains(catOut, "tonic") {
		t.Errorf("list_shop_catalog(gear) filter failed: %s", catOut)
	}

	invOut, err := reg.Execute(context.Background(), dmCtx, litellm.ToolCall{
		Function: litellm.ToolCallFunction{Name: "list_invites_and_events", Arguments: `{}`},
	})
	if err != nil {
		t.Fatalf("list_invites_and_events error: %v", err)
	}
	if !strings.Contains(invOut, "pending_invites") || !strings.Contains(invOut, "async_events") {
		t.Errorf("list_invites_and_events unexpected output: %s", invOut)
	}
}

// TestNewReadOnlyRegistryOmitsAndRejectsProposePlan ensures PR 2's read-only
// runtime neither exposes propose_plan in ToolsFor nor executes a hallucinated
// propose_plan call.
func TestNewReadOnlyRegistryOmitsAndRejectsProposePlan(t *testing.T) {
	st, campID, _ := newFixtureStore()
	reg := NewReadOnlyRegistry(st, nil)

	for _, role := range []Role{RoleDM, RolePlayer} {
		for _, tool := range reg.ToolsFor(role) {
			if tool.Function.Name == "propose_plan" {
				t.Fatalf("read-only registry exposed propose_plan for role %q", role)
			}
		}
		_, err := reg.Execute(context.Background(), ExecContext{
			CampaignID:  campID,
			GuildID:     "guild-1",
			ActorUserID: "user-1",
			Role:        role,
			SessionID:   uuid.New(),
		}, litellm.ToolCall{
			Function: litellm.ToolCallFunction{Name: "propose_plan", Arguments: `{"summary":"x","actions":[]}`},
		})
		if !errors.Is(err, ErrUnknownTool) {
			t.Fatalf("Execute(propose_plan) for role %q = %v, want ErrUnknownTool", role, err)
		}
	}
}

// TestProposePlanRoleScopedSchemaAndEnum guards that ToolsFor(role) emits a
// role-scoped JSON Schema enum of exact permitted action kinds and concise
// parameter docs so models never hallucinate action names or parameter shapes.
func TestProposePlanRoleScopedSchemaAndEnum(t *testing.T) {
	st, _, _ := newFixtureStore()
	reg := NewRegistry(st, nil)

	extractProposePlan := func(role Role) (string, []string) {
		t.Helper()
		for _, tl := range reg.ToolsFor(role) {
			if tl.Function.Name != "propose_plan" {
				continue
			}
			var schema struct {
				Properties struct {
					Actions struct {
						Items struct {
							Properties struct {
								Kind struct {
									Enum []string `json:"enum"`
								} `json:"kind"`
							} `json:"properties"`
						} `json:"items"`
					} `json:"actions"`
				} `json:"properties"`
			}
			if err := json.Unmarshal(tl.Function.Parameters, &schema); err != nil {
				t.Fatalf("unmarshal propose_plan schema for %q: %v", role, err)
			}
			return tl.Function.Description, schema.Properties.Actions.Items.Properties.Kind.Enum
		}
		t.Fatalf("propose_plan not found in ToolsFor(%q)", role)
		return "", nil
	}

	dmDesc, dmEnum := extractProposePlan(RoleDM)
	wantDM := AllowedActionsForRole(RoleDM)
	if len(wantDM) != 14 {
		t.Fatalf("AllowedActionsForRole(RoleDM) count = %d, want 14", len(wantDM))
	}
	if !slices.Equal(dmEnum, wantDM) {
		t.Errorf("DM propose_plan enum = %v, want %v", dmEnum, wantDM)
	}
	for _, snippet := range []string{"upsert_persona:{key,persona:{name,instructions,style?,appearance?,color?}}", "adjust_meter:{character_name? or character_id?,key,delta,label?,reason?}"} {
		if !strings.Contains(dmDesc, snippet) {
			t.Errorf("DM propose_plan description missing %q:\n%s", snippet, dmDesc)
		}
	}
	if strings.Contains(dmDesc, "shop_buy:") {
		t.Errorf("DM propose_plan description leaked player action docs:\n%s", dmDesc)
	}

	playerDesc, playerEnum := extractProposePlan(RolePlayer)
	wantPlayer := AllowedActionsForRole(RolePlayer)
	if len(wantPlayer) != 5 {
		t.Fatalf("AllowedActionsForRole(RolePlayer) count = %d, want 5", len(wantPlayer))
	}
	if !slices.Equal(playerEnum, wantPlayer) {
		t.Errorf("Player propose_plan enum = %v, want %v", playerEnum, wantPlayer)
	}
	for _, snippet := range []string{"shop_buy:{item_key,quantity?}", "claim_drop:{drop_id,decision:"} {
		if !strings.Contains(playerDesc, snippet) {
			t.Errorf("Player propose_plan description missing %q:\n%s", snippet, playerDesc)
		}
	}
	if strings.Contains(playerDesc, "upsert_persona:") {
		t.Errorf("Player propose_plan description leaked DM action docs:\n%s", playerDesc)
	}
}

// TestProposePlanUnknownKindListsAllowedKinds ensures rejected action kinds
// return ErrUnauthorized with the sorted allowed kinds for the caller's role.
func TestProposePlanUnknownKindListsAllowedKinds(t *testing.T) {
	st, campID, _ := newFixtureStore()
	reg := NewRegistry(st, nil)

	_, err := reg.Execute(context.Background(), ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        RoleDM,
		SessionID:   uuid.New(),
	}, litellm.ToolCall{
		Function: litellm.ToolCallFunction{
			Name:      "propose_plan",
			Arguments: `{"summary":"Create persona","actions":[{"kind":"create_persona","params":{}}]}`,
		},
	})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v, want ErrUnauthorized", err)
	}
	if !strings.Contains(err.Error(), "upsert_persona") || !strings.Contains(err.Error(), "adjust_meter") {
		t.Errorf("error should list allowed DM kinds, got: %v", err)
	}
}

// TestApplyConfigActionUpsertPersonaAppearance verifies upsert_persona accepts
// and persists appearance, preserves existing appearance when omitted on an
// update, and clears appearance when explicitly set to empty string.
func TestApplyConfigActionUpsertPersonaAppearance(t *testing.T) {
	pack := &campaignpack.Pack{}

	// 1. Create with appearance.
	_, err := ApplyConfigAction(pack, PlanAction{
		Kind: ActionUpsertPersona,
		Params: json.RawMessage(`{
			"key": "zev",
			"persona": {
				"name": "Zev (Borant PR Agent)",
				"instructions": "Be upbeat and corporate.",
				"style": "corporate",
				"appearance": "Small blue amphibious alien in a crisp suit."
			}
		}`),
	})
	if err != nil {
		t.Fatalf("create persona with appearance failed: %v", err)
	}
	if got := pack.Personas["zev"].Appearance; got != "Small blue amphibious alien in a crisp suit." {
		t.Fatalf("Appearance after create = %q, want saved appearance", got)
	}

	// 2. Update without appearance field -> must preserve existing appearance.
	_, err = ApplyConfigAction(pack, PlanAction{
		Kind: ActionUpsertPersona,
		Params: json.RawMessage(`{
			"key": "zev",
			"persona": {
				"name": "Zev (Borant PR Agent)",
				"instructions": "Be upbeat and slightly nervous."
			}
		}`),
	})
	if err != nil {
		t.Fatalf("update persona omitting appearance failed: %v", err)
	}
	if got := pack.Personas["zev"].Appearance; got != "Small blue amphibious alien in a crisp suit." {
		t.Errorf("Appearance after omitted update = %q, want preserved appearance", got)
	}

	// 3. Explicit empty string clears appearance.
	_, err = ApplyConfigAction(pack, PlanAction{
		Kind: ActionUpsertPersona,
		Params: json.RawMessage(`{
			"key": "zev",
			"persona": {
				"name": "Zev (Borant PR Agent)",
				"instructions": "Be upbeat.",
				"appearance": ""
			}
		}`),
	})
	if err != nil {
		t.Fatalf("update persona clearing appearance failed: %v", err)
	}
	if got := pack.Personas["zev"].Appearance; got != "" {
		t.Errorf("Appearance after explicit clear = %q, want empty", got)
	}
}

// TestGetMyOverviewProjectsPendingVTTMutations verifies that Player Concierge's
// get_my_overview tool overlays pending/dispatched outbox mutations onto the
// returned vtt_snapshot and surfaces vtt_pending_sync_count immediately.
func TestGetMyOverviewProjectsPendingVTTMutations(t *testing.T) {
	st, campID, _ := newFixtureStore()
	st.snapshots["player-1"] = &vtt.SheetSnapshot{
		CampaignID:      campID,
		ExternalActorID: "actor-aria",
		DiscordUserID:   "player-1",
		Name:            "Aria",
		Currencies:      map[string]int64{"credits": 100},
		Inventory:       []vtt.InventoryItem{{Name: "Ration", Quantity: 2}},
	}
	st.pendingOutbox = map[string][]vtt.Mutation{
		"actor-aria": {
			{
				CampaignID:      campID,
				ExternalActorID: "actor-aria",
				Kind:            vtt.MutationAdjustCurrency,
				CurrencyKey:     "credits",
				CurrencyDelta:   -40,
				Status:          vtt.StatusPending,
			},
			{
				CampaignID:      campID,
				ExternalActorID: "actor-aria",
				Kind:            vtt.MutationGrantItem,
				Payload:         map[string]any{"name": "Medkit", "quantity": 1},
				Status:          vtt.StatusDispatched,
			},
		},
	}

	reg := NewRegistry(st, nil)
	raw, err := reg.Execute(context.Background(), ExecContext{
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        RolePlayer,
	}, litellm.ToolCall{
		ID:   "call-1",
		Type: "function",
		Function: litellm.ToolCallFunction{
			Name:      "get_my_overview",
			Arguments: `{}`,
		},
	})
	if err != nil {
		t.Fatalf("get_my_overview failed: %v", err)
	}

	var resp struct {
		VTTSnapshot          *vtt.SheetSnapshot      `json:"vtt_snapshot"`
		VTTPendingSyncCount  int                     `json:"vtt_pending_sync_count"`
		VTTAvailableCurrency map[string]int64        `json:"vtt_available_currencies"`
		VTTPendingItemAdds   []vtt.PendingItemChange `json:"vtt_pending_item_additions"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal get_my_overview: %v", err)
	}
	if resp.VTTPendingSyncCount != 2 {
		t.Errorf("vtt_pending_sync_count = %d, want 2", resp.VTTPendingSyncCount)
	}
	if resp.VTTSnapshot == nil || resp.VTTSnapshot.Currencies["credits"] != 60 {
		t.Fatalf("projected credits = %v, want 60", resp.VTTSnapshot)
	}
	if resp.VTTAvailableCurrency["credits"] != 60 {
		t.Errorf("vtt_available_currencies[credits] = %d, want 60", resp.VTTAvailableCurrency["credits"])
	}
	if len(resp.VTTPendingItemAdds) != 1 || resp.VTTPendingItemAdds[0].Name != "Medkit" {
		t.Errorf("vtt_pending_item_additions = %+v, want Medkit", resp.VTTPendingItemAdds)
	}
	// Original stored snapshot must remain unmutated.
	if st.snapshots["player-1"].Currencies["credits"] != 100 {
		t.Errorf("stored snapshot was mutated: credits = %d, want 100", st.snapshots["player-1"].Currencies["credits"])
	}
}
