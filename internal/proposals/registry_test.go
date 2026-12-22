package proposals

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

type fakeStore struct {
	worldApplied    bool
	worldChange     *db.AppliedChange
	worldErr        error
	ledgerApplied   bool
	ledgerErr       error
	lastLedgerEntry db.LedgerEntry
	lastProposalID  uuid.UUID
	lastReviewerID  string
}

func (f *fakeStore) ApproveProposal(_ context.Context, id uuid.UUID, reviewerID string) (*db.AppliedChange, bool, error) {
	f.lastProposalID = id
	f.lastReviewerID = reviewerID
	return f.worldChange, f.worldApplied, f.worldErr
}

func (f *fakeStore) ApproveLedgerOnlyProposal(_ context.Context, proposalID uuid.UUID, reviewerID string, entry db.LedgerEntry) (bool, error) {
	f.lastProposalID = proposalID
	f.lastReviewerID = reviewerID
	f.lastLedgerEntry = entry
	return f.ledgerApplied, f.ledgerErr
}

// TestRegistryRegistrationRules ensures empty kinds, duplicate kinds, nil
// appliers, and invalid approval modes are rejected, while valid specs register
// cleanly and preserve deterministic registration order.
func TestRegistryRegistrationRules(t *testing.T) {
	reg := NewRegistry()
	noopApply := func(context.Context, db.StateProposal, string) error { return nil }

	if err := reg.Register(KindSpec{Kind: "", Apply: noopApply}); err == nil {
		t.Error("expected error for empty kind")
	}
	if err := reg.Register(KindSpec{Kind: "   ", Apply: noopApply}); err == nil {
		t.Error("expected error for whitespace-only kind")
	}
	if err := reg.Register(KindSpec{Kind: "custom", Apply: nil}); err == nil {
		t.Error("expected error for nil applier")
	}
	if err := reg.Register(KindSpec{Kind: "custom", DefaultApproval: "bogus", Apply: noopApply}); err == nil {
		t.Error("expected error for invalid default approval mode")
	}

	if err := reg.Register(KindSpec{
		Kind:            "rumor",
		Label:           "Rumor",
		DefaultApproval: campaignpack.ApprovalModeAuto,
		Apply:           noopApply,
	}); err != nil {
		t.Fatalf("valid registration failed: %v", err)
	}
	if err := reg.Register(KindSpec{Kind: "rumor", Apply: noopApply}); err == nil {
		t.Error("expected error for duplicate kind registration")
	}
	if err := reg.Register(KindSpec{Kind: "debt", Apply: noopApply}); err != nil {
		t.Fatalf("second valid registration failed: %v", err)
	}

	got, ok := reg.Get("debt")
	if !ok {
		t.Fatal("Get(debt) returned !ok")
	}
	if got.Label != "debt" {
		t.Errorf("default Label = %q, want %q", got.Label, "debt")
	}
	if got.DefaultApproval != campaignpack.ApprovalModeDMReview {
		t.Errorf("default DefaultApproval = %q, want %q", got.DefaultApproval, campaignpack.ApprovalModeDMReview)
	}
	if got.FormatCard == nil {
		t.Error("FormatCard should default to a non-nil formatter")
	}

	list := reg.List()
	if len(list) != 2 || list[0].Kind != "rumor" || list[1].Kind != "debt" {
		t.Errorf("List() order = %+v, want [rumor, debt]", list)
	}
}

