package drops

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// TestCanClaimEnforcesExactlyOnceAndKindTransitions guards the state machine
// invariants that prevent duplicate claims, expired claims, and mismatched
// actions (e.g., declining a container or opening an offer).
func TestCanClaimEnforcesExactlyOnceAndKindTransitions(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	past := now.Add(-time.Minute)

	cases := []struct {
		name    string
		kind    Kind
		current Status
		target  Status
		expires *time.Time
		wantErr error
	}{
		{"container queued -> opened", KindContainer, StatusQueued, StatusOpened, &future, nil},
		{"container delivered -> opened", KindContainer, StatusDelivered, StatusOpened, nil, nil},
		{"container delivery_failed -> opened", KindContainer, StatusDeliveryFailed, StatusOpened, nil, nil},
		{"message delivered -> opened", KindMessage, StatusDelivered, StatusOpened, nil, nil},
		{"offer delivered -> accepted", KindOffer, StatusDelivered, StatusAccepted, &future, nil},
		{"offer delivery_failed -> declined", KindOffer, StatusDeliveryFailed, StatusDeclined, nil, nil},
		{"duplicate click on opened container", KindContainer, StatusOpened, StatusOpened, nil, ErrAlreadyClaimed},
		{"duplicate click on accepted offer", KindOffer, StatusAccepted, StatusAccepted, nil, ErrAlreadyClaimed},
		{"duplicate click on declined offer", KindOffer, StatusDeclined, StatusAccepted, nil, ErrAlreadyClaimed},
		{"expired status rejected", KindContainer, StatusExpired, StatusOpened, nil, ErrExpired},
		{"past expires_at rejected", KindOffer, StatusDelivered, StatusAccepted, &past, ErrExpired},
		{"exact expires_at boundary rejected", KindContainer, StatusDelivered, StatusOpened, &now, ErrExpired},
		{"container cannot be declined", KindContainer, StatusDelivered, StatusDeclined, nil, ErrInvalidInput},
		{"message cannot be accepted", KindMessage, StatusDelivered, StatusAccepted, nil, ErrInvalidInput},
		{"offer cannot be opened", KindOffer, StatusDelivered, StatusOpened, nil, ErrInvalidInput},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CanClaim(tc.kind, tc.current, tc.target, tc.expires, now)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("CanClaim() unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CanClaim() error = %v, want %v", err, tc.wantErr)
			}
		})
	}

	if !CanDecline(KindOffer, StatusDelivered, &future, now) {
		t.Error("expected unexpired delivered offer to be declinable")
	}
	if CanDecline(KindContainer, StatusDelivered, &future, now) {
		t.Error("expected container drop not to be declinable")
	}
	if CanDecline(KindOffer, StatusAccepted, &future, now) {
		t.Error("expected already-accepted offer not to be declinable")
	}
	if CanDecline(KindOffer, StatusDelivered, &past, now) {
		t.Error("expected expired offer not to be declinable")
	}
}

// TestCanDeliverWithConsentDefaultsOffAndRequiresBothSides ensures opt-in
// tagged drops never deliver unless BOTH the campaign pack module and the
// recipient's personal preference are explicitly enabled.
func TestCanDeliverWithConsentDefaultsOffAndRequiresBothSides(t *testing.T) {
	emptyPack := campaignpack.Default()
	tagEnabledPack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"opt_in_whispers": true},
	}
	umbrellaPack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{ModuleDropsOptIn: true},
	}
	explicitOffPack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"opt_in_whispers": false, ModuleDropsOptIn: false},
	}

	// Untagged drops are never consent-gated.
	if !CanDeliverWithConsent(nil, "", false) {
		t.Error("untagged drop should be allowed even with nil pack and playerOptedIn=false")
	}

	// Tagged drops default to OFF when either side is missing or false.
	if CanDeliverWithConsent(nil, "whispers", true) {
		t.Error("tagged drop must be blocked when pack is nil")
	}
	if CanDeliverWithConsent(emptyPack, "whispers", true) {
		t.Error("tagged drop must be blocked when campaign pack module is unset")
	}
	if CanDeliverWithConsent(explicitOffPack, "whispers", true) {
		t.Error("tagged drop must be blocked when campaign pack module is explicitly false")
	}
	if CanDeliverWithConsent(tagEnabledPack, "whispers", false) {
		t.Error("tagged drop must be blocked when player has not opted in")
	}
	if CanDeliverWithConsent(umbrellaPack, "whispers", false) {
		t.Error("tagged drop must be blocked when umbrella module is on but player has not opted in")
	}

	// Explicit opt_in_<tag>: false must override an enabled drops_opt_in umbrella toggle.
	overrideOffPack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{
			ModuleDropsOptIn:  true,
			"opt_in_whispers": false,
		},
	}
	if CanDeliverWithConsent(overrideOffPack, "whispers", true) {
		t.Error("explicit opt_in_<tag>: false must override drops_opt_in: true")
	}

	// Both sides enabled -> allowed.
	if !CanDeliverWithConsent(tagEnabledPack, "whispers", true) {
		t.Error("tagged drop should be allowed when opt_in_<tag> and player opt-in are both true")
	}
	if !CanDeliverWithConsent(umbrellaPack, "whispers", true) {
		t.Error("tagged drop should be allowed when drops_opt_in and player opt-in are both true")
	}
}

