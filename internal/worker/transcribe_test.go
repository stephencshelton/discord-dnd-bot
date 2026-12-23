package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

// TestChunkMarkdownPreservesLines is the regression test for unreadable session
// notes: the notes are posted as chat messages (Discord soft-wraps those; its
// inline preview of an attached .md file does NOT wrap), and a chunk boundary
// must never land mid-line or the Markdown on either side of the split stops
// rendering (a heading becomes plain text, a bullet loses its bullet).
func TestChunkMarkdownPreservesLines(t *testing.T) {
	notes := strings.Join([]string{
		"## Recap",
		"The party returned from behind enemy lines and spent their triumph points.",
		"",
		"## Key Events",
		"- They returned Irovalin alive to friendly territory.",
		"- They spent four triumph points to resolve all four war interludes.",
		"- Prince Delamian assigned the hunt for the Spore Queen.",
		"",
		"## Open Threads",
		"- Combat with the Tanglebriar Regents is still underway.",
	}, "\n")

	chunks := chunkMarkdown(notes, 120)
	if len(chunks) < 2 {
		t.Fatalf("expected the notes to split across messages, got %d chunk(s)", len(chunks))
	}

	// Every original line must appear intact in exactly one chunk (no line split
	// across a boundary), and no chunk may exceed the limit.
	for _, c := range chunks {
		if n := len([]rune(c)); n > 120 {
			t.Errorf("chunk exceeds limit: %d runes", n)
		}
	}
	rejoined := strings.Join(chunks, "\n")
	for _, line := range strings.Split(notes, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.Contains(rejoined, line) {
			t.Errorf("line was split or lost across chunks: %q", line)
		}
	}
}

// TestChunkMarkdownEdgeCases covers empty input and a single line longer than the
// limit (which has no wrap opportunity and must be hard-split rather than dropped).
func TestChunkMarkdownEdgeCases(t *testing.T) {
	if got := chunkMarkdown("   \n\n  ", 100); got != nil {
		t.Errorf("blank notes should produce no messages, got %q", got)
	}
	if got := chunkMarkdown("short notes", 100); len(got) != 1 || got[0] != "short notes" {
		t.Errorf("short notes should be one chunk, got %q", got)
	}

	long := strings.Repeat("a", 250)
	chunks := chunkMarkdown(long, 100)
	if len(chunks) != 3 {
		t.Fatalf("expected an over-long line to be hard-split into 3, got %d", len(chunks))
	}
	if strings.Join(chunks, "") != long {
		t.Error("hard-split lost or reordered content")
	}
}

type fakeDowntimeRefillStore struct {
	pcs         []db.PlayerCharacter
	failCharID  uuid.UUID
	seenIdem    map[string]bool
	balances    map[uuid.UUID]int64
	refillCalls []db.TrackerRefillParams
}

func (f *fakeDowntimeRefillStore) ListPCs(_ context.Context, _ uuid.UUID) ([]db.PlayerCharacter, error) {
	return f.pcs, nil
}

func (f *fakeDowntimeRefillStore) RefillCharacterTracker(_ context.Context, p db.TrackerRefillParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	f.refillCalls = append(f.refillCalls, p)
	if p.CharacterID == f.failCharID {
		return nil, nil, errors.New("simulated transient db error")
	}
	if f.seenIdem[p.IdempotencyKey] {
		return &trackers.CharacterTracker{Value: f.balances[p.CharacterID]}, &trackers.LedgerEntry{}, nil
	}
	f.seenIdem[p.IdempotencyKey] = true
	d, next, err := trackers.ComputeMeterRefill(f.balances[p.CharacterID], p.Amount, p.MaxAmount)
	if err != nil {
		return nil, nil, err
	}
	f.balances[p.CharacterID] = next
	return &trackers.CharacterTracker{Value: next}, &trackers.LedgerEntry{Delta: d, ResultingValue: next}, nil
}

// TestRefillDowntimeBudgetsIdempotentAndBestEffort verifies that post-session
// downtime budget refill updates all PCs with session-scoped idempotency keys
// (so retries never double-refill), continues past per-character errors without
// failing the completed session, and is a no-op when downtime_budget is unset.
func TestRefillDowntimeBudgetsIdempotentAndBestEffort(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	pc1 := db.PlayerCharacter{ID: uuid.New(), CampaignID: campID, Name: "Lyra"}
	pc2 := db.PlayerCharacter{ID: uuid.New(), CampaignID: campID, Name: "Throck"}

	cfg := json.RawMessage(`{"version":1,"downtime_budget":{"meter_key":"downtime_actions","label":"Downtime Actions","refill_amount":2,"max_amount":3}}`)
	camp := &db.Campaign{ID: campID, Config: cfg}

	store := &fakeDowntimeRefillStore{
		pcs:      []db.PlayerCharacter{pc1, pc2},
		seenIdem: map[string]bool{},
		balances: map[uuid.UUID]int64{pc1.ID: 0, pc2.ID: 2},
	}

	got := refillDowntimeBudgets(context.Background(), store, camp, sessID, nil)
	if got != 2 {
		t.Fatalf("first refill count = %d, want 2", got)
	}
	if store.balances[pc1.ID] != 2 || store.balances[pc2.ID] != 3 {
		t.Fatalf("balances after first refill = %v, want pc1=2 pc2=3", store.balances)
	}

	// Retry with same sessionID must NOT double-refill.
	got = refillDowntimeBudgets(context.Background(), store, camp, sessID, nil)
	if got != 2 {
		t.Fatalf("retry refill count = %d, want 2", got)
	}
	if store.balances[pc1.ID] != 2 || store.balances[pc2.ID] != 3 {
		t.Fatalf("balances after retry = %v, want unchanged pc1=2 pc2=3", store.balances)
	}

	// Error on one PC must not stop refilling the other PC.
	sess2 := uuid.New()
	store.failCharID = pc1.ID
	got = refillDowntimeBudgets(context.Background(), store, camp, sess2, nil)
	if got != 1 {
		t.Fatalf("partial-failure refill count = %d, want 1", got)
	}

	// Campaign without downtime_budget is a clean no-op.
	emptyCamp := &db.Campaign{ID: campID, Config: json.RawMessage(`{}`)}
	beforeCalls := len(store.refillCalls)
	if got := refillDowntimeBudgets(context.Background(), store, emptyCamp, sess2, nil); got != 0 {
		t.Fatalf("empty pack refill count = %d, want 0", got)
	}
	if len(store.refillCalls) != beforeCalls {
		t.Fatalf("empty pack should not invoke RefillCharacterTracker")
	}
}

