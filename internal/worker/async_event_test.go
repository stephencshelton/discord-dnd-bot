package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// TestExtractHighlightReel verifies the ## Highlight Reel section is extracted
// cleanly without spilling into subsequent headings.
func TestExtractHighlightReel(t *testing.T) {
	notes := "## Recap\nStuff happened.\n\n## Highlight Reel\n- Grog backflipped.\n- Bob cheered.\n\n## Open Threads\nWhat next?"
	got := extractHighlightReel(notes)
	if !strings.Contains(got, "Grog backflipped.") || strings.Contains(got, "What next?") {
		t.Fatalf("extractHighlightReel = %q", got)
	}
	if empty := extractHighlightReel("## Recap\nNo reel here."); empty != "" {
		t.Fatalf("expected empty reel, got %q", empty)
	}
}

// TestHandleAsyncEventTurnPermanentOnInvalidPayload verifies malformed
// payloads, invalid UUIDs, and non-positive turn numbers are classified as
// queue.Permanent so Redis workers do not retry unrecoverable jobs.
func TestHandleAsyncEventTurnPermanentOnInvalidPayload(t *testing.T) {
	w := newTestWorker()
	cases := []json.RawMessage{
		json.RawMessage(`{invalid`),
		json.RawMessage(`{"event_id":"not-a-uuid","turn_number":1}`),
		json.RawMessage(`{"event_id":"11111111-1111-1111-1111-111111111111","turn_number":0}`),
	}
	for _, raw := range cases {
		err := w.handleAsyncEventTurn(context.Background(), raw)
		if !errors.Is(err, queue.ErrPermanent) {
			t.Errorf("handleAsyncEventTurn(%s) err = %v, want queue.ErrPermanent", string(raw), err)
		}
	}
}

// TestFormatFormulaMechanicalSummaryAndReceipt ensures Discord status lines
// clearly report check totals and approval routing.
func TestFormatFormulaMechanicalSummaryAndReceipt(t *testing.T) {
	s := formatFormulaMechanicalSummary(&asyncevents.FormulaResult{
		FormulaKey: "dc",
		StatKey:    "craft",
		Roll:       15,
		StatBonus:  3,
		Total:      18,
		DC:         14,
		Succeeded:  true,
	})
	if !strings.Contains(s, "Success") || !strings.Contains(s, "18 vs DC 14") {
		t.Fatalf("unexpected mechanical summary: %q", s)
	}
	dmFooter := formatReceiptFooter(&asyncevents.OutcomeReceipt{ApprovalMode: campaignpack.ApprovalModeDMReview})
	if !strings.Contains(dmFooter, "/review-session") {
		t.Fatalf("unexpected dm_review footer: %q", dmFooter)
	}
	autoFooter := formatReceiptFooter(&asyncevents.OutcomeReceipt{ApprovalMode: campaignpack.ApprovalModeAuto})
	if !strings.Contains(autoFooter, "auto-approved") {
		t.Fatalf("unexpected auto footer: %q", autoFooter)
	}
}

type fakeAsyncEventStore struct {
	mu           sync.Mutex
	ev           *db.AsyncEvent
	camp         *db.Campaign
	turns        []db.AsyncEventTurn
	proposals    []db.StateProposal
	ledgers      []db.LedgerEntry
	proposalErr  error
	failPropOnce bool
}

func (f *fakeAsyncEventStore) GetAsyncEvent(_ context.Context, id uuid.UUID) (*db.AsyncEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ev == nil || f.ev.ID != id {
		return nil, nil
	}
	cp := *f.ev
	cp.State = cloneStateMap(f.ev.State)
	return &cp, nil
}

func (f *fakeAsyncEventStore) GetCampaign(_ context.Context, _ uuid.UUID) (*db.Campaign, error) {
	return f.camp, nil
}

func (f *fakeAsyncEventStore) ListAsyncEventTurns(_ context.Context, _ uuid.UUID) ([]db.AsyncEventTurn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]db.AsyncEventTurn, len(f.turns))
	copy(out, f.turns)
	return out, nil
}

func (f *fakeAsyncEventStore) AppendAsyncEventTurn(_ context.Context, turn db.AsyncEventTurn) (*db.AsyncEventTurn, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.turns {
		if existing.TurnNumber == turn.TurnNumber {
			cp := existing
			return &cp, false, nil
		}
	}
	turn.ID = uuid.New()
	f.turns = append(f.turns, turn)
	return &turn, true, nil
}

func (f *fakeAsyncEventStore) TransitionAsyncEventStatus(_ context.Context, id uuid.UUID, fromStatus, toStatus string, turnCount int, state map[string]any) (*db.AsyncEvent, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ev == nil || f.ev.ID != id || f.ev.Status != fromStatus {
		return nil, false, nil
	}
	f.ev.Status = toStatus
	f.ev.TurnCount = turnCount
	f.ev.State = cloneStateMap(state)
	cp := *f.ev
	return &cp, true, nil
}

