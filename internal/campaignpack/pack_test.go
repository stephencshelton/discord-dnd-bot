package campaignpack

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// TestParseEmptyAndDefault ensures empty input and "{}" produce a valid v1
// pack with all optional modules disabled and dm_review as the default approval
// mode, preserving backward compatibility for existing campaign rows.
func TestParseEmptyAndDefault(t *testing.T) {
	for _, raw := range []string{"", "   ", "{}"} {
		p, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", raw, err)
		}
		if p.Version != SupportedVersion {
			t.Errorf("Parse(%q).Version = %d, want %d", raw, p.Version, SupportedVersion)
		}
		if p.ModuleEnabled("downtime") {
			t.Errorf("Parse(%q): unset module must default to false", raw)
		}
		if got := p.ApprovalModeFor("create_entity", ""); got != ApprovalModeDMReview {
			t.Errorf("Parse(%q).ApprovalModeFor() = %q, want %q", raw, got, ApprovalModeDMReview)
		}
	}
}

// TestParseValidFullPack verifies round-trip parsing, validation, marshaling,
// and helper accessors on a complete generic campaign pack.
func TestParseValidFullPack(t *testing.T) {
	raw := `{
		"version": 1,
		"modules": {
			"downtime": true,
			"audit_log": false
		},
		"personas": {
			"chronicler": {
				"name": "The Chronicler",
				"instructions": "Summarize events concisely in third person.",
				"style": "matter-of-fact",
				"color": 3447003
			}
		},
		"channels": {
			"broadcast_channel_id": "123456789012345678",
			"downtime_channel_id": "234567890123456789",
			"audit_log_channel_id": "345678901234567890"
		},
		"formulas": {
			"standard_dc": "10 + 2 * tier",
			"contested_dc": "10 + mod + tier"
		},
		"approval_policies": {
			"create_entity": "dm_review",
			"downtime_roll": "auto"
		}
	}`

	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse valid pack failed: %v", err)
	}
	if !p.ModuleEnabled("downtime") {
		t.Error("expected downtime module to be enabled")
	}
	if p.ModuleEnabled("audit_log") {
		t.Error("expected audit_log module to be disabled")
	}
	if p.ModuleEnabled("missing") {
		t.Error("expected missing module to be disabled")
	}
	if got := p.ApprovalModeFor("downtime_roll", ApprovalModeDMReview); got != ApprovalModeAuto {
		t.Errorf("ApprovalModeFor(downtime_roll) = %q, want %q", got, ApprovalModeAuto)
	}
	if got := p.ApprovalModeFor("create_entity", ApprovalModeAuto); got != ApprovalModeDMReview {
		t.Errorf("ApprovalModeFor(create_entity) = %q, want %q", got, ApprovalModeDMReview)
	}
	if got := p.ApprovalModeFor("unset_kind", ApprovalModeAuto); got != ApprovalModeAuto {
		t.Errorf("ApprovalModeFor(unset_kind, auto) = %q, want %q", got, ApprovalModeAuto)
	}
	if got := p.ApprovalModeFor("unset_kind", ""); got != ApprovalModeDMReview {
		t.Errorf("ApprovalModeFor(unset_kind, empty) = %q, want %q", got, ApprovalModeDMReview)
	}

	dc, err := p.EvalFormula("standard_dc", map[string]int{"tier": 3})
	if err != nil {
		t.Fatalf("EvalFormula(standard_dc) error: %v", err)
	}
	if dc != 16 {
		t.Errorf("standard_dc(tier=3) = %d, want 16", dc)
	}

	marshaled, err := p.Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	reparsed, err := Parse(marshaled)
	if err != nil {
		t.Fatalf("re-Parse after Marshal failed: %v", err)
	}
	if !reparsed.ModuleEnabled("downtime") || reparsed.Personas["chronicler"].Name != "The Chronicler" {
		t.Errorf("round-trip mismatch: %+v", reparsed)
	}
}

// TestParseRejectsUnknownFieldsAndTrailingData guards strict decoding so typos
// in imported JSON files fail loudly instead of being silently ignored.
func TestParseRejectsUnknownFieldsAndTrailingData(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"unknown top-level field", `{"version": 1, "unknown_key": true}`},
		{"unknown persona field", `{"personas": {"a": {"name": "A", "instructions": "Hi", "extra": 1}}}`},
		{"unknown channel field", `{"channels": {"other_channel_id": "123"}}`},
		{"trailing JSON object", `{"version": 1}{"version": 1}`},
		{"malformed JSON", `{"version": 1`},
		{"json null root", `null`},
		{"json array root", `[]`},
		{"json primitive root", `123`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); err == nil {
				t.Fatalf("Parse(%s) succeeded, want error", tc.raw)
			}
		})
	}
}

// TestParseRejectsOversizedPack guards the MaxPackBytes cap against oversized
// uploads before JSON decoding runs.
func TestParseRejectsOversizedPack(t *testing.T) {
	oversized := bytes.Repeat([]byte(" "), MaxPackBytes+1)
	if _, err := Parse(oversized); err == nil {
		t.Fatal("expected error for oversized pack")
	}
}

