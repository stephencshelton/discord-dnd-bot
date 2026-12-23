package gateway

import (
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/dice"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
)

// TestBuildRollEmbedHighlightsNat20AndNat1 verifies that a single d20 natural
// 20 renders in amber gold with a Critical badge, a natural 1 renders in
// crimson with a Fumble badge, and normal / non-d20 / multi-die rolls stay
// green without a critical/fumble badge.
func TestBuildRollEmbedHighlightsNat20AndNat1(t *testing.T) {
	nat20 := &dice.Result{
		Total:  25,
		Detail: "1d20 (20) + 5 = 25",
		Terms: []dice.Term{
			{Text: "1d20", Rolls: []int{20}, Kept: []int{20}, Value: 20},
			{Text: "5", Value: 5},
		},
	}
	e20 := buildRollEmbed(nat20, "Attack", "Throck")
	if e20.Color != colorAmber {
		t.Errorf("nat 20 color = 0x%x, want 0x%x (amber)", e20.Color, colorAmber)
	}
	if !strings.Contains(e20.Description, "🌟 Critical!") {
		t.Errorf("nat 20 description missing Critical badge: %q", e20.Description)
	}
	assertEmbedWithinDiscordLimits(t, e20)

	nat1 := &dice.Result{
		Total:  0,
		Detail: "d20 (1) - 1 = 0",
		Terms: []dice.Term{
			{Text: "d20", Rolls: []int{1}, Kept: []int{1}, Value: 1},
			{Text: "1", Value: -1},
		},
	}
	e1 := buildRollEmbed(nat1, "Stealth", "Throck")
	if e1.Color != colorCrimson {
		t.Errorf("nat 1 color = 0x%x, want 0x%x (crimson)", e1.Color, colorCrimson)
	}
	if !strings.Contains(e1.Description, "💀 Fumble!") {
		t.Errorf("nat 1 description missing Fumble badge: %q", e1.Description)
	}
	assertEmbedWithinDiscordLimits(t, e1)

	normal := &dice.Result{
		Total:  14,
		Detail: "1d20 (14) = 14",
		Terms:  []dice.Term{{Text: "1d20", Rolls: []int{14}, Kept: []int{14}, Value: 14}},
	}
	eNorm := buildRollEmbed(normal, "", "Throck")
	if eNorm.Color != colorGreen {
		t.Errorf("normal d20 color = 0x%x, want 0x%x (green)", eNorm.Color, colorGreen)
	}
	if strings.Contains(eNorm.Description, "Critical") || strings.Contains(eNorm.Description, "Fumble") {
		t.Errorf("normal roll should not show Critical/Fumble badge: %q", eNorm.Description)
	}

	// Multi-die roll that totals 20 (e.g. 2d10) must NOT trigger d20 critical.
	twoD10 := &dice.Result{
		Total:  20,
		Detail: "2d10 (10, 10) = 20",
		Terms:  []dice.Term{{Text: "2d10", Rolls: []int{10, 10}, Kept: []int{10, 10}, Value: 20}},
	}
	if _, ok := singleD20Natural(twoD10); ok {
		t.Error("2d10 must not be classified as a single d20")
	}

	// Multiple dice terms (1d20 + 1d4) must NOT trigger single-d20 highlight.
	multiTerm := &dice.Result{
		Total:  24,
		Detail: "1d20 (20) + 1d4 (4) = 24",
		Terms: []dice.Term{
			{Text: "1d20", Rolls: []int{20}, Kept: []int{20}, Value: 20},
			{Text: "1d4", Rolls: []int{4}, Kept: []int{4}, Value: 4},
		},
	}
	if _, ok := singleD20Natural(multiTerm); ok {
		t.Error("1d20+1d4 must not be classified as a single d20")
	}
}

// TestRollRerollCustomIDRoundTripAndCap guards that Re-roll custom IDs encode
// and decode cleanly (including colons inside reason) and strictly omit the
// button when the encoded ID would exceed Discord's 100-byte limit.
func TestRollRerollCustomIDRoundTripAndCap(t *testing.T) {
	id, ok := encodeRollRerollCustomID("1d20+5", "Save: Wis")
	if !ok {
		t.Fatal("expected valid custom ID")
	}
	if len(id) > maxRollCustomIDBytes {
		t.Fatalf("custom ID len = %d, exceeds %d", len(id), maxRollCustomIDBytes)
	}
	expr, reason, ok := parseRollRerollCustomID(id)
	if !ok || expr != "1d20+5" || reason != "Save: Wis" {
		t.Fatalf("parseRollRerollCustomID(%q) = (%q, %q, %v), want (1d20+5, Save: Wis, true)", id, expr, reason, ok)
	}

	// No reason case.
	idNoReason, ok := encodeRollRerollCustomID("4d6kh3", "")
	if !ok {
		t.Fatal("expected valid custom ID without reason")
	}
	expr, reason, ok = parseRollRerollCustomID(idNoReason)
	if !ok || expr != "4d6kh3" || reason != "" {
		t.Fatalf("parseRollRerollCustomID(%q) = (%q, %q, %v)", idNoReason, expr, reason, ok)
	}

	// Exactly at 100 bytes succeeds; 101 bytes omits the button cleanly.
	prefixPlusExpr := rollRerollPrefix + "1d20:"
	exactReason := strings.Repeat("a", maxRollCustomIDBytes-len(prefixPlusExpr))
	if gotID, ok := encodeRollRerollCustomID("1d20", exactReason); !ok || len(gotID) != maxRollCustomIDBytes {
		t.Fatalf("exact 100-byte ID failed: ok=%v len=%d", ok, len(gotID))
	}
	tooLongReason := exactReason + "b"
	if _, ok := encodeRollRerollCustomID("1d20", tooLongReason); ok {
		t.Error("expected 101-byte custom ID to be rejected")
	}
	if comps := rollRerollComponents("1d20", tooLongReason); comps != nil {
		t.Errorf("expected nil components when custom ID exceeds cap, got %+v", comps)
	}

	// Malformed IDs are rejected safely.
	for _, bad := range []string{"", "roll:other:1d20", "roll:reroll:", "roll:reroll::reason", "ev:resolve:123"} {
		if _, _, ok := parseRollRerollCustomID(bad); ok {
			t.Errorf("parseRollRerollCustomID(%q) = true, want false", bad)
		}
	}
}

