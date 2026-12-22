package gateway

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// TestParseEventButtonCustomID verifies strict parsing of ev:<verb>:<uuid>
// button IDs so malformed or unrelated component IDs are ignored safely.
func TestParseEventButtonCustomID(t *testing.T) {
	id := uuid.New()
	verb, gotID, ok := parseEventButtonCustomID("ev:resolve:" + id.String())
	if !ok || verb != "resolve" || gotID != id {
		t.Fatalf("parse resolve = (%q, %v, %v), want (resolve, %v, true)", verb, gotID, ok, id)
	}
	verb, gotID, ok = parseEventButtonCustomID("ev:cancel:" + id.String())
	if !ok || verb != "cancel" || gotID != id {
		t.Fatalf("parse cancel = (%q, %v, %v), want (cancel, %v, true)", verb, gotID, ok, id)
	}
	for _, bad := range []string{"", "ev:unknown:" + id.String(), "ev:resolve:not-a-uuid", "rev:approve:" + id.String()} {
		if _, _, ok := parseEventButtonCustomID(bad); ok {
			t.Errorf("parseEventButtonCustomID(%q) = true, want false", bad)
		}
	}
}

// TestFormatEventListAndUnknownType verifies user-facing summaries render
// configured pack events and recent user history cleanly without literal
// markdown glitches.
func TestFormatEventListAndUnknownType(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Events: map[string]campaignpack.EventTypeSpec{
			"craft": {
				Label:     "Workshop Session",
				Mode:      campaignpack.EventModeFormulaScene,
				ClockKey:  "downtime",
				ClockCost: 2,
			},
		},
	}
	recent := []db.AsyncEvent{
		{
			ID:           uuid.New(),
			EventTypeKey: "craft",
			Status:       "completed",
			TurnCount:    1,
			MaxTurns:     1,
		},
	}
	out := formatEventList(pack, recent)
	if !strings.Contains(out, "`craft`") || !strings.Contains(out, "Workshop Session") || !strings.Contains(out, "cost 2 downtime") {
		t.Fatalf("formatEventList missing expected event details: %s", out)
	}
	unk := formatUnknownEventType("missing", pack.Events)
	if !strings.Contains(unk, "`craft`") {
		t.Fatalf("formatUnknownEventType should list available keys, got: %s", unk)
	}
}