// TestBuildClaimMutationsProducesValidDeterministicMutations verifies that
// every generated VTT outbox mutation passes vtt.ValidateMutation (including
// required payload.name on grant_item) and uses deterministic idempotency keys.
func TestBuildClaimMutationsProducesValidDeterministicMutations(t *testing.T) {
	dropID := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	campID := uuid.MustParse("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")

	payload := RevealPayload{
		RevealText:    "Inside is a sealed supply kit.",
		GrantItemName: "Traveler's Ration Pack",
		GrantItemRef:  "item_ration_pack",
		GrantItemQty:  2,
		CurrencyKey:   "credits",
		CurrencyDelta: 50,
		MeterKey:      "focus",
		MeterDelta:    1,
		ApplyStatus:   "well_rested",
	}

	muts, err := BuildClaimMutations(dropID, campID, "actor-42", "user-99", payload, "corr-123")
	if err != nil {
		t.Fatalf("BuildClaimMutations() unexpected error: %v", err)
	}
	if len(muts) != 4 {
		t.Fatalf("expected 4 mutations, got %d", len(muts))
	}

	wantKeys := map[vtt.MutationKind]string{
		vtt.MutationGrantItem:      "drop:11111111-2222-3333-4444-555555555555:item",
		vtt.MutationAdjustCurrency: "drop:11111111-2222-3333-4444-555555555555:currency",
		vtt.MutationAdjustMeter:    "drop:11111111-2222-3333-4444-555555555555:meter",
		vtt.MutationApplyStatus:    "drop:11111111-2222-3333-4444-555555555555:status",
	}

	for _, m := range muts {
		if err := vtt.ValidateMutation(m); err != nil {
			t.Errorf("mutation %s failed vtt.ValidateMutation: %v", m.Kind, err)
		}
		if got := m.IdempotencyKey; got != wantKeys[m.Kind] {
			t.Errorf("mutation %s idempotency_key = %q, want %q", m.Kind, got, wantKeys[m.Kind])
		}
		if m.CampaignID != campID || m.ExternalActorID != "actor-42" || m.DiscordUserID != "user-99" {
			t.Errorf("mutation %s has wrong scope fields: %+v", m.Kind, m)
		}
		if m.Kind == vtt.MutationGrantItem {
			if m.Payload["name"] != "Traveler's Ration Pack" {
				t.Errorf("grant_item payload.name = %v, want Traveler's Ration Pack", m.Payload["name"])
			}
			if m.Payload["quantity"] != int64(2) {
				t.Errorf("grant_item payload.quantity = %v, want 2", m.Payload["quantity"])
			}
		}
	}

	// GrantItemRef alone must still satisfy vtt.ValidateMutation's payload.name requirement.
	refOnly, err := BuildClaimMutations(dropID, campID, "actor-42", "user-99", RevealPayload{
		GrantItemRef: "item_compass",
	}, "corr-456")
	if err != nil {
		t.Fatalf("ref-only BuildClaimMutations() error: %v", err)
	}
	if len(refOnly) != 1 || refOnly[0].Payload["name"] != "item_compass" || refOnly[0].Payload["quantity"] != int64(1) {
		t.Fatalf("unexpected ref-only mutation: %+v", refOnly)
	}

	// Empty payload produces zero mutations without error.
	empty, err := BuildClaimMutations(dropID, campID, "actor-42", "user-99", RevealPayload{RevealText: "Just a note."}, "corr-789")
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected 0 mutations for narrative-only drop, got len=%d err=%v", len(empty), err)
	}

	// Missing actor is rejected.
	if _, err := BuildClaimMutations(dropID, campID, "", "user-99", payload, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty actor, got %v", err)
	}
}

// TestValidateDropRejectsMalformedInputs ensures required fields, bounds, and
// tag syntax are enforced before any database write.
func TestValidateDropRejectsMalformedInputs(t *testing.T) {
	validPayload := RevealPayload{RevealText: "A folded map."}
	if err := ValidateDrop("12345", KindContainer, "Sealed Parcel", "Wax-stamped envelope", "whispers", validPayload); err != nil {
		t.Fatalf("expected valid drop to pass, got %v", err)
	}

	badCases := []struct {
		name      string
		recipient string
		kind      Kind
		title     string
		summary   string
		tag       string
		payload   RevealPayload
	}{
		{"empty recipient", "", KindContainer, "Title", "", "", validPayload},
		{"invalid kind", "123", Kind("lootbox"), "Title", "", "", validPayload},
		{"empty title", "123", KindMessage, "   ", "", "", validPayload},
		{"overlong title", "123", KindMessage, strings.Repeat("a", MaxTitleRunes+1), "", "", validPayload},
		{"overlong summary", "123", KindMessage, "Title", strings.Repeat("b", MaxSummaryRunes+1), "", validPayload},
		{"invalid opt-in tag chars", "123", KindMessage, "Title", "", "bad tag!", validPayload},
		{"overlong reveal text", "123", KindMessage, "Title", "", "", RevealPayload{RevealText: strings.Repeat("c", MaxRevealTextRunes+1)}},
		{"negative item qty", "123", KindContainer, "Title", "", "", RevealPayload{GrantItemName: "Coin", GrantItemQty: -1}},
		{"currency delta without key", "123", KindContainer, "Title", "", "", RevealPayload{CurrencyDelta: 10}},
		{"meter delta without key", "123", KindContainer, "Title", "", "", RevealPayload{MeterDelta: 1}},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateDrop(tc.recipient, tc.kind, tc.title, tc.summary, tc.tag, tc.payload); !errors.Is(err, ErrInvalidInput) {
				t.Errorf("ValidateDrop() = %v, want ErrInvalidInput", err)
			}
		})
	}
}
