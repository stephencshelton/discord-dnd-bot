package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/storage"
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

type fakeArtPortraitStore struct {
	portraits []db.ReferencePortrait
	err       error
}

func (f fakeArtPortraitStore) ListReferencePortraits(context.Context, uuid.UUID) ([]db.ReferencePortrait, error) {
	return f.portraits, f.err
}

type fakeArtBlobReader struct {
	blobs map[string][]byte
	errs  map[string]error
}

func (f fakeArtBlobReader) Get(_ context.Context, key string) ([]byte, error) {
	if err, ok := f.errs[key]; ok {
		return nil, err
	}
	b, ok := f.blobs[key]
	if !ok {
		return nil, errors.New("not found")
	}
	return b, nil
}

// TestLoadArtReferenceImagesOrderCapAndSkipErrors protects three invariants:
//  1. Matched portraits preserve subject priority order and also match subjects
//     mentioned in the prompt that lack text visual notes.
//  2. At most maxArtReferencePortraits (3) portraits are attached per /art call.
//  3. A storage fetch error for one portrait is skipped so remaining portraits
//     still attach.
func TestLoadArtReferenceImagesOrderCapAndSkipErrors(t *testing.T) {
	campID := uuid.New()
	store := fakeArtPortraitStore{
		portraits: []db.ReferencePortrait{
			{CampaignID: campID, SubjectKind: db.PortraitKindPersona, SubjectKey: "odette", SubjectName: "Odette", StorageKey: "portraits/c/persona/odette.png", ContentType: "image/png"},
			{CampaignID: campID, SubjectKind: db.PortraitKindCharacter, SubjectKey: "pc-kessa", SubjectName: "Kessa", StorageKey: "portraits/c/character/pc-kessa.jpg", ContentType: "image/jpeg"},
			{CampaignID: campID, SubjectKind: db.PortraitKindCharacter, SubjectKey: "pc-broken", SubjectName: "Broken", StorageKey: "portraits/c/character/pc-broken.png", ContentType: "image/png"},
			{CampaignID: campID, SubjectKind: db.PortraitKindWorldEntity, SubjectKey: "ent-varek", SubjectName: "Varek", StorageKey: "portraits/c/world_entity/ent-varek.webp", ContentType: "image/webp"},
			{CampaignID: campID, SubjectKind: db.PortraitKindCharacter, SubjectKey: "pc-bare", SubjectName: "Bare", StorageKey: "portraits/c/character/pc-bare.png", ContentType: "image/png"},
			{CampaignID: campID, SubjectKind: db.PortraitKindCharacter, SubjectKey: "pc-extra", SubjectName: "Extra", StorageKey: "portraits/c/character/pc-extra.png", ContentType: "image/png"},
		},
	}
	blobs := fakeArtBlobReader{
		blobs: map[string][]byte{
			"portraits/c/persona/odette.png":          []byte("odette-bytes"),
			"portraits/c/character/pc-kessa.jpg":      []byte("kessa-bytes"),
			"portraits/c/world_entity/ent-varek.webp": []byte("varek-bytes"),
			"portraits/c/character/pc-bare.png":       []byte("bare-bytes"),
			"portraits/c/character/pc-extra.png":      []byte("extra-bytes"),
		},
		errs: map[string]error{
			"portraits/c/character/pc-broken.png": errors.New("s3 timeout"),
		},
	}

	subjects := []prompts.ArtSubjectReference{
		{Name: "Odette", Kind: "persona", Description: "Host"},
		{Name: "Kessa", Kind: "player character", Description: "Elf Rogue"},
		{Name: "Broken", Kind: "player character", Description: "Unreachable blob"},
		{Name: "Varek", Kind: "npc", Description: "Harbor captain"},
	}

	// Prompt also mentions Bare (no text visual description) and Extra (beyond cap of 3).
	refs, names := loadArtReferenceImages(context.Background(), store, blobs, campID, "Odette, Kessa, Broken, Varek, Bare, and Extra meet at the pier", subjects, nil)
	if len(refs) != maxArtReferencePortraits {
		t.Fatalf("got %d refs, want %d (cap)", len(refs), maxArtReferencePortraits)
	}
	wantNames := []string{"Odette", "Kessa", "Varek"}
	for i, want := range wantNames {
		if names[i] != want {
			t.Errorf("names[%d] = %q, want %q", i, names[i], want)
		}
	}
	if refs[0].ContentType != "image/png" || !bytes.Equal(refs[0].Data, []byte("odette-bytes")) {
		t.Errorf("refs[0] = %+v", refs[0])
	}
	if refs[1].ContentType != "image/jpeg" || !bytes.Equal(refs[1].Data, []byte("kessa-bytes")) {
		t.Errorf("refs[1] = %+v", refs[1])
	}
	if refs[2].ContentType != "image/webp" || !bytes.Equal(refs[2].Data, []byte("varek-bytes")) {
		t.Errorf("refs[2] = %+v", refs[2])
	}

	// Verify a subject with no text ArtSubjectReference still matches its portrait via prompt mention.
	refs2, names2 := loadArtReferenceImages(context.Background(), store, blobs, campID, "Bare stands alone in the fog", nil, nil)
	if len(refs2) != 1 || len(names2) != 1 || names2[0] != "Bare" {
		t.Fatalf("expected Bare portrait without text subject, got refs=%d names=%v", len(refs2), names2)
	}
}