// TestValidateRejectsInvalidSchemas verifies every schema invariant: version,
// key characters, persona bounds/color, channel snowflake format, formula
// syntax, approval mode values, and collection caps.
func TestValidateRejectsInvalidSchemas(t *testing.T) {
	tooManyModules := make(map[string]bool, MaxModules+1)
	for i := 0; i <= MaxModules; i++ {
		tooManyModules["m"+strings.Repeat("x", 2)+string(rune('a'+i%26))+string(rune('0'+i/26))] = true
	}

	cases := []struct {
		name string
		pack *Pack
	}{
		{"nil pack", nil},
		{"unsupported version", &Pack{Version: 99}},
		{"negative version", &Pack{Version: -1}},
		{"empty module key", &Pack{Version: 1, Modules: map[string]bool{"": true}}},
		{"invalid module key char", &Pack{Version: 1, Modules: map[string]bool{"bad key!": true}}},
		{"overlong key", &Pack{Version: 1, Modules: map[string]bool{strings.Repeat("a", MaxKeyLen+1): true}}},
		{"too many modules", &Pack{Version: 1, Modules: tooManyModules}},
		{"persona empty name", &Pack{Version: 1, Personas: map[string]Persona{"p": {Name: "   ", Instructions: "ok"}}}},
		{"persona empty instructions", &Pack{Version: 1, Personas: map[string]Persona{"p": {Name: "A", Instructions: ""}}}},
		{"persona overlong name", &Pack{Version: 1, Personas: map[string]Persona{"p": {Name: strings.Repeat("a", MaxPersonaNameLen+1), Instructions: "ok"}}}},
		{"persona overlong instructions", &Pack{Version: 1, Personas: map[string]Persona{"p": {Name: "A", Instructions: strings.Repeat("a", MaxPersonaInstructionsLen+1)}}}},
		{"persona overlong style", &Pack{Version: 1, Personas: map[string]Persona{"p": {Name: "A", Instructions: "ok", Style: strings.Repeat("s", MaxPersonaStyleLen+1)}}}},
		{"persona negative color", &Pack{Version: 1, Personas: map[string]Persona{"p": {Name: "A", Instructions: "ok", Color: -1}}}},
		{"persona color exceeds 24-bit", &Pack{Version: 1, Personas: map[string]Persona{"p": {Name: "A", Instructions: "ok", Color: MaxEmbedColor + 1}}}},
		{"non-numeric channel ID", &Pack{Version: 1, Channels: ChannelBindings{BroadcastChannelID: "#general"}}},
		{"overlong channel ID", &Pack{Version: 1, Channels: ChannelBindings{AuditLogChannelID: strings.Repeat("1", MaxChannelIDLen+1)}}},
		{"invalid formula syntax", &Pack{Version: 1, Formulas: map[string]string{"dc": "10 + * 2"}}},
		{"empty formula", &Pack{Version: 1, Formulas: map[string]string{"dc": ""}}},
		{"invalid approval mode", &Pack{Version: 1, ApprovalPolicies: map[string]ApprovalMode{"create_entity": "yolo"}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(tc.pack); err == nil {
				t.Fatalf("Validate(%s) succeeded, want error", tc.name)
			}
		})
	}
}

// TestNilPackHelpersSafe verifies nil-receiver safety on Pack helper methods.
func TestNilPackHelpersSafe(t *testing.T) {
	var p *Pack
	if p.ModuleEnabled("x") {
		t.Error("nil pack ModuleEnabled must be false")
	}
	if got := p.ApprovalModeFor("x", ""); got != ApprovalModeDMReview {
		t.Errorf("nil pack ApprovalModeFor = %q, want %q", got, ApprovalModeDMReview)
	}
	if _, err := p.EvalFormula("x", nil); err == nil {
		t.Error("nil pack EvalFormula must error")
	}
	raw, err := p.Marshal()
	if err != nil {
		t.Fatalf("nil pack Marshal error: %v", err)
	}
	var decoded Pack
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal nil-pack output: %v", err)
	}
	if decoded.Version != SupportedVersion {
		t.Errorf("decoded.Version = %d, want %d", decoded.Version, SupportedVersion)
	}
}

