package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// TestMergeAskPassagesOrdersByDistanceAndLabels checks that canon and transcript
// results are interleaved by ascending distance and tagged by source so the
// answer model can prefer curated canon.
func TestMergeAskPassagesOrdersByDistanceAndLabels(t *testing.T) {
	transcripts := []db.RetrievedChunk{
		{Content: "the party fought a dragon", Distance: 0.30},
		{Content: "they camped for the night", Distance: 0.50},
	}
	canon := []db.RetrievedChunk{
		{Content: "NPC: Captain Varek", Distance: 0.10},
		{Content: "Quest: Missing Caravan", Distance: 0.40},
	}
	got := mergeAskPassages(transcripts, canon)
	if len(got) != 4 {
		t.Fatalf("expected 4 passages, got %d", len(got))
	}
	// Closest first: canon 0.10, transcript 0.30, canon 0.40, transcript 0.50.
	if !strings.HasPrefix(got[0], "[Campaign canon] ") || !strings.Contains(got[0], "Captain Varek") {
		t.Errorf("passage[0] = %q, want closest canon first", got[0])
	}
	if !strings.HasPrefix(got[1], "[Session record] ") || !strings.Contains(got[1], "dragon") {
		t.Errorf("passage[1] = %q, want transcript at 0.30", got[1])
	}
	if !strings.HasPrefix(got[2], "[Campaign canon] ") || !strings.Contains(got[2], "Missing Caravan") {
		t.Errorf("passage[2] = %q, want canon at 0.40", got[2])
	}
	if !strings.HasPrefix(got[3], "[Session record] ") {
		t.Errorf("passage[3] = %q, want transcript last", got[3])
	}
}

// TestMergeAskPassagesCap bounds the total passages sent to the model.
func TestMergeAskPassagesCap(t *testing.T) {
	var transcripts []db.RetrievedChunk
	for i := 0; i < 20; i++ {
		transcripts = append(transcripts, db.RetrievedChunk{Content: "t", Distance: float64(i)})
	}
	var canon []db.RetrievedChunk
	for i := 0; i < 20; i++ {
		canon = append(canon, db.RetrievedChunk{Content: "c", Distance: float64(i) + 0.5})
	}
	if got := len(mergeAskPassages(transcripts, canon)); got > 14 {
		t.Errorf("merged passages = %d, want capped at 14", got)
	}
}

// TestMergeAskPassagesEmpty handles no results.
func TestMergeAskPassagesEmpty(t *testing.T) {
	if got := mergeAskPassages(nil, nil); len(got) != 0 {
		t.Errorf("empty merge = %v, want nil/empty", got)
	}
}

// TestIsActiveQuest covers status interpretation for /prep.
func TestIsActiveQuest(t *testing.T) {
	active := []string{"", "active", "in progress", "started", "ongoing"}
	for _, s := range active {
		e := db.WorldEntity{Kind: db.KindQuest, Metadata: map[string]any{"status": s}}
		if !isActiveQuest(e) {
			t.Errorf("status %q should be active", s)
		}
	}
	done := []string{"completed", "Complete", "DONE", "failed", "resolved", "closed", "abandoned"}
	for _, s := range done {
		e := db.WorldEntity{Kind: db.KindQuest, Metadata: map[string]any{"status": s}}
		if isActiveQuest(e) {
			t.Errorf("status %q should NOT be active", s)
		}
	}
	// No metadata at all -> active.
	if !isActiveQuest(db.WorldEntity{Kind: db.KindQuest}) {
		t.Error("quest with no status should be active")
	}
}

// TestEntityPrepLine renders name + description + metadata summary.
func TestEntityPrepLine(t *testing.T) {
	e := db.WorldEntity{
		Kind: db.KindQuest, Name: "Missing Caravan",
		Description: "Find the lost caravan.",
		Metadata:    map[string]any{"status": "active", "objective": "return survivors"},
	}
	line := entityPrepLine(e)
	if !strings.Contains(line, "Missing Caravan") || !strings.Contains(line, "Find the lost caravan.") {
		t.Errorf("prep line missing core fields: %q", line)
	}
	if !strings.Contains(line, "status: active") {
		t.Errorf("prep line missing metadata summary: %q", line)
	}
}

