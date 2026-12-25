package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

type fakeCopilotPlanStore struct {
	plans    map[uuid.UUID]*db.CopilotPlan
	sessions map[uuid.UUID]*db.CopilotSession
	camp     *db.Campaign
	now      time.Time

	recordedTurns      []db.CopilotTurn
	lastReserveIdleTTL time.Duration
	updatedConfigs     []json.RawMessage
	syncFrontsCalls    int
	syncBroadcastCalls int
	upsertedClocks     []trackers.Clock
	tickCalls          []struct {
		key, idemKey string
		delta        int64
	}
	resetCalls          []struct{ key, idemKey string }
	meterCalls          []db.TrackerUpsertAdjustParams
	createdDrops        []db.SealedDrop
	deliveredDrops      []uuid.UUID
	deliveryFailedDrops []uuid.UUID
	claimedDrops        []uuid.UUID
	optInCalls          []struct {
		tag     string
		enabled bool
	}
	createdInvites []db.EventInvite
	catalogOrders  []db.CatalogOrderParams
	catalogSells   []db.CatalogSellParams
	catalogUses    []db.CatalogUseParams
	fronts         []db.WorldFront
	pcs            []db.PlayerCharacter
	dropsByID      map[uuid.UUID]*db.SealedDrop
	optIns         map[string]bool
	vttActors      []vtt.ActorWithLink
	upsertedLinks  []vtt.ActorLink
	deletedLinks   []string
	createdTokens  []struct {
		label     string
		tokenHash string
		token     vtt.BridgeToken
	}
	revokedTokens []uuid.UUID

	tickErr  error
	orderErr error
	sellErr  error
	useErr   error
}

func newFakeCopilotPlanStore(camp *db.Campaign, sess *db.CopilotSession, plan *db.CopilotPlan) *fakeCopilotPlanStore {
	s := &fakeCopilotPlanStore{
		plans:     make(map[uuid.UUID]*db.CopilotPlan),
		sessions:  make(map[uuid.UUID]*db.CopilotSession),
		dropsByID: make(map[uuid.UUID]*db.SealedDrop),
		optIns:    make(map[string]bool),
		camp:      camp,
		now:       time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
	}
	if sess != nil {
		cp := *sess
		s.sessions[cp.ID] = &cp
	}
	if plan != nil {
		cp := *plan
		s.plans[cp.ID] = &cp
	}
	return s
}

