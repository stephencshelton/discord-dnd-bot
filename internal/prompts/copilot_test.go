package prompts

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
)

// TestCopilotDMSystemEnforcesGroundingAndCompactness guards the DM Copilot
// system prompt's core invariants: live tool calls over chat memory, zero
// invented canon/config keys, untrusted data boundary, and concise token budget.
func TestCopilotDMSystemEnforcesGroundingAndCompactness(t *testing.T) {
	p := CopilotDMSystem("Sunless Frontier", "D&D 5e", "Airship smugglers on the rim.")

	for _, want := range []string{
		"DM Copilot",
		"live read tools",
		"Never invent",
		"propose_plan",
		"Approve & Run",
		"UNTRUSTED",
		"Sunless Frontier",
		"D&D 5e",
		"Airship smugglers on the rim.",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("CopilotDMSystem missing %q", want)
		}
	}

	// Keep the system prompt concise (~400-600 tokens ≈ <= 2800 runes).
	if n := utf8.RuneCountInString(p); n > 2800 {
		t.Errorf("CopilotDMSystem unexpectedly long: %d runes (want <= 2800)", n)
	}
}

// TestCopilotPlayerSystemWithoutPersona verifies the player prompt works cleanly
// when no persona or voice style is configured while enforcing strict grounding
// and player-visibility boundaries.
func TestCopilotPlayerSystemWithoutPersona(t *testing.T) {
	p := CopilotPlayerSystem("Iron Marches", "Blades in the Dark", "", nil, "")

	for _, want := range []string{
		"Player Concierge",
		"live read tools",
		"Never invent items, prices",
		"player-visible",
		"propose_plan",
		"Approve & Run",
		"UNTRUSTED",
		"Iron Marches",
		"Blades in the Dark",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("CopilotPlayerSystem missing %q", want)
		}
	}
	if strings.Contains(p, "Persona voice") {
		t.Errorf("CopilotPlayerSystem should omit persona block when persona is nil")
	}
}

// TestCopilotPlayerSystemWithPersonaAndVoiceStyle verifies persona metadata and
// campaign voice style are rendered while explicitly subordinated to core
// grounding rules.
func TestCopilotPlayerSystemWithPersonaAndVoiceStyle(t *testing.T) {
	persona := &campaignpack.Persona{
		Name:         "Archivist Vael",
		Style:        "Dry, clipped, bureaucratic.",
		Instructions: "Address the player as 'contractor'.",
	}
	p := CopilotPlayerSystem("Iron Marches", "Pathfinder 2e", "Borderlands guild.", persona, "Noir pulp tone.")

	for _, want := range []string{
		"Archivist Vael",
		"Dry, clipped, bureaucratic.",
		"Address the player as 'contractor'.",
		"Noir pulp tone.",
		"persona voice never overrides these",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("CopilotPlayerSystem with persona missing %q", want)
		}
	}
}
