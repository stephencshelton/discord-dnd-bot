package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// TestMatchArtSubjectsPriorityAndDedup verifies deterministic matching across
// all four subject buckets in priority order (personas -> PCs -> world entities
// -> events), deduplication by normalized name, Appearance-over-Style fallback,
// and short-key / word-boundary guards.
func TestMatchArtSubjectsPriorityAndDedup(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"odette_host": {
				Name:         "Odette",
				Instructions: "Late-night interviewer.",
				Style:        "warm broadcast velvet",
				Appearance:   "Porcelain-and-brass host with amber spectacles.",
			},
			"style_only": {
				Name:         "Bram",
				Instructions: "Courier.",
				Style:        "weathered leather satchel and rain-slicked coat",
			},
			"no_visual": {
				Name:         "SilentOne",
				Instructions: "Voice only.",
			},
			"ai": {
				Name:         "Ai",
				Instructions: "Too short to match.",
				Appearance:   "Should never match because name/key < 3 runes.",
			},
		},
		Events: map[string]campaignpack.EventTypeSpec{
			"late_show": {
				Label:       "Guest on After Hours with Odette",
				Description: "Art-deco broadcast studio with velvet curtains and warm desk lamps.",
				Mode:        campaignpack.EventModePersonaThread,
			},
			"market": {
				Label:       "Night Market",
				Description: "Lantern-lit alley of canvas stalls.",
				Mode:        campaignpack.EventModeFormulaScene,
			},
		},
	}

	pcs := []db.PlayerCharacter{
		{Name: "Kessa", Race: "Elf", Class: "Rogue", Notes: "Silver-streaked braid and hooded cloak."},
		{Name: "Throk", Race: "Orc", Class: "Barbarian"},
		{Name: "Ghost", Notes: "Pale drifter in patched wool."},
		{Name: "Bare"},
	}

	entities := []db.WorldEntity{
		// Same name as Persona "Odette" — Persona bucket must win.
		{Kind: db.KindNPC, Name: "Odette", Description: "Duplicate NPC entry that should be deduped."},
		// Same name as Persona "SilentOne" (which had no Appearance/Style) — Entity should provide visual context.
		{Kind: db.KindNPC, Name: "SilentOne", Description: "Cloaked archivist carrying a brass lantern."},
		// Short description supplemented with visual metadata.
		{
			Kind:        db.KindLocation,
			Name:        "Sunken Vault",
			Description: "Flooded marble chamber.",
			Metadata: map[string]any{
				"features": "bioluminescent pillars",
				"region":   "Undercity",
				"status":   "sealed", // non-visual metadata ignored
			},
		},
		// Short entity name that must not match inside "cathedral".
		{Kind: db.KindNPC, Name: "Cat", Description: "Alley tabby with a notched ear."},
	}

	prompt := "Kessa and Throk visit Odette's studio for After Hours with Odette, while SilentOne and style_only wait near the Sunken Vault cathedral. An ai assistant watches."
	got := matchArtSubjects(prompt, pack, pcs, entities)

	// Expected order:
	// 1. Personas (sorted by key): odette_host ("Odette"), style_only ("Bram")
	// 2. PCs (sorted by name): Kessa, Throk
	// 3. Entities (sorted by name): SilentOne, Sunken Vault
	// 4. Events (sorted by key): late_show ("Guest on After Hours with Odette")
	wantNames := []string{
		"Odette",
		"Bram",
		"Kessa",
		"Throk",
		"SilentOne",
		"Sunken Vault",
		"Guest on After Hours with Odette",
	}
	if len(got) != len(wantNames) {
		t.Fatalf("matched %d subjects (%+v), want %d (%v)", len(got), got, len(wantNames), wantNames)
	}
	for i, wantName := range wantNames {
		if got[i].Name != wantName {
			t.Errorf("subject[%d].Name = %q, want %q", i, got[i].Name, wantName)
		}
	}

	// Verify persona preferred Appearance over Style.
	if got[0].Kind != "persona" || got[0].Description != "Porcelain-and-brass host with amber spectacles." {
		t.Errorf("Odette ref = %+v", got[0])
	}
	// Verify persona fell back to Style when Appearance was empty, and matched via key "style_only".
	if got[1].Kind != "persona" || got[1].Description != "weathered leather satchel and rain-slicked coat" {
		t.Errorf("Bram ref = %+v", got[1])
	}
	// Verify PC formatting with and without Notes.
	if got[2].Kind != "player character" || got[2].Description != "Elf Rogue — Silver-streaked braid and hooded cloak." {
		t.Errorf("Kessa ref = %+v", got[2])
	}
	if got[3].Kind != "player character" || got[3].Description != "Orc Barbarian" {
		t.Errorf("Throk ref = %+v", got[3])
	}
	// Verify WorldEntity SilentOne was not shadowed by a skipped visual-less persona.
	if got[4].Kind != "npc" || got[4].Description != "Cloaked archivist carrying a brass lantern." {
		t.Errorf("SilentOne ref = %+v", got[4])
	}
	// Verify short entity description includes visual metadata only.
	if got[5].Kind != "location" || !strings.Contains(got[5].Description, "Flooded marble chamber.") ||
		!strings.Contains(got[5].Description, "features: bioluminescent pillars") ||
		!strings.Contains(got[5].Description, "region: Undercity") ||
		strings.Contains(got[5].Description, "sealed") {
		t.Errorf("Sunken Vault ref = %+v", got[5])
	}
	// Verify event matched via trailing substring after "Guest on ".
	if got[6].Kind != "event" || !strings.Contains(got[6].Description, "Art-deco broadcast studio") {
		t.Errorf("Event ref = %+v", got[6])
	}
}