func (f *fakeCopilotPlanStore) GetCopilotPlan(_ context.Context, id uuid.UUID) (*db.CopilotPlan, error) {
	p, ok := f.plans[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := *p
	return &cp, nil
}

func (f *fakeCopilotPlanStore) GetCopilotSession(_ context.Context, id uuid.UUID) (*db.CopilotSession, error) {
	s, ok := f.sessions[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (f *fakeCopilotPlanStore) CancelCopilotPlan(_ context.Context, planID uuid.UUID, decidedBy string) (bool, error) {
	p, ok := f.plans[planID]
	if !ok || p.Status != db.CopilotPlanStatusPending {
		return false, nil
	}
	p.Status = db.CopilotPlanStatusCancelled
	p.DecidedBy = decidedBy
	return true, nil
}

func (f *fakeCopilotPlanStore) ClaimCopilotPlanForExecution(_ context.Context, planID uuid.UUID, decidedBy string) (*db.CopilotPlan, bool, error) {
	p, ok := f.plans[planID]
	if !ok || p.Status != db.CopilotPlanStatusPending || !p.ExpiresAt.After(f.now) {
		return nil, false, nil
	}
	p.Status = db.CopilotPlanStatusExecuting
	p.DecidedBy = decidedBy
	cp := *p
	return &cp, true, nil
}

func (f *fakeCopilotPlanStore) CompleteCopilotPlan(_ context.Context, planID uuid.UUID, status string, result json.RawMessage) error {
	p, ok := f.plans[planID]
	if !ok || p.Status != db.CopilotPlanStatusExecuting {
		return db.ErrNotFound
	}
	p.Status = status
	p.Result = result
	return nil
}

func (f *fakeCopilotPlanStore) ReserveCopilotTurn(_ context.Context, sessionID uuid.UUID, idleTTL time.Duration) (*db.CopilotSession, int, bool, error) {
	s, ok := f.sessions[sessionID]
	if !ok {
		return nil, 0, false, db.ErrNotFound
	}
	f.lastReserveIdleTTL = idleTTL
	s.TurnSeq++
	cp := *s
	return &cp, s.TurnSeq, false, nil
}

func (f *fakeCopilotPlanStore) RecordCopilotTurn(_ context.Context, turn db.CopilotTurn) error {
	f.recordedTurns = append(f.recordedTurns, turn)
	return nil
}

func (f *fakeCopilotPlanStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	if f.camp == nil || f.camp.ID != id {
		return nil, db.ErrNotFound
	}
	cp := *f.camp
	return &cp, nil
}

func (f *fakeCopilotPlanStore) UpdateCampaignConfig(_ context.Context, _ uuid.UUID, raw json.RawMessage) error {
	cp := append(json.RawMessage(nil), raw...)
	f.updatedConfigs = append(f.updatedConfigs, cp)
	f.camp.Config = cp
	return nil
}

func (f *fakeCopilotPlanStore) SyncPackFronts(_ context.Context, _ uuid.UUID, _ *campaignpack.Pack, _ time.Time) (int, error) {
	f.syncFrontsCalls++
	return 1, nil
}

func (f *fakeCopilotPlanStore) SyncBroadcastSchedule(_ context.Context, _ uuid.UUID, _ *campaignpack.Pack, _ time.Time) error {
	f.syncBroadcastCalls++
	return nil
}

func (f *fakeCopilotPlanStore) UpsertClock(_ context.Context, c trackers.Clock) (*trackers.Clock, error) {
	f.upsertedClocks = append(f.upsertedClocks, c)
	cp := c
	return &cp, nil
}

func (f *fakeCopilotPlanStore) TickClock(_ context.Context, _ uuid.UUID, key string, delta int64, _, _, _, idemKey string) (*trackers.Clock, *trackers.LedgerEntry, error) {
	f.tickCalls = append(f.tickCalls, struct {
		key, idemKey string
		delta        int64
	}{key: key, idemKey: idemKey, delta: delta})
	if f.tickErr != nil {
		return nil, nil, f.tickErr
	}
	return &trackers.Clock{Key: key, Label: "City Heat", CurrentValue: 4, MaxValue: 6}, nil, nil
}

func (f *fakeCopilotPlanStore) ResetClock(_ context.Context, _ uuid.UUID, key string, _, _, _, idemKey string) (*trackers.Clock, *trackers.LedgerEntry, error) {
	f.resetCalls = append(f.resetCalls, struct{ key, idemKey string }{key: key, idemKey: idemKey})
	return &trackers.Clock{Key: key, Label: "City Heat", CurrentValue: 0, MaxValue: 6}, nil, nil
}

func (f *fakeCopilotPlanStore) UpsertAndAdjustCharacterTracker(_ context.Context, p db.TrackerUpsertAdjustParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	f.meterCalls = append(f.meterCalls, p)
	label := p.Label
	if label == "" {
		label = p.Key
	}
	return &trackers.CharacterTracker{Key: p.Key, Label: label, Value: p.Delta}, nil, nil
}

func (f *fakeCopilotPlanStore) ListPCs(_ context.Context, _ uuid.UUID) ([]db.PlayerCharacter, error) {
	return f.pcs, nil
}

func (f *fakeCopilotPlanStore) GetPCByName(_ context.Context, _ uuid.UUID, name string) (*db.PlayerCharacter, error) {
	for _, pc := range f.pcs {
		if strings.EqualFold(pc.Name, name) {
			cp := pc
			return &cp, nil
		}
	}
	return nil, db.ErrNotFound
}

func (f *fakeCopilotPlanStore) GetCharacterSnapshotByUser(_ context.Context, _ uuid.UUID, _ string) (*vtt.SheetSnapshot, error) {
	return &vtt.SheetSnapshot{ExternalActorID: "actor-1"}, nil
}

func (f *fakeCopilotPlanStore) ListVTTActorsWithLinks(_ context.Context, _ uuid.UUID) ([]vtt.ActorWithLink, error) {
	return f.vttActors, nil
}

func (f *fakeCopilotPlanStore) UpsertVTTActorLink(_ context.Context, link vtt.ActorLink) (*vtt.ActorLink, error) {
	f.upsertedLinks = append(f.upsertedLinks, link)
	cp := link
	return &cp, nil
}

func (f *fakeCopilotPlanStore) DeleteVTTActorLink(_ context.Context, _ uuid.UUID, externalActorID string) error {
	f.deletedLinks = append(f.deletedLinks, externalActorID)
	return nil
}

func (f *fakeCopilotPlanStore) CreateBridgeToken(_ context.Context, campaignID uuid.UUID, label, tokenHash string) (*vtt.BridgeToken, error) {
	tok := vtt.BridgeToken{
		ID:         uuid.New(),
		CampaignID: campaignID,
		Label:      label,
		TokenHash:  tokenHash,
		CreatedAt:  f.now,
	}
	f.createdTokens = append(f.createdTokens, struct {
		label     string
		tokenHash string
		token     vtt.BridgeToken
	}{label: label, tokenHash: tokenHash, token: tok})
	return &tok, nil
}

func (f *fakeCopilotPlanStore) RevokeBridgeToken(_ context.Context, _ uuid.UUID, tokenID uuid.UUID) error {
	f.revokedTokens = append(f.revokedTokens, tokenID)
	return nil
}

func (f *fakeCopilotPlanStore) CreateSealedDrop(_ context.Context, d db.SealedDrop) (*db.SealedDrop, bool, error) {
	if d.ID == uuid.Nil {
		d.ID = uuid.New()
	}
	f.createdDrops = append(f.createdDrops, d)
	cp := d
	return &cp, true, nil
}

func (f *fakeCopilotPlanStore) MarkDropDelivered(_ context.Context, dropID uuid.UUID) error {
	f.deliveredDrops = append(f.deliveredDrops, dropID)
	return nil
}

func (f *fakeCopilotPlanStore) MarkDropDeliveryFailed(_ context.Context, dropID uuid.UUID, _ string) error {
	f.deliveryFailedDrops = append(f.deliveryFailedDrops, dropID)
	return nil
}

func (f *fakeCopilotPlanStore) IsPlayerOptedIn(_ context.Context, _ uuid.UUID, userID, tag string) (bool, error) {
	return f.optIns[userID+":"+tag], nil
}

func (f *fakeCopilotPlanStore) FindPlayerCharacterByUser(_ context.Context, _ uuid.UUID, userID string) (*uuid.UUID, error) {
	for _, pc := range f.pcs {
		if pc.DiscordUserID == userID {
			id := pc.ID
			return &id, nil
		}
	}
	return nil, nil
}

func (f *fakeCopilotPlanStore) GetSealedDrop(_ context.Context, dropID uuid.UUID) (*db.SealedDrop, error) {
	d, ok := f.dropsByID[dropID]
	if !ok {
		return nil, drops.ErrNotFound
	}
	cp := *d
	return &cp, nil
}

func (f *fakeCopilotPlanStore) ClaimSealedDrop(_ context.Context, dropID uuid.UUID, _ string, targetStatus drops.Status, _, _ string) (*db.SealedDrop, bool, error) {
	d, ok := f.dropsByID[dropID]
	if !ok {
		return nil, false, drops.ErrNotFound
	}
	if !drops.IsClaimableStatus(d.Status) {
		cp := *d
		return &cp, false, nil
	}
	d.Status = targetStatus
	f.claimedDrops = append(f.claimedDrops, dropID)
	cp := *d
	return &cp, true, nil
}

func (f *fakeCopilotPlanStore) SetPlayerDropOptIn(_ context.Context, _ uuid.UUID, userID, tag string, enabled bool) (*db.PlayerDropOptIn, error) {
	f.optIns[userID+":"+tag] = enabled
	f.optInCalls = append(f.optInCalls, struct {
		tag     string
		enabled bool
	}{tag: tag, enabled: enabled})
	return &db.PlayerDropOptIn{OptInTag: tag, Enabled: enabled}, nil
}

func (f *fakeCopilotPlanStore) CreateEventInvite(_ context.Context, inv db.EventInvite) (*db.EventInvite, bool, error) {
	if inv.ID == uuid.Nil {
		inv.ID = uuid.New()
	}
	f.createdInvites = append(f.createdInvites, inv)
	cp := inv
	return &cp, true, nil
}

func (f *fakeCopilotPlanStore) TransitionEventInviteStatus(_ context.Context, id uuid.UUID, _, toStatus, _ string, _ *uuid.UUID) (*db.EventInvite, bool, error) {
	return &db.EventInvite{ID: id, Status: toStatus}, true, nil
}

func (f *fakeCopilotPlanStore) AllocateManualWorldTick(_ context.Context, _ uuid.UUID, _ string) ([]db.WorldFront, error) {
	return f.fronts, nil
}

func (f *fakeCopilotPlanStore) AllocateManualBroadcastWindow(_ context.Context, _ uuid.UUID) (*db.BroadcastSchedule, error) {
	return &db.BroadcastSchedule{LastWindowEpoch: 7}, nil
}

func (f *fakeCopilotPlanStore) ExecuteCatalogOrder(_ context.Context, p db.CatalogOrderParams) (*db.CatalogOrder, bool, error) {
	f.catalogOrders = append(f.catalogOrders, p)
	if f.orderErr != nil {
		return nil, false, f.orderErr
	}
	return &db.CatalogOrder{
		ID:        uuid.New(),
		OrderKind: p.OrderKind,
		ItemKey:   p.ItemKey,
		ItemName:  p.ItemName,
		Quantity:  p.OutputQuantity,
	}, true, nil
}

func (f *fakeCopilotPlanStore) ExecuteCatalogSell(_ context.Context, p db.CatalogSellParams) (*db.CatalogOrder, bool, error) {
	f.catalogSells = append(f.catalogSells, p)
	if f.sellErr != nil {
		return nil, false, f.sellErr
	}
	return &db.CatalogOrder{
		ID:           uuid.New(),
		OrderKind:    catalog.OrderKindSell,
		ItemKey:      p.ItemKey,
		ItemName:     p.ItemName,
		Quantity:     p.Quantity,
		CurrencyKey:  p.CurrencyKey,
		CurrencyCost: p.UnitSellPrice * int64(p.Quantity),
		Status:       "completed",
	}, true, nil
}

func (f *fakeCopilotPlanStore) ExecuteCatalogUse(_ context.Context, p db.CatalogUseParams) (*db.CatalogOrder, bool, error) {
	f.catalogUses = append(f.catalogUses, p)
	if f.useErr != nil {
		return nil, false, f.useErr
	}
	return &db.CatalogOrder{
		ID:        uuid.New(),
		OrderKind: catalog.OrderKindUse,
		ItemKey:   p.ItemKey,
		ItemName:  p.ItemName,
		Quantity:  p.Quantity,
		Status:    "completed",
	}, true, nil
}

type fakePlanQueue struct {
	enqueued []struct {
		jobType queue.JobType
		payload any
	}
}

func (f *fakePlanQueue) Enqueue(_ context.Context, jobType queue.JobType, payload any) error {
	f.enqueued = append(f.enqueued, struct {
		jobType queue.JobType
		payload any
	}{jobType: jobType, payload: payload})
	return nil
}

func mustMarshalActions(t *testing.T, actions []copilot.PlanAction) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(actions)
	if err != nil {
		t.Fatalf("marshal actions: %v", err)
	}
	return b
}

// TestCopilotPlanAuthorizationAndScopingGuards verifies that wrong-user,
// cross-channel, cross-guild, disallowed-guild, and revoked Manage Server (for
// RoleDM) clicks are rejected ephemerally with zero state mutations.
func TestCopilotPlanAuthorizationAndScopingGuards(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Test", Config: json.RawMessage(`{}`)}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "dm-1", Role: db.CopilotRoleDM, Status: db.CopilotSessionActive}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Tick heat clock",
		Actions:     mustMarshalActions(t, []copilot.PlanAction{{Kind: copilot.ActionTickClock, Params: json.RawMessage(`{"key":"heat","delta":1}`)}}),
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	deps := copilotPlanDeps{
		store:       st,
		allowsGuild: func(gid string) bool { return gid == "guild-1" },
		now:         func() time.Time { return st.now },
	}

	cases := []struct {
		name    string
		req     copilotPlanClickReq
		wantSub string
	}{
		{
			name:    "wrong_user",
			req:     copilotPlanClickReq{PlanID: planID, ActorUserID: "intruder-2", ChannelID: "thread-1", GuildID: "guild-1", CanManageGuild: true},
			wantSub: "Only the user who requested this plan",
		},
		{
			name:    "wrong_channel",
			req:     copilotPlanClickReq{PlanID: planID, ActorUserID: "dm-1", ChannelID: "other-thread", GuildID: "guild-1", CanManageGuild: true},
			wantSub: "copilot session channel",
		},
		{
			name:    "wrong_guild",
			req:     copilotPlanClickReq{PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-1", GuildID: "other-guild", CanManageGuild: true},
			wantSub: "copilot session channel",
		},
		{
			name:    "dm_manage_server_revoked",
			req:     copilotPlanClickReq{PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-1", GuildID: "guild-1", CanManageGuild: false},
			wantSub: "Manage Server",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := approveCopilotPlanCore(context.Background(), deps, tc.req)
			if !strings.Contains(res.ephemeralErr, tc.wantSub) || res.cardEmbed != nil {
				t.Fatalf("approve = %+v, want ephemeral containing %q", res, tc.wantSub)
			}
			cres := cancelCopilotPlanCore(context.Background(), deps, tc.req)
			if !strings.Contains(cres.ephemeralErr, tc.wantSub) || cres.cardEmbed != nil {
				t.Fatalf("cancel = %+v, want ephemeral containing %q", cres, tc.wantSub)
			}
		})
	}

	// Disallowed guild rejected.
	deniedDeps := deps
	deniedDeps.allowsGuild = func(string) bool { return false }
	res := approveCopilotPlanCore(context.Background(), deniedDeps, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-1", GuildID: "guild-1", CanManageGuild: true,
	})
	if !strings.Contains(res.ephemeralErr, "not configured for this server") {
		t.Fatalf("disallowed guild approve = %+v, want not configured", res)
	}

	if st.plans[planID].Status != db.CopilotPlanStatusPending || len(st.tickCalls) != 0 {
		t.Fatalf("unauthorized attempts mutated plan status=%q ticks=%d", st.plans[planID].Status, len(st.tickCalls))
	}
}

// TestCopilotPlanCancelAndDoubleCancel verifies cancellation updates the card
// to slate, records a compact system_receipt turn with idleTTL=0, and rejects
// a second cancel attempt cleanly.
func TestCopilotPlanCancelAndDoubleCancel(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Test", Config: json.RawMessage(`{}`)}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "player-1", Role: db.CopilotRolePlayer, Status: db.CopilotSessionActive, TurnSeq: 2}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        db.CopilotRolePlayer,
		Summary:     "Buy healing potion",
		Actions:     mustMarshalActions(t, []copilot.PlanAction{{Kind: copilot.ActionShopBuy, Params: json.RawMessage(`{"item_key":"potion"}`)}}),
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	deps := copilotPlanDeps{store: st, now: func() time.Time { return st.now }}
	req := copilotPlanClickReq{PlanID: planID, ActorUserID: "player-1", ChannelID: "thread-1", GuildID: "guild-1"}

	res := cancelCopilotPlanCore(context.Background(), deps, req)
	if res.ephemeralErr != "" || res.cardEmbed == nil {
		t.Fatalf("cancel failed: %+v", res)
	}
	if res.cardEmbed.Color != colorSlate || res.cardEmbed.Title != "❌ Plan Cancelled" {
		t.Errorf("cancel embed = %+v, want slate ❌ Plan Cancelled", res.cardEmbed)
	}
	if st.plans[planID].Status != db.CopilotPlanStatusCancelled {
		t.Errorf("plan status = %q, want cancelled", st.plans[planID].Status)
	}
	if st.lastReserveIdleTTL != 0 {
		t.Errorf("receipt ReserveCopilotTurn idleTTL = %v, want 0", st.lastReserveIdleTTL)
	}
	if len(st.recordedTurns) != 1 || st.recordedTurns[0].Role != db.CopilotTurnRoleSystemReceipt || st.recordedTurns[0].TurnSeq != 3 {
		t.Fatalf("unexpected recorded receipt turns: %+v", st.recordedTurns)
	}
	if !strings.Contains(st.recordedTurns[0].Content, "[Plan cancelled: Buy healing potion]") {
		t.Errorf("receipt content = %q", st.recordedTurns[0].Content)
	}

	// Second cancel rejected ephemerally.
	res2 := cancelCopilotPlanCore(context.Background(), deps, req)
	if !strings.Contains(res2.ephemeralErr, "already been handled or expired") || res2.cardEmbed != nil {
		t.Fatalf("second cancel = %+v, want already handled", res2)
	}
}

// TestCopilotPlanDoubleClickIdempotencyAndExpiry guards against duplicate
// approval clicks and expired plans executing any action.
func TestCopilotPlanDoubleClickIdempotencyAndExpiry(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	expiredID := uuid.New()
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Test", Config: json.RawMessage(`{}`)}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "dm-1", Role: db.CopilotRoleDM, Status: db.CopilotSessionActive}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Tick heat",
		Actions:     mustMarshalActions(t, []copilot.PlanAction{{Kind: copilot.ActionTickClock, Params: json.RawMessage(`{"key":"heat","delta":1}`)}}),
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	st.plans[expiredID] = &db.CopilotPlan{
		ID:          expiredID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Expired plan",
		Actions:     plan.Actions,
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   st.now.Add(-1 * time.Minute),
	}
	deps := copilotPlanDeps{store: st, now: func() time.Time { return st.now }}

	// Expired plan is rejected without executing.
	expRes := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: expiredID, ActorUserID: "dm-1", ChannelID: "thread-1", GuildID: "guild-1", CanManageGuild: true,
	})
	if !strings.Contains(expRes.ephemeralErr, "already been handled or expired") {
		t.Fatalf("expired plan approve = %+v, want expired rejection", expRes)
	}
	if len(st.tickCalls) != 0 {
		t.Fatalf("expired plan executed %d ticks, want 0", len(st.tickCalls))
	}

	// First approve succeeds; second click is rejected ephemerally with zero duplicate execution.
	req := copilotPlanClickReq{PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-1", GuildID: "guild-1", CanManageGuild: true}
	first := approveCopilotPlanCore(context.Background(), deps, req)
	if first.ephemeralErr != "" || first.cardEmbed == nil || first.cardEmbed.Color != colorGreen {
		t.Fatalf("first approve failed: %+v", first)
	}
	second := approveCopilotPlanCore(context.Background(), deps, req)
	if !strings.Contains(second.ephemeralErr, "already been handled or expired") || second.cardEmbed != nil {
		t.Fatalf("second approve = %+v, want already handled rejection", second)
	}
	if len(st.tickCalls) != 1 {
		t.Fatalf("tickCalls = %d, want 1 (no double execution)", len(st.tickCalls))
	}
}

// TestCopilotPlanStaleConfigHashAbortsCleanly verifies that if the campaign
// pack changed between propose_plan and Approve & Run, the plan is marked
// failed, zero mutations run, and the card updates to crimson abort notice.
func TestCopilotPlanStaleConfigHashAbortsCleanly(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	oldCfg := json.RawMessage(`{"modules":{"catalog":false}}`)
	newCfg := json.RawMessage(`{"modules":{"catalog":true}}`)
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Test", Config: newCfg}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "dm-1", Role: db.CopilotRoleDM, Status: db.CopilotSessionActive}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Enable broadcasts",
		ConfigHash:  copilot.ConfigHash(oldCfg),
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionToggleModule, Params: json.RawMessage(`{"module":"broadcasts","enabled":true}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	deps := copilotPlanDeps{store: st, now: func() time.Time { return st.now }}

	res := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-1", GuildID: "guild-1", CanManageGuild: true,
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil {
		t.Fatalf("stale config hash approve = %+v, want crimson abort card", res)
	}
	if res.cardEmbed.Color != colorCrimson || res.cardEmbed.Title != "⚠️ Plan Aborted" {
		t.Errorf("abort embed = %+v, want crimson ⚠️ Plan Aborted", res.cardEmbed)
	}
	if !strings.Contains(res.cardEmbed.Description, "Campaign config changed since this plan was proposed") {
		t.Errorf("abort description = %q", res.cardEmbed.Description)
	}
	if st.plans[planID].Status != db.CopilotPlanStatusFailed {
		t.Errorf("plan status = %q, want failed", st.plans[planID].Status)
	}
	if len(st.updatedConfigs) != 0 {
		t.Errorf("updatedConfigs = %d, want 0", len(st.updatedConfigs))
	}
}

// TestCopilotPlanDMConfigAndDomainExecution verifies a multi-step DM plan
// combining campaign-config batch mutations and operational domain actions
// executes in order with deterministic copilot:<planID>:<idx> idempotency keys,
// syncs broadcast schedule, marks the plan executed, and writes a compact
// system_receipt turn.
func TestCopilotPlanDMConfigAndDomainExecution(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	pcID := uuid.New()
	initialCfg := json.RawMessage(`{
		"modules":{"events":true,"broadcasts":true},
		"channels":{"downtime_channel_id":"100000000000000001","broadcast_channel_id":"100000000000000002"},
		"fronts":{"syndicate":{"name":"Syndicate","goal":"Take over docks","schedule_interval_hours":24}}
	}`)
	if _, err := campaignpack.Parse(initialCfg); err != nil {
		t.Fatalf("invalid test fixture initialCfg: %v", err)
	}
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Neon Rim", Config: initialCfg}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-dm", UserID: "dm-1", Role: db.CopilotRoleDM, Status: db.CopilotSessionActive}
	actions := []copilot.PlanAction{
		{
			Kind:   copilot.ActionUpsertPersona,
			Params: json.RawMessage(`{"key":"fixer","persona":{"name":"Vex","style":"Sharp","instructions":"Offer jobs."}}`),
		},
		{
			Kind:   copilot.ActionToggleModule,
			Params: json.RawMessage(`{"module":"catalog","enabled":true}`),
		},
		{
			Kind:   copilot.ActionSetClock,
			Params: json.RawMessage(`{"key":"heat","label":"City Heat","max_value":6}`),
		},
		{
			Kind:   copilot.ActionAdjustMeter,
			Params: json.RawMessage(`{"character_name":"Kael","key":"downtime","delta":2,"reason":"bonus"}`),
		},
		{
			Kind:   copilot.ActionTriggerWorldTick,
			Params: json.RawMessage(`{"front_key":"syndicate"}`),
		},
	}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Add fixer persona, enable catalog, set heat clock, grant downtime, and tick syndicate",
		ConfigHash:  copilot.ConfigHash(initialCfg),
		Actions:     mustMarshalActions(t, actions),
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	st.pcs = []db.PlayerCharacter{{ID: pcID, Name: "Kael", DiscordUserID: "player-1"}}
	st.fronts = []db.WorldFront{{ID: uuid.New(), Key: "syndicate", LastTickEpoch: 3}}
	q := &fakePlanQueue{}
	deps := copilotPlanDeps{store: st, queue: q, now: func() time.Time { return st.now }}

	res := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-dm", GuildID: "guild-1", CanManageGuild: true,
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil {
		t.Fatalf("DM plan approve failed: %+v", res)
	}
	if res.cardEmbed.Color != colorGreen || res.cardEmbed.Title != "✅ Plan Executed" {
		t.Errorf("embed = %+v, want green ✅ Plan Executed", res.cardEmbed)
	}
	if st.plans[planID].Status != db.CopilotPlanStatusExecuted {
		t.Errorf("plan status = %q, want executed", st.plans[planID].Status)
	}
	// Config batch (steps 0 and 1) persisted in one UpdateCampaignConfig + SyncPackFronts + SyncBroadcastSchedule.
	if len(st.updatedConfigs) != 1 || st.syncFrontsCalls < 1 || st.syncBroadcastCalls != 1 {
		t.Errorf("config syncs: updates=%d fronts=%d broadcasts=%d", len(st.updatedConfigs), st.syncFrontsCalls, st.syncBroadcastCalls)
	}
	if len(st.upsertedClocks) != 1 || st.upsertedClocks[0].Key != "heat" {
		t.Errorf("upsertedClocks = %+v", st.upsertedClocks)
	}
	if len(st.meterCalls) != 1 || st.meterCalls[0].IdempotencyKey != "copilot:"+planID.String()+":3" {
		t.Errorf("meterCalls = %+v, want deterministic idempotency key for step 3", st.meterCalls)
	}
	if len(q.enqueued) != 1 || q.enqueued[0].jobType != queue.JobWorldTick {
		t.Errorf("enqueued = %+v, want 1 JobWorldTick", q.enqueued)
	}
	if len(st.recordedTurns) != 1 || utf8.RuneCountInString(st.recordedTurns[0].Content) > maxCopilotReceiptRunes {
		t.Errorf("recorded receipt = %+v, want 1 turn <= %d runes", st.recordedTurns, maxCopilotReceiptRunes)
	}
}

// TestCopilotPlanPlayerExecution verifies player actions (shop_buy, shop_craft,
// start_event, claim_drop, set_drop_opt_in) execute with actor scoping and
// deterministic idempotency keys, and that a dm_only start_event is rejected.
func TestCopilotPlanPlayerExecution(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	dropID := uuid.New()
	cfg := json.RawMessage(`{
		"modules":{"catalog":true,"events":true},
		"personas":{"broker":{"name":"Broker","style":"Terse","instructions":"Deal in gear."}},
		"catalog":{
			"items":{"stim":{"name":"Stimpack","price":25,"currency_key":"gp","vtt_item_ref":"item-stim"}},
			"recipes":{"salve":{"name":"Field Salve","output_item_ref":"item-salve"}}
		},
		"events":{
			"market":{"label":"Black Market","mode":"persona_thread","access":"player","persona_key":"broker"}
		}
	}`)
	if _, err := campaignpack.Parse(cfg); err != nil {
		t.Fatalf("invalid test fixture cfg: %v", err)
	}
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Neon Rim", Config: cfg}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-p1", UserID: "player-1", Role: db.CopilotRolePlayer, Status: db.CopilotSessionActive}
	actions := []copilot.PlanAction{
		{Kind: copilot.ActionShopBuy, Params: json.RawMessage(`{"item_key":"stim","quantity":2}`)},
		{Kind: copilot.ActionShopCraft, Params: json.RawMessage(`{"recipe_key":"salve"}`)},
		{Kind: copilot.ActionStartEvent, Params: json.RawMessage(`{"event_key":"market","note":"Looking for optics"}`)},
		{Kind: copilot.ActionClaimDrop, Params: json.RawMessage(`{"drop_id":"` + dropID.String() + `","decision":"open"}`)},
		{Kind: copilot.ActionSetDropOptIn, Params: json.RawMessage(`{"opt_in_tag":"spoilers","enabled":true}`)},
	}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        db.CopilotRolePlayer,
		Summary:     "Buy 2 stims, craft salve, visit market, open drop, opt in",
		Actions:     mustMarshalActions(t, actions),
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	st.dropsByID[dropID] = &db.SealedDrop{
		ID:              dropID,
		CampaignID:      campID,
		RecipientUserID: "player-1",
		Kind:            drops.KindMessage,
		Title:           "Encrypted Note",
		Status:          drops.StatusDelivered,
		RevealPayload:   drops.RevealPayload{RevealText: "Meet at Pier 9 at midnight."},
	}

	var launchedEvents []string
	var dmReceipts int
	deps := copilotPlanDeps{
		store: st,
		now:   func() time.Time { return st.now },
		sendDropReceiptDM: func(_ context.Context, _ string, _ *db.SealedDrop, _ discord.Embed) {
			dmReceipts++
		},
		launchAsyncEvent: func(_ context.Context, _, _, idemKey string, _ *db.Campaign, _ *campaignpack.Pack, typeKey string, _ campaignpack.EventTypeSpec, _ string, target eventStartTarget) (*db.AsyncEvent, string, bool, string, error) {
			launchedEvents = append(launchedEvents, typeKey+":"+target.userID+":"+idemKey)
			return &db.AsyncEvent{ID: uuid.New()}, "thread-evt", true, "", nil
		},
	}

	res := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "player-1", ActorDisplayName: "Kael", ChannelID: "thread-p1", GuildID: "guild-1",
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil {
		t.Fatalf("player plan approve failed: %+v", res)
	}
	if res.cardEmbed.Color != colorGreen || res.cardEmbed.Title != "✅ Plan Executed" {
		t.Fatalf("embed = %+v, want green ✅ Plan Executed", res.cardEmbed)
	}
	// 2 shop_buy orders + 1 shop_craft order = 3 ExecuteCatalogOrder calls.
	if len(st.catalogOrders) != 3 {
		t.Fatalf("catalogOrders = %d, want 3", len(st.catalogOrders))
	}
	if st.catalogOrders[0].IdempotencyKey != "copilot:"+planID.String()+":0" ||
		st.catalogOrders[1].IdempotencyKey != "copilot:"+planID.String()+":0:1" ||
		st.catalogOrders[2].IdempotencyKey != "copilot:"+planID.String()+":1" {
		t.Errorf("unexpected catalog idempotency keys: %+v", st.catalogOrders)
	}
	if len(launchedEvents) != 1 || launchedEvents[0] != "market:player-1:copilot:"+planID.String()+":2" {
		t.Errorf("launchedEvents = %+v", launchedEvents)
	}
	if len(st.claimedDrops) != 1 || st.claimedDrops[0] != dropID || dmReceipts != 1 {
		t.Errorf("claimedDrops=%+v dmReceipts=%d", st.claimedDrops, dmReceipts)
	}
	if !strings.Contains(res.cardEmbed.Description, "Purchased 2x **Stimpack**") || strings.Contains(res.cardEmbed.Description, "(`stim`)") {
		t.Errorf("shop_buy receipt should omit raw slug, got:\n%s", res.cardEmbed.Description)
	}
	if !strings.Contains(res.cardEmbed.Description, "Crafted **Field Salve**") || strings.Contains(res.cardEmbed.Description, "(`salve`)") {
		t.Errorf("shop_craft receipt should omit raw slug, got:\n%s", res.cardEmbed.Description)
	}
	if !strings.Contains(res.cardEmbed.Description, "Meet at Pier 9 at midnight.") {
		t.Errorf("receipt missing revealed drop text:\n%s", res.cardEmbed.Description)
	}
	if len(st.optInCalls) != 1 || st.optInCalls[0].tag != "spoilers" || !st.optInCalls[0].enabled {
		t.Errorf("optInCalls = %+v", st.optInCalls)
	}
}

// TestCopilotPlanPartialFailureStopsOnFirstError verifies that when step 2 of 3
// fails, step 1's receipt is preserved, step 2 records the error, step 3 never
// runs, the plan transitions to failed, and the card turns crimson.
func TestCopilotPlanPartialFailureStopsOnFirstError(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Test", Config: json.RawMessage(`{}`)}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "dm-1", Role: db.CopilotRoleDM, Status: db.CopilotSessionActive}
	actions := []copilot.PlanAction{
		{Kind: copilot.ActionSetClock, Params: json.RawMessage(`{"key":"heat","label":"City Heat","max_value":6}`)},
		{Kind: copilot.ActionTickClock, Params: json.RawMessage(`{"key":"heat","delta":99}`)},
		{Kind: copilot.ActionResetClock, Params: json.RawMessage(`{"key":"heat"}`)},
	}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Set, tick, and reset heat",
		Actions:     mustMarshalActions(t, actions),
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	st.tickErr = errors.New("exceeds hard cap")
	deps := copilotPlanDeps{store: st, now: func() time.Time { return st.now }}

	res := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-1", GuildID: "guild-1", CanManageGuild: true,
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil {
		t.Fatalf("partial failure approve = %+v", res)
	}
	if res.cardEmbed.Color != colorCrimson || res.cardEmbed.Title != "⚠️ Plan Partially Failed" {
		t.Errorf("embed = %+v, want crimson ⚠️ Plan Partially Failed", res.cardEmbed)
	}
	if !strings.Contains(res.cardEmbed.Description, "✅ Step 1:") || !strings.Contains(res.cardEmbed.Description, "❌ Step 2: exceeds hard cap") {
		t.Errorf("unexpected partial-failure receipts:\n%s", res.cardEmbed.Description)
	}
	if len(st.upsertedClocks) != 1 || len(st.tickCalls) != 1 || len(st.resetCalls) != 0 {
		t.Errorf("execution counts: set=%d tick=%d reset=%d, want 1/1/0", len(st.upsertedClocks), len(st.tickCalls), len(st.resetCalls))
	}
	if st.plans[planID].Status != db.CopilotPlanStatusFailed {
		t.Errorf("plan status = %q, want failed", st.plans[planID].Status)
	}
}

// TestCopilotPlanVTTActorLinkingExecution verifies execution-time RBAC,
// anti-hijack protection, and human-readable receipts for link_vtt_actor across
// both DM and Player plans.
func TestCopilotPlanVTTActorLinkingExecution(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Spore War", Config: json.RawMessage(`{}`)}

	// 1. DM batch link + unlink succeeds with actor name receipts.
	dmPlanID := uuid.New()
	dmSess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-dm", UserID: "dm-1", Role: db.CopilotRoleDM, Status: db.CopilotSessionActive}
	dmPlan := &db.CopilotPlan{
		ID:          dmPlanID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Link Throk and unlink old actor",
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionLinkVTTActor, Params: json.RawMessage(`{"external_actor_id":"actor-throk","discord_user_id":"player-1","is_primary":true}`)},
			{Kind: copilot.ActionLinkVTTActor, Params: json.RawMessage(`{"external_actor_id":"actor-old","unlink":true}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, dmSess, dmPlan)
	st.vttActors = []vtt.ActorWithLink{
		{Snapshot: vtt.SheetSnapshot{CampaignID: campID, ExternalActorID: "actor-throk", Name: "Throk Bloodrend", ActorType: "character"}},
		{
			Snapshot: vtt.SheetSnapshot{CampaignID: campID, ExternalActorID: "actor-old", Name: "Old Familiar", ActorType: "familiar"},
			Link:     &vtt.ActorLink{CampaignID: campID, ExternalActorID: "actor-old", DiscordUserID: "player-1"},
		},
	}
	res := approveCopilotPlanCore(context.Background(), copilotPlanDeps{store: st, now: func() time.Time { return st.now }}, copilotPlanClickReq{
		PlanID: dmPlanID, ActorUserID: "dm-1", ChannelID: "thread-dm", GuildID: "guild-1", CanManageGuild: true,
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil || res.cardEmbed.Color != colorGreen {
		t.Fatalf("DM link_vtt_actor approve failed: %+v", res)
	}
	if len(st.upsertedLinks) != 1 || st.upsertedLinks[0].ExternalActorID != "actor-throk" || st.upsertedLinks[0].DiscordUserID != "player-1" || !st.upsertedLinks[0].IsPrimary {
		t.Errorf("upsertedLinks = %+v", st.upsertedLinks)
	}
	if len(st.deletedLinks) != 1 || st.deletedLinks[0] != "actor-old" {
		t.Errorf("deletedLinks = %+v", st.deletedLinks)
	}
	if !strings.Contains(res.cardEmbed.Description, "Linked **Throk Bloodrend** to <@player-1> (primary)") {
		t.Errorf("receipt missing human-readable actor name:\n%s", res.cardEmbed.Description)
	}
	if !strings.Contains(res.cardEmbed.Description, "Unlinked VTT actor **Old Familiar**") {
		t.Errorf("receipt missing unlink line:\n%s", res.cardEmbed.Description)
	}

	// 2. Player self-link succeeds (defaults discord_user_id to caller).
	pSessID := uuid.New()
	pPlanID := uuid.New()
	pSess := &db.CopilotSession{ID: pSessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-p1", UserID: "player-1", Role: db.CopilotRolePlayer, Status: db.CopilotSessionActive}
	pPlan := &db.CopilotPlan{
		ID:          pPlanID,
		SessionID:   pSessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        db.CopilotRolePlayer,
		Summary:     "Link my character",
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionLinkVTTActor, Params: json.RawMessage(`{"external_actor_id":"actor-throk"}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	pStore := newFakeCopilotPlanStore(camp, pSess, pPlan)
	pStore.vttActors = []vtt.ActorWithLink{
		{Snapshot: vtt.SheetSnapshot{CampaignID: campID, ExternalActorID: "actor-throk", Name: "Throk Bloodrend", ActorType: "character"}},
	}
	pRes := approveCopilotPlanCore(context.Background(), copilotPlanDeps{store: pStore, now: func() time.Time { return pStore.now }}, copilotPlanClickReq{
		PlanID: pPlanID, ActorUserID: "player-1", ChannelID: "thread-p1", GuildID: "guild-1", CanManageGuild: false,
	})
	if pRes.ephemeralErr != "" || pRes.cardEmbed == nil || pRes.cardEmbed.Color != colorGreen {
		t.Fatalf("Player self-link approve failed: %+v", pRes)
	}
	if len(pStore.upsertedLinks) != 1 || pStore.upsertedLinks[0].DiscordUserID != "player-1" || !pStore.upsertedLinks[0].IsPrimary {
		t.Errorf("player upsertedLinks = %+v", pStore.upsertedLinks)
	}

	// 3. Execution-time anti-hijack guard: if another player claimed the actor
	// before approval, execution must fail cleanly without calling UpsertVTTActorLink.
	hijackPlanID := uuid.New()
	hijackPlan := &db.CopilotPlan{
		ID:          hijackPlanID,
		SessionID:   pSessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        db.CopilotRolePlayer,
		Summary:     "Attempt hijack",
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionLinkVTTActor, Params: json.RawMessage(`{"external_actor_id":"actor-taken"}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	hStore := newFakeCopilotPlanStore(camp, pSess, hijackPlan)
	hStore.vttActors = []vtt.ActorWithLink{
		{
			Snapshot: vtt.SheetSnapshot{CampaignID: campID, ExternalActorID: "actor-taken", Name: "Lyra Dawn", ActorType: "character"},
			Link:     &vtt.ActorLink{CampaignID: campID, ExternalActorID: "actor-taken", DiscordUserID: "player-2", IsPrimary: true},
		},
	}
	hRes := approveCopilotPlanCore(context.Background(), copilotPlanDeps{store: hStore, now: func() time.Time { return hStore.now }}, copilotPlanClickReq{
		PlanID: hijackPlanID, ActorUserID: "player-1", ChannelID: "thread-p1", GuildID: "guild-1", CanManageGuild: false,
	})
	if hRes.cardEmbed == nil || hRes.cardEmbed.Color != colorCrimson {
		t.Fatalf("expected hijack plan to fail crimson, got %+v", hRes)
	}
	if !strings.Contains(hRes.cardEmbed.Description, "already linked to another player") {
		t.Errorf("unexpected hijack error receipt:\n%s", hRes.cardEmbed.Description)
	}
	if len(hStore.upsertedLinks) != 0 {
		t.Errorf("anti-hijack guard must not call UpsertVTTActorLink, got %+v", hStore.upsertedLinks)
	}
}

// TestCopilotPlanManageVTTTokenEphemeralSecretDelivery verifies the critical
// secret-handling invariant: newly minted VTT bridge tokens are delivered ONLY
// in ephemeralFollowups, NEVER in the public thread receipt embed, copilot_plans
// result JSON, or copilot_turns history, while revoke works cleanly and
// RolePlayer is strictly blocked.
func TestCopilotPlanManageVTTTokenEphemeralSecretDelivery(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	revokeTokenID := uuid.New()
	camp := &db.Campaign{ID: campID, GuildID: "guild-1", Name: "Spore War", Config: json.RawMessage(`{}`)}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-dm", UserID: "dm-1", Role: db.CopilotRoleDM, Status: db.CopilotSessionActive}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "dm-1",
		Role:        db.CopilotRoleDM,
		Summary:     "Mint new bridge token and revoke old one",
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionManageVTTToken, Params: json.RawMessage(`{"operation":"create","label":"spore-war-eks"}`)},
			{Kind: copilot.ActionManageVTTToken, Params: json.RawMessage(`{"operation":"revoke","token_id":"` + revokeTokenID.String() + `"}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)

	res := approveCopilotPlanCore(context.Background(), copilotPlanDeps{store: st, now: func() time.Time { return st.now }}, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "dm-1", ChannelID: "thread-dm", GuildID: "guild-1", CanManageGuild: true,
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil || res.cardEmbed.Color != colorGreen {
		t.Fatalf("DM manage_vtt_token approve failed: %+v", res)
	}
	if len(st.createdTokens) != 1 || st.createdTokens[0].label != "spore-war-eks" {
		t.Fatalf("createdTokens = %+v", st.createdTokens)
	}
	if len(st.revokedTokens) != 1 || st.revokedTokens[0] != revokeTokenID {
		t.Fatalf("revokedTokens = %+v, want [%s]", st.revokedTokens, revokeTokenID)
	}
	if len(res.ephemeralFollowups) != 1 {
		t.Fatalf("ephemeralFollowups count = %d, want 1", len(res.ephemeralFollowups))
	}

	// Extract the raw token from the code block in the ephemeral followup and
	// verify it hashes to the stored SHA-256 digest.
	followup := res.ephemeralFollowups[0]
	parts := strings.Split(followup, "```\n")
	if len(parts) != 2 {
		t.Fatalf("expected fenced code block in ephemeral followup, got:\n%s", followup)
	}
	rawToken := strings.TrimSpace(strings.Split(parts[1], "\n```")[0])
	if len(rawToken) != vtt.TokenByteLength*2 {
		t.Fatalf("rawToken len = %d, want %d", len(rawToken), vtt.TokenByteLength*2)
	}
	if vtt.HashToken(rawToken) != st.createdTokens[0].tokenHash {
		t.Fatalf("stored token hash does not match SHA-256 of ephemeral raw token")
	}

	// CRITICAL SECRET INVARIANT: rawToken and tokenHash must NEVER appear in
	// the public embed, persisted plan result JSON, or copilot_turns history.
	for _, secret := range []string{rawToken, st.createdTokens[0].tokenHash} {
		if strings.Contains(res.cardEmbed.Description, secret) {
			t.Fatalf("SECRET LEAK in public cardEmbed.Description!")
		}
		if strings.Contains(string(st.plans[planID].Result), secret) {
			t.Fatalf("SECRET LEAK in persisted copilot_plans.result!")
		}
		for _, turn := range st.recordedTurns {
			if strings.Contains(turn.Content, secret) {
				t.Fatalf("SECRET LEAK in persisted copilot_turns!")
			}
		}
	}
	if !strings.Contains(res.cardEmbed.Description, "Minted VTT bridge token **spore-war-eks** (sent privately in an ephemeral message)") {
		t.Errorf("public receipt missing expected create line:\n%s", res.cardEmbed.Description)
	}
	if !strings.Contains(res.cardEmbed.Description, "Revoked VTT bridge token `"+revokeTokenID.String()+"`") {
		t.Errorf("public receipt missing expected revoke line:\n%s", res.cardEmbed.Description)
	}
}

// TestApproveCopilotPlanShopSell verifies Player Copilot approval of shop_sell
// invokes ExecuteCatalogSell with the effective sell price, emits a clean human
// receipt without raw item slugs, and surfaces insufficient inventory errors.
func TestApproveCopilotPlanShopSell(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"catalog": true},
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"healing_potion": {
					Name:        "Healing Potion",
					Price:       50,
					CurrencyKey: "gold",
					VTTItemRef:  "item.healing_potion",
				},
			},
		},
	}
	raw, err := pack.Marshal()
	if err != nil {
		t.Fatalf("pack.Marshal: %v", err)
	}
	camp := &db.Campaign{ID: campID, Name: "Kyonin", Config: raw}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-p1", UserID: "player-1", Role: db.CopilotRolePlayer}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        db.CopilotRolePlayer,
		Summary:     "Sell spare Healing Potions",
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionShopSell, Params: json.RawMessage(`{"item_key":"healing_potion","quantity":2}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	var auditVerb string
	deps := copilotPlanDeps{
		store: st,
		now:   func() time.Time { return st.now },
		postShopAudit: func(_ *campaignpack.Pack, _ string, verb string, _ *db.CatalogOrder) {
			auditVerb = verb
		},
	}

	res := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "player-1", ChannelID: "thread-p1", GuildID: "guild-1",
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil || res.cardEmbed.Color != colorGreen {
		t.Fatalf("shop_sell approve failed: %+v", res)
	}
	if len(st.catalogSells) != 1 {
		t.Fatalf("catalogSells count = %d, want 1", len(st.catalogSells))
	}
	got := st.catalogSells[0]
	if got.ItemKey != "healing_potion" || got.Quantity != 2 || got.UnitSellPrice != 25 || got.CurrencyKey != "gold" {
		t.Errorf("ExecuteCatalogSell params = %+v", got)
	}
	if auditVerb != "sold" {
		t.Errorf("auditVerb = %q, want sold", auditVerb)
	}
	if !strings.Contains(res.cardEmbed.Description, "Sold 2× **Healing Potion** for **50 gold**") {
		t.Errorf("receipt missing expected line:\n%s", res.cardEmbed.Description)
	}
	if strings.Contains(res.cardEmbed.Description, "healing_potion") {
		t.Errorf("receipt must not expose raw item slug:\n%s", res.cardEmbed.Description)
	}

	// Failure path: insufficient inventory surfaces cleanly.
	planID2 := uuid.New()
	st.plans[planID2] = &db.CopilotPlan{
		ID:          planID2,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        db.CopilotRolePlayer,
		Summary:     "Sell missing potion",
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionShopSell, Params: json.RawMessage(`{"item_key":"healing_potion","quantity":2}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st.sellErr = catalog.ErrInsufficientInventory
	failRes := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: planID2, ActorUserID: "player-1", ChannelID: "thread-p1", GuildID: "guild-1",
	})
	if failRes.cardEmbed == nil || failRes.cardEmbed.Color != colorCrimson {
		t.Fatalf("expected crimson failure embed, got: %+v", failRes)
	}
}

// TestApproveCopilotPlanShopUse verifies Player Copilot shop_use plan execution
// calls ExecuteCatalogUse for both catalog and non-catalog items, posts an
// audit notice, and renders a clean slug-free receipt.
func TestApproveCopilotPlanShopUse(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	planID := uuid.New()
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"catalog": true},
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"greater_healing": {
					Name:        "Greater Healing Potion",
					Price:       100,
					CurrencyKey: "gold",
					VTTItemRef:  "item.greater_healing",
				},
			},
		},
	}
	raw, err := pack.Marshal()
	if err != nil {
		t.Fatalf("pack.Marshal: %v", err)
	}
	camp := &db.Campaign{ID: campID, Name: "Kyonin", Config: raw}
	sess := &db.CopilotSession{ID: sessID, CampaignID: campID, GuildID: "guild-1", ChannelID: "thread-p1", UserID: "player-1", Role: db.CopilotRolePlayer}
	plan := &db.CopilotPlan{
		ID:          planID,
		SessionID:   sessID,
		CampaignID:  campID,
		GuildID:     "guild-1",
		ActorUserID: "player-1",
		Role:        db.CopilotRolePlayer,
		Summary:     "Drink healing potion and antidote",
		Actions: mustMarshalActions(t, []copilot.PlanAction{
			{Kind: copilot.ActionShopUse, Params: json.RawMessage(`{"item_key":"greater_healing","quantity":1}`)},
			{Kind: copilot.ActionShopUse, Params: json.RawMessage(`{"item":"Looted Antidote","quantity":2}`)},
		}),
		Status:    db.CopilotPlanStatusPending,
		ExpiresAt: time.Date(2026, 6, 1, 12, 15, 0, 0, time.UTC),
	}
	st := newFakeCopilotPlanStore(camp, sess, plan)
	var auditVerbs []string
	deps := copilotPlanDeps{
		store: st,
		now:   func() time.Time { return st.now },
		postShopAudit: func(_ *campaignpack.Pack, _ string, verb string, _ *db.CatalogOrder) {
			auditVerbs = append(auditVerbs, verb)
		},
	}

	res := approveCopilotPlanCore(context.Background(), deps, copilotPlanClickReq{
		PlanID: planID, ActorUserID: "player-1", ChannelID: "thread-p1", GuildID: "guild-1",
	})
	if res.ephemeralErr != "" || res.cardEmbed == nil || res.cardEmbed.Color != colorGreen {
		t.Fatalf("shop_use approve failed: %+v", res)
	}
	if len(st.catalogUses) != 2 {
		t.Fatalf("catalogUses count = %d, want 2", len(st.catalogUses))
	}
	if st.catalogUses[0].ItemKey != "greater_healing" || st.catalogUses[0].ItemName != "Greater Healing Potion" || st.catalogUses[0].ItemRef != "item.greater_healing" || st.catalogUses[0].Quantity != 1 {
		t.Errorf("catalogUses[0] = %+v", st.catalogUses[0])
	}
	if st.catalogUses[1].ItemName != "Looted Antidote" || st.catalogUses[1].Quantity != 2 {
		t.Errorf("catalogUses[1] = %+v", st.catalogUses[1])
	}
	if len(auditVerbs) != 2 || auditVerbs[0] != "used" || auditVerbs[1] != "used" {
		t.Errorf("auditVerbs = %v, want [used used]", auditVerbs)
	}
	for _, want := range []string{"Used 1× **Greater Healing Potion**", "Used 2× **Looted Antidote**"} {
		if !strings.Contains(res.cardEmbed.Description, want) {
			t.Errorf("receipt missing %q:\n%s", want, res.cardEmbed.Description)
		}
	}
	if strings.Contains(res.cardEmbed.Description, "greater_healing") {
		t.Errorf("receipt must not expose raw slug:\n%s", res.cardEmbed.Description)
	}
}