// TestParsePackEvents verifies valid formula_scene and persona_thread event
// definitions parse cleanly and invalid references or bounds are rejected.
func TestParsePackEvents(t *testing.T) {
	validJSON := `{
		"version": 1,
		"modules": {"events": true},
		"personas": {
			"host": {"name": "The Host", "instructions": "Ask sharp questions."}
		},
		"formulas": {
			"work_dc": "10 + 2 * tier"
		},
		"events": {
			"workshop": {
				"label": "Workshop Montage",
				"mode": "formula_scene",
				"formula_key": "work_dc",
				"stat_key": "craft",
				"clock_key": "downtime",
				"clock_cost": 4,
				"success_outcome": {"ledger_summary": "Success!", "meter_key": "renown", "meter_delta": 1}
			},
			"interview": {
				"label": "Patron Interview",
				"mode": "persona_thread",
				"access": "dm_only",
				"persona_key": "host",
				"max_turns": 6
			},
			"open_chat": {
				"label": "Open Chat",
				"mode": "persona_thread",
				"access": "player",
				"persona_key": "host"
			}
		}
	}`
	pack, err := Parse([]byte(validJSON))
	if err != nil {
		t.Fatalf("Parse valid events pack failed: %v", err)
	}
	if got := pack.Events["workshop"].EffectiveMaxTurns(); got != DefaultFormulaSceneMaxTurns {
		t.Errorf("workshop EffectiveMaxTurns = %d, want %d", got, DefaultFormulaSceneMaxTurns)
	}
	if got := pack.Events["workshop"].EffectiveAccess(); got != EventAccessPlayer {
		t.Errorf("workshop EffectiveAccess = %q, want %q", got, EventAccessPlayer)
	}
	if pack.Events["workshop"].IsDMOnly() {
		t.Error("workshop with omitted access must not be DM-only")
	}
	if got := pack.Events["interview"].EffectiveMaxTurns(); got != 6 {
		t.Errorf("interview EffectiveMaxTurns = %d, want 6", got)
	}
	if got := pack.Events["interview"].EffectiveAccess(); got != EventAccessDMOnly || !pack.Events["interview"].IsDMOnly() {
		t.Errorf("interview access = %q (IsDMOnly=%v), want %q (true)", got, pack.Events["interview"].IsDMOnly(), EventAccessDMOnly)
	}
	if got := pack.Events["open_chat"].EffectiveAccess(); got != EventAccessPlayer || pack.Events["open_chat"].IsDMOnly() {
		t.Errorf("open_chat access = %q (IsDMOnly=%v), want %q (false)", got, pack.Events["open_chat"].IsDMOnly(), EventAccessPlayer)
	}

	invalidCases := map[string]string{
		"bad_mode":         `{"events":{"e":{"label":"E","mode":"unknown"}}}`,
		"bad_access":       `{"events":{"e":{"label":"E","mode":"formula_scene","access":"invite_only"}}}`,
		"missing_persona":  `{"events":{"e":{"label":"E","mode":"persona_thread","persona_key":"nope"}}}`,
		"missing_formula":  `{"events":{"e":{"label":"E","mode":"formula_scene","formula_key":"nope"}}}`,
		"clock_no_key":     `{"events":{"e":{"label":"E","mode":"formula_scene","clock_cost":2}}}`,
		"negative_cost":    `{"events":{"e":{"label":"E","mode":"formula_scene","currency_key":"gold","currency_cost":-5}}}`,
		"max_turns_exceed": `{"events":{"e":{"label":"E","mode":"persona_thread","max_turns":99}}}`,
	}
	for name, raw := range invalidCases {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("case %s: expected Parse error, got nil", name)
		}
	}
}

// TestParsePackCatalog verifies valid storefront items and crafting recipes
// parse cleanly while invalid prices, missing VTT item refs, or invalid recipe
// inputs are rejected.
func TestParsePackCatalog(t *testing.T) {
	validJSON := `{
		"version": 1,
		"modules": {"catalog": true},
		"formulas": {"craft_dc": "12 + tier"},
		"catalog": {
			"items": {
				"torch": {
					"name": "Torch",
					"category": "Gear",
					"price": 1,
					"currency_key": "copper",
					"stock_limit": 20,
					"per_player_limit": 5,
					"vtt_item_ref": "item.torch"
				}
			},
			"recipes": {
				"iron_dagger": {
					"name": "Iron Dagger",
					"category": "Weapons",
					"inputs": [{"name": "Iron Ingot", "quantity": 2}],
					"clock_key": "downtime",
					"clock_cost": 4,
					"formula_key": "craft_dc",
					"output_item_ref": "item.iron_dagger"
				}
			}
		}
	}`
	pack, err := Parse([]byte(validJSON))
	if err != nil {
		t.Fatalf("Parse valid catalog pack failed: %v", err)
	}
	if pack.Catalog == nil || pack.Catalog.Items["torch"].EffectiveQuantity() != 1 || pack.Catalog.Recipes["iron_dagger"].EffectiveOutputQuantity() != 1 {
		t.Fatalf("unexpected parsed catalog: %+v", pack.Catalog)
	}

	invalidCases := map[string]string{
		"missing_vtt_ref":  `{"catalog":{"items":{"x":{"name":"X","price":5,"currency_key":"gold"}}}}`,
		"negative_price":   `{"catalog":{"items":{"x":{"name":"X","price":-1,"currency_key":"gold","vtt_item_ref":"r"}}}}`,
		"price_no_curr":    `{"catalog":{"items":{"x":{"name":"X","price":5,"vtt_item_ref":"r"}}}}`,
		"recipe_bad_input": `{"catalog":{"recipes":{"r":{"name":"R","inputs":[{"name":"Ore","quantity":0}],"output_item_ref":"o"}}}}`,
		"recipe_bad_form":  `{"catalog":{"recipes":{"r":{"name":"R","formula_key":"missing","output_item_ref":"o"}}}}`,
	}
	for name, raw := range invalidCases {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("case %s: expected Parse error, got nil", name)
		}
	}
}

// TestParseFrontsValidAndDefaults verifies that campaign packs with optional
// fronts parse cleanly, apply DefaultFrontMaxProgress when max_progress is
// omitted, and preserve strict unknown-field rejection and empty-pack compat.
func TestParseFrontsValidAndDefaults(t *testing.T) {
	raw := `{
		"version": 1,
		"formulas": {
			"faction_dc": "10 + tier * 2"
		},
		"fronts": {
			"trade_guild": {
				"name": "River Trade Guild",
				"goal": "Secure the northern toll road",
				"difficulty_formula": "faction_dc",
				"modifier": 2,
				"schedule_interval_hours": 168,
				"trigger_rules": [
					{
						"kind": "stalled_for",
						"threshold": 2,
						"hook_title": "Caravan Supply Shortage",
						"hook_summary": "Merchants seek escorts after repeated delays."
					},
					{
						"kind": "progress_at",
						"threshold": 4,
						"hook_title": "Toll Gate Erected",
						"hook_summary": "The guild levies tariffs on river traffic."
					},
					{
						"kind": "status_is",
						"status": "completed",
						"hook_title": "Northern Monopoly",
						"hook_summary": "The guild controls every crossing."
					}
				]
			}
		}
	}`
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse valid fronts pack failed: %v", err)
	}
	f, ok := p.Fronts["trade_guild"]
	if !ok {
		t.Fatalf("front trade_guild missing after parse")
	}
	if got := f.EffectiveMaxProgress(); got != DefaultFrontMaxProgress {
		t.Errorf("EffectiveMaxProgress() = %d, want %d", got, DefaultFrontMaxProgress)
	}
	if len(f.TriggerRules) != 3 {
		t.Errorf("len(TriggerRules) = %d, want 3", len(f.TriggerRules))
	}

	// Empty pack remains 100% backward compatible.
	empty, err := Parse([]byte(`{}`))
	if err != nil {
		t.Fatalf("Parse empty pack failed: %v", err)
	}
	if len(empty.Fronts) != 0 {
		t.Errorf("empty pack should have 0 fronts, got %d", len(empty.Fronts))
	}
}