func (f *fakeAsyncEventStore) CreateStateProposal(_ context.Context, p db.StateProposal) (*db.StateProposal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPropOnce {
		f.failPropOnce = false
		return nil, errors.New("transient db error")
	}
	if f.proposalErr != nil {
		return nil, f.proposalErr
	}
	p.ID = uuid.New()
	f.proposals = append(f.proposals, p)
	return &p, nil
}

func (f *fakeAsyncEventStore) InsertLedgerEntry(_ context.Context, e db.LedgerEntry) (*db.LedgerEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e.ID = uuid.New()
	f.ledgers = append(f.ledgers, e)
	return &e, nil
}

func (f *fakeAsyncEventStore) UpsertAndAdjustCharacterTracker(_ context.Context, p db.TrackerUpsertAdjustParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error) {
	return &trackers.CharacterTracker{Key: p.Key}, &trackers.LedgerEntry{}, nil
}

func (f *fakeAsyncEventStore) EnqueueMutation(_ context.Context, m vtt.Mutation) (*vtt.Mutation, error) {
	m.ID = uuid.New()
	return &m, nil
}

func (f *fakeAsyncEventStore) GetCharacterSnapshotByUser(_ context.Context, _ uuid.UUID, _ string) (*vtt.SheetSnapshot, error) {
	return nil, nil
}

func (f *fakeAsyncEventStore) RecentCompletedNotes(_ context.Context, _ uuid.UUID, _ int) ([]string, error) {
	return nil, nil
}

func (f *fakeAsyncEventStore) ListLedgerEntries(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.LedgerEntry, error) {
	return nil, nil
}

