package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

// TestFilterAutocompleteChoicesCapsAndTruncates guards Discord's autocomplete
// protocol caps: <= 25 choices, each name and value <= 100 runes, prefix
// matches ranked ahead of substring matches, and blank entries dropped.
func TestFilterAutocompleteChoicesCapsAndTruncates(t *testing.T) {
	cands := make([]autocompleteCandidate, 0, 42)
	cands = append(cands,
		autocompleteCandidate{Name: "   ", Value: "empty_name"},
		autocompleteCandidate{Name: "empty_value", Value: "   "},
	)
	for i := 0; i < 40; i++ {
		cands = append(cands, autocompleteCandidate{
			Name:  fmt.Sprintf("Item %02d %s", i, strings.Repeat("é", 120)),
			Value: fmt.Sprintf("key_%02d_%s", i, strings.Repeat("z", 120)),
		})
	}

	got := filterAutocompleteChoices(cands, "")
	if len(got) != maxAutocompleteChoices {
		t.Fatalf("len(got) = %d, want %d", len(got), maxAutocompleteChoices)
	}
	for i, ch := range got {
		s, ok := ch.(discord.AutocompleteChoiceString)
		if !ok {
			t.Fatalf("choice %d has unexpected type %T", i, ch)
		}
		if n := utf8.RuneCountInString(s.Name); n == 0 || n > maxAutocompleteNameRunes {
			t.Errorf("choice %d Name rune count = %d, want 1..%d", i, n, maxAutocompleteNameRunes)
		}
		if n := utf8.RuneCountInString(s.Value); n == 0 || n > maxAutocompleteValueRunes {
			t.Errorf("choice %d Value rune count = %d, want 1..%d", i, n, maxAutocompleteValueRunes)
		}
	}

	// Prefix matches must precede substring-only matches, case-insensitively.
	ranked := filterAutocompleteChoices([]autocompleteCandidate{
		{Name: "Healing Potion", Value: "healing_potion"},
		{Name: "Potion of Flying", Value: "potion_flying"},
		{Name: "Iron Shield", Value: "iron_shield"},
	}, "POTION")
	if len(ranked) != 2 {
		t.Fatalf("len(ranked) = %d, want 2", len(ranked))
	}
	first := ranked[0].(discord.AutocompleteChoiceString)
	second := ranked[1].(discord.AutocompleteChoiceString)
	if first.Value != "potion_flying" || second.Value != "healing_potion" {
		t.Errorf("ranking = [%s, %s], want [potion_flying, healing_potion]", first.Value, second.Value)
	}
}

