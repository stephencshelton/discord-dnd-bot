package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/fronts"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

type fakeWorldTickStore struct {
	mu             sync.Mutex
	front          *db.WorldFront
	camp           *db.Campaign
	ticks          map[int64]db.WorldFrontTick
	proposals      []db.StateProposal
	ledgers        []db.LedgerEntry
	conflictNext   bool
	failCommitOnce error
}

func newFakeWorldTickStore(front *db.WorldFront, camp *db.Campaign) *fakeWorldTickStore {
	return &fakeWorldTickStore{
		front: front,
		camp:  camp,
		ticks: make(map[int64]db.WorldFrontTick),
	}
}

func (f *fakeWorldTickStore) GetWorldFront(_ context.Context, id uuid.UUID) (*db.WorldFront, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.front == nil || f.front.ID != id {
		return nil, db.ErrNotFound
	}
	cp := *f.front
	return &cp, nil
}

func (f *fakeWorldTickStore) GetWorldFrontTick(_ context.Context, frontID uuid.UUID, tickEpoch int64) (*db.WorldFrontTick, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.front == nil || f.front.ID != frontID {
		return nil, db.ErrNotFound
	}
	t, ok := f.ticks[tickEpoch]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := t
	return &cp, nil
}

func (f *fakeWorldTickStore) RecordWorldFrontTick(
	_ context.Context,
	front db.WorldFront,
	tick db.WorldFrontTick,
	proposals []db.StateProposal,
	ledgers []db.LedgerEntry,
) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCommitOnce != nil {
		err := f.failCommitOnce
		f.failCommitOnce = nil
		return false, err
	}
	if f.conflictNext {
		f.conflictNext = false
		return false, nil
	}
	if _, exists := f.ticks[tick.TickEpoch]; exists {
		return false, nil
	}
	tick.ID = uuid.New()
	f.ticks[tick.TickEpoch] = tick
	if f.front != nil && f.front.ID == front.ID {
		f.front.Progress = front.Progress
		f.front.Status = front.Status
		f.front.StalledTicks = front.StalledTicks
	}
	for _, p := range proposals {
		p.ID = uuid.New()
		f.proposals = append(f.proposals, p)
	}
	for _, e := range ledgers {
		e.ID = uuid.New()
		f.ledgers = append(f.ledgers, e)
	}
	return true, nil
}

func (f *fakeWorldTickStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.camp == nil || f.camp.ID != id {
		return nil, db.ErrNotFound
	}
	cp := *f.camp
	return &cp, nil
}

func (f *fakeWorldTickStore) ListLedgerEntries(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.LedgerEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]db.LedgerEntry, len(f.ledgers))
	copy(out, f.ledgers)
	return out, nil
}

func (f *fakeWorldTickStore) CreateStateProposal(_ context.Context, p db.StateProposal) (*db.StateProposal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p.ID = uuid.New()
	f.proposals = append(f.proposals, p)
	return &p, nil
}

func (f *fakeWorldTickStore) InsertLedgerEntry(_ context.Context, e db.LedgerEntry) (*db.LedgerEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e.ID = uuid.New()
	f.ledgers = append(f.ledgers, e)
	return &e, nil
}

// TestHandleWorldTickPermanentOnInvalidPayload ensures malformed payloads,
// invalid UUIDs, and non-positive tick epochs return queue.ErrPermanent so the
// worker drops them instead of retrying forever.
func TestHandleWorldTickPermanentOnInvalidPayload(t *testing.T) {
	w := newTestWorker()
	store := newFakeWorldTickStore(nil, nil)
	cases := []json.RawMessage{
		json.RawMessage(`{bad`),
		json.RawMessage(`{"campaign_id":"11111111-1111-1111-1111-111111111111","front_id":"nope","tick_epoch":1}`),
		json.RawMessage(`{"campaign_id":"nope","front_id":"11111111-1111-1111-1111-111111111111","tick_epoch":1}`),
		json.RawMessage(`{"campaign_id":"11111111-1111-1111-1111-111111111111","front_id":"22222222-2222-2222-2222-222222222222","tick_epoch":0}`),
	}
	for _, raw := range cases {
		err := w.handleWorldTickWithStore(context.Background(), store, nil, raw)
		if !errors.Is(err, queue.ErrPermanent) {
			t.Errorf("handleWorldTickWithStore(%s) = %v, want queue.ErrPermanent", string(raw), err)
		}
	}
}