func newTestEventFixture(t *testing.T) (*db.Campaign, *db.AsyncEvent) {
	t.Helper()
	campID := uuid.New()
	packJSON := []byte(`{
		"version": 1,
		"modules": {"events": true},
		"formulas": {"dc": "10"},
		"events": {
			"workshop": {
				"label": "Workshop",
				"mode": "formula_scene",
				"formula_key": "dc",
				"success_outcome": {"ledger_summary": "Success"}
			}
		}
	}`)
	camp := &db.Campaign{ID: campID, Name: "Test", Config: packJSON}
	ev := &db.AsyncEvent{
		ID:           uuid.New(),
		CampaignID:   campID,
		UserID:       "u1",
		EventTypeKey: "workshop",
		Mode:         string(campaignpack.EventModeFormulaScene),
		Status:       string(asyncevents.StatusResolving),
		TurnCount:    0,
		MaxTurns:     1,
		State:        map[string]any{},
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	return camp, ev
}

// TestHandleAsyncEventTurnUsesChatTokensAndMarksTruncated verifies the worker
// uses cfg.LiteLLM.ChatTokens() (never a small hardcoded cap) and marks
// length-truncated replies.
func TestHandleAsyncEventTurnUsesChatTokensAndMarksTruncated(t *testing.T) {
	var gotMaxTokens int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotMaxTokens = req.MaxTokens
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Partial narration"},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	w := newTestWorker()
	w.cfg.LiteLLM.ChatModel = "test-chat"
	w.ai = litellm.New(srv.URL, "k", 5*time.Second)

	camp, ev := newTestEventFixture(t)
	store := &fakeAsyncEventStore{camp: camp, ev: ev}

	raw, _ := json.Marshal(queue.AsyncEventTurnPayload{
		EventID:    ev.ID.String(),
		TurnNumber: 1,
		Resolve:    true,
	})
	if err := w.handleAsyncEventTurnWithStore(context.Background(), store, raw); err != nil {
		t.Fatalf("handleAsyncEventTurnWithStore error: %v", err)
	}
	if gotMaxTokens != w.cfg.LiteLLM.ChatTokens() {
		t.Fatalf("max_tokens = %d, want ChatTokens() = %d", gotMaxTokens, w.cfg.LiteLLM.ChatTokens())
	}
	if len(store.turns) != 1 || !strings.Contains(store.turns[0].Content, "hit its length limit") {
		t.Fatalf("expected truncated turn to include truncation notice, got: %+v", store.turns)
	}
}

// TestHandleAsyncEventTurnRetryCompletesWithoutDuplicateLLMOrOutcome verifies
// that a Redis retry after AppendAsyncEventTurn succeeded (but RouteOutcome
// failed transiently) reuses the persisted turn without calling the LLM again
// and completes cleanly with exactly one outcome.
func TestHandleAsyncEventTurnRetryCompletesWithoutDuplicateLLMOrOutcome(t *testing.T) {
	var llmCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		llmCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Scene resolved."},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	w := newTestWorker()
	w.cfg.LiteLLM.ChatModel = "test-chat"
	w.ai = litellm.New(srv.URL, "k", 5*time.Second)

	camp, ev := newTestEventFixture(t)
	store := &fakeAsyncEventStore{camp: camp, ev: ev, failPropOnce: true}
	raw, _ := json.Marshal(queue.AsyncEventTurnPayload{
		EventID:    ev.ID.String(),
		TurnNumber: 1,
		Resolve:    true,
	})

	// Attempt 1 persists the turn, then fails transiently in CreateStateProposal.
	if err := w.handleAsyncEventTurnWithStore(context.Background(), store, raw); err == nil {
		t.Fatal("expected attempt 1 to fail transiently")
	}
	if llmCalls != 1 {
		t.Fatalf("attempt 1 llmCalls = %d, want 1", llmCalls)
	}

	// Attempt 2 reuses the persisted turn (no second LLM call) and completes.
	if err := w.handleAsyncEventTurnWithStore(context.Background(), store, raw); err != nil {
		t.Fatalf("attempt 2 unexpected error: %v", err)
	}
	if llmCalls != 1 {
		t.Fatalf("attempt 2 invoked LLM again: llmCalls = %d, want 1", llmCalls)
	}
	if store.ev.Status != string(asyncevents.StatusCompleted) {
		t.Fatalf("final status = %q, want completed", store.ev.Status)
	}
	if len(store.proposals) != 1 {
		t.Fatalf("proposals = %d, want 1", len(store.proposals))
	}
}

// TestHandleAsyncEventTurnCancelledDuringLLMNoPhantomOutcome verifies that if
// a player cancels an event while the worker is executing the LLM call, no
// proposal or ledger entry is written and the event stays cancelled.
func TestHandleAsyncEventTurnCancelledDuringLLMNoPhantomOutcome(t *testing.T) {
	camp, ev := newTestEventFixture(t)
	store := &fakeAsyncEventStore{camp: camp, ev: ev}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Simulate user cancelling while the LLM call is in flight.
		store.mu.Lock()
		store.ev.Status = string(asyncevents.StatusCancelled)
		store.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Too late."},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	w := newTestWorker()
	w.cfg.LiteLLM.ChatModel = "test-chat"
	w.ai = litellm.New(srv.URL, "k", 5*time.Second)

	raw, _ := json.Marshal(queue.AsyncEventTurnPayload{
		EventID:    ev.ID.String(),
		TurnNumber: 1,
		Resolve:    true,
	})
	if err := w.handleAsyncEventTurnWithStore(context.Background(), store, raw); err != nil {
		t.Fatalf("unexpected error on cancelled event: %v", err)
	}
	if len(store.proposals) != 0 || len(store.ledgers) != 0 {
		t.Fatalf("cancelled event emitted phantom outcomes: proposals=%d ledgers=%d", len(store.proposals), len(store.ledgers))
	}
	if store.ev.Status != string(asyncevents.StatusCancelled) {
		t.Fatalf("status = %q, want cancelled", store.ev.Status)
	}
}

// TestRunPersonaThreadOutcomeLeadsWithLedgerSummary verifies that resolving a
// persona_thread event leads its proposal Explanation with
// success_outcome.ledger_summary when configured, and falls back to the generic
// completion string when ledger_summary is empty.
func TestRunPersonaThreadOutcomeLeadsWithLedgerSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"The patron nods in approval."},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	w := newTestWorker()
	w.cfg.LiteLLM.ChatModel = "test-chat"
	w.ai = litellm.New(srv.URL, "k", 5*time.Second)

	campID := uuid.New()
	packJSON := []byte(`{
		"version": 1,
		"modules": {"events": true},
		"personas": {"host": {"name": "The Host", "instructions": "Be terse."}},
		"events": {
			"interview": {
				"label": "Patron Interview",
				"mode": "persona_thread",
				"persona_key": "host",
				"max_turns": 5,
				"success_outcome": {
					"ledger_summary": "Earned the patron's backing for the expedition.",
					"meter_key": "popularity",
					"meter_delta": 1
				}
			}
		}
	}`)
	camp := &db.Campaign{ID: campID, Name: "Test", Config: packJSON}
	ev := &db.AsyncEvent{
		ID:           uuid.New(),
		CampaignID:   campID,
		UserID:       "u1",
		EventTypeKey: "interview",
		Mode:         string(campaignpack.EventModePersonaThread),
		Status:       string(asyncevents.StatusResolving),
		TurnCount:    5,
		MaxTurns:     5,
		State:        map[string]any{},
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	store := &fakeAsyncEventStore{camp: camp, ev: ev}
	raw, _ := json.Marshal(queue.AsyncEventTurnPayload{
		EventID:    ev.ID.String(),
		TurnNumber: 10,
		Resolve:    true,
	})
	if err := w.handleAsyncEventTurnWithStore(context.Background(), store, raw); err != nil {
		t.Fatalf("handleAsyncEventTurnWithStore error: %v", err)
	}
	if len(store.proposals) != 1 {
		t.Fatalf("proposals created = %d, want 1", len(store.proposals))
	}
	got := store.proposals[0].Explanation
	if !strings.HasPrefix(got, "Earned the patron's backing for the expedition.") {
		t.Errorf("proposal Explanation = %q, want prefix from outcome.ledger_summary", got)
	}
	if strings.HasPrefix(got, "Completed Patron Interview") {
		t.Errorf("proposal Explanation should not lead with generic completion text: %q", got)
	}

	// Fallback when ledger_summary is absent.
	fallback := personaThreadOutcomeSummary(campaignpack.EventTypeSpec{Label: "Patron Interview"}, 5, 5)
	if fallback != "Completed Patron Interview (5/5 turns)." {
		t.Errorf("fallback summary = %q, want %q", fallback, "Completed Patron Interview (5/5 turns).")
	}
}