type fakePostSessionInviteStore struct {
	pcs       []db.PlayerCharacter
	listErr   error
	failForID uuid.UUID
	created   map[string]db.EventInvite
	calls     []db.EventInvite
}

func (f *fakePostSessionInviteStore) ListPCs(_ context.Context, _ uuid.UUID) ([]db.PlayerCharacter, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.pcs, nil
}

func (f *fakePostSessionInviteStore) CreateEventInvite(_ context.Context, inv db.EventInvite) (*db.EventInvite, bool, error) {
	f.calls = append(f.calls, inv)
	if inv.CharacterID != nil && *inv.CharacterID == f.failForID {
		return nil, false, errors.New("simulated invite insert error")
	}
	if f.created == nil {
		f.created = map[string]db.EventInvite{}
	}
	if existing, ok := f.created[inv.IdempotencyKey]; ok {
		cp := existing
		return &cp, false, nil
	}
	if inv.ID == uuid.Nil {
		inv.ID = uuid.New()
	}
	f.created[inv.IdempotencyKey] = inv
	cp := inv
	return &cp, true, nil
}

// TestRollPostSessionInvitesIdempotentAndBestEffort verifies post-session
// invite rolling extracts the Highlight Reel hook note, persists invites with
// deterministic session+PC idempotency keys, survives per-PC persistence errors,
// and is a clean no-op when events or invite_roll is disabled.
func TestRollPostSessionInvitesIdempotentAndBestEffort(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	pc1 := uuid.New()
	pc2 := uuid.New()

	store := &fakePostSessionInviteStore{
		pcs: []db.PlayerCharacter{
			{ID: pc1, CampaignID: campID, Name: "Aria", DiscordUserID: "u1"},
			{ID: pc2, CampaignID: campID, Name: "Borin", DiscordUserID: "u2"},
		},
	}

	camp := &db.Campaign{
		ID: campID,
		Config: json.RawMessage(`{
			"version": 1,
			"modules": {"events": true},
			"invite_roll": {"chance_percent": 100},
			"events": {
				"patron_summons": {
					"label": "Patron Summons",
					"mode": "persona_thread",
					"access": "dm_only",
					"invite_weight": 2
				}
			}
		}`),
	}
	notes := "## Summary\nQuiet night.\n\n## Highlight Reel\n- Aria stole the guild ledger from the harbor vault.\n- Borin held the bridge.\n\n## Open Threads\nFollow the ledger."
	zeroRand := func(int) (int, error) { return 0, nil }

	if got := rollPostSessionInvites(context.Background(), store, camp, sessID, notes, zeroRand, nil); got != 2 {
		t.Fatalf("first rollPostSessionInvites created = %d, want 2", got)
	}
	wantKey1 := "session:" + sessID.String() + ":invite_roll:" + pc1.String()
	wantKey2 := "session:" + sessID.String() + ":invite_roll:" + pc2.String()
	inv1, ok1 := store.created[wantKey1]
	inv2, ok2 := store.created[wantKey2]
	if !ok1 || !ok2 {
		t.Fatalf("missing deterministic idempotency keys in store: %+v", store.created)
	}
	if inv1.HookNote != "Aria stole the guild ledger from the harbor vault." {
		t.Errorf("inv1.HookNote = %q, want Highlight Reel excerpt", inv1.HookNote)
	}
	if inv2.EventTypeKey != "patron_summons" || inv2.Status != db.EventInviteStatusPending {
		t.Errorf("inv2 = %+v, want pending patron_summons", inv2)
	}

	// Retry on the same session must not create duplicates.
	if got := rollPostSessionInvites(context.Background(), store, camp, sessID, notes, zeroRand, nil); got != 0 {
		t.Fatalf("retry rollPostSessionInvites created = %d, want 0 (idempotent)", got)
	}

	// Best-effort isolation: an insert error for pc1 must still persist pc2.
	sess2 := uuid.New()
	store.failForID = pc1
	if got := rollPostSessionInvites(context.Background(), store, camp, sess2, notes, zeroRand, nil); got != 1 {
		t.Fatalf("partial-error rollPostSessionInvites created = %d, want 1", got)
	}

	// Disabled events module is a clean no-op.
	disabledCamp := &db.Campaign{
		ID: campID,
		Config: json.RawMessage(`{
			"version": 1,
			"modules": {"events": false},
			"invite_roll": {"chance_percent": 100},
			"events": {"patron_summons": {"label": "Patron", "mode": "formula_scene", "access": "dm_only", "invite_weight": 1}}
		}`),
	}
	beforeCalls := len(store.calls)
	if got := rollPostSessionInvites(context.Background(), store, disabledCamp, uuid.New(), notes, zeroRand, nil); got != 0 {
		t.Fatalf("disabled-events rollPostSessionInvites = %d, want 0", got)
	}
	if len(store.calls) != beforeCalls {
		t.Fatalf("disabled-events pack should not invoke CreateEventInvite")
	}
}