// TestAutocompleteCandidateBuilders verifies the pure candidate builders for
// clocks, meters, shop items/recipes/categories, events, personas, sessions,
// modules, approval kinds, and proposal kinds.
func TestAutocompleteCandidateBuilders(t *testing.T) {
	clocks := clockAutocompleteCandidates([]trackers.Clock{
		{Key: "siege_timer", Label: "Siege Countdown"},
		{Key: "heat", Label: "heat"},
	})
	if len(clocks) != 2 || clocks[0].Name != "Siege Countdown (siege_timer)" || clocks[1].Name != "heat" {
		t.Errorf("clockAutocompleteCandidates = %+v", clocks)
	}

	// Meter keys deduplicate across characters and sort deterministically.
	meters := meterKeyAutocompleteCandidates([]trackers.CharacterTracker{
		{Key: "stress", Label: "Stress"},
		{Key: "stress", Label: "Stress"},
		{Key: "ammo", Label: "Ammo"},
	})
	if len(meters) != 2 || meters[0].Value != "ammo" || meters[1].Value != "stress" {
		t.Errorf("meterKeyAutocompleteCandidates = %+v", meters)
	}

	pack := &campaignpack.Pack{
		Modules: map[string]bool{"catalog": true, "custom_mod": false},
		Personas: map[string]campaignpack.Persona{
			"quartermaster": {Name: "Quartermaster", Style: "gruff_veteran"},
		},
		ApprovalPolicies: map[string]campaignpack.ApprovalMode{
			"catalog": campaignpack.ApprovalModeAuto,
		},
		Events: map[string]campaignpack.EventTypeSpec{
			"patrol": {Label: "Night Patrol", ApprovalKind: "patrol_event"},
			"secret": {Label: "Patron Summons", Access: campaignpack.EventAccessDMOnly},
		},
		Catalog: &campaignpack.CatalogSpec{
			Items: map[string]campaignpack.CatalogItemSpec{
				"potion": {Name: "Healing Potion", Category: "consumables"},
			},
			Recipes: map[string]campaignpack.CatalogRecipeSpec{
				"bomb": {Name: "Alchemist Fire", Category: "alchemy"},
			},
		},
	}

	if items := shopAutocompleteCandidates(pack, "item", ""); len(items) != 1 || items[0].Value != "potion" {
		t.Errorf("shop item candidates = %+v", items)
	}
	if recipes := shopAutocompleteCandidates(pack, "recipe", ""); len(recipes) != 1 || recipes[0].Value != "bomb" {
		t.Errorf("shop recipe candidates = %+v", recipes)
	}
	if cats := shopAutocompleteCandidates(pack, "category", ""); len(cats) != 2 || cats[0].Value != "alchemy" || cats[1].Value != "consumables" {
		t.Errorf("shop all-tab categories = %+v", cats)
	}
	if cats := shopAutocompleteCandidates(pack, "category", "recipes"); len(cats) != 1 || cats[0].Value != "alchemy" {
		t.Errorf("shop recipes-tab categories = %+v", cats)
	}

	if evTypes := eventTypeAutocompleteCandidates(pack, false); len(evTypes) != 1 || evTypes[0].Value != "patrol" {
		t.Errorf("eventTypeAutocompleteCandidates(includeDMOnly=false) = %+v, want only player event patrol", evTypes)
	}
	if evTypes := eventTypeAutocompleteCandidates(pack, true); len(evTypes) != 2 || evTypes[0].Value != "patrol" || evTypes[1].Value != "secret" {
		t.Errorf("eventTypeAutocompleteCandidates(includeDMOnly=true) = %+v, want patrol and secret", evTypes)
	}

	activeID := uuid.New()
	doneID := uuid.New()
	activeEvs := activeEventAutocompleteCandidates([]db.AsyncEvent{
		{ID: activeID, EventTypeKey: "patrol", Status: string(asyncevents.StatusActive)},
		{ID: doneID, EventTypeKey: "patrol", Status: string(asyncevents.StatusCompleted)},
	})
	if len(activeEvs) != 1 || activeEvs[0].Value != activeID.String() {
		t.Errorf("activeEventAutocompleteCandidates = %+v, want only active event %s", activeEvs, activeID)
	}

	if personas := personaAutocompleteCandidates(pack); len(personas) != 1 || personas[0].Name != "Quartermaster (quartermaster)" || personas[0].Value != "quartermaster" {
		t.Errorf("personaAutocompleteCandidates = %+v", personas)
	}

	// Personas whose display name already includes parentheses must still emit
	// the human-readable label as Name and strictly the slug key as Value.
	parenPack := &campaignpack.Pack{
		Personas: map[string]campaignpack.Persona{
			"zev": {Name: "Zev (Borant PR Agent)"},
		},
	}
	zevChoices := filterAutocompleteChoices(personaAutocompleteCandidates(parenPack), "zev")
	if len(zevChoices) != 1 {
		t.Fatalf("zev autocomplete choices = %d, want 1", len(zevChoices))
	}
	zevChoice := zevChoices[0].(discord.AutocompleteChoiceString)
	if zevChoice.Name != "Zev (Borant PR Agent) (zev)" || zevChoice.Value != "zev" {
		t.Errorf("zev choice = {Name:%q Value:%q}, want Name=%q Value=%q",
			zevChoice.Name, zevChoice.Value, "Zev (Borant PR Agent) (zev)", "zev")
	}

	olderID, newerID := uuid.New(), uuid.New()
	older := time.Date(2026, 1, 10, 18, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 2, 10, 18, 0, 0, 0, time.UTC)
	sessCands := sessionAutocompleteCandidates([]db.Session{
		{ID: olderID, Status: "complete", StartedAt: older},
		{ID: newerID, Status: "failed", StartedAt: newer},
		{ID: newerID, Status: "failed", StartedAt: newer}, // duplicate
	})
	if len(sessCands) != 2 || sessCands[0].Value != newerID.String() || sessCands[1].Value != olderID.String() {
		t.Errorf("sessionAutocompleteCandidates = %+v, want newest first without duplicates", sessCands)
	}

	mods := moduleAutocompleteCandidates(pack)
	var sawCatalogOn, sawCustom bool
	for _, m := range mods {
		if m.Value == "catalog" && strings.Contains(m.Name, "(on)") {
			sawCatalogOn = true
		}
		if m.Value == "custom_mod" {
			sawCustom = true
		}
	}
	if !sawCatalogOn || !sawCustom {
		t.Errorf("moduleAutocompleteCandidates missing expected entries: %+v", mods)
	}

	approvals := approvalKindAutocompleteCandidates(pack, defaultFormatRegistry)
	var sawPatrolKind, sawWorldState bool
	for _, a := range approvals {
		if a.Value == "patrol_event" {
			sawPatrolKind = true
		}
		if a.Value == proposals.KindWorldState {
			sawWorldState = true
		}
	}
	if !sawPatrolKind || !sawWorldState {
		t.Errorf("approvalKindAutocompleteCandidates missing expected kinds: %+v", approvals)
	}

	propKinds := proposalKindAutocompleteCandidates(defaultFormatRegistry)
	if len(propKinds) < 2 {
		t.Errorf("proposalKindAutocompleteCandidates = %+v, want at least world_state and ledger", propKinds)
	}

	// Also verify dynamic underscored persona style renders with *...* instead of _..._.
	cfgSummary := formatCampaignConfigSummary("Test", pack)
	if !strings.Contains(cfgSummary, "*(gruff_veteran)*") {
		t.Errorf("formatCampaignConfigSummary should wrap style in *...*, got:\n%s", cfgSummary)
	}
}
