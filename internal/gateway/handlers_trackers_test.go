package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

// TestClockCommandRegistered guards that /clock is registered as guild-only
// with status, set, tick, and reset subcommands and surfaced cleanly by /help.
func TestClockCommandRegistered(t *testing.T) {
	var spec *commandSpec
	for _, sp := range allCommandSpecs() {
		if sp.def.Name == "clock" {
			cp := sp
			spec = &cp
			break
		}
	}
	if spec == nil {
		t.Fatal("clock command not registered in allCommandSpecs")
	}
	if spec.dm {
		t.Error("clock must be guild-only (dm=false)")
	}

	subs := map[string]discord.ApplicationCommandOptionSubCommand{}
	for _, opt := range spec.def.Options {
		if sub, ok := opt.(discord.ApplicationCommandOptionSubCommand); ok {
			subs[sub.Name] = sub
		}
	}
	for _, want := range []string{"status", "set", "tick", "reset"} {
		if _, ok := subs[want]; !ok {
			t.Errorf("clock missing subcommand %q", want)
		}
	}

	detail := commandDetailEmbed("clock")
	joined := detail.Description
	for _, f := range detail.Fields {
		joined += "\n" + f.Name + "\n" + f.Value
	}
	for _, want := range []string{"/clock status", "/clock set", "/clock tick", "/clock reset", "delta"} {
		if !strings.Contains(joined, want) {
			t.Errorf("/help detail for /clock missing %q; got:\n%s", want, joined)
		}
	}
}

// TestMeterCommandRegistered guards that /meter is registered as guild-only
// with show and adjust subcommands and surfaced cleanly by /help.
func TestMeterCommandRegistered(t *testing.T) {
	var spec *commandSpec
	for _, sp := range allCommandSpecs() {
		if sp.def.Name == "meter" {
			cp := sp
			spec = &cp
			break
		}
	}
	if spec == nil {
		t.Fatal("meter command not registered in allCommandSpecs")
	}
	if spec.dm {
		t.Error("meter must be guild-only (dm=false)")
	}

	subs := map[string]discord.ApplicationCommandOptionSubCommand{}
	for _, opt := range spec.def.Options {
		if sub, ok := opt.(discord.ApplicationCommandOptionSubCommand); ok {
			subs[sub.Name] = sub
		}
	}
	for _, want := range []string{"show", "adjust"} {
		if _, ok := subs[want]; !ok {
			t.Errorf("meter missing subcommand %q", want)
		}
	}

	detail := commandDetailEmbed("meter")
	joined := detail.Description
	for _, f := range detail.Fields {
		joined += "\n" + f.Name + "\n" + f.Value
	}
	for _, want := range []string{"/meter show", "/meter adjust", "character", "vtt_meter_key"} {
		if !strings.Contains(joined, want) {
			t.Errorf("/help detail for /meter missing %q; got:\n%s", want, joined)
		}
	}
}

// TestHasDMOnlyClocks guards the ephemerality check so DM-only clocks are never
// accidentally posted to a public channel.
func TestHasDMOnlyClocks(t *testing.T) {
	pub := []trackers.Clock{{Key: "a", Visibility: trackers.VisibilityPublic}}
	if hasDMOnlyClocks(pub) {
		t.Error("expected false for public-only clocks")
	}
	mixed := append(pub, trackers.Clock{Key: "b", Visibility: trackers.VisibilityDMOnly})
	if !hasDMOnlyClocks(mixed) {
		t.Error("expected true when a dm_only clock is present")
	}
}

// TestFormatClockValue verifies that open-ended clocks (MaxValue == 0) render
// without a misleading "/0" denominator, matching FormatClockStatus.
func TestFormatClockValue(t *testing.T) {
	bounded := &trackers.Clock{CurrentValue: 3, MaxValue: 6, Unit: "segments"}
	if got := formatClockValue(bounded); got != "**3/6** segments" {
		t.Errorf("bounded formatClockValue = %q, want %q", got, "**3/6** segments")
	}
	openEnded := &trackers.Clock{CurrentValue: 3, MaxValue: 0, Unit: "days"}
	if got := formatClockValue(openEnded); got != "**3** days" {
		t.Errorf("open-ended formatClockValue = %q, want %q", got, "**3** days")
	}
}