// TestParseFrontsRejectsInvalidSpecs ensures unknown fields, missing formula
// references, invalid trigger rules, and negative schedule intervals are
// rejected at parse time.
func TestParseFrontsRejectsInvalidSpecs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "unknown_field",
			raw:  `{"fronts":{"a":{"name":"A","bogus":1}}}`,
		},
		{
			name: "missing_name",
			raw:  `{"fronts":{"a":{"goal":"do something"}}}`,
		},
		{
			name: "undefined_formula",
			raw:  `{"fronts":{"a":{"name":"A","difficulty_formula":"missing"}}}`,
		},
		{
			name: "negative_interval",
			raw:  `{"fronts":{"a":{"name":"A","schedule_interval_hours":-1}}}`,
		},
		{
			name: "max_progress_too_large",
			raw:  `{"fronts":{"a":{"name":"A","max_progress":101}}}`,
		},
		{
			name: "invalid_trigger_kind",
			raw:  `{"fronts":{"a":{"name":"A","trigger_rules":[{"kind":"nope","hook_title":"H"}]}}}`,
		},
		{
			name: "stalled_for_zero_threshold",
			raw:  `{"fronts":{"a":{"name":"A","trigger_rules":[{"kind":"stalled_for","threshold":0,"hook_title":"H"}]}}}`,
		},
		{
			name: "progress_at_above_max",
			raw:  `{"fronts":{"a":{"name":"A","max_progress":4,"trigger_rules":[{"kind":"progress_at","threshold":5,"hook_title":"H"}]}}}`,
		},
		{
			name: "status_is_invalid_status",
			raw:  `{"fronts":{"a":{"name":"A","trigger_rules":[{"kind":"status_is","status":"unknown","hook_title":"H"}]}}}`,
		},
		{
			name: "missing_hook_title",
			raw:  `{"fronts":{"a":{"name":"A","trigger_rules":[{"kind":"status_is","status":"crisis"}]}}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); err == nil {
				t.Errorf("Parse(%s) succeeded, want error", tc.name)
			}
		})
	}
}

// TestParseBroadcastValid verifies optional broadcast pack configuration parses
// cleanly and preserves backward compatibility with empty {} packs.
func TestParseBroadcastValid(t *testing.T) {
	empty, err := Parse([]byte(`{}`))
	if err != nil {
		t.Fatalf("Parse({}) unexpected error: %v", err)
	}
	if empty.Broadcast != nil {
		t.Fatalf("expected nil Broadcast on {}, got %+v", empty.Broadcast)
	}

	raw := `{
		"version": 1,
		"modules": {"broadcast": true, "fronts": true},
		"personas": {
			"announcer": {
				"name": "Town Crier",
				"instructions": "Deliver concise dispatches grounded only in verified reports.",
				"style": "crisp"
			}
		},
		"broadcast": {
			"persona_key": "announcer",
			"title": "Harbor Dispatch",
			"schedule_interval_hours": 168,
			"background_templates": [
				"Merchant barges await tide clearance at the south pier.",
				"Lantern crews check the seawall beacons before dusk."
			],
			"include_fronts": true
		}
	}`
	pack, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse(valid broadcast) unexpected error: %v", err)
	}
	if pack.Broadcast == nil {
		t.Fatal("expected non-nil Broadcast")
	}
	if pack.Broadcast.PersonaKey != "announcer" || pack.Broadcast.Title != "Harbor Dispatch" {
		t.Errorf("unexpected broadcast metadata: %+v", pack.Broadcast)
	}
	if pack.Broadcast.ScheduleIntervalHours != 168 || !pack.Broadcast.IncludeFronts {
		t.Errorf("unexpected broadcast schedule/fronts: %+v", pack.Broadcast)
	}
	if len(pack.Broadcast.BackgroundTemplates) != 2 {
		t.Errorf("len(BackgroundTemplates) = %d, want 2", len(pack.Broadcast.BackgroundTemplates))
	}
}

// TestParseBroadcastRejectsInvalid verifies broadcast validation rejects
// undefined persona references, negative schedules, oversized fields, and
// unknown JSON fields.
func TestParseBroadcastRejectsInvalid(t *testing.T) {
	tooMany := make([]string, MaxBroadcastTemplates+1)
	for i := range tooMany {
		tooMany[i] = `"ambient item"`
	}
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "undefined_persona",
			raw:  `{"broadcast":{"persona_key":"missing"}}`,
		},
		{
			name: "negative_schedule",
			raw:  `{"broadcast":{"schedule_interval_hours":-1}}`,
		},
		{
			name: "title_too_long",
			raw:  `{"broadcast":{"title":"` + strings.Repeat("a", MaxPersonaNameLen+1) + `"}}`,
		},
		{
			name: "empty_background_template",
			raw:  `{"broadcast":{"background_templates":["   "]}}`,
		},
		{
			name: "background_template_too_long",
			raw:  `{"broadcast":{"background_templates":["` + strings.Repeat("x", MaxEventDescriptionLen+1) + `"]}}`,
		},
		{
			name: "too_many_background_templates",
			raw:  `{"broadcast":{"background_templates":[` + strings.Join(tooMany, ",") + `]}}`,
		},
		{
			name: "unknown_field",
			raw:  `{"broadcast":{"unknown_knob":true}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); err == nil {
				t.Errorf("Parse(%s) succeeded, want error", tc.name)
			}
		})
	}
}