// TestPersonaThreadCompletionSchedulesAutoArchive verifies that completing a
// persona_thread event triggers the best-effort 1h auto-archive update on its
// thread (without failing the job if Discord returns an error), while non-final
// turns leave the thread's auto-archive duration untouched.
func TestPersonaThreadCompletionSchedulesAutoArchive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Farewell, traveler."},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	campID := uuid.New()
	packJSON := []byte(`{
		"version": 1,
		"modules": {"events": true},
		"personas": {"host": {"name": "The Host", "instructions": "Be terse."}},
		"events": {
			"interview": {
				"label": "Patron Interview",
				"mode": "persona_thread",
				"persona_key": "host",
				"max_turns": 3
			}
		}
	}`)
	camp := &db.Campaign{ID: campID, Name: "Test", Config: packJSON}

	// Non-final turn must NOT schedule auto-archive.
	w := newTestWorker()
	w.cfg.LiteLLM.ChatModel = "test-chat"
	w.ai = litellm.New(srv.URL, "k", 5*time.Second)
	var archived []string
	w.threadAutoArchiver = func(_ context.Context, threadID string) error {
		archived = append(archived, threadID)
		return nil
	}
	evActive := &db.AsyncEvent{
		ID:           uuid.New(),
		CampaignID:   campID,
		UserID:       "u1",
		EventTypeKey: "interview",
		Mode:         string(campaignpack.EventModePersonaThread),
		Status:       string(asyncevents.StatusActive),
		ThreadID:     "999888777",
		TurnCount:    1,
		MaxTurns:     3,
		State:        map[string]any{},
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	raw1, _ := json.Marshal(queue.AsyncEventTurnPayload{EventID: evActive.ID.String(), TurnNumber: 2})
	if err := w.handleAsyncEventTurnWithStore(context.Background(), &fakeAsyncEventStore{camp: camp, ev: evActive}, raw1); err != nil {
		t.Fatalf("non-final turn failed: %v", err)
	}
	if len(archived) != 0 {
		t.Fatalf("non-final turn scheduled auto-archive %v, want none", archived)
	}

	// Final turn schedules auto-archive and succeeds even when the REST update errors.
	w.threadAutoArchiver = func(_ context.Context, threadID string) error {
		archived = append(archived, threadID)
		return errors.New("discord 500")
	}
	evFinal := &db.AsyncEvent{
		ID:           uuid.New(),
		CampaignID:   campID,
		UserID:       "u1",
		EventTypeKey: "interview",
		Mode:         string(campaignpack.EventModePersonaThread),
		Status:       string(asyncevents.StatusResolving),
		ThreadID:     "999888777",
		TurnCount:    3,
		MaxTurns:     3,
		State:        map[string]any{},
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
	}
	finalStore := &fakeAsyncEventStore{camp: camp, ev: evFinal}
	raw2, _ := json.Marshal(queue.AsyncEventTurnPayload{EventID: evFinal.ID.String(), TurnNumber: 6, Resolve: true})
	if err := w.handleAsyncEventTurnWithStore(context.Background(), finalStore, raw2); err != nil {
		t.Fatalf("final turn failed on best-effort auto-archive error: %v", err)
	}
	if len(archived) != 1 || archived[0] != "999888777" {
		t.Fatalf("final turn auto-archived = %v, want [999888777]", archived)
	}
	if finalStore.ev.Status != string(asyncevents.StatusCompleted) {
		t.Errorf("final event status = %q, want completed", finalStore.ev.Status)
	}
}