// TestBuildClockStatusEmbedVisibilityAndLimits verifies /clock status renders a
// teal embed with inline fields, Unicode progress bars, campaign footer,
// timestamp, dm_only filtering, and strict Discord embed limit compliance.
func TestBuildClockStatusEmbedVisibilityAndLimits(t *testing.T) {
	now := time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)
	clocks := []trackers.Clock{
		{Key: "siege", Label: "Siege Timer", CurrentValue: 3, MaxValue: 6, Unit: "days", Direction: trackers.DirectionCountDown, HardCapped: true, Visibility: trackers.VisibilityPublic},
		{Key: "secret", Label: "Lich Ritual", CurrentValue: 2, MaxValue: 4, Unit: "segments", Direction: trackers.DirectionCountUp, HardCapped: true, Visibility: trackers.VisibilityDMOnly},
	}

	pubEmbed := buildClockStatusEmbed("Kyonin", clocks, false, now)
	if pubEmbed.Color != colorTeal {
		t.Errorf("clock embed color = 0x%x, want 0x%x", pubEmbed.Color, colorTeal)
	}
	if pubEmbed.Footer == nil || pubEmbed.Footer.Text != "Kyonin" {
		t.Errorf("clock embed footer = %+v, want Kyonin", pubEmbed.Footer)
	}
	if pubEmbed.Timestamp == nil || !pubEmbed.Timestamp.Equal(now) {
		t.Errorf("clock embed timestamp = %v, want %v", pubEmbed.Timestamp, now)
	}
	if len(pubEmbed.Fields) != 1 {
		t.Fatalf("public clock embed fields = %d, want 1 (dm_only must be hidden)", len(pubEmbed.Fields))
	}
	if !strings.Contains(pubEmbed.Fields[0].Value, "█████░░░░░") {
		t.Errorf("clock field missing Unicode progress bar: %q", pubEmbed.Fields[0].Value)
	}
	assertEmbedWithinDiscordLimits(t, pubEmbed)

	dmEmbed := buildClockStatusEmbed("Kyonin", clocks, true, now)
	if len(dmEmbed.Fields) != 2 {
		t.Fatalf("DM clock embed fields = %d, want 2", len(dmEmbed.Fields))
	}
	assertEmbedWithinDiscordLimits(t, dmEmbed)

	// Overflow stress test: 35 clocks must stay within Discord's 25-field cap.
	many := make([]trackers.Clock, 0, 35)
	for i := 0; i < 35; i++ {
		many = append(many, trackers.Clock{
			Key: fmt.Sprintf("clk_%02d", i), Label: fmt.Sprintf("Clock %02d", i),
			CurrentValue: 1, MaxValue: 4, Direction: trackers.DirectionCountDown,
			HardCapped: true, Visibility: trackers.VisibilityPublic,
		})
	}
	assertEmbedWithinDiscordLimits(t, buildClockStatusEmbed("Kyonin", many, false, now))
}

// TestBuildMeterShowEmbedGroupsByCharacterAndRespectsLimits verifies /meter
// show renders a teal embed with one inline field per character and obeys all
// Discord embed limits even with many characters/meters.
func TestBuildMeterShowEmbedGroupsByCharacterAndRespectsLimits(t *testing.T) {
	now := time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)
	c1, c2 := uuid.New(), uuid.New()
	minV, maxV := int64(0), int64(10)
	items := []trackers.CharacterTracker{
		{CharacterID: c1, Key: "stress", Label: "Stress", Value: 4, MinValue: &minV, MaxValue: &maxV},
		{CharacterID: c1, Key: "luck", Label: "Luck", Value: 2},
		{CharacterID: c2, Key: "ammo", Label: "Arrows", Value: 15},
	}
	names := map[uuid.UUID]string{c1: "Lyra", c2: "Throck"}

	embed := buildMeterShowEmbed("Kyonin", items, names, now)
	if embed.Color != colorTeal {
		t.Errorf("meter embed color = 0x%x, want 0x%x", embed.Color, colorTeal)
	}
	if len(embed.Fields) != 2 {
		t.Fatalf("meter embed fields = %d, want 2 (one per character)", len(embed.Fields))
	}
	if embed.Fields[0].Name != "Lyra" || !strings.Contains(embed.Fields[0].Value, "[0..10]") {
		t.Errorf("unexpected first character field: %+v", embed.Fields[0])
	}
	assertEmbedWithinDiscordLimits(t, embed)

	// Many characters stress test.
	var many []trackers.CharacterTracker
	manyNames := make(map[uuid.UUID]string, 30)
	for i := 0; i < 30; i++ {
		id := uuid.New()
		manyNames[id] = fmt.Sprintf("Char %02d", i)
		many = append(many, trackers.CharacterTracker{CharacterID: id, Key: "hp", Label: "HP", Value: 20})
	}
	assertEmbedWithinDiscordLimits(t, buildMeterShowEmbed("Kyonin", many, manyNames, now))
}