// TestParsePromptTuningValidAndCompat verifies per-campaign prompt tuning
// round-trips cleanly through Parse/Marshal, IsEmpty handles nil/blank/populated
// receivers, and packs omitting "prompts" remain backward compatible.
func TestParsePromptTuningValidAndCompat(t *testing.T) {
	empty, err := Parse([]byte(`{}`))
	if err != nil {
		t.Fatalf("Parse({}) unexpected error: %v", err)
	}
	if empty.Prompts != nil {
		t.Fatalf("expected nil Prompts on {}, got %+v", empty.Prompts)
	}
	if !empty.Prompts.IsEmpty() {
		t.Error("nil PromptTuning.IsEmpty() = false, want true")
	}
	if !(&PromptTuning{VoiceStyle: "   \t\n  "}).IsEmpty() {
		t.Error("whitespace-only PromptTuning.IsEmpty() = false, want true")
	}

	raw := `{
		"version": 1,
		"prompts": {
			"voice_style": "Dry, grounded frontier chronicle.",
			"art_style": "ink wash woodblock print, muted ochre palette",
			"notes_focus": "Track faction debts and supply attrition.",
			"prep_focus": "Highlight unresolved travel hazards.",
			"recap_tone": "Crisp tactical briefing.",
			"extract_focus": "Pay special attention to ship repairs and crew morale.",
			"critic_focus": "Keep any change to patron standing."
		}
	}`
	pack, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse(valid prompts) unexpected error: %v", err)
	}
	if pack.Prompts == nil || pack.Prompts.IsEmpty() {
		t.Fatal("expected populated Prompts")
	}
	if pack.Prompts.VoiceStyle != "Dry, grounded frontier chronicle." ||
		pack.Prompts.ArtStyle != "ink wash woodblock print, muted ochre palette" ||
		pack.Prompts.NotesFocus != "Track faction debts and supply attrition." ||
		pack.Prompts.PrepFocus != "Highlight unresolved travel hazards." ||
		pack.Prompts.RecapTone != "Crisp tactical briefing." ||
		pack.Prompts.ExtractFocus != "Pay special attention to ship repairs and crew morale." ||
		pack.Prompts.CriticFocus != "Keep any change to patron standing." {
		t.Errorf("parsed Prompts mismatch: %+v", pack.Prompts)
	}

	marshaled, err := pack.Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	reparsed, err := Parse(marshaled)
	if err != nil {
		t.Fatalf("re-Parse after Marshal failed: %v", err)
	}
	if reparsed.Prompts == nil || *reparsed.Prompts != *pack.Prompts {
		t.Errorf("round-trip mismatch: got %+v, want %+v", reparsed.Prompts, pack.Prompts)
	}

	// Exact-at-cap multibyte rune values must be accepted (rune count, not bytes).
	atCap := &Pack{
		Version: SupportedVersion,
		Prompts: &PromptTuning{
			VoiceStyle:   strings.Repeat("é", MaxPromptVoiceStyleRunes),
			ArtStyle:     strings.Repeat("é", MaxPromptArtStyleRunes),
			NotesFocus:   strings.Repeat("é", MaxPromptFocusRunes),
			PrepFocus:    strings.Repeat("é", MaxPromptFocusRunes),
			RecapTone:    strings.Repeat("é", MaxPromptRecapToneRunes),
			ExtractFocus: strings.Repeat("é", MaxPromptFocusRunes),
			CriticFocus:  strings.Repeat("é", MaxPromptCriticFocusRunes),
		},
	}
	if err := Validate(atCap); err != nil {
		t.Fatalf("Validate(exact-at-cap multibyte prompts) unexpected error: %v", err)
	}
}

