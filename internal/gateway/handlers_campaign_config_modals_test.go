package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
)

// assertModalProtocolBounds verifies Discord's hard modal limits:
// custom ID <= 100 bytes, title <= 45 runes, <= 5 components,
// every label <= 45 runes, and every placeholder <= 100 runes.
func assertModalProtocolBounds(t *testing.T, name string, m discord.ModalCreate) {
	t.Helper()
	if len(m.CustomID) == 0 || len(m.CustomID) > maxModalCustomIDBytes {
		t.Errorf("%s: custom ID %q len=%d out of [1,%d]", name, m.CustomID, len(m.CustomID), maxModalCustomIDBytes)
	}
	if n := utf8.RuneCountInString(m.Title); n == 0 || n > maxModalTitleRunes {
		t.Errorf("%s: title %q runes=%d out of [1,%d]", name, m.Title, n, maxModalTitleRunes)
	}
	if len(m.Components) == 0 || len(m.Components) > maxModalComponents {
		t.Errorf("%s: components=%d out of [1,%d]", name, len(m.Components), maxModalComponents)
	}
	for i, c := range m.Components {
		lbl, ok := c.(discord.LabelComponent)
		if !ok {
			t.Errorf("%s: component[%d] is not a LabelComponent (%T)", name, i, c)
			continue
		}
		if n := utf8.RuneCountInString(lbl.Label); n == 0 || n > maxModalLabelRunes {
			t.Errorf("%s: label[%d] %q runes=%d out of [1,%d]", name, i, lbl.Label, n, maxModalLabelRunes)
		}
		ti, ok := lbl.Component.(discord.TextInputComponent)
		if !ok {
			t.Errorf("%s: label[%d] child is not TextInputComponent (%T)", name, i, lbl.Component)
			continue
		}
		if n := utf8.RuneCountInString(ti.Placeholder); n > maxModalPlaceholderRunes {
			t.Errorf("%s: placeholder[%d] %q runes=%d exceeds %d", name, i, ti.Placeholder, n, maxModalPlaceholderRunes)
		}
		if ti.MaxLength > 0 && utf8.RuneCountInString(ti.Value) > ti.MaxLength {
			t.Errorf("%s: field %q prefill len=%d exceeds MaxLength=%d",
				name, ti.GetCustomID(), utf8.RuneCountInString(ti.Value), ti.MaxLength)
		}
	}
}

