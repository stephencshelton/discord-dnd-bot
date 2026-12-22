package fronts

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
)

func fixedRoller(val int) Roller {
	return func(int) (int, error) { return val, nil }
}

// TestResolveTickDeterministicProgressAndStatus verifies normal advance (+1),
// critical advance (+2 on nat 20 or beat DC by >= 5), clamping at max_progress
// -> completed, and consecutive failures transitioning stalled -> crisis.
func TestResolveTickDeterministicProgressAndStatus(t *testing.T) {
	pack, err := campaignpack.Parse([]byte(`{
		"formulas": {
			"hard_dc": "10 + tier * 2"
		}
	}`))
	if err != nil {
		t.Fatalf("parse pack: %v", err)
	}

	base := Front{
		Key:               "faction_a",
		Name:              "Faction A",
		Progress:          1,
		MaxProgress:       6,
		Status:            StatusAdvancing,
		DifficultyFormula: "hard_dc",
		Modifier:          2,
		StalledTicks:      1,
	}

	// Standard success: DC = 10 + 2*2 = 14; roll 12 + mod 2 = 14 -> delta +1, stalled resets to 0.
	out, err := ResolveTick(pack, base, map[string]int{"tier": 2}, fixedRoller(12))
	if err != nil {
		t.Fatalf("ResolveTick standard success: %v", err)
	}
	if out.DC != 14 || out.Delta != 1 || out.NewProgress != 2 || out.NewStatus != StatusAdvancing || out.NewStalledTicks != 0 {
		t.Fatalf("unexpected standard success outcome: %+v", out)
	}

	// Critical success via beat-by-5: DC = 14; roll 17 + mod 2 = 19 (>= 19) -> delta +2.
	out, err = ResolveTick(pack, base, map[string]int{"tier": 2}, fixedRoller(17))
	if err != nil {
		t.Fatalf("ResolveTick crit beat-by-5: %v", err)
	}
	if out.Delta != 2 || out.NewProgress != 3 || out.NewStatus != StatusAdvancing {
		t.Fatalf("unexpected crit beat-by-5 outcome: %+v", out)
	}

	// Critical success via natural 20 clamping at max_progress -> completed.
	nearDone := base
	nearDone.Progress = 5
	out, err = ResolveTick(pack, nearDone, map[string]int{"tier": 2}, fixedRoller(20))
	if err != nil {
		t.Fatalf("ResolveTick completion clamp: %v", err)
	}
	if out.Delta != 2 || out.NewProgress != 6 || out.NewStatus != StatusCompleted || out.NewStalledTicks != 0 {
		t.Fatalf("unexpected completion outcome: %+v", out)
	}

	// Failure below crisis threshold: stalled_ticks 1 -> 2, status stalled.
	out, err = ResolveTick(pack, base, map[string]int{"tier": 2}, fixedRoller(5))
	if err != nil {
		t.Fatalf("ResolveTick stall: %v", err)
	}
	if out.Delta != 0 || out.NewProgress != 1 || out.NewStatus != StatusStalled || out.NewStalledTicks != 2 {
		t.Fatalf("unexpected stall outcome: %+v", out)
	}

	// Failure reaching crisis threshold: stalled_ticks 2 -> 3, status crisis.
	nearCrisis := base
	nearCrisis.StalledTicks = 2
	nearCrisis.Status = StatusStalled
	out, err = ResolveTick(pack, nearCrisis, map[string]int{"tier": 2}, fixedRoller(5))
	if err != nil {
		t.Fatalf("ResolveTick crisis: %v", err)
	}
	if out.Delta != 0 || out.NewStatus != StatusCrisis || out.NewStalledTicks != 3 {
		t.Fatalf("unexpected crisis outcome: %+v", out)
	}
}