// TestParsePromptTuningRejectsCapsAndUnknownFields guards strict decoding and
// per-field rune caps on prompts so typos or oversized prompt blocks fail at
// import time.
func TestParsePromptTuningRejectsCapsAndUnknownFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"unknown_field", `{"prompts":{"bogus_field":"hi"}}`},
		{"voice_style_over_cap", `{"prompts":{"voice_style":"` + strings.Repeat("a", MaxPromptVoiceStyleRunes+1) + `"}}`},
		{"art_style_over_cap", `{"prompts":{"art_style":"` + strings.Repeat("a", MaxPromptArtStyleRunes+1) + `"}}`},
		{"notes_focus_over_cap", `{"prompts":{"notes_focus":"` + strings.Repeat("a", MaxPromptFocusRunes+1) + `"}}`},
		{"prep_focus_over_cap", `{"prompts":{"prep_focus":"` + strings.Repeat("a", MaxPromptFocusRunes+1) + `"}}`},
		{"recap_tone_over_cap", `{"prompts":{"recap_tone":"` + strings.Repeat("a", MaxPromptRecapToneRunes+1) + `"}}`},
		{"extract_focus_over_cap", `{"prompts":{"extract_focus":"` + strings.Repeat("a", MaxPromptFocusRunes+1) + `"}}`},
		{"critic_focus_over_cap", `{"prompts":{"critic_focus":"` + strings.Repeat("a", MaxPromptCriticFocusRunes+1) + `"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); err == nil {
				t.Errorf("Parse(%s) succeeded, want error", tc.name)
			}
		})
	}
}

// TestParseDowntimeBudgetMeterCostAndStatuses verifies that downtime_budget,
// event meter_cost_key/meter_cost, and outcome apply_status/remove_status
// (including Foundry Compendium UUIDs) parse and round-trip cleanly.
func TestParseDowntimeBudgetMeterCostAndStatuses(t *testing.T) {
	raw := `{
		"version": 1,
		"downtime_budget": {
			"meter_key": "downtime_actions",
			"label": "Downtime Actions",
			"refill_amount": 2,
			"max_amount": 3
		},
		"events": {
			"carouse": {
				"label": "Carouse",
				"mode": "formula_scene",
				"meter_cost_key": "downtime_actions",
				"meter_cost": 1,
				"success_outcome": {
					"ledger_summary": "Made a useful contact.",
					"remove_status": "Compendium.pf2e.conditionitems.ActiveEffect.ABC1234567890"
				},
				"failure_outcome": {
					"ledger_summary": "Overdid it at the tavern.",
					"apply_status": "fatigued"
				}
			}
		}
	}`
	pack, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse(valid downtime budget + status outcomes) unexpected error: %v", err)
	}
	if pack.DowntimeBudget == nil || pack.DowntimeBudget.MeterKey != "downtime_actions" ||
		pack.DowntimeBudget.EffectiveLabel() != "Downtime Actions" ||
		pack.DowntimeBudget.RefillAmount != 2 || pack.DowntimeBudget.MaxAmount != 3 {
		t.Fatalf("unexpected DowntimeBudget: %+v", pack.DowntimeBudget)
	}
	ev := pack.Events["carouse"]
	if ev.MeterCostKey != "downtime_actions" || ev.MeterCost != 1 {
		t.Fatalf("unexpected meter cost: key=%q cost=%d", ev.MeterCostKey, ev.MeterCost)
	}
	if ev.SuccessOutcome == nil || ev.SuccessOutcome.RemoveStatus != "Compendium.pf2e.conditionitems.ActiveEffect.ABC1234567890" {
		t.Fatalf("unexpected success outcome: %+v", ev.SuccessOutcome)
	}
	if ev.FailureOutcome == nil || ev.FailureOutcome.ApplyStatus != "fatigued" {
		t.Fatalf("unexpected failure outcome: %+v", ev.FailureOutcome)
	}

	marshaled, err := pack.Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if _, err := Parse(marshaled); err != nil {
		t.Fatalf("re-Parse after Marshal failed: %v", err)
	}
}

// TestParseDowntimeBudgetAndStatusValidationRejectsInvalid guards validation
// bounds on downtime_budget, event meter costs, and outcome status refs.
func TestParseDowntimeBudgetAndStatusValidationRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"negative_meter_cost", `{"events":{"a":{"label":"A","mode":"formula_scene","meter_cost_key":"dt","meter_cost":-1}}}`},
		{"meter_cost_missing_key", `{"events":{"a":{"label":"A","mode":"formula_scene","meter_cost":1}}}`},
		{"meter_cost_invalid_key", `{"events":{"a":{"label":"A","mode":"formula_scene","meter_cost_key":"bad key!","meter_cost":1}}}`},
		{"budget_missing_meter_key", `{"downtime_budget":{"refill_amount":2}}`},
		{"budget_zero_refill", `{"downtime_budget":{"meter_key":"dt","refill_amount":0}}`},
		{"budget_negative_refill", `{"downtime_budget":{"meter_key":"dt","refill_amount":-1}}`},
		{"budget_negative_max", `{"downtime_budget":{"meter_key":"dt","refill_amount":2,"max_amount":-1}}`},
		{"budget_max_below_refill", `{"downtime_budget":{"meter_key":"dt","refill_amount":3,"max_amount":2}}`},
		{"whitespace_apply_status", `{"events":{"a":{"label":"A","mode":"formula_scene","failure_outcome":{"apply_status":"   "}}}}`},
		{"whitespace_remove_status", `{"events":{"a":{"label":"A","mode":"formula_scene","success_outcome":{"remove_status":" \t "}}}}`},
		{"oversized_apply_status", `{"events":{"a":{"label":"A","mode":"formula_scene","failure_outcome":{"apply_status":"` + strings.Repeat("a", MaxStatusRefLen+1) + `"}}}}`},
		{"budget_unknown_field", `{"downtime_budget":{"meter_key":"dt","refill_amount":2,"bogus":true}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); err == nil {
				t.Errorf("Parse(%s) succeeded, want error", tc.name)
			}
		})
	}
}