// TestConfigEditModalBuildersProtocolBoundsAndPrefill guards that all 5
// /campaign-config edit modals satisfy Discord's strict title/label/placeholder/
// custom-ID/5-input limits (including max-length 64-char keys) and prefill
// existing campaign pack values faithfully.
func TestConfigEditModalBuildersProtocolBoundsAndPrefill(t *testing.T) {
	longKey := strings.Repeat("a", campaignpack.MaxKeyLen)
	existingPersona := &campaignpack.Persona{
		Name:         "Barnaby the Barkeep",
		Style:        "gruff, warm",
		Instructions: "Speak like a tired tavern owner who knows everyone.",
		Appearance:   "Broad-shouldered dwarf with an iron apron.",
		Color:        0xAA5500,
	}
	existingEvent := campaignpack.EventTypeSpec{
		Label:         "Tavern Rumors",
		Description:   "Listen for whispers over a mug of ale.",
		Mode:          campaignpack.EventModePersonaThread,
		Access:        campaignpack.EventAccessDMOnly,
		InviteWeight:  3,
		PersonaKey:    "barnaby",
		MaxTurns:      4,
		MeterCostKey:  "downtime_actions",
		MeterCost:     1,
		CurrencyKey:   "gold",
		CurrencyCost:  25,
		ClockKey:      "floor_collapse",
		ClockCost:     2,
		FormulaKey:    "dc_medium",
		StatKey:       "persuasion",
		OutcomePrompt: "Award a concrete lead if the player asks sharp questions.",
		SuccessOutcome: &campaignpack.EventOutcomeSpec{
			LedgerSummary: "Learned a secret about the docks.",
			MeterKey:      "reputation",
			MeterDelta:    2,
			CurrencyKey:   "gold",
			CurrencyDelta: -5,
			GrantItemRef:  "encrypted_note",
			ApplyStatus:   "informed",
			RemoveStatus:  "confused",
		},
		FailureOutcome: &campaignpack.EventOutcomeSpec{
			LedgerSummary: "Drew unwanted attention.",
			MeterKey:      "heat",
			MeterDelta:    1,
		},
	}
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{configModuleBroadcast: true},
		Channels: campaignpack.ChannelBindings{
			BroadcastChannelID: "123456789012345678",
		},
		Personas: map[string]campaignpack.Persona{"barnaby": *existingPersona},
		Broadcast: &campaignpack.BroadcastSpec{
			PersonaKey:            "barnaby",
			Title:                 "The Evening Crier",
			ScheduleIntervalHours: 24,
			BackgroundTemplates:   []string{"Dockyard fog rolls in.", "Lanterns flicker along High Street."},
			IncludeFronts:         true,
		},
		Prompts: &campaignpack.PromptTuning{
			VoiceStyle:   "Noir fantasy.",
			ArtStyle:     "Ink wash.",
			NotesFocus:   "Track faction debts.",
			PrepFocus:    "Highlight unresolved clocks.",
			RecapTone:    "Terse.",
			ExtractFocus: "Capture promises.",
			CriticFocus:  "Drop tavern banter.",
		},
	}

	modals := []struct {
		name string
		m    discord.ModalCreate
	}{
		{"persona_add_blank", buildConfigPersonaModal("", nil)},
		{"persona_add_prefilled_key", buildConfigPersonaModal("new_npc", nil)},
		{"persona_edit", buildConfigPersonaModal("barnaby", existingPersona)},
		{"persona_edit_long_key", buildConfigPersonaModal(longKey, existingPersona)},
		{"prompts_empty", buildConfigPromptsModal(nil)},
		{"prompts_prefill", buildConfigPromptsModal(pack.Prompts)},
		{"broadcast_empty", buildConfigBroadcastModal(campaignpack.Default())},
		{"broadcast_prefill", buildConfigBroadcastModal(pack)},
		{"event_basic_add", buildConfigEventBasicModal("tavern_rumors", nil)},
		{"event_basic_edit", buildConfigEventBasicModal("tavern_rumors", &existingEvent)},
		{"event_basic_long_key", buildConfigEventBasicModal(longKey, &existingEvent)},
		{"event_outcomes_edit", buildConfigEventOutcomesModal("tavern_rumors", existingEvent)},
		{"event_outcomes_long_key", buildConfigEventOutcomesModal(longKey, existingEvent)},
	}
	for _, tc := range modals {
		assertModalProtocolBounds(t, tc.name, tc.m)
	}

	// Spot-check prefill values across all 5 editors.
	pVals := modalFieldValues(buildConfigPersonaModal("barnaby", existingPersona))
	if pVals["key"] != "barnaby" || pVals["name"] != "Barnaby the Barkeep" || pVals["appearance"] != existingPersona.Appearance {
		t.Errorf("persona prefill mismatch: %+v", pVals)
	}
	prVals := modalFieldValues(buildConfigPromptsModal(pack.Prompts))
	if prVals["voice_style"] != "Noir fantasy." || prVals["extract_focus"] != "Capture promises." {
		t.Errorf("prompts prefill mismatch: %+v", prVals)
	}
	bVals := modalFieldValues(buildConfigBroadcastModal(pack))
	if bVals["enabled"] != "true" || bVals["channel_id"] != "123456789012345678" || bVals["interval_hours"] != "24" {
		t.Errorf("broadcast prefill mismatch: %+v", bVals)
	}
	if bVals["prompt"] != "The Evening Crier\nDockyard fog rolls in.\nLanterns flicker along High Street." {
		t.Errorf("broadcast prompt prefill = %q", bVals["prompt"])
	}
	ebVals := modalFieldValues(buildConfigEventBasicModal("tavern_rumors", &existingEvent))
	if ebVals["access_and_mode"] != "dm_only | persona_thread | turns=4 | persona=barnaby" {
		t.Errorf("event basic access_and_mode prefill = %q", ebVals["access_and_mode"])
	}
	if ebVals["costs"] != "meter:downtime_actions=1, currency:gold=25, clock:floor_collapse=2" {
		t.Errorf("event basic costs prefill = %q", ebVals["costs"])
	}
	eoVals := modalFieldValues(buildConfigEventOutcomesModal("tavern_rumors", existingEvent))
	if eoVals["success_effects"] != "meter:reputation=+2, currency:gold=-5, item:encrypted_note, +status:informed, -status:confused" {
		t.Errorf("event outcomes success_effects prefill = %q", eoVals["success_effects"])
	}
	if eoVals["check_and_weight"] != "formula=dc_medium | stat=persuasion | weight=3" {
		t.Errorf("event outcomes check_and_weight prefill = %q", eoVals["check_and_weight"])
	}
}

