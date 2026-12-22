package gateway

import (
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"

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