// TestRollAndPrepOptionsRegisteredInCommandsAndHelp guards that /roll's secret
// option and /prep's private option are registered in allCommandSpecs and
// surfaced in /help.
func TestRollAndPrepOptionsRegisteredInCommandsAndHelp(t *testing.T) {
	checkBoolOpt := func(cmdName, optName string) {
		t.Helper()
		var found bool
		for _, sp := range allCommandSpecs() {
			if sp.def.Name != cmdName {
				continue
			}
			for _, o := range sp.def.Options {
				if bo, ok := o.(discord.ApplicationCommandOptionBool); ok && bo.Name == optName {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("/%s missing bool option %q in allCommandSpecs", cmdName, optName)
		}
		detail := commandDetailEmbed(cmdName)
		joined := detail.Description
		for _, f := range detail.Fields {
			joined += "\n" + f.Name + "\n" + f.Value
		}
		if !strings.Contains(joined, optName) {
			t.Errorf("/help detail for /%s missing option %q; got:\n%s", cmdName, optName, joined)
		}
	}
	checkBoolOpt("roll", "secret")
	checkBoolOpt("prep", "private")
}

// TestBuildAskAndLoreEmbedsStayWithinLimits verifies /ask (colorSky + source
// count footer) and /lore (colorViolet + campaign footer) stay within Discord's
// 4096-char description cap and spill overflow cleanly.
func TestBuildAskAndLoreEmbedsStayWithinLimits(t *testing.T) {
	longAnswer := strings.Repeat("The guild archives record a forgotten treaty signed beneath the obsidian spire. ", 80)

	askEmbed, askOverflow := buildAskEmbed("Kyonin", "Who signed the treaty?", longAnswer, true, 7)
	if askEmbed.Color != colorSky {
		t.Errorf("/ask color = 0x%x, want 0x%x", askEmbed.Color, colorSky)
	}
	if askEmbed.Footer == nil || !strings.Contains(askEmbed.Footer.Text, "7 sources") {
		t.Errorf("/ask footer = %+v, want source count", askEmbed.Footer)
	}
	if askOverflow == "" {
		t.Error("/ask long answer should produce overflow")
	}
	if n := len([]rune(askEmbed.Description)); n > discordfmt.EmbedDescriptionLimit {
		t.Errorf("/ask description = %d runes, want <= %d", n, discordfmt.EmbedDescriptionLimit)
	}
	assertEmbedWithinDiscordLimits(t, askEmbed)

	loreEmbed, loreOverflow := buildLoreEmbed("Kyonin", "Describe the spire", longAnswer, false)
	if loreEmbed.Color != colorViolet {
		t.Errorf("/lore color = 0x%x, want 0x%x", loreEmbed.Color, colorViolet)
	}
	if loreEmbed.Footer == nil || loreEmbed.Footer.Text != "Kyonin" {
		t.Errorf("/lore footer = %+v, want campaign name", loreEmbed.Footer)
	}
	if loreOverflow == "" {
		t.Error("/lore long answer should produce overflow")
	}
	assertEmbedWithinDiscordLimits(t, loreEmbed)
}

// TestBuildRollEmbedBoundsLargeRoll guards that even a max-size valid roll
// (10x 100d1000) stays within Discord's 4096-char embed description cap and
// preserves the closing backtick around the roll detail.
func TestBuildRollEmbedBoundsLargeRoll(t *testing.T) {
	res, err := dice.Roll(strings.Repeat("100d1000+", 9) + "100d1000")
	if err != nil {
		t.Fatalf("dice.Roll max-size expression failed: %v", err)
	}
	embed := buildRollEmbed(res, "Meteor Swarm", "Throck")
	assertEmbedWithinDiscordLimits(t, embed)
	if !strings.HasSuffix(embed.Description, "`") {
		t.Errorf("truncated roll description must preserve closing backtick, got suffix %q", embed.Description[max(0, len(embed.Description)-20):])
	}
}