// TestConfigEditModalCustomIDParsing verifies every valid cfgedit:* custom ID
// parses cleanly and malformed/injection-attempt IDs are rejected.
func TestConfigEditModalCustomIDParsing(t *testing.T) {
	valid := []struct {
		id   string
		kind configEditKind
		key  string
	}{
		{configEditModalPersonaNewID, configEditPersona, "new"},
		{configEditModalPersonaPrefix + "guide_1", configEditPersona, "guide_1"},
		{configEditModalPromptsID, configEditPrompts, ""},
		{configEditModalBroadcastID, configEditBroadcast, ""},
		{configEditModalEventBasicPrefix + "tavern.rumors", configEditEventBasic, "tavern.rumors"},
		{configEditModalEventOutcomesPrefix + "tavern-rumors", configEditEventOutcomes, "tavern-rumors"},
	}
	for _, tc := range valid {
		got, ok := parseConfigEditModalCustomID(tc.id)
		if !ok || got.kind != tc.kind || got.key != tc.key {
			t.Errorf("parseConfigEditModalCustomID(%q) = (%+v, %v), want ({%v %q}, true)", tc.id, got, ok, tc.kind, tc.key)
		}
	}

	invalid := []string{
		"",
		"cfgedit:",
		"cfgedit:persona:",
		"cfgedit:persona:bad key!",
		"cfgedit:persona:a:b",
		"cfgedit:event:basic:",
		"cfgedit:event:outcomes:has space",
		"cfgedit:unknown",
		"cfg:export",
	}
	for _, id := range invalid {
		if got, ok := parseConfigEditModalCustomID(id); ok {
			t.Errorf("parseConfigEditModalCustomID(%q) unexpectedly succeeded: %+v", id, got)
		}
	}
}