// TestInviteRollAndWeightValidation verifies invite_roll and event invite_weight
// schema bounds: chance_percent in [1, 100], max_per_session >= 0, and
// invite_weight >= 0.
func TestInviteRollAndWeightValidation(t *testing.T) {
	validJSON := `{
		"version": 1,
		"modules": {"events": true},
		"invite_roll": {"chance_percent": 35, "max_per_session": 2},
		"events": {
			"patron_summons": {
				"label": "Patron Summons",
				"mode": "persona_thread",
				"access": "dm_only",
				"invite_weight": 3
			}
		}
	}`
	pack, err := Parse([]byte(validJSON))
	if err != nil {
		t.Fatalf("Parse valid invite_roll pack failed: %v", err)
	}
	if pack.InviteRoll == nil || pack.InviteRoll.ChancePercent != 35 || pack.InviteRoll.MaxPerSession != 2 {
		t.Fatalf("parsed InviteRoll = %+v, want {35, 2}", pack.InviteRoll)
	}
	if got := pack.Events["patron_summons"].InviteWeight; got != 3 {
		t.Fatalf("InviteWeight = %d, want 3", got)
	}
	if _, err := pack.Marshal(); err != nil {
		t.Fatalf("Marshal valid invite_roll pack failed: %v", err)
	}

	// Boundary values: chance_percent = 1 and 100, max_per_session = 0, invite_weight = 0.
	for _, chance := range []int{MinInviteRollChancePercent, MaxInviteRollChancePercent} {
		p := &Pack{
			Version:    SupportedVersion,
			InviteRoll: &InviteRollSpec{ChancePercent: chance, MaxPerSession: 0},
			Events: map[string]EventTypeSpec{
				"ev": {Label: "Ev", Mode: EventModeFormulaScene, Access: EventAccessDMOnly, InviteWeight: 0},
			},
		}
		if err := Validate(p); err != nil {
			t.Errorf("Validate(chance=%d) unexpected error: %v", chance, err)
		}
	}

	invalidCases := []struct {
		name    string
		jsonStr string
		wantErr string
	}{
		{
			name:    "chance_percent zero",
			jsonStr: `{"invite_roll": {"chance_percent": 0}}`,
			wantErr: "chance_percent",
		},
		{
			name:    "chance_percent negative",
			jsonStr: `{"invite_roll": {"chance_percent": -5}}`,
			wantErr: "chance_percent",
		},
		{
			name:    "chance_percent over 100",
			jsonStr: `{"invite_roll": {"chance_percent": 101}}`,
			wantErr: "chance_percent",
		},
		{
			name:    "negative max_per_session",
			jsonStr: `{"invite_roll": {"chance_percent": 50, "max_per_session": -1}}`,
			wantErr: "max_per_session",
		},
		{
			name: "negative invite_weight",
			jsonStr: `{"events": {"ev": {
				"label": "Ev", "mode": "formula_scene", "access": "dm_only", "invite_weight": -1
			}}}`,
			wantErr: "invite_weight",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.jsonStr))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestPersonaAppearanceValidation verifies Persona.Appearance is optional
// (backward-compatible), round-trips through Parse/Marshal, allows exact
// MaxPersonaAppearanceLen runes, and rejects oversized descriptions.
func TestPersonaAppearanceValidation(t *testing.T) {
	// Empty appearance remains valid and is omitted on marshal.
	withoutAppearance, err := Parse([]byte(`{
		"personas": {
			"host": {
				"name": "Velvet",
				"instructions": "Host the late-night broadcast."
			}
		}
	}`))
	if err != nil {
		t.Fatalf("Parse without appearance failed: %v", err)
	}
	if withoutAppearance.Personas["host"].Appearance != "" {
		t.Errorf("expected empty appearance, got %q", withoutAppearance.Personas["host"].Appearance)
	}
	rawOut, err := withoutAppearance.Marshal()
	if err != nil {
		t.Fatalf("Marshal without appearance failed: %v", err)
	}
	if strings.Contains(string(rawOut), `"appearance"`) {
		t.Errorf("empty appearance should be omitted from JSON, got: %s", string(rawOut))
	}

	// Valid appearance at exact rune limit (including multi-byte runes) passes and round-trips.
	exactAppearance := strings.Repeat("é", MaxPersonaAppearanceLen)
	exactPack := &Pack{
		Version: SupportedVersion,
		Personas: map[string]Persona{
			"host": {
				Name:         "Velvet",
				Instructions: "Host the broadcast.",
				Appearance:   exactAppearance,
			},
		},
	}
	marshaled, err := exactPack.Marshal()
	if err != nil {
		t.Fatalf("Marshal exact MaxPersonaAppearanceLen failed: %v", err)
	}
	parsed, err := Parse(marshaled)
	if err != nil {
		t.Fatalf("Parse exact MaxPersonaAppearanceLen failed: %v", err)
	}
	if parsed.Personas["host"].Appearance != exactAppearance {
		t.Errorf("round-tripped appearance mismatch (len=%d)", len(parsed.Personas["host"].Appearance))
	}

	// Over-limit appearance is rejected with a clear error.
	tooLong := &Pack{
		Version: SupportedVersion,
		Personas: map[string]Persona{
			"host": {
				Name:         "Velvet",
				Instructions: "Host the broadcast.",
				Appearance:   strings.Repeat("x", MaxPersonaAppearanceLen+1),
			},
		},
	}
	if err := Validate(tooLong); err == nil {
		t.Fatal("expected Validate to reject oversized persona appearance")
	} else if !strings.Contains(err.Error(), "appearance") {
		t.Errorf("error = %q, want mention of appearance", err.Error())
	}
}

// TestCatalogSellPriceAndRatio verifies optional catalog sell_ratio and
// per-item sell_price validation, EffectiveSellPrice flooring and overrides
// (including explicit 0 = unsellable), and backward compatibility.
func TestCatalogSellPriceAndRatio(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	floatPtr := func(v float64) *float64 { return &v }

	// Default 50% ratio when sell_ratio is omitted.
	pack, err := Parse([]byte(`{
		"catalog": {
			"items": {
				"potion":  {"name": "Healing Potion", "price": 50, "currency_key": "gold", "vtt_item_ref": "item.potion"},
				"torch":   {"name": "Torch", "price": 1, "currency_key": "gold", "vtt_item_ref": "item.torch"},
				"relic":   {"name": "Cursed Relic", "price": 100, "sell_price": 0, "currency_key": "gold", "vtt_item_ref": "item.relic"},
				"gem":     {"name": "Ruby", "price": 100, "sell_price": 90, "currency_key": "gold", "vtt_item_ref": "item.gem"},
				"freebie": {"name": "Token", "price": 0, "vtt_item_ref": "item.token"}
			}
		}
	}`))
	if err != nil {
		t.Fatalf("Parse valid catalog sell config failed: %v", err)
	}
	if got := pack.Catalog.EffectiveSellRatio(); got != DefaultCatalogSellRatio {
		t.Fatalf("EffectiveSellRatio() = %v, want %v", got, DefaultCatalogSellRatio)
	}
	ratio := pack.Catalog.EffectiveSellRatio()
	if got := pack.Catalog.Items["potion"].EffectiveSellPrice(ratio); got != 25 {
		t.Errorf("potion EffectiveSellPrice = %d, want 25", got)
	}
	// floor(1 * 0.5) = 0 -> unsellable.
	if got := pack.Catalog.Items["torch"].EffectiveSellPrice(ratio); got != 0 {
		t.Errorf("torch EffectiveSellPrice = %d, want 0", got)
	}
	// Explicit sell_price: 0 overrides ratio -> unsellable.
	if got := pack.Catalog.Items["relic"].EffectiveSellPrice(ratio); got != 0 {
		t.Errorf("relic EffectiveSellPrice = %d, want 0", got)
	}
	// Explicit sell_price: 90 overrides ratio.
	if got := pack.Catalog.Items["gem"].EffectiveSellPrice(ratio); got != 90 {
		t.Errorf("gem EffectiveSellPrice = %d, want 90", got)
	}
	// Price 0 with no sell_price -> 0.
	if got := pack.Catalog.Items["freebie"].EffectiveSellPrice(ratio); got != 0 {
		t.Errorf("freebie EffectiveSellPrice = %d, want 0", got)
	}
	// Negative ratio passed directly falls back to DefaultCatalogSellRatio.
	if got := pack.Catalog.Items["potion"].EffectiveSellPrice(-1); got != 25 {
		t.Errorf("potion EffectiveSellPrice(-1) = %d, want 25", got)
	}

	// Custom sell_ratio (0.75) and explicit sell_ratio: 0.
	custom := &CatalogSpec{
		SellRatio: floatPtr(0.75),
		Items: map[string]CatalogItemSpec{
			"sword": {Name: "Longsword", Price: 15, CurrencyKey: "gold", VTTItemRef: "item.sword"},
		},
	}
	// floor(15 * 0.75) = floor(11.25) = 11.
	if got := custom.Items["sword"].EffectiveSellPrice(custom.EffectiveSellRatio()); got != 11 {
		t.Errorf("custom ratio EffectiveSellPrice = %d, want 11", got)
	}
	zeroRatio := &CatalogSpec{
		SellRatio: floatPtr(0),
		Items: map[string]CatalogItemSpec{
			"sword": {Name: "Longsword", Price: 15, CurrencyKey: "gold", VTTItemRef: "item.sword"},
			"gem":   {Name: "Ruby", Price: 100, SellPrice: intPtr(80), CurrencyKey: "gold", VTTItemRef: "item.gem"},
		},
	}
	if got := zeroRatio.Items["sword"].EffectiveSellPrice(zeroRatio.EffectiveSellRatio()); got != 0 {
		t.Errorf("zero ratio sword EffectiveSellPrice = %d, want 0", got)
	}
	if got := zeroRatio.Items["gem"].EffectiveSellPrice(zeroRatio.EffectiveSellRatio()); got != 80 {
		t.Errorf("zero ratio explicit gem EffectiveSellPrice = %d, want 80", got)
	}

	// Invalid configs rejected.
	invalidCases := []struct {
		name    string
		jsonStr string
		wantErr string
	}{
		{
			name:    "sell_ratio negative",
			jsonStr: `{"catalog":{"sell_ratio":-0.1}}`,
			wantErr: "sell_ratio",
		},
		{
			name:    "sell_ratio > 1",
			jsonStr: `{"catalog":{"sell_ratio":1.25}}`,
			wantErr: "sell_ratio",
		},
		{
			name:    "negative sell_price",
			jsonStr: `{"catalog":{"items":{"x":{"name":"X","price":10,"sell_price":-5,"currency_key":"gold","vtt_item_ref":"item.x"}}}}`,
			wantErr: "sell_price",
		},
		{
			name:    "positive sell_price without currency_key",
			jsonStr: `{"catalog":{"items":{"x":{"name":"X","sell_price":5,"vtt_item_ref":"item.x"}}}}`,
			wantErr: "currency_key",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.jsonStr))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse(%s) err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}
}