// TestLoadArtReferenceImagesNilDependenciesDoNotPanic protects against Go
// typed-nil interface panics when *db.Store or *storage.Store is nil.
func TestLoadArtReferenceImagesNilDependenciesDoNotPanic(t *testing.T) {
	var nilStore *db.Store
	var nilStorage *storage.Store
	refs, names := loadArtReferenceImages(
		context.Background(),
		artPortraitStoreOrNil(nilStore),
		artBlobReaderOrNil(nilStorage),
		uuid.New(),
		"Odette at her desk",
		nil,
		nil,
	)
	if len(refs) != 0 || len(names) != 0 {
		t.Fatalf("expected empty result with nil dependencies, got refs=%d names=%v", len(refs), names)
	}
}

type fakeArtImageGenerator struct {
	textCalls        int
	textPrompt       string
	textB64          string
	textErr          error
	multimodalCalls  int
	multimodalPrompt string
	multimodalRefs   []litellm.ReferenceImage
	multimodalOut    []byte
	multimodalErr    error
}

func (f *fakeArtImageGenerator) GenerateImage(_ context.Context, _, prompt, _ string) (string, string, error) {
	f.textCalls++
	f.textPrompt = prompt
	return "", f.textB64, f.textErr
}

func (f *fakeArtImageGenerator) GenerateImageWithReferences(_ context.Context, _, prompt, _ string, refs []litellm.ReferenceImage) ([]byte, error) {
	f.multimodalCalls++
	f.multimodalPrompt = prompt
	f.multimodalRefs = refs
	return f.multimodalOut, f.multimodalErr
}

// TestGenerateArtImageMultimodalAndAutomaticFallback protects the core /art
// reliability contract: multimodal edits run when portraits are matched, fall
// back transparently to text-only GenerateImage if /v1/images/edits fails, and
// leave the zero-portrait text-only path untouched.
func TestGenerateArtImageMultimodalAndAutomaticFallback(t *testing.T) {
	w := &Worker{}
	subjects := []prompts.ArtSubjectReference{
		{Name: "Odette", Kind: "persona", Description: "Porcelain-and-brass host."},
	}
	refs := []litellm.ReferenceImage{
		{Name: "odette.png", ContentType: "image/png", Data: []byte("ref-png")},
	}

	t.Run("multimodal succeeds without calling text-only", func(t *testing.T) {
		ai := &fakeArtImageGenerator{
			multimodalOut: []byte("multimodal-result"),
			textB64:       base64.StdEncoding.EncodeToString([]byte("text-result")),
		}
		got, err := w.generateArtImage(context.Background(), ai, "dnd-art", "D&D 5e", "Odette at her desk", "", subjects, refs, []string{"Odette"}, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, []byte("multimodal-result")) {
			t.Errorf("got %q, want multimodal-result", got)
		}
		if ai.multimodalCalls != 1 || ai.textCalls != 0 {
			t.Errorf("calls: multimodal=%d text=%d, want 1/0", ai.multimodalCalls, ai.textCalls)
		}
		if !strings.Contains(ai.multimodalPrompt, "Reference portraits attached in order for: Odette.") {
			t.Errorf("multimodal prompt missing reference note: %q", ai.multimodalPrompt)
		}
	})

	t.Run("multimodal failure automatically falls back to text-only", func(t *testing.T) {
		ai := &fakeArtImageGenerator{
			multimodalErr: errors.New("images/edits unsupported"),
			textB64:       base64.StdEncoding.EncodeToString([]byte("fallback-result")),
		}
		got, err := w.generateArtImage(context.Background(), ai, "dnd-art", "D&D 5e", "Odette at her desk", "", subjects, refs, []string{"Odette"}, nil)
		if err != nil {
			t.Fatalf("unexpected error on fallback: %v", err)
		}
		if !bytes.Equal(got, []byte("fallback-result")) {
			t.Errorf("got %q, want fallback-result", got)
		}
		if ai.multimodalCalls != 1 || ai.textCalls != 1 {
			t.Errorf("calls: multimodal=%d text=%d, want 1/1", ai.multimodalCalls, ai.textCalls)
		}
		if strings.Contains(ai.textPrompt, "Reference portraits attached") {
			t.Errorf("text fallback prompt should not mention attached portraits: %q", ai.textPrompt)
		}
	})

	t.Run("zero portraits takes unchanged text-only path", func(t *testing.T) {
		ai := &fakeArtImageGenerator{
			textB64: base64.StdEncoding.EncodeToString([]byte("plain-result")),
		}
		got, err := w.generateArtImage(context.Background(), ai, "dnd-art", "D&D 5e", "A quiet tavern", "", nil, nil, nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, []byte("plain-result")) {
			t.Errorf("got %q, want plain-result", got)
		}
		if ai.multimodalCalls != 0 || ai.textCalls != 1 {
			t.Errorf("calls: multimodal=%d text=%d, want 0/1", ai.multimodalCalls, ai.textCalls)
		}
	})
}