// TestConfigEditParsersRoundTrip verifies compact modal field grammars round-trip
// losslessly through their formatters and parsers, including channel mention
// stripping.
func TestConfigEditParsersRoundTrip(t *testing.T) {
	if got := normalizeDiscordChannelID("  <#123456789012345678>  "); got != "123456789012345678" {
		t.Errorf("normalizeDiscordChannelID mention = %q, want 123456789012345678", got)
	}
	if got := normalizeDiscordChannelID("9876543210"); got != "9876543210" {
		t.Errorf("normalizeDiscordChannelID raw = %q, want 9876543210", got)
	}

	// Broadcast prompt round-trip (with and without title).
	title, tmpls := parseBroadcastPromptField(formatBroadcastPromptField("Morning Herald", []string{"Line A", "Line B"}))
	if title != "Morning Herald" || len(tmpls) != 2 || tmpls[0] != "Line A" || tmpls[1] != "Line B" {
		t.Errorf("broadcast prompt round-trip got title=%q tmpls=%v", title, tmpls)
	}
	titleOnly, tmplsOnly := parseBroadcastPromptField(formatBroadcastPromptField("", []string{"Ambient Only"}))
	if titleOnly != "" || len(tmplsOnly) != 1 || tmplsOnly[0] != "Ambient Only" {
		t.Errorf("broadcast prompt blank-title round-trip got title=%q tmpls=%v", titleOnly, tmplsOnly)
	}

	// Event access_and_mode round-trip.
	spec := campaignpack.EventTypeSpec{
		Access:     campaignpack.EventAccessDMOnly,
		Mode:       campaignpack.EventModePersonaThread,
		MaxTurns:   6,
		PersonaKey: "oracle",
	}
	acc, mode, turns, persona, err := parseEventAccessAndMode(formatEventAccessAndMode(spec))
	if err != nil || acc != spec.Access || mode != spec.Mode || turns != spec.MaxTurns || persona != spec.PersonaKey {
		t.Fatalf("access_and_mode round-trip = (%q, %q, %d, %q, %v)", acc, mode, turns, persona, err)
	}

	// Event costs round-trip.
	spec.MeterCostKey, spec.MeterCost = "downtime_actions", 1
	spec.CurrencyKey, spec.CurrencyCost = "gold", 25
	spec.ClockKey, spec.ClockCost = "heat", 2
	costs, err := parseEventCosts(formatEventCosts(spec))
	if err != nil || costs.meterKey != "downtime_actions" || costs.meterCost != 1 ||
		costs.currencyKey != "gold" || costs.currencyCost != 25 ||
		costs.clockKey != "heat" || costs.clockCost != 2 {
		t.Fatalf("costs round-trip = (%+v, %v)", costs, err)
	}

	// Event outcome effects round-trip.
	wantOutcome := &campaignpack.EventOutcomeSpec{
		LedgerSummary: "Found the relic.",
		MeterKey:      "renown",
		MeterDelta:    3,
		CurrencyKey:   "gold",
		CurrencyDelta: -15,
		GrantItemRef:  "sun_amulet",
		ApplyStatus:   "blessed",
		RemoveStatus:  "cursed",
	}
	gotOutcome, err := parseEventOutcome(wantOutcome.LedgerSummary, formatEventOutcomeEffects(wantOutcome))
	if err != nil {
		t.Fatalf("parseEventOutcome failed: %v", err)
	}
	if *gotOutcome != *wantOutcome {
		t.Errorf("outcome round-trip mismatch:\n got: %+v\nwant: %+v", *gotOutcome, *wantOutcome)
	}

	// Blank summary + blank effects must clear the outcome branch to nil.
	cleared, err := parseEventOutcome("   ", "  ")
	if err != nil || cleared != nil {
		t.Errorf("blank outcome = (%+v, %v), want (nil, nil)", cleared, err)
	}

	// Check & weight round-trip.
	spec.FormulaKey, spec.StatKey, spec.InviteWeight = "dc_hard", "arcana", 5
	fk, sk, w, err := parseEventCheckAndWeight(formatEventCheckAndWeight(spec))
	if err != nil || fk != "dc_hard" || sk != "arcana" || w != 5 {
		t.Fatalf("check_and_weight round-trip = (%q, %q, %d, %v)", fk, sk, w, err)
	}
}

