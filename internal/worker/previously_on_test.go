package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

type fakePreviouslyOnStore struct {
	campaigns   map[uuid.UUID]*db.Campaign
	sessions    []db.Session
	fullSession map[uuid.UUID]*db.Session
	fronts      []db.WorldFront
	frontTicks  []db.WorldFrontTick
	asyncEvents []db.AsyncEvent
	ledger      []db.LedgerEntry
	entities    map[db.WorldEntityKind][]db.WorldEntity
}

func (f *fakePreviouslyOnStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	c, ok := f.campaigns[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := *c
	return &cp, nil
}

func (f *fakePreviouslyOnStore) ListSessionsByStatusForCampaign(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.Session, error) {
	return append([]db.Session(nil), f.sessions...), nil
}

func (f *fakePreviouslyOnStore) GetSession(_ context.Context, id uuid.UUID) (*db.Session, error) {
	s, ok := f.fullSession[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (f *fakePreviouslyOnStore) ListWorldFronts(_ context.Context, _ uuid.UUID) ([]db.WorldFront, error) {
	return append([]db.WorldFront(nil), f.fronts...), nil
}

func (f *fakePreviouslyOnStore) ListWorldFrontTicksSince(_ context.Context, _ uuid.UUID, _ time.Time, _ int) ([]db.WorldFrontTick, error) {
	return append([]db.WorldFrontTick(nil), f.frontTicks...), nil
}

func (f *fakePreviouslyOnStore) ListAsyncEvents(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.AsyncEvent, error) {
	return append([]db.AsyncEvent(nil), f.asyncEvents...), nil
}

func (f *fakePreviouslyOnStore) ListLedgerEntriesSince(_ context.Context, _ uuid.UUID, _ time.Time, _ int) ([]db.LedgerEntry, error) {
	return append([]db.LedgerEntry(nil), f.ledger...), nil
}

func (f *fakePreviouslyOnStore) ListWorldEntities(_ context.Context, _ uuid.UUID, kind db.WorldEntityKind) ([]db.WorldEntity, error) {
	return append([]db.WorldEntity(nil), f.entities[kind]...), nil
}

type fakePreviouslyOnChat struct {
	mu       sync.Mutex
	calls    int
	lastMsgs []litellm.Message
	res      litellm.ChatResult
	err      error
}

func (f *fakePreviouslyOnChat) Chat(_ context.Context, _ string, messages []litellm.Message, _ int) (litellm.ChatResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastMsgs = append([]litellm.Message(nil), messages...)
	if f.err != nil {
		return litellm.ChatResult{}, f.err
	}
	return f.res, nil
}

type fakePreviouslyOnQueue struct {
	mu       sync.Mutex
	claimed  map[string]bool
	enqueued []struct {
		jobType queue.JobType
		payload any
	}
}

func newFakePreviouslyOnQueue() *fakePreviouslyOnQueue {
	return &fakePreviouslyOnQueue{claimed: make(map[string]bool)}
}

func (f *fakePreviouslyOnQueue) Enqueue(_ context.Context, jobType queue.JobType, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueued = append(f.enqueued, struct {
		jobType queue.JobType
		payload any
	}{jobType: jobType, payload: payload})
	return nil
}

func (f *fakePreviouslyOnQueue) ClaimIdempotencyKey(_ context.Context, key string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimed[key] {
		return false, nil
	}
	f.claimed[key] = true
	return true, nil
}

func (f *fakePreviouslyOnQueue) ReleaseIdempotencyKey(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.claimed, key)
	return nil
}

func newPreviouslyOnTestWorker() *Worker {
	w := newTestWorker()
	w.cfg.LiteLLM = config.LiteLLMConfig{
		ChatModel:  "dnd-chat",
		ImageModel: "dnd-image",
	}
	return w
}

// TestHandlePreviouslyOnHappyPathWithArt verifies that handlePreviouslyOn posts
// the cleaned "Previously On…" digest (without the TITLE_CARD_PROMPT line),
// enqueues one JobGenerateArt carrying CampaignID for multimodal /portrait
// matching, and deduplicates repeat deliveries via IdempotencyKey.
func TestHandlePreviouslyOnHappyPathWithArt(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	endedAt := time.Date(2026, 4, 5, 22, 0, 0, 0, time.UTC)
	afterSess := endedAt.Add(6 * time.Hour)

	st := &fakePreviouslyOnStore{
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {ID: campID, GuildID: "guild-1", Name: "Ashen Crown", System: "D&D 5e"},
		},
		sessions: []db.Session{{ID: sessID, CampaignID: campID, GuildID: "guild-1", Status: "complete", StartedAt: endedAt.Add(-3 * time.Hour)}},
		fullSession: map[uuid.UUID]*db.Session{
			sessID: {
				ID:         sessID,
				CampaignID: campID,
				GuildID:    "guild-1",
				Status:     "complete",
				Notes:      "The party infiltrated the sunken archive and triggered the obsidian seal.",
				StartedAt:  endedAt.Add(-3 * time.Hour),
				EndedAt:    &endedAt,
			},
		},
		fronts: []db.WorldFront{
			{Name: "Cult of Glass", Progress: 3, MaxProgress: 6, Status: "advancing", Goal: "Shatter the ward"},
		},
		frontTicks: []db.WorldFrontTick{
			{Summary: "Cultists seized the harbor beacon."},
		},
		asyncEvents: []db.AsyncEvent{
			{EventTypeKey: "downtime_research", UserID: "u1", Status: "completed", CompletedAt: &afterSess, State: map[string]any{"outcome_summary": "Lira decoded the ward runes."}},
		},
		ledger: []db.LedgerEntry{
			{Kind: "shop_order", Title: "Silvered Halberd", Summary: "Borin commissioned a silvered halberd."},
		},
		entities: map[db.WorldEntityKind][]db.WorldEntity{
			db.KindHook: {{Kind: db.KindHook, Name: "Harbor Warning", Description: "Who tipped off the watch?"}},
		},
	}
	chatAI := &fakePreviouslyOnChat{
		res: litellm.ChatResult{
			Content: "**Last Session Recap**\nThe party broke into the sunken archive.\n\n**While You Were Away**\n- Cult of Glass hit 3/6.\n\n**Open Hooks & Next Steps**\n- Investigate the harbor warning.\n\nTITLE_CARD_PROMPT: Lira and Borin standing before a glowing obsidian seal in a flooded archive.",
		},
	}
	q := newFakePreviouslyOnQueue()

	var posted []struct{ ch, body string }
	postFn := func(ch, body string) {
		posted = append(posted, struct{ ch, body string }{ch: ch, body: body})
	}

	raw, _ := json.Marshal(queue.PreviouslyOnPayload{
		GuildID:        "guild-1",
		CampaignID:     campID.String(),
		ChannelID:      "chan-notes",
		RequestedBy:    "dm-1",
		IncludeArt:     true,
		IdempotencyKey: "previously-on:test:1",
	})

	w := newPreviouslyOnTestWorker()
	if err := w.handlePreviouslyOnWithDeps(context.Background(), st, chatAI, q, true, postFn, raw); err != nil {
		t.Fatalf("handlePreviouslyOnWithDeps returned error: %v", err)
	}

	if len(posted) != 1 {
		t.Fatalf("posted count = %d, want 1", len(posted))
	}
	if posted[0].ch != "chan-notes" {
		t.Errorf("posted channel = %q, want chan-notes", posted[0].ch)
	}
	if !strings.HasPrefix(posted[0].body, "🎬 **Previously On… — Ashen Crown**") {
		t.Errorf("posted body missing title header: %q", posted[0].body)
	}
	if strings.Contains(posted[0].body, "TITLE_CARD_PROMPT:") {
		t.Errorf("TITLE_CARD_PROMPT line leaked into Discord post: %q", posted[0].body)
	}

	if len(q.enqueued) != 1 {
		t.Fatalf("enqueued art count = %d, want 1", len(q.enqueued))
	}
	if q.enqueued[0].jobType != queue.JobGenerateArt {
		t.Errorf("enqueued jobType = %q, want %q", q.enqueued[0].jobType, queue.JobGenerateArt)
	}
	artP, ok := q.enqueued[0].payload.(queue.GenerateArtPayload)
	if !ok {
		t.Fatalf("enqueued payload type = %T, want queue.GenerateArtPayload", q.enqueued[0].payload)
	}
	if artP.CampaignID != campID.String() {
		t.Errorf("art payload CampaignID = %q, want %q", artP.CampaignID, campID.String())
	}
	if artP.Prompt != "Lira and Borin standing before a glowing obsidian seal in a flooded archive." {
		t.Errorf("art payload Prompt = %q", artP.Prompt)
	}

	// Second delivery with the same IdempotencyKey must be a clean no-op.
	if err := w.handlePreviouslyOnWithDeps(context.Background(), st, chatAI, q, true, postFn, raw); err != nil {
		t.Fatalf("duplicate delivery returned error: %v", err)
	}
	if chatAI.calls != 1 {
		t.Errorf("chatAI calls after duplicate = %d, want 1", chatAI.calls)
	}
	if len(posted) != 1 {
		t.Errorf("posted count after duplicate = %d, want 1", len(posted))
	}
}

// TestHandlePreviouslyOnIncludeArtFalse verifies no JobGenerateArt is enqueued
// when IncludeArt is false.
func TestHandlePreviouslyOnIncludeArtFalse(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakePreviouslyOnStore{
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {ID: campID, GuildID: "guild-1", Name: "Ashen Crown"},
		},
		sessions: []db.Session{{ID: sessID, CampaignID: campID, GuildID: "guild-1", Status: "complete", StartedAt: time.Now().UTC()}},
		fullSession: map[uuid.UUID]*db.Session{
			sessID: {ID: sessID, CampaignID: campID, GuildID: "guild-1", Status: "complete", Notes: "Session notes.", StartedAt: time.Now().UTC()},
		},
	}
	chatAI := &fakePreviouslyOnChat{
		res: litellm.ChatResult{Content: "**Last Session Recap**\nShort recap."},
	}
	q := newFakePreviouslyOnQueue()

	var posted int
	raw, _ := json.Marshal(queue.PreviouslyOnPayload{
		GuildID:     "guild-1",
		CampaignID:  campID.String(),
		ChannelID:   "chan-notes",
		RequestedBy: "dm-1",
		IncludeArt:  false,
	})

	w := newPreviouslyOnTestWorker()
	if err := w.handlePreviouslyOnWithDeps(context.Background(), st, chatAI, q, true, func(_, _ string) { posted++ }, raw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if posted != 1 {
		t.Errorf("posted = %d, want 1", posted)
	}
	if len(q.enqueued) != 0 {
		t.Errorf("enqueued = %d, want 0 when IncludeArt=false", len(q.enqueued))
	}
}

// TestHandlePreviouslyOnEmptySessions verifies that campaigns with 0 completed
// sessions reply cleanly when triggered on-demand and skip silently when
// triggered by the scheduled T-24h loop.
func TestHandlePreviouslyOnEmptySessions(t *testing.T) {
	campID := uuid.New()
	st := &fakePreviouslyOnStore{
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {ID: campID, GuildID: "guild-1", Name: "Brand New Campaign"},
		},
	}
	chatAI := &fakePreviouslyOnChat{}
	q := newFakePreviouslyOnQueue()
	w := newPreviouslyOnTestWorker()

	// Scheduled (RequestedBy == ""): skip silently, no LLM call, no Discord post.
	schedRaw, _ := json.Marshal(queue.PreviouslyOnPayload{
		GuildID:    "guild-1",
		CampaignID: campID.String(),
		ChannelID:  "chan-notes",
		IncludeArt: true,
	})
	var schedPosts []string
	if err := w.handlePreviouslyOnWithDeps(context.Background(), st, chatAI, q, true, func(_, body string) { schedPosts = append(schedPosts, body) }, schedRaw); err != nil {
		t.Fatalf("scheduled empty sessions error: %v", err)
	}
	if len(schedPosts) != 0 || chatAI.calls != 0 {
		t.Errorf("scheduled empty sessions: posts=%d calls=%d, want 0, 0", len(schedPosts), chatAI.calls)
	}

	// On-demand (RequestedBy != ""): post friendly notice, no LLM call.
	manualRaw, _ := json.Marshal(queue.PreviouslyOnPayload{
		GuildID:     "guild-1",
		CampaignID:  campID.String(),
		ChannelID:   "chan-notes",
		RequestedBy: "dm-1",
		IncludeArt:  true,
	})
	var manualPosts []string
	if err := w.handlePreviouslyOnWithDeps(context.Background(), st, chatAI, q, true, func(_, body string) { manualPosts = append(manualPosts, body) }, manualRaw); err != nil {
		t.Fatalf("on-demand empty sessions error: %v", err)
	}
	if len(manualPosts) != 1 || manualPosts[0] != previouslyOnNoSessionsReply {
		t.Errorf("on-demand empty sessions posts = %q, want [%q]", manualPosts, previouslyOnNoSessionsReply)
	}
	if chatAI.calls != 0 {
		t.Errorf("on-demand empty sessions called chatAI %d times, want 0", chatAI.calls)
	}
}