type fakeArtCampaignStore struct {
	byID   map[uuid.UUID]*db.Campaign
	active map[string]*db.Campaign
}

func (f *fakeArtCampaignStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	c, ok := f.byID[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	return c, nil
}

func (f *fakeArtCampaignStore) GetActiveCampaign(_ context.Context, guildID string) (*db.Campaign, error) {
	c, ok := f.active[guildID]
	if !ok {
		return nil, db.ErrNotFound
	}
	return c, nil
}

// TestResolveArtCampaignPrefersSnapshottedCampaignID guards that the worker
// loads the exact campaign snapshotted in GenerateArtPayload.CampaignID even if
// the guild's active_campaign changed before the job ran, and only falls back
// to GetActiveCampaign for legacy payloads with empty CampaignID.
func TestResolveArtCampaignPrefersSnapshottedCampaignID(t *testing.T) {
	snapID := uuid.New()
	activeID := uuid.New()
	foreignID := uuid.New()
	st := &fakeArtCampaignStore{
		byID: map[uuid.UUID]*db.Campaign{
			snapID:    {ID: snapID, GuildID: "g1", Name: "Spore War", System: "PF2e"},
			activeID:  {ID: activeID, GuildID: "g1", Name: "Strahd", System: "D&D 5e"},
			foreignID: {ID: foreignID, GuildID: "g-other", Name: "Foreign Secrets", System: "PF2e"},
		},
		active: map[string]*db.Campaign{
			"g1": {ID: activeID, GuildID: "g1", Name: "Strahd", System: "D&D 5e"},
		},
	}

	t.Run("snapshotted campaign_id wins over changed active_campaign", func(t *testing.T) {
		got := resolveArtCampaign(context.Background(), st, "g1", snapID.String(), nil)
		if got == nil || got.ID != snapID {
			t.Fatalf("got %+v, want snapshotted campaign %s", got, snapID)
		}
	})

	t.Run("foreign-guild snapshotted campaign_id returns nil instead of leaking cross-guild data", func(t *testing.T) {
		got := resolveArtCampaign(context.Background(), st, "g1", foreignID.String(), nil)
		if got != nil {
			t.Fatalf("expected nil for foreign-guild campaign, got %+v", got)
		}
	})

	t.Run("empty campaign_id (legacy payload) falls back to active_campaign", func(t *testing.T) {
		got := resolveArtCampaign(context.Background(), st, "g1", "", nil)
		if got == nil || got.ID != activeID {
			t.Fatalf("got %+v, want active campaign %s", got, activeID)
		}
	})

	t.Run("missing snapshotted campaign_id returns nil instead of leaking active campaign", func(t *testing.T) {
		got := resolveArtCampaign(context.Background(), st, "g1", uuid.New().String(), nil)
		if got != nil {
			t.Fatalf("expected nil for deleted snapshotted campaign, got %+v", got)
		}
	})

	t.Run("invalid snapshotted campaign_id returns nil instead of leaking active campaign", func(t *testing.T) {
		got := resolveArtCampaign(context.Background(), st, "g1", "not-a-uuid", nil)
		if got != nil {
			t.Fatalf("expected nil for invalid campaign_id, got %+v", got)
		}
	})
}
