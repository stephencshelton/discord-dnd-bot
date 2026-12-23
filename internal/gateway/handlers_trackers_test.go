package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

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