// TestHandlePreviouslyOnRejectsCrossGuildCampaign ensures a payload targeting a
// campaign owned by another guild is permanently rejected without calling the
// LLM or posting to Discord.
func TestHandlePreviouslyOnRejectsCrossGuildCampaign(t *testing.T) {
	campID := uuid.New()
	st := &fakePreviouslyOnStore{
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {ID: campID, GuildID: "guild-owner", Name: "Secret Campaign"},
		},
	}
	chatAI := &fakePreviouslyOnChat{}
	q := newFakePreviouslyOnQueue()
	w := newPreviouslyOnTestWorker()

	raw, _ := json.Marshal(queue.PreviouslyOnPayload{
		GuildID:     "guild-attacker",
		CampaignID:  campID.String(),
		ChannelID:   "chan-1",
		RequestedBy: "user-1",
		IncludeArt:  true,
	})

	err := w.handlePreviouslyOnWithDeps(context.Background(), st, chatAI, q, true, func(_, _ string) {
		t.Error("must not post to Discord on cross-guild rejection")
	}, raw)
	if err == nil {
		t.Fatal("expected error on cross-guild campaign, got nil")
	}
	if !queue.IsPermanent(err) {
		t.Errorf("cross-guild error must be permanent, got: %v", err)
	}
	if chatAI.calls != 0 {
		t.Errorf("chatAI calls = %d, want 0", chatAI.calls)
	}
}