// TestApplyConfigEditModalSubmitPreservesUntouchedFields guards the core
// non-destructive invariant across all 5 modal editors: editing any surface
// leaves every unexposed pack field intact.
func TestApplyConfigEditModalSubmitPreservesUntouchedFields(t *testing.T) {
	initialPack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Modules: map[string]bool{"events": true, configModuleBroadcast: false},
		Personas: map[string]campaignpack.Persona{
			"barnaby": {
				Name:         "Barnaby",
				Style:        "gruff",
				Instructions: "Old instructions.",
				Color:        0x123456,
			},
		},
		Channels: campaignpack.ChannelBindings{
			DowntimeChannelID: "111111111111111111",
			AuditLogChannelID: "222222222222222222",
		},
		Formulas: map[string]string{"dc_medium": "12 + tier"},
		Broadcast: &campaignpack.BroadcastSpec{
			PersonaKey:    "barnaby",
			Title:         "Old Title",
			IncludeFronts: true,
		},
		Prompts: &campaignpack.PromptTuning{
			VoiceStyle:  "Old voice",
			RecapTone:   "Keep recaps punchy.",
			CriticFocus: "Filter trivial shopping.",
		},
		Events: map[string]campaignpack.EventTypeSpec{
			"rumors": {
				Label:        "Old Rumors",
				Mode:         campaignpack.EventModePersonaThread,
				Access:       campaignpack.EventAccessPlayer,
				PersonaKey:   "barnaby",
				FormulaKey:   "dc_medium",
				StatKey:      "persuasion",
				InviteWeight: 4,
				ApprovalKind: "custom_approval",
				SuccessOutcome: &campaignpack.EventOutcomeSpec{
					LedgerSummary: "Old success.",
				},
				FailureOutcome: &campaignpack.EventOutcomeSpec{
					LedgerSummary: "Old failure.",
				},
			},
		},
	}
	raw, err := initialPack.Marshal()
	if err != nil {
		t.Fatalf("marshal initial pack: %v", err)
	}

	// 1. Persona edit preserves Color and unrelated sections.
	raw, updated, _, syncB, err := applyConfigEditModalSubmit(raw, configEditTarget{kind: configEditPersona, key: "barnaby"}, map[string]string{
		"key":          "barnaby",
		"name":         "Barnaby the Elder",
		"style":        "gruff, wise",
		"instructions": "New instructions.",
		"appearance":   "Silver beard, brass spectacles.",
	})
	if err != nil {
		t.Fatalf("persona edit failed: %v", err)
	}
	if syncB {
		t.Error("persona edit should not request broadcast schedule sync")
	}
	if got := updated.Personas["barnaby"]; got.Color != 0x123456 || got.Appearance != "Silver beard, brass spectacles." {
		t.Errorf("persona edit lost Color or failed to save appearance: %+v", got)
	}

	// 2. Prompt tuning edit preserves RecapTone and CriticFocus; clearing all 5
	// exposed fields keeps RecapTone/CriticFocus intact.
	raw, updated, _, _, err = applyConfigEditModalSubmit(raw, configEditTarget{kind: configEditPrompts}, map[string]string{
		"voice_style":   "",
		"art_style":     "Oil painting",
		"notes_focus":   "",
		"prep_focus":    "",
		"extract_focus": "",
	})
	if err != nil {
		t.Fatalf("prompts edit failed: %v", err)
	}
	if updated.Prompts == nil || updated.Prompts.RecapTone != "Keep recaps punchy." || updated.Prompts.CriticFocus != "Filter trivial shopping." {
		t.Errorf("prompts edit lost RecapTone/CriticFocus: %+v", updated.Prompts)
	}
	if updated.Prompts.VoiceStyle != "" || updated.Prompts.ArtStyle != "Oil painting" {
		t.Errorf("prompts edit did not apply/clear exposed fields: %+v", updated.Prompts)
	}

	// 3. Broadcast edit strips <#...> channel mention, preserves IncludeFronts
	// and other channel bindings, and signals SyncBroadcastSchedule.
	raw, updated, _, syncB, err = applyConfigEditModalSubmit(raw, configEditTarget{kind: configEditBroadcast}, map[string]string{
		"enabled":        "true",
		"channel_id":     "<#333333333333333333>",
		"persona_key":    "barnaby",
		"interval_hours": "12",
		"prompt":         "The Lantern Post\nMist drifts over the canals.\nBells toll at midnight.",
	})
	if err != nil {
		t.Fatalf("broadcast edit failed: %v", err)
	}
	if !syncB {
		t.Error("broadcast edit must request broadcast schedule sync")
	}
	if !updated.ModuleEnabled(configModuleBroadcast) || !updated.ModuleEnabled("events") {
		t.Errorf("broadcast edit modules = %+v", updated.Modules)
	}
	if updated.Channels.BroadcastChannelID != "333333333333333333" || updated.Channels.DowntimeChannelID != "111111111111111111" {
		t.Errorf("broadcast edit channels = %+v", updated.Channels)
	}
	if updated.Broadcast == nil || !updated.Broadcast.IncludeFronts || updated.Broadcast.ScheduleIntervalHours != 12 ||
		updated.Broadcast.Title != "The Lantern Post" || len(updated.Broadcast.BackgroundTemplates) != 2 {
		t.Errorf("broadcast edit lost IncludeFronts or fields: %+v", updated.Broadcast)
	}

	// 4. Event Basic edit preserves FormulaKey, StatKey, InviteWeight,
	// ApprovalKind, SuccessOutcome, and FailureOutcome.
	raw, updated, _, _, err = applyConfigEditModalSubmit(raw, configEditTarget{kind: configEditEventBasic, key: "rumors"}, map[string]string{
		"label":           "Harbor Rumors",
		"description":     "Ask around the pier.",
		"access_and_mode": "dm_only | formula_scene | turns=1 | persona=barnaby",
		"costs":           "meter:downtime_actions=1, currency:gold=10",
		"outcome_prompt":  "Keep it grounded.",
	})
	if err != nil {
		t.Fatalf("event basic edit failed: %v", err)
	}
	ev := updated.Events["rumors"]
	if ev.Label != "Harbor Rumors" || ev.Access != campaignpack.EventAccessDMOnly || ev.Mode != campaignpack.EventModeFormulaScene ||
		ev.MeterCostKey != "downtime_actions" || ev.CurrencyCost != 10 {
		t.Errorf("event basic edit fields mismatch: %+v", ev)
	}
	if ev.FormulaKey != "dc_medium" || ev.StatKey != "persuasion" || ev.InviteWeight != 4 ||
		ev.ApprovalKind != "custom_approval" || ev.SuccessOutcome == nil || ev.FailureOutcome == nil {
		t.Errorf("event basic edit clobbered preserved fields: %+v", ev)
	}

	// 5. Event Outcomes edit preserves all Basic fields and clears blank FailureOutcome to nil.
	_, updated, _, _, err = applyConfigEditModalSubmit(raw, configEditTarget{kind: configEditEventOutcomes, key: "rumors"}, map[string]string{
		"success_summary":  "Uncovered a smuggling route.",
		"success_effects":  "meter:reputation=+1, +status:connected",
		"failure_summary":  "",
		"failure_effects":  "",
		"check_and_weight": "formula=dc_medium | stat=investigation | weight=2",
	})
	if err != nil {
		t.Fatalf("event outcomes edit failed: %v", err)
	}
	ev = updated.Events["rumors"]
	if ev.Label != "Harbor Rumors" || ev.Description != "Ask around the pier." ||
		ev.MeterCostKey != "downtime_actions" || ev.ApprovalKind != "custom_approval" {
		t.Errorf("event outcomes edit clobbered basic fields: %+v", ev)
	}
	if ev.SuccessOutcome == nil || ev.SuccessOutcome.ApplyStatus != "connected" || ev.FailureOutcome != nil {
		t.Errorf("event outcomes mismatch: success=%+v failure=%+v", ev.SuccessOutcome, ev.FailureOutcome)
	}
	if ev.StatKey != "investigation" || ev.InviteWeight != 2 {
		t.Errorf("event check_and_weight mismatch: stat=%q weight=%d", ev.StatKey, ev.InviteWeight)
	}
}

