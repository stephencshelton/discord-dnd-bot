package asyncevents

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// TestStateMachineTransitions verifies legal lifecycle transitions and ensures
// terminal states (completed, expired, cancelled) cannot be reopened.
func TestStateMachineTransitions(t *testing.T) {
	allowed := [][2]Status{
		{StatusPending, StatusActive},
		{StatusPending, StatusResolving},
		{StatusPending, StatusCancelled},
		{StatusPending, StatusExpired},
		{StatusActive, StatusResolving},
		{StatusActive, StatusCompleted},
		{StatusActive, StatusCancelled},
		{StatusActive, StatusExpired},
		{StatusResolving, StatusCompleted},
		{StatusResolving, StatusCancelled},
		{StatusResolving, StatusExpired},
	}
	for _, pair := range allowed {
		if !CanTransition(pair[0], pair[1]) {
			t.Errorf("CanTransition(%q, %q) = false, want true", pair[0], pair[1])
		}
	}

	forbidden := [][2]Status{
		{StatusCompleted, StatusActive},
		{StatusCompleted, StatusPending},
		{StatusExpired, StatusActive},
		{StatusCancelled, StatusActive},
		{StatusActive, StatusPending},
		{StatusResolving, StatusActive},
		{StatusActive, StatusActive},
		{"unknown", StatusActive},
	}
	for _, pair := range forbidden {
		if CanTransition(pair[0], pair[1]) {
			t.Errorf("CanTransition(%q, %q) = true, want false", pair[0], pair[1])
		}
	}
}

// TestResolveFormulaScene verifies deterministic DC evaluation, stat bonus
// addition, and success vs. failure outcome selection.
func TestResolveFormulaScene(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Formulas: map[string]string{
			"craft_dc": "10 + 2 * tier",
		},
	}
	spec := campaignpack.EventTypeSpec{
		Label:      "Workshop Tinkering",
		Mode:       campaignpack.EventModeFormulaScene,
		FormulaKey: "craft_dc",
		StatKey:    "craft",
		SuccessOutcome: &campaignpack.EventOutcomeSpec{
			LedgerSummary: "Crafted a fine tool.",
			MeterKey:      "renown",
			MeterDelta:    2,
		},
		FailureOutcome: &campaignpack.EventOutcomeSpec{
			LedgerSummary: "Materials spoiled on the bench.",
			MeterKey:      "renown",
			MeterDelta:    -1,
		},
	}

	// DC = 10 + 2*2 = 14; roll 11 + stat 3 = 14 -> success.
	res, out, err := ResolveFormulaScene(pack, spec, map[string]int{"tier": 2}, 3, func(int) (int, error) {
		return 11, nil
	})
	if err != nil {
		t.Fatalf("ResolveFormulaScene(success) error: %v", err)
	}
	if !res.Succeeded || res.DC != 14 || res.Total != 14 || res.Roll != 11 {
		t.Fatalf("unexpected success result: %+v", res)
	}
	if out == nil || out.MeterDelta != 2 {
		t.Fatalf("unexpected success outcome: %+v", out)
	}

	// Roll 10 + stat 3 = 13 < 14 -> failure.
	res, out, err = ResolveFormulaScene(pack, spec, map[string]int{"tier": 2}, 3, func(int) (int, error) {
		return 10, nil
	})
	if err != nil {
		t.Fatalf("ResolveFormulaScene(failure) error: %v", err)
	}
	if res.Succeeded || res.Total != 13 {
		t.Fatalf("unexpected failure result: %+v", res)
	}
	if out == nil || out.MeterDelta != -1 {
		t.Fatalf("unexpected failure outcome: %+v", out)
	}
}

// TestValidatePlayerTurn verifies ownership, max_turns cap, expiration, and
// terminal state enforcement.
func TestValidatePlayerTurn(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	base := Event{
		ID:        uuid.New(),
		UserID:    "user-1",
		Status:    StatusActive,
		TurnCount: 2,
		MaxTurns:  5,
		ExpiresAt: now.Add(time.Hour),
	}

	if err := ValidatePlayerTurn(&base, "user-1", now); err != nil {
		t.Fatalf("valid turn rejected: %v", err)
	}
	if err := ValidatePlayerTurn(&base, "user-2", now); !errors.Is(err, ErrUnauthorizedUser) {
		t.Fatalf("wrong user err = %v, want ErrUnauthorizedUser", err)
	}

	atCap := base
	atCap.TurnCount = 5
	if err := ValidatePlayerTurn(&atCap, "user-1", now); !errors.Is(err, ErrTurnLimitReached) {
		t.Fatalf("at max_turns err = %v, want ErrTurnLimitReached", err)
	}

	expired := base
	expired.ExpiresAt = now
	if err := ValidatePlayerTurn(&expired, "user-1", now); !errors.Is(err, ErrEventExpired) {
		t.Fatalf("expired err = %v, want ErrEventExpired", err)
	}

	done := base
	done.Status = StatusCompleted
	if err := ValidatePlayerTurn(&done, "user-1", now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("completed err = %v, want ErrInvalidTransition", err)
	}
}