// TestResolveTickDefaultDCAndTriggerRules verifies default DC (12) when no
// formula is configured and exact trigger-rule edge semantics for stalled_for,
// progress_at (crossing only), and status_is (transition only).
func TestResolveTickDefaultDCAndTriggerRules(t *testing.T) {
	rules := []TriggerRule{
		{
			Kind:        campaignpack.FrontTriggerStalledFor,
			Threshold:   2,
			HookTitle:   "Supply Crunch",
			HookSummary: "Stalled twice in a row.",
		},
		{
			Kind:        campaignpack.FrontTriggerProgressAt,
			Threshold:   3,
			HookTitle:   "Halfway Milestone",
			HookSummary: "Reached progress 3.",
		},
		{
			Kind:        campaignpack.FrontTriggerStatusIs,
			Status:      string(StatusCrisis),
			HookTitle:   "Leadership Split",
			HookSummary: "Entered crisis.",
		},
	}

	// Crossing progress_at from 2 -> 3 fires once.
	f := Front{
		Key:          "guild",
		Name:         "Guild",
		Progress:     2,
		MaxProgress:  6,
		Status:       StatusAdvancing,
		TriggerRules: rules,
	}
	out, err := ResolveTick(nil, f, nil, fixedRoller(12))
	if err != nil {
		t.Fatalf("ResolveTick default DC: %v", err)
	}
	if out.DC != DefaultDC {
		t.Fatalf("DC = %d, want %d", out.DC, DefaultDC)
	}
	if len(out.TriggeredHooks) != 1 || out.TriggeredHooks[0].HookTitle != "Halfway Milestone" {
		t.Fatalf("expected Halfway Milestone hook, got %+v", out.TriggeredHooks)
	}

	// Already at progress 3 advancing to 4 must NOT re-fire progress_at=3.
	f.Progress = 3
	out, err = ResolveTick(nil, f, nil, fixedRoller(12))
	if err != nil {
		t.Fatalf("ResolveTick after threshold: %v", err)
	}
	if len(out.TriggeredHooks) != 0 {
		t.Fatalf("expected 0 hooks when already past progress_at, got %+v", out.TriggeredHooks)
	}

	// Transitioning stalled (2) -> crisis (3) fires both stalled_for>=2 and status_is=crisis.
	f.Status = StatusStalled
	f.StalledTicks = 2
	out, err = ResolveTick(nil, f, nil, fixedRoller(3))
	if err != nil {
		t.Fatalf("ResolveTick crisis transition: %v", err)
	}
	if len(out.TriggeredHooks) != 2 {
		t.Fatalf("expected 2 hooks (stalled_for + status_is), got %+v", out.TriggeredHooks)
	}

	// Remaining in crisis on next failure must NOT re-fire status_is=crisis.
	f.Status = StatusCrisis
	f.StalledTicks = 3
	out, err = ResolveTick(nil, f, nil, fixedRoller(3))
	if err != nil {
		t.Fatalf("ResolveTick staying in crisis: %v", err)
	}
	if len(out.TriggeredHooks) != 1 || out.TriggeredHooks[0].HookTitle != "Supply Crunch" {
		t.Fatalf("expected only stalled_for hook when staying in crisis, got %+v", out.TriggeredHooks)
	}
}

type fakeHookStore struct {
	proposals []db.StateProposal
	ledgers   []db.LedgerEntry
}

func (f *fakeHookStore) CreateStateProposal(_ context.Context, p db.StateProposal) (*db.StateProposal, error) {
	p.ID = uuid.New()
	f.proposals = append(f.proposals, p)
	return &p, nil
}

func (f *fakeHookStore) InsertLedgerEntry(_ context.Context, e db.LedgerEntry) (*db.LedgerEntry, error) {
	e.ID = uuid.New()
	f.ledgers = append(f.ledgers, e)
	return &e, nil
}

// TestEmitHooksRespectsApprovalMode ensures world_tick defaults to dm_review
// (pending ledger proposals) and switches to direct campaign_ledger writes only
// when approval_policies["world_tick"] == "auto".
func TestEmitHooksRespectsApprovalMode(t *testing.T) {
	front := Front{
		ID:          uuid.New(),
		CampaignID:  uuid.New(),
		Key:         "harbor_watch",
		Name:        "Harbor Watch",
		MaxProgress: 6,
	}
	outcome := &TickOutcome{
		Roll:             18,
		Modifier:         1,
		Total:            19,
		DC:               12,
		Delta:            2,
		PreviousProgress: 2,
		NewProgress:      4,
		PreviousStatus:   StatusAdvancing,
		NewStatus:        StatusAdvancing,
		TriggeredHooks: []TriggeredHook{
			{
				RuleKind:    campaignpack.FrontTriggerProgressAt,
				HookTitle:   "Pier Lockdown",
				HookSummary: "Patrols inspect every vessel.",
			},
		},
	}

	// Default pack -> dm_review.
	dmStore := &fakeHookStore{}
	dmReceipt, err := EmitHooks(context.Background(), dmStore, campaignpack.Default(), front, 1, outcome, "summary")
	if err != nil {
		t.Fatalf("EmitHooks dm_review: %v", err)
	}
	if dmReceipt.ApprovalMode != campaignpack.ApprovalModeDMReview {
		t.Fatalf("ApprovalMode = %q, want dm_review", dmReceipt.ApprovalMode)
	}
	if len(dmStore.proposals) != 1 || len(dmStore.ledgers) != 0 {
		t.Fatalf("expected 1 proposal and 0 ledgers, got %d proposals / %d ledgers", len(dmStore.proposals), len(dmStore.ledgers))
	}
	if dmStore.proposals[0].ProposalKind != proposals.KindLedger {
		t.Errorf("ProposalKind = %q, want %q", dmStore.proposals[0].ProposalKind, proposals.KindLedger)
	}

	// Auto pack -> direct campaign_ledger.
	autoPack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{
			ApprovalKindWorldTick: campaignpack.ApprovalModeAuto,
		},
	}
	autoStore := &fakeHookStore{}
	autoReceipt, err := EmitHooks(context.Background(), autoStore, autoPack, front, 1, outcome, "summary")
	if err != nil {
		t.Fatalf("EmitHooks auto: %v", err)
	}
	if autoReceipt.ApprovalMode != campaignpack.ApprovalModeAuto {
		t.Fatalf("ApprovalMode = %q, want auto", autoReceipt.ApprovalMode)
	}
	if len(autoStore.ledgers) != 1 || len(autoStore.proposals) != 0 {
		t.Fatalf("expected 1 ledger and 0 proposals, got %d ledgers / %d proposals", len(autoStore.ledgers), len(autoStore.proposals))
	}
}