// TestHandleWorldTickIdempotentReplayAndChatTokens proves that:
// 1) the worker resolves deterministically and passes cfg.LiteLLM.ChatTokens(),
// 2) triggered hooks emit pending proposals under dm_review, and
// 3) replaying the same (front_id, tick_epoch) makes zero additional LLM calls,
// zero progress mutations, and zero duplicate proposals.
func TestHandleWorldTickIdempotentReplayAndChatTokens(t *testing.T) {
	var (
		mu           sync.Mutex
		llmCalls     int
		gotMaxTokens int
	)
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		llmCalls++
		gotMaxTokens = req.MaxTokens
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"The guild tightened its grip on the northern road."},"finish_reason":"stop"}]}`))
	}))
	defer aiSrv.Close()

	campID := uuid.New()
	frontID := uuid.New()
	rulesJSON, _ := json.Marshal([]fronts.TriggerRule{
		{
			Kind:        campaignpack.FrontTriggerProgressAt,
			Threshold:   2,
			HookTitle:   "Road Toll Imposed",
			HookSummary: "Traders complain of new levies.",
		},
	})
	store := newFakeWorldTickStore(
		&db.WorldFront{
			ID:           frontID,
			CampaignID:   campID,
			Key:          "trade_guild",
			Name:         "River Trade Guild",
			Goal:         "Secure the northern road",
			Progress:     1,
			MaxProgress:  6,
			Status:       string(fronts.StatusAdvancing),
			Modifier:     2,
			TriggerRules: rulesJSON,
		},
		&db.Campaign{
			ID:     campID,
			Name:   "Test Campaign",
			Config: json.RawMessage(`{}`),
		},
	)

	w := newTestWorker()
	w.cfg.LiteLLM = config.LiteLLMConfig{
		BaseURL:        aiSrv.URL,
		ChatModel:      "test-model",
		ChatMaxTokens:  2048,
		RequestTimeout: 5 * time.Second,
	}
	w.ai = litellm.New(aiSrv.URL, "", 5*time.Second)

	payload, _ := json.Marshal(queue.WorldTickPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		FrontID:    frontID.String(),
		TickEpoch:  1,
	})
	roller := func(int) (int, error) { return 12, nil } // 12 + 2 = 14 vs DC 12 -> +1 (progress 1 -> 2)

	// First delivery commits tick, advances progress, creates 1 proposal.
	if err := w.handleWorldTickWithStore(context.Background(), store, roller, payload); err != nil {
		t.Fatalf("first handleWorldTickWithStore failed: %v", err)
	}
	if llmCalls != 1 {
		t.Fatalf("llmCalls = %d, want 1", llmCalls)
	}
	if wantTokens := w.cfg.LiteLLM.ChatTokens(); gotMaxTokens != wantTokens {
		t.Fatalf("max_tokens sent to LiteLLM = %d, want ChatTokens() = %d", gotMaxTokens, wantTokens)
	}
	if store.front.Progress != 2 {
		t.Fatalf("front.Progress = %d, want 2", store.front.Progress)
	}
	if len(store.proposals) != 1 || store.proposals[0].ProposalKind != proposals.KindLedger {
		t.Fatalf("expected 1 ledger proposal, got %+v", store.proposals)
	}

	// Second delivery (duplicate Redis replay) must be a strict no-op.
	if err := w.handleWorldTickWithStore(context.Background(), store, roller, payload); err != nil {
		t.Fatalf("replay handleWorldTickWithStore failed: %v", err)
	}
	if llmCalls != 1 {
		t.Fatalf("replay invoked LLM: llmCalls = %d, want 1", llmCalls)
	}
	if store.front.Progress != 2 {
		t.Fatalf("replay mutated progress: got %d, want 2", store.front.Progress)
	}
	if len(store.proposals) != 1 {
		t.Fatalf("replay duplicated proposals: got %d, want 1", len(store.proposals))
	}
}

// TestHandleWorldTickAutoModeAndConcurrentConflict verifies auto approval mode
// writes triggered hooks directly to campaign_ledger and a concurrent DB insert
// conflict skips duplicate hook emission.
func TestHandleWorldTickAutoModeAndConcurrentConflict(t *testing.T) {
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"The front reached crisis."},"finish_reason":"stop"}]}`))
	}))
	defer aiSrv.Close()

	campID := uuid.New()
	frontID := uuid.New()
	rulesJSON, _ := json.Marshal([]fronts.TriggerRule{
		{
			Kind:        campaignpack.FrontTriggerStatusIs,
			Status:      string(fronts.StatusCrisis),
			HookTitle:   "Internal Rift",
			HookSummary: "Factions splinter after repeated setbacks.",
		},
	})
	store := newFakeWorldTickStore(
		&db.WorldFront{
			ID:           frontID,
			CampaignID:   campID,
			Key:          "council",
			Name:         "Harbor Council",
			Progress:     1,
			MaxProgress:  6,
			Status:       string(fronts.StatusStalled),
			StalledTicks: 2,
			TriggerRules: rulesJSON,
		},
		&db.Campaign{
			ID:     campID,
			Name:   "Test Campaign",
			Config: json.RawMessage(`{"approval_policies":{"world_tick":"auto"}}`),
		},
	)

	w := newTestWorker()
	w.cfg.LiteLLM = config.LiteLLMConfig{
		BaseURL:        aiSrv.URL,
		ChatModel:      "test-model",
		ChatMaxTokens:  1024,
		RequestTimeout: 5 * time.Second,
	}
	w.ai = litellm.New(aiSrv.URL, "", 5*time.Second)

	payload, _ := json.Marshal(queue.WorldTickPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		FrontID:    frontID.String(),
		TickEpoch:  3,
	})
	failRoller := func(int) (int, error) { return 2, nil } // fails DC 12 -> stalled_ticks 3 -> crisis

	// Simulate concurrent conflict on commit: must NOT emit ledger rows.
	store.conflictNext = true
	if err := w.handleWorldTickWithStore(context.Background(), store, failRoller, payload); err != nil {
		t.Fatalf("conflict handleWorldTickWithStore failed: %v", err)
	}
	if len(store.ledgers) != 0 || len(store.proposals) != 0 {
		t.Fatalf("concurrent conflict should emit 0 hooks, got %d ledgers / %d proposals", len(store.ledgers), len(store.proposals))
	}

	// Normal commit under auto mode writes directly to campaign_ledger.
	if err := w.handleWorldTickWithStore(context.Background(), store, failRoller, payload); err != nil {
		t.Fatalf("auto handleWorldTickWithStore failed: %v", err)
	}
	if len(store.ledgers) != 1 || len(store.proposals) != 0 {
		t.Fatalf("expected 1 ledger entry and 0 proposals, got %d ledgers / %d proposals", len(store.ledgers), len(store.proposals))
	}
	if store.front.Status != string(fronts.StatusCrisis) {
		t.Fatalf("front.Status = %q, want %q", store.front.Status, fronts.StatusCrisis)
	}
}