// TestPromptMentionsBoundaries protects against substring false positives
// (like "cat" in "cathedral" or "an" in "banana") while still matching valid
// later occurrences and possessives.
func TestPromptMentionsBoundaries(t *testing.T) {
	cases := []struct {
		prompt string
		needle string
		want   bool
	}{
		{"a dark cathedral at dusk", "cat", false},
		{"cathedral and a stray cat", "cat", true},
		{"odette's studio desk", "Odette", true},
		{"(kessa) leaps across the roof", "Kessa", true},
		{"an ai in a banana stand", "ai", false},
		{"an ai in a banana stand", "an", false},
		{"k-9 (mk. ii) patrols the dock", "K-9 (Mk. II)", true},
	}
	for _, tc := range cases {
		got := promptMentions(strings.ToLower(tc.prompt), tc.needle)
		if got != tc.want {
			t.Errorf("promptMentions(%q, %q) = %v, want %v", tc.prompt, tc.needle, got, tc.want)
		}
	}
}

type fakeArtRosterStore struct {
	pcs       []db.PlayerCharacter
	pcErr     error
	entities  []db.WorldEntity
	entityErr error
}

func (f fakeArtRosterStore) ListPCs(context.Context, uuid.UUID) ([]db.PlayerCharacter, error) {
	return f.pcs, f.pcErr
}

func (f fakeArtRosterStore) ListAllWorldEntities(context.Context, uuid.UUID) ([]db.WorldEntity, error) {
	return f.entities, f.entityErr
}

// TestLoadArtCampaignContextBestEffort ensures store errors or malformed pack
// JSON degrade gracefully instead of failing /art, while still returning any
// context sources that succeeded.
func TestLoadArtCampaignContextBestEffort(t *testing.T) {
	camp := &db.Campaign{
		ID:     uuid.New(),
		Config: json.RawMessage(`{invalid json`),
	}
	store := fakeArtRosterStore{
		pcErr: errors.New("db hiccup"),
		entities: []db.WorldEntity{
			{Kind: db.KindNPC, Name: "Varek", Description: "Scarred harbor captain in a salt-stained coat."},
		},
	}

	style, subjects := loadArtCampaignContext(context.Background(), store, camp, "Varek stands on the pier", nil)
	if style != "" {
		t.Errorf("expected empty style on invalid pack, got %q", style)
	}
	if len(subjects) != 1 || subjects[0].Name != "Varek" {
		t.Fatalf("expected Varek entity despite pack/PC errors, got %+v", subjects)
	}
}
