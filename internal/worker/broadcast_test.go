package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/broadcast"
	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

type fakeBroadcastStore struct {
	mu             sync.Mutex
	campaigns      map[uuid.UUID]*db.Campaign
	broadcasts     map[string]*db.Broadcast
	proposals      []db.StateProposal
	latestPub      *time.Time
	notes          []string
	notesErr       error
	ledger         []db.LedgerEntry
	ledgerErr      error
	frontTicks     []db.WorldFrontTick
	frontTicksErr  error
	frontTickCalls int
	webhookUpdates []struct {
		id     uuid.UUID
		status string
		errMsg string
	}
}

func newFakeBroadcastStore() *fakeBroadcastStore {
	return &fakeBroadcastStore{
		campaigns:  make(map[uuid.UUID]*db.Campaign),
		broadcasts: make(map[string]*db.Broadcast),
	}
}

func broadcastMapKey(campaignID uuid.UUID, windowKey string) string {
	return campaignID.String() + "|" + windowKey
}

func (f *fakeBroadcastStore) GetBroadcastByWindow(_ context.Context, campaignID uuid.UUID, windowKey string) (*db.Broadcast, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.broadcasts[broadcastMapKey(campaignID, windowKey)]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := *b
	return &cp, nil
}

func (f *fakeBroadcastStore) LatestPublishedBroadcastTime(_ context.Context, _ uuid.UUID) (*time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.latestPub, nil
}