// TestPrepCommandRegistered ensures /prep exists and is DM-capable.
func TestPrepCommandRegistered(t *testing.T) {
	var found, dm bool
	for _, sp := range allCommandSpecs() {
		if sp.def.Name == "prep" {
			found = true
			dm = sp.dm
		}
	}
	if !found {
		t.Fatal("prep command not registered")
	}
	if !dm {
		t.Error("prep should be DM-capable (dm=true)")
	}
}

// TestSelectPrepKeyEntitiesCapsAndPrioritizesActiveRecent ensures /prep never
// dumps an unbounded entity list in large campaigns, skips quests/hooks, and
// ranks active recently updated entities ahead of stale or deceased ones.
func TestSelectPrepKeyEntitiesCapsAndPrioritizesActiveRecent(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	entities := []db.WorldEntity{
		{Kind: db.KindQuest, Name: "Active Quest", UpdatedAt: now},
		{Kind: db.KindHook, Name: "Open Hook", UpdatedAt: now},
		{Kind: db.KindNPC, Name: "Fallen Guard", Metadata: map[string]any{"status": "dead"}, UpdatedAt: now},
		{Kind: db.KindNPC, Name: "Old Innkeeper", UpdatedAt: now.Add(-48 * time.Hour)},
		{Kind: db.KindNPC, Name: "Fresh Ally", Metadata: map[string]any{"status": "alive"}, UpdatedAt: now.Add(-1 * time.Hour)},
	}
	for i := 0; i < 40; i++ {
		entities = append(entities, db.WorldEntity{
			Kind:      db.KindLocation,
			Name:      fmt.Sprintf("Place %02d", i),
			UpdatedAt: now.Add(-time.Duration(i+2) * time.Hour),
		})
	}

	got := selectPrepKeyEntities(entities, maxPrepKeyEntities)
	if len(got) != maxPrepKeyEntities {
		t.Fatalf("selectPrepKeyEntities returned %d items, want capped at %d", len(got), maxPrepKeyEntities)
	}
	if !strings.HasPrefix(got[0], "Fresh Ally") {
		t.Errorf("expected most recently updated active entity first, got %q", got[0])
	}
	for _, line := range got {
		if strings.Contains(line, "Active Quest") || strings.Contains(line, "Open Hook") {
			t.Errorf("quests and hooks should not appear in keyEntities: %q", line)
		}
		if strings.Contains(line, "Fallen Guard") {
			t.Errorf("dead entity should be ranked behind 30 active entities and capped out: %q", line)
		}
	}
}

// TestFormatActiveFrontsForPrep verifies completed fronts are omitted and the
// remaining fronts are capped cleanly for /prep.
func TestFormatActiveFrontsForPrep(t *testing.T) {
	fronts := []db.WorldFront{
		{Name: "River Guild", Status: "advancing", Progress: 2, MaxProgress: 5, Goal: "Control tolls"},
		{Name: "Old Cult", Status: "completed", Progress: 4, MaxProgress: 4, Goal: "Summon beast"},
		{Name: "Iron Syndicate", Status: "stalled", Progress: 1, MaxProgress: 6, Goal: "Corner ore market"},
	}
	got := formatActiveFrontsForPrep(fronts, 1)
	if len(got) != 1 {
		t.Fatalf("expected 1 capped front, got %d: %v", len(got), got)
	}
	if !strings.Contains(got[0], "River Guild [advancing, 2/5] — Control tolls") {
		t.Errorf("unexpected formatted front: %q", got[0])
	}

	all := formatActiveFrontsForPrep(fronts, maxPrepWorldFronts)
	if len(all) != 2 {
		t.Fatalf("expected 2 non-completed fronts, got %d: %v", len(all), all)
	}
}

// TestFormatLedgerForPrompt verifies campaign ledger entries format cleanly and
// skip empty entries.
func TestFormatLedgerForPrompt(t *testing.T) {
	got := formatLedgerForPrompt([]db.LedgerEntry{
		{Title: "Downtime Craft", Summary: "Forged a silver dagger."},
		{Title: "   ", Summary: "   "},
	})
	if len(got) != 1 || got[0] != "Downtime Craft: Forged a silver dagger." {
		t.Errorf("unexpected formatted ledger: %v", got)
	}
}