type fakeCostStore struct {
	spendCalls    int
	refundCalls   int
	currencyCalls int
	mutationCalls int
	spendErr      error
	currencyErr   error
	lastSpendIdem string
	lastRefIdem   string
	lastRefundMut vtt.Mutation
}

func (f *fakeCostStore) SpendClock(_ context.Context, _ uuid.UUID, _ string, _ int64, _, _, _, idem string) (*trackers.Clock, *trackers.LedgerEntry, error) {
	f.spendCalls++
	f.lastSpendIdem = idem
	if f.spendErr != nil {
		return nil, nil, f.spendErr
	}
	return &trackers.Clock{}, &trackers.LedgerEntry{}, nil
}

func (f *fakeCostStore) TickClock(_ context.Context, _ uuid.UUID, _ string, _ int64, _, _, _, idem string) (*trackers.Clock, *trackers.LedgerEntry, error) {
	f.refundCalls++
	f.lastRefIdem = idem
	return &trackers.Clock{}, &trackers.LedgerEntry{}, nil
}

func (f *fakeCostStore) EnqueueCurrencySpend(_ context.Context, _ vtt.Mutation) (*vtt.Mutation, error) {
	f.currencyCalls++
	if f.currencyErr != nil {
		return nil, f.currencyErr
	}
	return &vtt.Mutation{ID: uuid.New()}, nil
}

func (f *fakeCostStore) EnqueueMutation(_ context.Context, m vtt.Mutation) (*vtt.Mutation, error) {
	f.mutationCalls++
	f.lastRefundMut = m
	return &vtt.Mutation{ID: uuid.New()}, nil
}

// TestRefundCostsRestoresClockAndCurrency verifies that RefundCosts restores
// both startup clock spend and VTT currency spend using deterministic
// idempotency keys when enqueue fails after ChargeCosts.
func TestRefundCostsRestoresClockAndCurrency(t *testing.T) {
	store := &fakeCostStore{}
	campID := uuid.New()
	evID := uuid.New()
	spec := campaignpack.EventTypeSpec{
		Label:        "Sponsor Audition",
		Mode:         campaignpack.EventModePersonaThread,
		ClockKey:     "downtime",
		ClockCost:    4,
		CurrencyKey:  "gold",
		CurrencyCost: 50,
	}

	if err := RefundCosts(context.Background(), store, campID, evID, "u1", "actor-1", "audition", spec); err != nil {
		t.Fatalf("RefundCosts unexpected error: %v", err)
	}
	if store.refundCalls != 1 {
		t.Fatalf("clock refund calls = %d, want 1", store.refundCalls)
	}
	if store.mutationCalls != 1 {
		t.Fatalf("currency refund mutation calls = %d, want 1", store.mutationCalls)
	}
	if store.lastRefundMut.CurrencyDelta != 50 || store.lastRefundMut.CurrencyKey != "gold" {
		t.Fatalf("unexpected currency refund mutation: %+v", store.lastRefundMut)
	}
	wantIdem := "event:" + evID.String() + ":currency_refund"
	if store.lastRefundMut.IdempotencyKey != wantIdem {
		t.Fatalf("currency refund idempotency_key = %q, want %q", store.lastRefundMut.IdempotencyKey, wantIdem)
	}
}

// TestChargeCostsRefundsClockOnCurrencyFailure verifies atomic cost gating:
// if the VTT currency debit fails after the campaign clock was spent, the
// clock cost is immediately refunded using a deterministic idempotency key.
func TestChargeCostsRefundsClockOnCurrencyFailure(t *testing.T) {
	store := &fakeCostStore{currencyErr: vtt.ErrInsufficientFunds}
	campID := uuid.New()
	evID := uuid.New()
	spec := campaignpack.EventTypeSpec{
		Label:        "Sponsor Audition",
		Mode:         campaignpack.EventModePersonaThread,
		ClockKey:     "downtime",
		ClockCost:    4,
		CurrencyKey:  "gold",
		CurrencyCost: 50,
	}

	err := ChargeCosts(context.Background(), store, campID, evID, "u1", "actor-1", "audition", spec)
	if !errors.Is(err, vtt.ErrInsufficientFunds) {
		t.Fatalf("ChargeCosts err = %v, want ErrInsufficientFunds", err)
	}
	if store.spendCalls != 1 || store.currencyCalls != 1 || store.refundCalls != 1 {
		t.Fatalf("calls spend=%d currency=%d refund=%d, want 1/1/1",
			store.spendCalls, store.currencyCalls, store.refundCalls)
	}
	if store.lastSpendIdem == "" || store.lastRefIdem == "" || store.lastSpendIdem == store.lastRefIdem {
		t.Fatalf("expected distinct non-empty idempotency keys, got spend=%q refund=%q",
			store.lastSpendIdem, store.lastRefIdem)
	}
}