func (f *fakeBroadcastStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.campaigns[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := *c
	return &cp, nil
}

func (f *fakeBroadcastStore) RecentCompletedNotesSince(_ context.Context, _ uuid.UUID, _ time.Time, _ int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.notesErr != nil {
		return nil, f.notesErr
	}
	return append([]string(nil), f.notes...), nil
}

func (f *fakeBroadcastStore) ListLedgerEntries(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.LedgerEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ledgerErr != nil {
		return nil, f.ledgerErr
	}
	return append([]db.LedgerEntry(nil), f.ledger...), nil
}

func (f *fakeBroadcastStore) ListLedgerEntriesSince(_ context.Context, _ uuid.UUID, _ time.Time, _ int) ([]db.LedgerEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ledgerErr != nil {
		return nil, f.ledgerErr
	}
	return append([]db.LedgerEntry(nil), f.ledger...), nil
}

func (f *fakeBroadcastStore) ListWorldFrontTicksSince(_ context.Context, _ uuid.UUID, _ time.Time, _ int) ([]db.WorldFrontTick, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frontTickCalls++
	if f.frontTicksErr != nil {
		return nil, f.frontTicksErr
	}
	return append([]db.WorldFrontTick(nil), f.frontTicks...), nil
}

func (f *fakeBroadcastStore) RecordBroadcastResult(_ context.Context, b db.Broadcast, proposal *db.StateProposal) (*db.Broadcast, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := broadcastMapKey(b.CampaignID, b.WindowKey)
	if _, exists := f.broadcasts[k]; exists {
		return nil, false, nil
	}
	if b.ID == uuid.Nil {
		b.ID = uuid.New()
	}
	if proposal != nil {
		p := *proposal
		if p.ID == uuid.Nil {
			p.ID = uuid.New()
		}
		f.proposals = append(f.proposals, p)
		b.ProposalID = &p.ID
	}
	cp := b
	f.broadcasts[k] = &cp
	return &cp, true, nil
}

func (f *fakeBroadcastStore) UpdateBroadcastWebhookStatus(_ context.Context, id uuid.UUID, status, errMsg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.webhookUpdates = append(f.webhookUpdates, struct {
		id     uuid.UUID
		status string
		errMsg string
	}{id: id, status: status, errMsg: errMsg})
	for _, b := range f.broadcasts {
		if b.ID == id {
			b.WebhookStatus = status
			b.WebhookError = errMsg
		}
	}
	return nil
}

func newFakeBroadcastAIServer(t *testing.T, reply string, calls *atomic.Int32, lastReq *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if lastReq != nil {
			*lastReq = string(body)
		}
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"choices": []map[string]any{
				{
					"message":       map[string]any{"role": "assistant", "content": reply},
					"finish_reason": "stop",
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func newBroadcastTestWorker(aiURL string) *Worker {
	cfg := &config.Config{
		LiteLLM: config.LiteLLMConfig{
			BaseURL:        aiURL,
			ChatModel:      "test-chat",
			RecapModel:     "test-recap",
			RecapMaxTokens: 4200,
		},
		Broadcast: config.BroadcastConfig{
			WebhookTimeoutDuration: 2 * time.Second,
		},
	}
	return &Worker{
		cfg: cfg,
		log: discardLogger(),
		ai:  litellm.New(aiURL, "", 5*time.Second),
	}
}

// TestHandleGenerateBroadcastDMReviewQueuesProposalOnly verifies that in the
// default dm_review mode, the worker atomically persists a pending_review
// broadcast + ledger state_proposal and NEVER posts to Discord or fires the
// outbound webhook.
func TestHandleGenerateBroadcastDMReviewQueuesProposalOnly(t *testing.T) {
	var aiCalls atomic.Int32
	var lastAIReq string
	aiSrv := newFakeBroadcastAIServer(t, "Good evening citizens, the harbor bell tolled twice.", &aiCalls, &lastAIReq)
	defer aiSrv.Close()

	var webhookHits atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		webhookHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	store := newFakeBroadcastStore()
	campID := uuid.New()
	store.campaigns[campID] = &db.Campaign{
		ID:      campID,
		GuildID: "123",
		Name:    "Harbor Campaign",
		Config: json.RawMessage(`{
			"version": 1,
			"modules": {"broadcast": true, "fronts": false},
			"channels": {"broadcast_channel_id": "999"},
			"personas": {"crier": {"name": "Harbor Crier", "instructions": "Be brief."}},
			"broadcast": {"persona_key": "crier", "title": "Evening Dispatch", "include_fronts": true}
		}`),
	}
	store.notes = []string{"## Recap\nShort.\n\n## Highlight Reel\n- The party negotiated port fees."}
	store.frontTicks = []db.WorldFrontTick{{Summary: "Secret front tick should be skipped when module disabled."}}

	w := newBroadcastTestWorker(aiSrv.URL)
	hookClient := broadcast.NewWebhookClient(hookSrv.URL, "secret", time.Second, broadcast.WithWebhookRetryDelay(0))

	var posted []string
	postFn := func(ch, msg string) { posted = append(posted, ch+":"+msg) }

	raw, _ := json.Marshal(queue.GenerateBroadcastPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		ChannelID:  "888",
		WindowKey:  "epoch-1",
	})
	if err := w.handleGenerateBroadcastWithDeps(context.Background(), store, hookClient, postFn, raw); err != nil {
		t.Fatalf("handleGenerateBroadcastWithDeps unexpected error: %v", err)
	}

	if aiCalls.Load() != 1 {
		t.Fatalf("aiCalls = %d, want 1", aiCalls.Load())
	}
	if store.frontTickCalls != 0 {
		t.Errorf("fronts module was disabled; frontTickCalls = %d, want 0", store.frontTickCalls)
	}
	if strings.Contains(lastAIReq, "Secret front tick") {
		t.Errorf("disabled fronts tick leaked into LLM prompt")
	}
	if !strings.Contains(lastAIReq, "negotiated port fees") {
		t.Errorf("expected highlight reel excerpt in LLM prompt")
	}
	if len(posted) != 0 {
		t.Errorf("dm_review mode must not post to Discord; got %v", posted)
	}
	if webhookHits.Load() != 0 {
		t.Errorf("dm_review mode must not fire webhook; hits = %d", webhookHits.Load())
	}
	if len(store.proposals) != 1 {
		t.Fatalf("proposals = %d, want 1", len(store.proposals))
	}
	if store.proposals[0].ProposalKind != proposals.KindLedger || store.proposals[0].EntityKind != broadcast.EntityKindBroadcast {
		t.Errorf("unexpected proposal kind/entity: %+v", store.proposals[0])
	}
	b := store.broadcasts[broadcastMapKey(campID, "epoch-1")]
	if b == nil || b.Status != broadcast.StatusPendingReview || b.ProposalID == nil {
		t.Fatalf("expected pending_review broadcast linked to proposal, got %+v", b)
	}
}

// TestHandleGenerateBroadcastAutoPublishesAndIsIdempotent verifies auto mode
// posts to the configured broadcast channel, fires the signed v1 webhook,
// records webhook_status=delivered, and skips duplicate deliveries with zero
// extra LLM calls, Discord posts, or webhook fires.
func TestHandleGenerateBroadcastAutoPublishesAndIsIdempotent(t *testing.T) {
	var aiCalls atomic.Int32
	var lastAIReq string
	aiSrv := newFakeBroadcastAIServer(t, "The river barges resumed service at dawn.", &aiCalls, &lastAIReq)
	defer aiSrv.Close()

	const secret = "webhook-hmac-secret"
	var webhookHits atomic.Int32
	var gotPayload broadcast.WebhookPayload
	var gotAuth, gotSig string
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		gotAuth = r.Header.Get("Authorization")
		gotSig = r.Header.Get("X-Broadcast-Signature")
		_ = json.Unmarshal(body, &gotPayload)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	store := newFakeBroadcastStore()
	campID := uuid.New()
	store.campaigns[campID] = &db.Campaign{
		ID:      campID,
		GuildID: "123",
		Name:    "River Campaign",
		Config: json.RawMessage(`{
			"version": 1,
			"modules": {"broadcast": true, "fronts": true},
			"channels": {"broadcast_channel_id": "999"},
			"approval_policies": {"broadcast": "auto"},
			"personas": {"crier": {"name": "River Herald", "instructions": "Report only facts."}},
			"broadcast": {
				"persona_key": "crier",
				"title": "River Dispatch",
				"include_fronts": true,
				"background_templates": ["Fog lingers along the locks."]
			}
		}`),
	}
	store.ledger = []db.LedgerEntry{{Title: "Trade Pact", Summary: "Toll rates lowered."}}
	store.frontTicks = []db.WorldFrontTick{{Summary: "River Guild cleared the lock."}}

	w := newBroadcastTestWorker(aiSrv.URL)
	hookClient := broadcast.NewWebhookClient(hookSrv.URL, secret, 2*time.Second, broadcast.WithWebhookRetryDelay(0))

	var postedCh, postedBody string
	var postCount int
	postFn := func(ch, msg string) {
		postCount++
		postedCh = ch
		postedBody = msg
	}

	raw, _ := json.Marshal(queue.GenerateBroadcastPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		ChannelID:  "888",
		WindowKey:  "epoch-7",
	})

	// First delivery: publishes, posts to Discord, fires webhook.
	if err := w.handleGenerateBroadcastWithDeps(context.Background(), store, hookClient, postFn, raw); err != nil {
		t.Fatalf("first delivery unexpected error: %v", err)
	}
	if store.frontTickCalls != 1 {
		t.Errorf("expected front ticks queried when fronts enabled; calls = %d", store.frontTickCalls)
	}
	if !strings.Contains(lastAIReq, "River Guild cleared the lock.") || !strings.Contains(lastAIReq, "Toll rates lowered.") {
		t.Errorf("expected modular fronts + ledger inputs in prompt")
	}
	if postCount != 1 || postedCh != "999" || !strings.Contains(postedBody, "River Dispatch") {
		t.Errorf("unexpected Discord post: count=%d ch=%q body=%q", postCount, postedCh, postedBody)
	}
	if webhookHits.Load() != 1 {
		t.Fatalf("webhookHits = %d, want 1", webhookHits.Load())
	}
	if gotAuth != "Bearer "+secret || !strings.HasPrefix(gotSig, "sha256=") {
		t.Errorf("missing webhook auth/signature headers: auth=%q sig=%q", gotAuth, gotSig)
	}
	if gotPayload.Version != "v1" || gotPayload.Title != "River Dispatch" || gotPayload.Persona != "River Herald" {
		t.Errorf("unexpected webhook payload: %+v", gotPayload)
	}
	b := store.broadcasts[broadcastMapKey(campID, "epoch-7")]
	if b == nil || b.Status != broadcast.StatusPublished || b.WebhookStatus != broadcast.WebhookStatusDelivered {
		t.Fatalf("expected published+delivered broadcast, got %+v", b)
	}

	// Second delivery (at-least-once Redis replay): strict no-op!
	if err := w.handleGenerateBroadcastWithDeps(context.Background(), store, hookClient, postFn, raw); err != nil {
		t.Fatalf("replay delivery unexpected error: %v", err)
	}
	if aiCalls.Load() != 1 || postCount != 1 || webhookHits.Load() != 1 {
		t.Errorf("replay must be idempotent no-op: ai=%d posts=%d webhooks=%d", aiCalls.Load(), postCount, webhookHits.Load())
	}
}

// TestHandleGenerateBroadcastWebhookTimeoutRecordsFailed verifies a timed-out
// outbound webhook records webhook_status=failed with a sanitized error without
// leaking secrets or failing the already-published Discord broadcast.
func TestHandleGenerateBroadcastWebhookTimeoutRecordsFailed(t *testing.T) {
	var aiCalls atomic.Int32
	aiSrv := newFakeBroadcastAIServer(t, "Short dispatch.", &aiCalls, nil)
	defer aiSrv.Close()

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	store := newFakeBroadcastStore()
	campID := uuid.New()
	store.campaigns[campID] = &db.Campaign{
		ID:      campID,
		GuildID: "123",
		Name:    "Camp",
		Config: json.RawMessage(`{
			"version": 1,
			"approval_policies": {"broadcast": "auto"},
			"broadcast": {"background_templates": ["Quiet night."]}
		}`),
	}

	w := newBroadcastTestWorker(aiSrv.URL)
	hookClient := broadcast.NewWebhookClient(
		slowSrv.URL+"/hook?api_key=leak-me-not",
		"header-secret-not-logged",
		40*time.Millisecond,
		broadcast.WithWebhookMaxAttempts(1),
	)

	raw, _ := json.Marshal(queue.GenerateBroadcastPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		ChannelID:  "888",
		WindowKey:  "epoch-2",
	})
	if err := w.handleGenerateBroadcastWithDeps(context.Background(), store, hookClient, func(string, string) {}, raw); err != nil {
		t.Fatalf("webhook timeout should not fail published broadcast: %v", err)
	}

	b := store.broadcasts[broadcastMapKey(campID, "epoch-2")]
	if b == nil || b.WebhookStatus != broadcast.WebhookStatusFailed {
		t.Fatalf("expected webhook_status=failed, got %+v", b)
	}
	if strings.Contains(b.WebhookError, "leak-me-not") || strings.Contains(b.WebhookError, "header-secret-not-logged") {
		t.Errorf("webhook_error leaked secret: %q", b.WebhookError)
	}
}

// TestHandleGenerateBroadcastPermanentErrors verifies malformed payloads and
// missing campaigns are classified with queue.Permanent so the worker drops
// them immediately rather than retrying forever.
func TestHandleGenerateBroadcastPermanentErrors(t *testing.T) {
	store := newFakeBroadcastStore()
	w := newBroadcastTestWorker("http://127.0.0.1:0")

	cases := []struct {
		name string
		raw  json.RawMessage
	}{
		{"invalid_json", json.RawMessage(`{not json`)},
		{"bad_uuid", json.RawMessage(`{"campaign_id":"nope","window_key":"epoch-1"}`)},
		{"missing_window_key", json.RawMessage(`{"campaign_id":"` + uuid.NewString() + `"}`)},
		{"missing_campaign", json.RawMessage(`{"campaign_id":"` + uuid.NewString() + `","window_key":"epoch-1"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := w.handleGenerateBroadcastWithDeps(context.Background(), store, nil, nil, tc.raw)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !queue.IsPermanent(err) {
				t.Errorf("%s error %q must satisfy queue.IsPermanent == true", tc.name, err)
			}
		})
	}
}

// TestHandleGenerateBroadcastTransientDBErrorRetries verifies transient DB
// read errors during input assembly are returned as retryable errors (not
// swallowed and not wrapped with queue.Permanent) without invoking the LLM.
func TestHandleGenerateBroadcastTransientDBErrorRetries(t *testing.T) {
	var aiCalls atomic.Int32
	aiSrv := newFakeBroadcastAIServer(t, "Should not be called.", &aiCalls, nil)
	defer aiSrv.Close()

	store := newFakeBroadcastStore()
	campID := uuid.New()
	store.campaigns[campID] = &db.Campaign{
		ID:      campID,
		GuildID: "123",
		Name:    "Camp",
		Config:  json.RawMessage(`{"version":1,"modules":{"fronts":true},"broadcast":{"include_fronts":true}}`),
	}
	store.ledgerErr = errors.New("connection reset by peer")

	w := newBroadcastTestWorker(aiSrv.URL)
	raw, _ := json.Marshal(queue.GenerateBroadcastPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		WindowKey:  "epoch-9",
	})
	err := w.handleGenerateBroadcastWithDeps(context.Background(), store, nil, nil, raw)
	if err == nil {
		t.Fatal("expected retryable error on transient ledger DB failure")
	}
	if queue.IsPermanent(err) {
		t.Errorf("transient DB error must not be marked permanent: %v", err)
	}
	if aiCalls.Load() != 0 {
		t.Errorf("LLM should not be called when input assembly fails; calls = %d", aiCalls.Load())
	}
}

// TestHandleGenerateBroadcastSkipsRejectedOrFailedWindow verifies the early
// idempotency guard skips any already-recorded window (including rejected or
// failed rows) so stale redeliveries never burn LLM tokens.
func TestHandleGenerateBroadcastSkipsRejectedOrFailedWindow(t *testing.T) {
	var aiCalls atomic.Int32
	aiSrv := newFakeBroadcastAIServer(t, "Should not be called.", &aiCalls, nil)
	defer aiSrv.Close()

	store := newFakeBroadcastStore()
	campID := uuid.New()
	store.campaigns[campID] = &db.Campaign{ID: campID, GuildID: "123", Name: "Camp", Config: json.RawMessage(`{}`)}
	store.broadcasts[broadcastMapKey(campID, "epoch-10")] = &db.Broadcast{
		ID:         uuid.New(),
		CampaignID: campID,
		WindowKey:  "epoch-10",
		Status:     broadcast.StatusRejected,
	}

	w := newBroadcastTestWorker(aiSrv.URL)
	raw, _ := json.Marshal(queue.GenerateBroadcastPayload{
		CampaignID: campID.String(),
		GuildID:    "123",
		WindowKey:  "epoch-10",
	})
	if err := w.handleGenerateBroadcastWithDeps(context.Background(), store, nil, nil, raw); err != nil {
		t.Fatalf("expected nil on already-rejected window, got %v", err)
	}
	if aiCalls.Load() != 0 {
		t.Errorf("expected 0 LLM calls for already-recorded rejected window, got %d", aiCalls.Load())
	}
}