// TestApplyConfigEditModalSubmitRejectsInvalidInputs guards that malformed
// modal input and campaignpack.Parse schema violations are rejected cleanly
// without producing persisted JSON.
func TestApplyConfigEditModalSubmitRejectsInvalidInputs(t *testing.T) {
	basePack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"guide": {Name: "Guide", Instructions: "Be helpful."},
		},
		Formulas: map[string]string{"dc_std": "10 + tier"},
		Events: map[string]campaignpack.EventTypeSpec{
			"scouting": {Label: "Scouting", Mode: campaignpack.EventModeFormulaScene},
		},
	}
	baseJSON, err := basePack.Marshal()
	if err != nil {
		t.Fatalf("marshal basePack: %v", err)
	}

	cases := []struct {
		name   string
		target configEditTarget
		vals   map[string]string
	}{
		{
			name:   "invalid_persona_key",
			target: configEditTarget{kind: configEditPersona, key: "new"},
			vals:   map[string]string{"key": "bad key!", "name": "X", "instructions": "Y"},
		},
		{
			name:   "empty_persona_instructions",
			target: configEditTarget{kind: configEditPersona, key: "new"},
			vals:   map[string]string{"key": "ok_key", "name": "X", "instructions": "   "},
		},
		{
			name:   "broadcast_bad_bool",
			target: configEditTarget{kind: configEditBroadcast},
			vals:   map[string]string{"enabled": "yes"},
		},
		{
			name:   "broadcast_negative_interval",
			target: configEditTarget{kind: configEditBroadcast},
			vals:   map[string]string{"enabled": "true", "interval_hours": "-3"},
		},
		{
			name:   "broadcast_unknown_persona",
			target: configEditTarget{kind: configEditBroadcast},
			vals:   map[string]string{"enabled": "true", "persona_key": "ghost"},
		},
		{
			name:   "broadcast_non_numeric_channel_id",
			target: configEditTarget{kind: configEditBroadcast},
			vals:   map[string]string{"enabled": "true", "channel_id": "not-a-snowflake"},
		},
		{
			name:   "event_unknown_access",
			target: configEditTarget{kind: configEditEventBasic, key: "scouting"},
			vals:   map[string]string{"label": "Scouting", "access_and_mode": "public | formula_scene"},
		},
		{
			name:   "event_unknown_mode",
			target: configEditTarget{kind: configEditEventBasic, key: "scouting"},
			vals:   map[string]string{"label": "Scouting", "access_and_mode": "player | freeform"},
		},
		{
			name:   "event_bad_cost_syntax",
			target: configEditTarget{kind: configEditEventBasic, key: "scouting"},
			vals:   map[string]string{"label": "Scouting", "access_and_mode": "player | formula_scene", "costs": "xp:hero=5"},
		},
		{
			name:   "event_outcomes_missing_event",
			target: configEditTarget{kind: configEditEventOutcomes, key: "does_not_exist"},
			vals:   map[string]string{"success_summary": "Done."},
		},
		{
			name:   "event_outcomes_bad_effect_syntax",
			target: configEditTarget{kind: configEditEventOutcomes, key: "scouting"},
			vals:   map[string]string{"success_effects": "bogus:thing=1"},
		},
		{
			name:   "event_outcomes_unknown_formula",
			target: configEditTarget{kind: configEditEventOutcomes, key: "scouting"},
			vals:   map[string]string{"check_and_weight": "formula=nonexistent"},
		},
		{
			name:   "event_outcomes_negative_weight",
			target: configEditTarget{kind: configEditEventOutcomes, key: "scouting"},
			vals:   map[string]string{"check_and_weight": "weight=-1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _, _, _, err := applyConfigEditModalSubmit(baseJSON, tc.target, tc.vals)
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil (raw=%s)", tc.name, string(raw))
			}
		})
	}
}