// TestHandleWorldTickRetryAfterTransientCommitFailure verifies MUST-1: when
// RecordWorldFrontTick fails transiently on attempt 1, the transaction rolls
// back completely (zero partial tick/progress/hooks), and replaying the exact
// same (front_id, tick_epoch) on attempt 2 advances progress once and persists
// triggered hooks exactly once.
func TestHandleWorldTickRetryAfterTransientCommitFailure(t *testing.T) {
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"The front advanced after retry."},"finish_reason":"stop"}]}`))
	}))
	defer aiSrv.Close()

	campID := uuid.New()
	frontID := uuid.New()
	rulesJSON, _ := json.Marshal([]fronts.TriggerRule{
		{
			Kind:        campaignpack.FrontTriggerProgressAt,
			Threshold:   2,
			HookTitle:   "Checkpoint Reached",
			HookSummary: "Watchtowers erected along the ridge.",
		},
	})
	store := newFakeWorldTickStore(
		&db.WorldFront{
			ID:           frontID,
			CampaignID:   campID,
			Key:          "ridge_watch",
			Name:         "Ridge Watch",
			Progress:     1,
			MaxProgress:  6,
			Status:       string(fronts.StatusAdvancing),
			TriggerRules: rulesJSON,
		},
		&db.Campaign{
			ID:     campID,
			Name:   "Test Campaign",
			Config: json.RawMessage(`{}`),
		},
	)
	store.failCommitOnce = errors.New("transient postgres connection reset")

	w := newTestWorker()
	w.cfg.LiteLLM = config.LiteLLMConfig{
		BaseURL:        aiSrv.URL,
		ChatModel:      "test-model",
		ChatMaxTokens:  1024,
		RequestTimeout: 5 * time.Second,
	}
	w.ai = litellm.New(aiSrv.URL, "", 5*time.Second)

	payload, _ := json.Marshal(queue.WorldTickPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		FrontID:    frontID.String(),
		TickEpoch:  7,
	})
	roller := func(int) (int, error) { return 14, nil }

	// Attempt 1 fails with retryable error (not queue.ErrPermanent) and leaves state clean.
	err := w.handleWorldTickWithStore(context.Background(), store, roller, payload)
	if err == nil {
		t.Fatal("attempt 1 succeeded, want transient commit error")
	}
	if errors.Is(err, queue.ErrPermanent) {
		t.Fatalf("transient commit error must not be queue.ErrPermanent: %v", err)
	}
	if store.front.Progress != 1 || len(store.ticks) != 0 || len(store.proposals) != 0 {
		t.Fatalf("failed attempt 1 left partial state: progress=%d ticks=%d proposals=%d",
			store.front.Progress, len(store.ticks), len(store.proposals))
	}

	// Attempt 2 succeeds atomically: progress advances once, 1 proposal persisted.
	if err := w.handleWorldTickWithStore(context.Background(), store, roller, payload); err != nil {
		t.Fatalf("attempt 2 failed: %v", err)
	}
	if store.front.Progress != 2 || len(store.ticks) != 1 || len(store.proposals) != 1 {
		t.Fatalf("unexpected state after attempt 2: progress=%d ticks=%d proposals=%d",
			store.front.Progress, len(store.ticks), len(store.proposals))
	}

	// Attempt 3 replay is a strict no-op.
	if err := w.handleWorldTickWithStore(context.Background(), store, roller, payload); err != nil {
		t.Fatalf("attempt 3 replay failed: %v", err)
	}
	if store.front.Progress != 2 || len(store.ticks) != 1 || len(store.proposals) != 1 {
		t.Fatalf("replay duplicated state: progress=%d ticks=%d proposals=%d",
			store.front.Progress, len(store.ticks), len(store.proposals))
	}
}

// TestHandleWorldTickDynamicFormulaVars verifies SHOULD-2: handleWorldTick
// populates front state variables (progress, max_progress, stalled_ticks,
// modifier, tick_epoch) so dynamic difficulty_formula expressions evaluate
// cleanly instead of failing on missing variables.
func TestHandleWorldTickDynamicFormulaVars(t *testing.T) {
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Escalating difficulty checked."},"finish_reason":"stop"}]}`))
	}))
	defer aiSrv.Close()

	campID := uuid.New()
	frontID := uuid.New()
	store := newFakeWorldTickStore(
		&db.WorldFront{
			ID:                frontID,
			CampaignID:        campID,
			Key:               "escalating",
			Name:              "Escalating Threat",
			Progress:          3,
			MaxProgress:       6,
			Status:            string(fronts.StatusAdvancing),
			DifficultyFormula: "escalating_dc",
			Modifier:          0,
		},
		&db.Campaign{
			ID:     campID,
			Name:   "Test Campaign",
			Config: json.RawMessage(`{"formulas":{"escalating_dc":"10 + progress"}}`),
		},
	)

	w := newTestWorker()
	w.cfg.LiteLLM = config.LiteLLMConfig{
		BaseURL:        aiSrv.URL,
		ChatModel:      "test-model",
		ChatMaxTokens:  1024,
		RequestTimeout: 5 * time.Second,
	}
	w.ai = litellm.New(aiSrv.URL, "", 5*time.Second)

	// At progress=3, DC = 10 + 3 = 13. Roll 12 must stall (delta 0, DC 13).
	payload1, _ := json.Marshal(queue.WorldTickPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		FrontID:    frontID.String(),
		TickEpoch:  1,
	})
	if err := w.handleWorldTickWithStore(context.Background(), store, func(int) (int, error) { return 12, nil }, payload1); err != nil {
		t.Fatalf("tick 1 with dynamic formula failed: %v", err)
	}
	tick1 := store.ticks[1]
	if tick1.DC != 13 || tick1.Delta != 0 || store.front.Progress != 3 {
		t.Fatalf("tick 1 expected DC=13 delta=0 progress=3, got DC=%d delta=%d progress=%d",
			tick1.DC, tick1.Delta, store.front.Progress)
	}

	// Roll 13 meets DC 13 and advances progress 3 -> 4.
	payload2, _ := json.Marshal(queue.WorldTickPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		FrontID:    frontID.String(),
		TickEpoch:  2,
	})
	if err := w.handleWorldTickWithStore(context.Background(), store, func(int) (int, error) { return 13, nil }, payload2); err != nil {
		t.Fatalf("tick 2 with dynamic formula failed: %v", err)
	}
	tick2 := store.ticks[2]
	if tick2.DC != 13 || tick2.Delta != 1 || store.front.Progress != 4 {
		t.Fatalf("tick 2 expected DC=13 delta=1 progress=4, got DC=%d delta=%d progress=%d",
			tick2.DC, tick2.Delta, store.front.Progress)
	}
}
