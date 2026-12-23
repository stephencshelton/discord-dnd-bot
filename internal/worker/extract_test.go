package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// TestExtractStatePayloadRoundTrip confirms the extract-state job payload
// serializes/deserializes cleanly (the worker decodes it in handleExtractState).
func TestExtractStatePayloadRoundTrip(t *testing.T) {
	in := queue.ExtractStatePayload{SessionID: "abc", GuildID: "g1", Notify: true}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out, err := unmarshal[queue.ExtractStatePayload](json.RawMessage(raw))
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Errorf("round-trip mismatch: got %+v want %+v", out, in)
	}
}

// TestExtractStateIsSeparateJobType documents the key safety invariant: state
// extraction runs as its OWN job type, decoupled from transcription. Because
// transcription and extraction are different jobs, an extraction failure is
// handled by the worker's retry/drop logic for the extract job alone and can
// never mark the (already-complete) session failed. This test guards against a
// future refactor accidentally collapsing them back together.
func TestExtractStateIsSeparateJobType(t *testing.T) {
	if queue.JobExtractState == queue.JobTranscribeSession {
		t.Fatal("extract-state must be a distinct job type from transcription so a failure can't fail the session")
	}
	if queue.JobExtractState == "" {
		t.Fatal("JobExtractState must have a non-empty type identifier")
	}
}

// TestFormatEntityForExtractionIncludesSortedMetadata verifies existing world
// entities carry their structured metadata in deterministic sorted key order so
// the state extractor can obey rule 5 (don't restate already-known facts) and
// merge instead of overwriting.
func TestFormatEntityForExtractionIncludesSortedMetadata(t *testing.T) {
	id := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	e := db.WorldEntity{
		ID:          id,
		Kind:        db.KindNPC,
		Name:        "Captain Varek",
		Description: "Harbor master of Saltmarsh.",
		Metadata: map[string]any{
			"status":   "alive",
			"attitude": "suspicious",
			"promises": "Will grant dock pass if smugglers are caught",
			"role":     "Harbor Master",
			"blank":    "  ",
		},
	}
	got := formatEntityForExtraction(e)
	wantMeta := "(attitude: suspicious; promises: Will grant dock pass if smugglers are caught; role: Harbor Master; status: alive)"
	if !strings.Contains(got, "[npc] Captain Varek (id: 11111111-1111-1111-1111-111111111111) — Harbor master of Saltmarsh.") {
		t.Errorf("missing core entity identity/description: %q", got)
	}
	if !strings.Contains(got, wantMeta) {
		t.Errorf("expected sorted metadata %q in: %q", wantMeta, got)
	}
	if strings.Contains(got, "blank:") {
		t.Errorf("blank metadata key should be omitted: %q", got)
	}

	// Empty metadata omits the parenthesized block cleanly.
	bare := formatEntityForExtraction(db.WorldEntity{ID: id, Kind: db.KindLocation, Name: "Eastwatch"})
	if bare != "[location] Eastwatch (id: 11111111-1111-1111-1111-111111111111)" {
		t.Errorf("unexpected bare entity line: %q", bare)
	}
}