// TestCampaignConfigAutocompleteCandidates verifies /campaign-config edit-*
// subcommands return personas for edit-persona and all events (including
// dm_only) for edit-event and edit-event-outcomes.
func TestCampaignConfigAutocompleteCandidates(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"barnaby": {Name: "Barnaby", Instructions: "Speak gruffly."},
		},
		Events: map[string]campaignpack.EventTypeSpec{
			"rumors": {Label: "Tavern Rumors", Mode: campaignpack.EventModePersonaThread, Access: campaignpack.EventAccessPlayer},
			"secret": {Label: "Secret Summons", Mode: campaignpack.EventModePersonaThread, Access: campaignpack.EventAccessDMOnly},
		},
	}

	pCands := campaignConfigAutocompleteCandidates(pack, nil, "edit-persona", "key")
	if len(pCands) != 1 || pCands[0].Value != "barnaby" {
		t.Errorf("edit-persona autocomplete = %+v, want [barnaby]", pCands)
	}

	for _, sub := range []string{"edit-event", "edit-event-outcomes"} {
		eCands := campaignConfigAutocompleteCandidates(pack, nil, sub, "key")
		if len(eCands) != 2 {
			t.Errorf("%s autocomplete = %+v, want 2 events (including dm_only)", sub, eCands)
		}
	}

	// Clearing all prompts in a pack with no RecapTone/CriticFocus sets Prompts to nil.
	emptyPromptJSON := json.RawMessage(`{"version":1,"prompts":{"voice_style":"Temporary"}}`)
	_, updated, _, _, err := applyConfigEditModalSubmit(emptyPromptJSON, configEditTarget{kind: configEditPrompts}, map[string]string{
		"voice_style":   "",
		"art_style":     "",
		"notes_focus":   "",
		"prep_focus":    "",
		"extract_focus": "",
	})
	if err != nil {
		t.Fatalf("clear prompts failed: %v", err)
	}
	if updated.Prompts != nil {
		t.Errorf("expected nil Prompts after clearing all fields, got %+v", updated.Prompts)
	}
}