// TestParseClockButtonCustomID guards strict parsing of DM quick-tick button
// custom IDs ("clock:tick:<key>:<delta>" and "clock:reset:<key>").
func TestParseClockButtonCustomID(t *testing.T) {
	action, key, delta, ok := parseClockButtonCustomID(formatClockTickCustomID("siege_timer", -1))
	if !ok || action != "tick" || key != "siege_timer" || delta != -1 {
		t.Fatalf("parse tick -1 = (%q, %q, %d, %v), want (tick, siege_timer, -1, true)", action, key, delta, ok)
	}
	action, key, delta, ok = parseClockButtonCustomID(formatClockTickCustomID("siege_timer", 1))
	if !ok || action != "tick" || key != "siege_timer" || delta != 1 {
		t.Fatalf("parse tick +1 = (%q, %q, %d, %v), want (tick, siege_timer, 1, true)", action, key, delta, ok)
	}
	action, key, delta, ok = parseClockButtonCustomID(formatClockResetCustomID("siege_timer"))
	if !ok || action != "reset" || key != "siege_timer" || delta != 0 {
		t.Fatalf("parse reset = (%q, %q, %d, %v), want (reset, siege_timer, 0, true)", action, key, delta, ok)
	}

	for _, bad := range []string{
		"",
		"clock:select",
		"clock:tick::1",
		"clock:tick:siege:0",
		"clock:tick:siege:abc",
		"clock:tick:siege:1:extra",
		"clock:reset:",
		"clock:reset:siege:extra",
		"clock:delete:siege",
		"drop:open:siege",
		"clock:reset:" + strings.Repeat("a", maxDiscordCustomIDBytes),
	} {
		if _, _, _, ok := parseClockButtonCustomID(bad); ok {
			t.Errorf("parseClockButtonCustomID(%q) = true, want false", bad)
		}
	}
}