// TestHandlePreviouslyOnReleasesIdempotencyOnTransientError ensures a transient
// LiteLLM failure releases the claimed idempotency key so the queued retry can
// succeed.
func TestHandlePreviouslyOnReleasesIdempotencyOnTransientError(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakePreviouslyOnStore{
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {ID: campID, GuildID: "guild-1", Name: "Ashen Crown"},
		},
		sessions: []db.Session{{ID: sessID, CampaignID: campID, GuildID: "guild-1", Status: "complete", StartedAt: time.Now().UTC()}},
		fullSession: map[uuid.UUID]*db.Session{
			sessID: {ID: sessID, CampaignID: campID, GuildID: "guild-1", Status: "complete", Notes: "Session notes.", StartedAt: time.Now().UTC()},
		},
	}
	chatAI := &fakePreviouslyOnChat{err: errors.New("upstream 503")}
	q := newFakePreviouslyOnQueue()
	w := newPreviouslyOnTestWorker()

	raw, _ := json.Marshal(queue.PreviouslyOnPayload{
		GuildID:        "guild-1",
		CampaignID:     campID.String(),
		ChannelID:      "chan-1",
		IdempotencyKey: "previously-on:retry-test",
	})

	err := w.handlePreviouslyOnWithDeps(context.Background(), st, chatAI, q, false, nil, raw)
	if err == nil || queue.IsPermanent(err) {
		t.Fatalf("expected retryable error, got %v", err)
	}
	if q.claimed["previously-on:retry-test"] {
		t.Error("expected idempotency key to be released after transient error")
	}
}