type fakeOutcomeStore struct {
	proposals []db.StateProposal
	ledgers   []db.LedgerEntry
	trackers  []trackers.CharacterTracker
	mutations []vtt.Mutation
}

func (f *fakeOutcomeStore) CreateStateProposal(_ context.Context, p db.StateProposal) (*db.StateProposal, error) {
	p.ID = uuid.New()
	f.proposals = append(f.proposals, p)
	return &p, nil
}

func (f *fakeOutcomeStore) InsertLedgerEntry(_ context.Context, e db.LedgerEntry) (*db.LedgerEntry, error) {
	e.ID = uuid.New()
	f.ledgers = append(f.ledgers, e)
	return &e, nil
}

func (f *fakeOutcomeStore) UpsertAndAdjustCharacterTracker(_ context.Context, p db.TrackerUpsertAdjustParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	tr := trackers.CharacterTracker{
		CampaignID:  p.CampaignID,
		CharacterID: p.CharacterID,
		Key:         p.Key,
		Label:       p.Label,
	}
	f.trackers = append(f.trackers, tr)
	return &tr, &trackers.LedgerEntry{}, nil
}

func (f *fakeOutcomeStore) EnqueueMutation(_ context.Context, m vtt.Mutation) (*vtt.Mutation, error) {
	m.ID = uuid.New()
	f.mutations = append(f.mutations, m)
	return &m, nil
}

// TestRouteOutcomeDMReviewVsAuto verifies that dm_review queues a pending
// proposal without touching canon/VTT, while auto writes the ledger and applies
// bounded meter, currency, and item mutations.
func TestRouteOutcomeDMReviewVsAuto(t *testing.T) {
	charID := uuid.New()
	ev := Event{
		ID:           uuid.New(),
		CampaignID:   uuid.New(),
		CharacterID:  &charID,
		UserID:       "u1",
		EventTypeKey: "workshop",
		Mode:         campaignpack.EventModeFormulaScene,
	}
	spec := campaignpack.EventTypeSpec{
		Label: "Workshop",
		Mode:  campaignpack.EventModeFormulaScene,
	}
	outcome := &campaignpack.EventOutcomeSpec{
		LedgerSummary: "Forged a sturdy grapple.",
		MeterKey:      "renown",
		MeterDelta:    1,
		CurrencyKey:   "gold",
		CurrencyDelta: 15,
		GrantItemRef:  "item.grapple",
	}

	// Default pack (empty ApprovalPolicies) -> dm_review.
	dmStore := &fakeOutcomeStore{}
	dmReceipt, err := RouteOutcome(context.Background(), dmStore, OutcomeRequest{
		Event:           ev,
		Spec:            spec,
		Pack:            campaignpack.Default(),
		Outcome:         outcome,
		ExternalActorID: "actor-1",
	})
	if err != nil {
		t.Fatalf("RouteOutcome(dm_review) error: %v", err)
	}
	if dmReceipt.ApprovalMode != campaignpack.ApprovalModeDMReview || dmReceipt.ProposalID == nil {
		t.Fatalf("unexpected dm_review receipt: %+v", dmReceipt)
	}
	if len(dmStore.proposals) != 1 || len(dmStore.ledgers) != 0 || len(dmStore.trackers) != 0 || len(dmStore.mutations) != 0 {
		t.Fatalf("dm_review mutated canon directly: proposals=%d ledgers=%d trackers=%d mutations=%d",
			len(dmStore.proposals), len(dmStore.ledgers), len(dmStore.trackers), len(dmStore.mutations))
	}

	// Pack with async_event=auto -> ledger + tracker + 2 VTT mutations.
	autoPack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{
			"async_event": campaignpack.ApprovalModeAuto,
		},
	}
	autoStore := &fakeOutcomeStore{}
	autoReceipt, err := RouteOutcome(context.Background(), autoStore, OutcomeRequest{
		Event:           ev,
		Spec:            spec,
		Pack:            autoPack,
		Outcome:         outcome,
		ExternalActorID: "actor-1",
	})
	if err != nil {
		t.Fatalf("RouteOutcome(auto) error: %v", err)
	}
	if autoReceipt.ApprovalMode != campaignpack.ApprovalModeAuto || autoReceipt.LedgerID == nil {
		t.Fatalf("unexpected auto receipt: %+v", autoReceipt)
	}
	if len(autoStore.proposals) != 0 || len(autoStore.ledgers) != 1 || len(autoStore.trackers) != 1 || len(autoStore.mutations) != 2 {
		t.Fatalf("unexpected auto side effects: proposals=%d ledgers=%d trackers=%d mutations=%d",
			len(autoStore.proposals), len(autoStore.ledgers), len(autoStore.trackers), len(autoStore.mutations))
	}
}