// TestBuildClockControlComponents guards the DM-only quick-tick controls:
// absent for non-DMs, absent when empty, and within Discord's 25-option,
// 100-rune, and 100-byte custom-ID limits for DMs.
func TestBuildClockControlComponents(t *testing.T) {
	clocks := []trackers.Clock{
		{Key: "siege", Label: "Siege Timer", CurrentValue: 3, MaxValue: 6, Unit: "days", Visibility: trackers.VisibilityPublic},
		{Key: "ritual", Label: "Lich Ritual", CurrentValue: 2, MaxValue: 4, Unit: "segments", Visibility: trackers.VisibilityDMOnly},
	}

	// Non-DM must receive zero control components (strictly read-only).
	if comps := buildClockControlComponents(clocks, false, false, ""); comps != nil {
		t.Fatalf("non-DM clock status must have nil components, got %d", len(comps))
	}
	if comps := buildClockControlComponents(nil, true, true, ""); comps != nil {
		t.Fatalf("empty clock list must have nil components, got %d", len(comps))
	}

	// DM receives Row 1 (clock:select) + Row 2 (-1, +1, Reset) targeting selected clock.
	comps := buildClockControlComponents(clocks, true, true, "siege")
	if len(comps) != 2 {
		t.Fatalf("DM clock control rows = %d, want 2", len(comps))
	}
	selectRow := comps[0].(discord.ActionRowComponent)
	menu := selectRow.Components[0].(discord.StringSelectMenuComponent)
	if menu.CustomID != clockSelectCustomID {
		t.Errorf("select custom ID = %q, want %q", menu.CustomID, clockSelectCustomID)
	}
	if len(menu.Options) != 2 {
		t.Fatalf("select options = %d, want 2", len(menu.Options))
	}
	var siegeDefault bool
	for _, opt := range menu.Options {
		if opt.Value == "siege" && opt.Default {
			siegeDefault = true
		}
	}
	if !siegeDefault {
		t.Error("expected selected clock 'siege' to be marked default in select menu")
	}

	btnRow := comps[1].(discord.ActionRowComponent)
	if len(btnRow.Components) != 3 {
		t.Fatalf("quick-tick button count = %d, want 3 (-1, +1, Reset)", len(btnRow.Components))
	}
	wantIDs := []string{"clock:tick:siege:-1", "clock:tick:siege:1", "clock:reset:siege"}
	for i, wantID := range wantIDs {
		btn := btnRow.Components[i].(discord.ButtonComponent)
		if btn.CustomID != wantID {
			t.Errorf("button %d custom ID = %q, want %q", i, btn.CustomID, wantID)
		}
		if len(btn.CustomID) > maxDiscordCustomIDBytes {
			t.Errorf("button %d custom ID exceeds %d bytes", i, maxDiscordCustomIDBytes)
		}
		if _, _, _, ok := parseClockButtonCustomID(btn.CustomID); !ok {
			t.Errorf("button %d custom ID %q failed parseClockButtonCustomID", i, btn.CustomID)
		}
	}

	// Overflow test: 30 clocks with max-length keys & long labels stay within Discord caps.
	many := make([]trackers.Clock, 30)
	for i := range many {
		many[i] = trackers.Clock{
			Key:          fmt.Sprintf("%s_%02d", strings.Repeat("k", trackers.MaxKeyLen-3), i),
			Label:        fmt.Sprintf("%s %02d", strings.Repeat("Long Clock Label ", 8), i),
			CurrentValue: 1,
			MaxValue:     6,
			Unit:         "segments",
			Visibility:   trackers.VisibilityPublic,
		}
	}
	manyComps := buildClockControlComponents(many, true, true, "")
	if len(manyComps) != 2 {
		t.Fatalf("overflow DM clock control rows = %d, want 2", len(manyComps))
	}
	manyMenu := manyComps[0].(discord.ActionRowComponent).Components[0].(discord.StringSelectMenuComponent)
	if len(manyMenu.Options) != maxDiscordSelectOptions {
		t.Fatalf("overflow select options = %d, want %d", len(manyMenu.Options), maxDiscordSelectOptions)
	}
	for i, opt := range manyMenu.Options {
		if n := utf8.RuneCountInString(opt.Label); n == 0 || n > maxDiscordSelectOptionRunes {
			t.Errorf("overflow option %d label = %d runes, want 1..%d", i, n, maxDiscordSelectOptionRunes)
		}
		if n := utf8.RuneCountInString(opt.Description); n > maxDiscordSelectOptionRunes {
			t.Errorf("overflow option %d desc = %d runes, want <= %d", i, n, maxDiscordSelectOptionRunes)
		}
	}
	for i, c := range manyComps[1].(discord.ActionRowComponent).Components {
		btn := c.(discord.ButtonComponent)
		if len(btn.CustomID) > maxDiscordCustomIDBytes {
			t.Errorf("overflow button %d custom ID %q exceeds %d bytes", i, btn.CustomID, maxDiscordCustomIDBytes)
		}
	}
}

// TestMemberCanManageGuild verifies the shared permission guard used by both
// slash commands and DM-only clock/drop component handlers.
func TestMemberCanManageGuild(t *testing.T) {
	if memberCanManageGuild(nil) {
		t.Error("nil member must not have Manage Server permission")
	}
	regular := &discord.ResolvedMember{Permissions: discord.PermissionSendMessages}
	if memberCanManageGuild(regular) {
		t.Error("regular member without ManageGuild/Admin must be denied")
	}
	manager := &discord.ResolvedMember{Permissions: discord.PermissionManageGuild}
	if !memberCanManageGuild(manager) {
		t.Error("member with PermissionManageGuild must be allowed")
	}
	admin := &discord.ResolvedMember{Permissions: discord.PermissionAdministrator}
	if !memberCanManageGuild(admin) {
		t.Error("member with PermissionAdministrator must be allowed")
	}
}