// TestResolveApprovalModeHonorsPackOverrides verifies that campaign pack
// approval_policies override kind defaults, kind defaults apply when the pack
// has no override, and unknown kinds fall back safely to dm_review.
func TestResolveApprovalModeHonorsPackOverrides(t *testing.T) {
	reg := NewRegistry()
	noopApply := func(context.Context, db.StateProposal, string) error { return nil }
	if err := reg.Register(KindSpec{
		Kind:            KindWorldState,
		DefaultApproval: campaignpack.ApprovalModeDMReview,
		Apply:           noopApply,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(KindSpec{
		Kind:            "auto_kind",
		DefaultApproval: campaignpack.ApprovalModeAuto,
		Apply:           noopApply,
	}); err != nil {
		t.Fatal(err)
	}

	// Nil pack: use kind defaults, unknown falls back to dm_review.
	if got := reg.ResolveApprovalMode(nil, KindWorldState); got != campaignpack.ApprovalModeDMReview {
		t.Errorf("nil pack world_state = %q, want dm_review", got)
	}
	if got := reg.ResolveApprovalMode(nil, ""); got != campaignpack.ApprovalModeDMReview {
		t.Errorf("nil pack empty kind = %q, want dm_review", got)
	}
	if got := reg.ResolveApprovalMode(nil, "auto_kind"); got != campaignpack.ApprovalModeAuto {
		t.Errorf("nil pack auto_kind = %q, want auto", got)
	}
	if got := reg.ResolveApprovalMode(nil, "unregistered"); got != campaignpack.ApprovalModeDMReview {
		t.Errorf("nil pack unregistered = %q, want dm_review", got)
	}

	// Pack overrides win in both directions (dm_review -> auto, auto -> dm_review).
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{
			KindWorldState: campaignpack.ApprovalModeAuto,
			"auto_kind":    campaignpack.ApprovalModeDMReview,
		},
	}
	if got := reg.ResolveApprovalMode(pack, KindWorldState); got != campaignpack.ApprovalModeAuto {
		t.Errorf("pack override world_state = %q, want auto", got)
	}
	if got := reg.ResolveApprovalMode(pack, ""); got != campaignpack.ApprovalModeAuto {
		t.Errorf("pack override empty kind (normalized to world_state) = %q, want auto", got)
	}
	if got := reg.ResolveApprovalMode(pack, "auto_kind"); got != campaignpack.ApprovalModeDMReview {
		t.Errorf("pack override auto_kind = %q, want dm_review", got)
	}
}

// TestFormatCardsForBuiltinKinds verifies world_state and ledger card
// formatting, editability, colors, and evidence preservation.
func TestFormatCardsForBuiltinKinds(t *testing.T) {
	createProp := db.StateProposal{
		ID:           uuid.New(),
		ProposalKind: KindWorldState,
		Action:       db.ActionCreateEntity,
		EntityKind:   db.KindNPC,
		EntityName:   "Captain Varek",
		Patch:        map[string]any{"description": "Watch captain", "attitude": "friendly"},
		Explanation:  "Introduced at the harbor.",
		Evidence:     "\"I am Captain Varek of the harbor guard.\"",
	}
	createCard := FormatWorldStateCard(createProp)
	if createCard.KindLabel != "World state" {
		t.Errorf("KindLabel = %q, want World state", createCard.KindLabel)
	}
	if !strings.Contains(createCard.Title, "New NPC") {
		t.Errorf("Title = %q, want New NPC", createCard.Title)
	}
	if createCard.Color != colorCreate {
		t.Errorf("Color = %#x, want %#x", createCard.Color, colorCreate)
	}
	if !createCard.Editable {
		t.Error("world_state card should be editable")
	}
	if createCard.Summary != createProp.Explanation {
		t.Errorf("Summary = %q, want %q", createCard.Summary, createProp.Explanation)
	}
	if createCard.Evidence != createProp.Evidence {
		t.Errorf("Evidence = %q, want %q", createCard.Evidence, createProp.Evidence)
	}

	updateProp := createProp
	updateProp.Action = db.ActionUpdateEntity
	updateCard := FormatWorldStateCard(updateProp)
	if !strings.Contains(updateCard.Title, "Update NPC") || updateCard.Color != colorUpdate {
		t.Errorf("update card = %+v, want Update NPC with blue color", updateCard)
	}

	ledgerProp := db.StateProposal{
		ID:           uuid.New(),
		ProposalKind: KindLedger,
		EntityName:   "Oath to Lady Mara",
		Patch:        map[string]any{"description": "Swore to return the signet ring before winter."},
		Evidence:     "\"By the tide, we'll bring it back.\"",
	}
	ledgerCard := FormatLedgerCard(ledgerProp)
	if ledgerCard.KindLabel != "Ledger" {
		t.Errorf("ledger KindLabel = %q, want Ledger", ledgerCard.KindLabel)
	}
	if !strings.Contains(ledgerCard.Title, "Oath to Lady Mara") {
		t.Errorf("ledger Title = %q, want Oath to Lady Mara", ledgerCard.Title)
	}
	if ledgerCard.Summary != "Swore to return the signet ring before winter." {
		t.Errorf("ledger Summary should fall back to patch description, got %q", ledgerCard.Summary)
	}
	if ledgerCard.Editable {
		t.Error("ledger card must not be editable")
	}
}

// TestBuildLedgerEntryPreservesEvidenceAndPayload verifies every proposal maps
// cleanly into a campaign_ledger record with defensive payload copy.
func TestBuildLedgerEntryPreservesEvidenceAndPayload(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	propID := uuid.New()
	prop := db.StateProposal{
		ID:           propID,
		CampaignID:   campID,
		SessionID:    &sessID,
		ProposalKind: "", // empty must normalize to world_state
		EntityName:   "The Sunken Bell",
		Patch:        map[string]any{"description": "An underwater shrine.", "region": "Saltmarsh"},
		Explanation:  "Party discovered the shrine.",
		Evidence:     "\"The bell hangs twenty feet beneath the pier.\"",
	}

	entry := BuildLedgerEntry(prop, "dm-42")
	if entry.CampaignID != campID {
		t.Errorf("CampaignID = %v, want %v", entry.CampaignID, campID)
	}
	if entry.SessionID == nil || *entry.SessionID != sessID {
		t.Errorf("SessionID = %v, want %v", entry.SessionID, sessID)
	}
	if entry.ProposalID == nil || *entry.ProposalID != propID {
		t.Errorf("ProposalID = %v, want %v", entry.ProposalID, propID)
	}
	if entry.Kind != KindWorldState {
		t.Errorf("Kind = %q, want %q", entry.Kind, KindWorldState)
	}
	if entry.Title != "The Sunken Bell" {
		t.Errorf("Title = %q, want The Sunken Bell", entry.Title)
	}
	if entry.Summary != "Party discovered the shrine." {
		t.Errorf("Summary = %q", entry.Summary)
	}
	if entry.Evidence != prop.Evidence {
		t.Errorf("Evidence = %q, want %q", entry.Evidence, prop.Evidence)
	}
	if entry.ApprovedBy != "dm-42" {
		t.Errorf("ApprovedBy = %q, want dm-42", entry.ApprovedBy)
	}
	if entry.Payload["region"] != "Saltmarsh" {
		t.Errorf("Payload[region] = %v, want Saltmarsh", entry.Payload["region"])
	}
	// Mutating entry.Payload must not mutate prop.Patch.
	entry.Payload["region"] = "mutated"
	if prop.Patch["region"] != "Saltmarsh" {
		t.Error("BuildLedgerEntry must copy Payload instead of aliasing prop.Patch")
	}
}

// TestDefaultRegistryAppliers verifies both built-in appliers dispatch to the
// right store method, fire the world hook only on applied world_state changes,
// and return ErrAlreadyDecided on idempotent no-ops.
func TestDefaultRegistryAppliers(t *testing.T) {
	st := &fakeStore{
		worldApplied:  true,
		worldChange:   &db.AppliedChange{SourceKind: db.CanonSourceEntity, SourceID: uuid.New(), DisplayName: "Varek"},
		ledgerApplied: true,
	}
	var hookCalled bool
	reg, err := NewDefaultRegistry(st, func(_ context.Context, _ db.StateProposal, ch *db.AppliedChange) {
		hookCalled = ch != nil && ch.DisplayName == "Varek"
	})
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}

	wsSpec, ok := reg.Get(KindWorldState)
	if !ok {
		t.Fatal("world_state not registered")
	}
	wsProp := db.StateProposal{ID: uuid.New(), CampaignID: uuid.New(), ProposalKind: KindWorldState, EntityName: "Varek"}
	if err := wsSpec.Apply(context.Background(), wsProp, "dm-1"); err != nil {
		t.Fatalf("world_state Apply: %v", err)
	}
	if !hookCalled {
		t.Error("expected world apply hook to be called")
	}

	// Idempotent double-click -> ErrAlreadyDecided, hook must not re-fire.
	hookCalled = false
	st.worldApplied = false
	if err := wsSpec.Apply(context.Background(), wsProp, "dm-1"); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("expected ErrAlreadyDecided, got %v", err)
	}
	if hookCalled {
		t.Error("world apply hook must not fire when proposal was already decided")
	}

	ledgerSpec, ok := reg.Get(KindLedger)
	if !ok {
		t.Fatal("ledger not registered")
	}
	ledgerProp := db.StateProposal{
		ID:           uuid.New(),
		CampaignID:   uuid.New(),
		ProposalKind: KindLedger,
		EntityName:   "Debt repaid",
		Explanation:  "Paid 50gp to the Dockworkers Guild.",
		Evidence:     "\"Here is the fifty gold.\"",
	}
	if err := ledgerSpec.Apply(context.Background(), ledgerProp, "dm-2"); err != nil {
		t.Fatalf("ledger Apply: %v", err)
	}
	if st.lastLedgerEntry.Title != "Debt repaid" || st.lastLedgerEntry.ApprovedBy != "dm-2" {
		t.Errorf("unexpected ledger entry passed to store: %+v", st.lastLedgerEntry)
	}

	st.ledgerApplied = false
	if err := ledgerSpec.Apply(context.Background(), ledgerProp, "dm-2"); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("expected ErrAlreadyDecided for ledger double-click, got %v", err)
	}
}