// TestClockComponentIncludesDMOnlyAndExcludesSecretClocksOnPublicMessage guards
// against leaking dm_only clocks when updating a public /clock status message
// in place.
func TestClockComponentIncludesDMOnlyAndExcludesSecretClocksOnPublicMessage(t *testing.T) {
	if clockComponentIncludesDMOnly(discord.MessageFlags(0)) {
		t.Error("public message flags (0) must NOT include dm_only clocks")
	}
	if !clockComponentIncludesDMOnly(discord.MessageFlagEphemeral) {
		t.Error("ephemeral message flags must include dm_only clocks")
	}

	now := time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)
	clocks := []trackers.Clock{
		{Key: "siege", Label: "Siege Timer", CurrentValue: 3, MaxValue: 6, Unit: "days", Visibility: trackers.VisibilityPublic},
		{Key: "ritual", Label: "Lich Ritual", CurrentValue: 2, MaxValue: 4, Unit: "segments", Visibility: trackers.VisibilityDMOnly},
	}

	includeDMOnly := clockComponentIncludesDMOnly(discord.MessageFlags(0))
	embed := buildClockStatusEmbed("Kyonin", clocks, includeDMOnly, now)
	if len(embed.Fields) != 1 || strings.Contains(embed.Fields[0].Name, "Lich Ritual") {
		t.Fatalf("public status embed must exclude dm_only clocks, got fields=%+v", embed.Fields)
	}

	comps := buildClockControlComponents(clocks, true, includeDMOnly, "ritual")
	if len(comps) != 2 {
		t.Fatalf("expected 2 control rows for remaining public clock, got %d", len(comps))
	}
	menu := comps[0].(discord.ActionRowComponent).Components[0].(discord.StringSelectMenuComponent)
	if len(menu.Options) != 1 || menu.Options[0].Value != "siege" {
		t.Fatalf("public control select menu must exclude dm_only clocks, got options=%+v", menu.Options)
	}
	for _, c := range comps[1].(discord.ActionRowComponent).Components {
		btn := c.(discord.ButtonComponent)
		if strings.Contains(btn.CustomID, "ritual") {
			t.Errorf("public control buttons must not target dm_only clock, got %q", btn.CustomID)
		}
	}

	// If only dm_only clocks exist and includeDMOnly is false, return nil controls.
	dmOnly := []trackers.Clock{clocks[1]}
	if got := buildClockControlComponents(dmOnly, true, false, ""); got != nil {
		t.Fatalf("dm_only clocks with includeDMOnly=false must produce nil controls, got %d", len(got))
	}
}

// TestFormatMeterRefillSummaryAndCommandSpec verifies /meter refill formatting
// (including capped, uncapped, and already-at-max entries) and checks that the
// refill subcommand is registered on /meter.
func TestFormatMeterRefillSummaryAndCommandSpec(t *testing.T) {
	budget := &campaignpack.DowntimeBudgetSpec{
		MeterKey:     "downtime_actions",
		Label:        "Downtime Actions",
		RefillAmount: 2,
		MaxAmount:    3,
	}
	summary := formatMeterRefillSummary(budget, []meterRefillResult{
		{CharacterName: "Lyra", Value: 2, Delta: 2, MaxAmount: 3},
		{CharacterName: "Throck", Value: 3, Delta: 0, MaxAmount: 3},
	})
	for _, want := range []string{"Downtime Actions", "`downtime_actions`", "**Lyra**: **2/3** (`+2`)", "**Throck**: **3/3** *(already at max)*"} {
		if !strings.Contains(summary, want) {
			t.Errorf("refill summary missing %q:\n%s", want, summary)
		}
	}

	foundRefill := false
	for _, cmd := range allCommandDefs() {
		if cmd.Name != "meter" {
			continue
		}
		for _, opt := range cmd.Options {
			if sub, ok := opt.(discord.ApplicationCommandOptionSubCommand); ok && sub.Name == "refill" {
				foundRefill = true
			}
		}
	}
	if !foundRefill {
		t.Fatal("/meter command spec missing refill subcommand")
	}
}
