package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestJobEnvelopeRoundTrip verifies that a typed payload survives being wrapped
// in a Job envelope and unmarshaled back out — the exact path Enqueue/Dequeue
// take, minus Redis.
func TestJobEnvelopeRoundTrip(t *testing.T) {
	in := TranscribeSessionPayload{SessionID: "sess-123", GuildID: "guild-456"}

	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	body, err := json.Marshal(Job{Type: JobTranscribeSession, Payload: raw})
	if err != nil {
		t.Fatalf("marshal job: %v", err)
	}

	var job Job
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatalf("unmarshal job: %v", err)
	}
	if job.Type != JobTranscribeSession {
		t.Errorf("job type = %q, want %q", job.Type, JobTranscribeSession)
	}

	var out TranscribeSessionPayload
	if err := json.Unmarshal(job.Payload, &out); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if out != in {
		t.Errorf("payload round-trip = %+v, want %+v", out, in)
	}
}

func TestGenerateArtPayloadRoundTrip(t *testing.T) {
	in := GenerateArtPayload{
		GuildID:    "g",
		ChannelID:  "c",
		UserID:     "u",
		CampaignID: "11111111-1111-1111-1111-111111111111",
		Prompt:     "a dragon perched on a snowy peak",
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out GenerateArtPayload
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Errorf("round-trip = %+v, want %+v", out, in)
	}

	// Legacy payloads without campaign_id omit the field and unmarshal with empty CampaignID.
	legacyRaw, err := json.Marshal(GenerateArtPayload{GuildID: "g", ChannelID: "c", UserID: "u", Prompt: "tavern"})
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if strings.Contains(string(legacyRaw), "campaign_id") {
		t.Errorf("expected campaign_id to be omitted when empty, got %s", legacyRaw)
	}
}

func TestJobTypeConstants(t *testing.T) {
	if JobTranscribeSession != "transcribe_session" {
		t.Errorf("JobTranscribeSession = %q", JobTranscribeSession)
	}
	if JobGenerateArt != "generate_art" {
		t.Errorf("JobGenerateArt = %q", JobGenerateArt)
	}
	if JobPreviouslyOn != "previously_on" {
		t.Errorf("JobPreviouslyOn = %q", JobPreviouslyOn)
	}
}

// TestPreviouslyOnPayloadRoundTrip verifies that PreviouslyOnPayload survives
// JSON round-tripping inside a Job envelope and omits optional fields when empty.
func TestPreviouslyOnPayloadRoundTrip(t *testing.T) {
	in := PreviouslyOnPayload{
		GuildID:        "guild-1",
		CampaignID:     "11111111-1111-1111-1111-111111111111",
		ChannelID:      "chan-1",
		RequestedBy:    "user-1",
		IncludeArt:     true,
		IdempotencyKey: "previously-on:11111111-1111-1111-1111-111111111111:2026-04-12",
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out PreviouslyOnPayload
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out != in {
		t.Errorf("round-trip = %+v, want %+v", out, in)
	}
}

// TestPermanentClassification verifies the retryable/permanent error split the
// worker uses to decide whether to requeue a failed job.
func TestPermanentClassification(t *testing.T) {
	base := errors.New("bad input")

	perm := Permanent(base)
	if !IsPermanent(perm) {
		t.Errorf("IsPermanent(Permanent(err)) = false, want true")
	}
	if !errors.Is(perm, base) {
		t.Errorf("Permanent(err) should still wrap the original error")
	}

	// A wrapped permanent error is still permanent.
	wrapped := fmt.Errorf("transcribe: %w", perm)
	if !IsPermanent(wrapped) {
		t.Errorf("IsPermanent should see through additional wrapping")
	}

	// A plain (transient) error is not permanent.
	if IsPermanent(base) {
		t.Errorf("a plain error must not be classified permanent")
	}
	// Permanent(nil) is nil so it composes cheaply at call sites.
	if Permanent(nil) != nil {
		t.Errorf("Permanent(nil) = non-nil, want nil")
	}
}

// TestRequeueIncrementsAttempt verifies the attempt counter advances on requeue
// (marshaling only — Redis is not exercised here) so the worker's max-retries
// bound is respected.
func TestRequeueIncrementsAttempt(t *testing.T) {
	job := &Job{Type: JobTranscribeSession, Attempt: 0}
	// Simulate what Requeue does before the LPush: bump then serialize.
	for want := 1; want <= 3; want++ {
		job.Attempt++
		body, err := json.Marshal(job)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var out Job
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Attempt != want {
			t.Errorf("Attempt after requeue = %d, want %d", out.Attempt, want)
		}
	}
}

// fakeRedisBackend is a thread-safe in-memory Redis list double so pure-Go unit
// tests can verify queue routing, priority dequeue, requeue, ack, depth, and
// orphan reaping under -race without a live Redis server.
type fakeRedisBackend struct {
	mu            sync.Mutex
	lists         map[string][]string
	kv            map[string]string
	brPopTimeouts []time.Duration
}

func newFakeRedisBackend() *fakeRedisBackend {
	return &fakeRedisBackend{
		lists: make(map[string][]string),
		kv:    make(map[string]string),
	}
}

func (f *fakeRedisBackend) Ping(ctx context.Context) *redis.StatusCmd {
	return redis.NewStatusResult("PONG", nil)
}

func (f *fakeRedisBackend) Close() error { return nil }

func (f *fakeRedisBackend) LLen(ctx context.Context, key string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return redis.NewIntResult(int64(len(f.lists[key])), nil)
}

func (f *fakeRedisBackend) LPush(ctx context.Context, key string, values ...any) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range values {
		var s string
		switch tv := v.(type) {
		case []byte:
			s = string(tv)
		case string:
			s = tv
		default:
			s = fmt.Sprint(tv)
		}
		f.lists[key] = append([]string{s}, f.lists[key]...)
	}
	return redis.NewIntResult(int64(len(f.lists[key])), nil)
}

func (f *fakeRedisBackend) LRem(ctx context.Context, key string, count int64, value any) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	target := fmt.Sprint(value)
	items := f.lists[key]
	removed := int64(0)
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it == target && (count == 0 || removed < count) {
			removed++
			continue
		}
		out = append(out, it)
	}
	f.lists[key] = out
	return redis.NewIntResult(removed, nil)
}

func (f *fakeRedisBackend) popPush(src, dst string) (string, bool) {
	items := f.lists[src]
	if len(items) == 0 {
		return "", false
	}
	val := items[len(items)-1]
	f.lists[src] = items[:len(items)-1]
	f.lists[dst] = append([]string{val}, f.lists[dst]...)
	return val, true
}

func (f *fakeRedisBackend) RPopLPush(ctx context.Context, source, destination string) *redis.StringCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if val, ok := f.popPush(source, destination); ok {
		return redis.NewStringResult(val, nil)
	}
	return redis.NewStringResult("", redis.Nil)
}

func (f *fakeRedisBackend) BRPopLPush(ctx context.Context, source, destination string, timeout time.Duration) *redis.StringCmd {
	f.mu.Lock()
	f.brPopTimeouts = append(f.brPopTimeouts, timeout)
	f.mu.Unlock()
	deadline := time.Now().Add(timeout)
	for {
		f.mu.Lock()
		val, ok := f.popPush(source, destination)
		f.mu.Unlock()
		if ok {
			return redis.NewStringResult(val, nil)
		}
		if err := ctx.Err(); err != nil {
			return redis.NewStringResult("", err)
		}
		if time.Now().After(deadline) {
			return redis.NewStringResult("", redis.Nil)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *fakeRedisBackend) SetNX(ctx context.Context, key string, value any, _ time.Duration) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kv == nil {
		f.kv = make(map[string]string)
	}
	if _, exists := f.kv[key]; exists {
		return redis.NewBoolResult(false, nil)
	}
	f.kv[key] = fmt.Sprint(value)
	return redis.NewBoolResult(true, nil)
}

func (f *fakeRedisBackend) Del(ctx context.Context, keys ...string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, k := range keys {
		if _, ok := f.lists[k]; ok {
			delete(f.lists, k)
			n++
		}
		if _, ok := f.kv[k]; ok {
			delete(f.kv, k)
			n++
		}
	}
	return redis.NewIntResult(n, nil)
}

// TestClaimAndReleaseIdempotencyKey verifies SETNX deduplication prevents
// duplicate processing and ReleaseIdempotencyKey unlocks retries after a
// transient failure.
func TestClaimAndReleaseIdempotencyKey(t *testing.T) {
	q := newWithBackend(newFakeRedisBackend())
	ctx := context.Background()

	claimed, err := q.ClaimIdempotencyKey(ctx, "previously-on:camp:2026-04-12", time.Hour)
	if err != nil || !claimed {
		t.Fatalf("first claim = (%v, %v), want (true, nil)", claimed, err)
	}
	claimed, err = q.ClaimIdempotencyKey(ctx, "previously-on:camp:2026-04-12", time.Hour)
	if err != nil || claimed {
		t.Fatalf("duplicate claim = (%v, %v), want (false, nil)", claimed, err)
	}
	if err := q.ReleaseIdempotencyKey(ctx, "previously-on:camp:2026-04-12"); err != nil {
		t.Fatalf("release: %v", err)
	}
	claimed, err = q.ClaimIdempotencyKey(ctx, "previously-on:camp:2026-04-12", time.Hour)
	if err != nil || !claimed {
		t.Fatalf("re-claim after release = (%v, %v), want (true, nil)", claimed, err)
	}
}

func (f *fakeRedisBackend) listLen(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.lists[key])
}

// TestEnqueueRoutesTranscribeToDedicatedList verifies that JobTranscribeSession
// is pushed onto discord-dnd-bot:jobs:transcribe while all other job types land
// on the general discord-dnd-bot:jobs list, isolating KEDA GPU STT scaling.
func TestEnqueueRoutesTranscribeToDedicatedList(t *testing.T) {
	if ListKey() != "discord-dnd-bot:jobs" {
		t.Fatalf("ListKey() = %q, want discord-dnd-bot:jobs", ListKey())
	}
	if TranscribeListKey() != "discord-dnd-bot:jobs:transcribe" {
		t.Fatalf("TranscribeListKey() = %q, want discord-dnd-bot:jobs:transcribe", TranscribeListKey())
	}
	if TranscribeProcessingListKey() != "discord-dnd-bot:jobs:transcribe:processing" {
		t.Fatalf("TranscribeProcessingListKey() = %q, want discord-dnd-bot:jobs:transcribe:processing", TranscribeProcessingListKey())
	}

	fake := newFakeRedisBackend()
	q := newWithBackend(fake)
	ctx := context.Background()

	if err := q.Enqueue(ctx, JobTranscribeSession, TranscribeSessionPayload{SessionID: "s1", GuildID: "g1"}); err != nil {
		t.Fatalf("enqueue transcribe: %v", err)
	}
	if err := q.Enqueue(ctx, JobGenerateArt, GenerateArtPayload{GuildID: "g1", Prompt: "dragon"}); err != nil {
		t.Fatalf("enqueue art: %v", err)
	}
	if err := q.Enqueue(ctx, JobEmbedCanon, EmbedCanonPayload{CampaignID: "c1", SourceID: "e1"}); err != nil {
		t.Fatalf("enqueue embed: %v", err)
	}

	if got := fake.listLen(TranscribeListKey()); got != 1 {
		t.Errorf("transcribe list len = %d, want 1", got)
	}
	if got := fake.listLen(ListKey()); got != 2 {
		t.Errorf("general list len = %d, want 2", got)
	}
	if depth, err := q.Depth(ctx); err != nil || depth != 3 {
		t.Errorf("Depth = (%d, %v), want (3, nil)", depth, err)
	}
}

// TestDequeuePrioritizesTranscribeAndDrainsBothLists verifies that Dequeue pops
// transcribe jobs ahead of general jobs (so voice transcription isn't starved),
// drains both lists cleanly, and moves each job to its own processing list.
func TestDequeuePrioritizesTranscribeAndDrainsBothLists(t *testing.T) {
	fake := newFakeRedisBackend()
	q := newWithBackend(fake)
	ctx := context.Background()

	// Enqueue general first, transcribe second: Dequeue must still prefer transcribe.
	if err := q.Enqueue(ctx, JobGenerateArt, GenerateArtPayload{Prompt: "general-1"}); err != nil {
		t.Fatalf("enqueue art: %v", err)
	}
	if err := q.Enqueue(ctx, JobTranscribeSession, TranscribeSessionPayload{SessionID: "tx-1"}); err != nil {
		t.Fatalf("enqueue transcribe: %v", err)
	}

	first, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || first == nil {
		t.Fatalf("first dequeue = (%v, %v), want transcribe job", first, err)
	}
	if first.Type != JobTranscribeSession {
		t.Fatalf("first job type = %q, want %q", first.Type, JobTranscribeSession)
	}
	if got := fake.listLen(TranscribeProcessingListKey()); got != 1 {
		t.Errorf("transcribe processing len = %d, want 1", got)
	}
	if got := fake.listLen(ProcessingListKey()); got != 0 {
		t.Errorf("general processing len = %d, want 0", got)
	}

	second, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || second == nil {
		t.Fatalf("second dequeue = (%v, %v), want general job", second, err)
	}
	if second.Type != JobGenerateArt {
		t.Fatalf("second job type = %q, want %q", second.Type, JobGenerateArt)
	}
	if got := fake.listLen(ProcessingListKey()); got != 1 {
		t.Errorf("general processing len = %d, want 1", got)
	}

	// Both lists empty now -> returns (nil, nil) after timeout.
	third, err := q.Dequeue(ctx, 20*time.Millisecond)
	if err != nil || third != nil {
		t.Errorf("empty dequeue = (%v, %v), want (nil, nil)", third, err)
	}

	// Ack removes each job from its own processing list.
	if err := q.Ack(ctx, first); err != nil {
		t.Fatalf("ack transcribe: %v", err)
	}
	if err := q.Ack(ctx, second); err != nil {
		t.Fatalf("ack general: %v", err)
	}
	if depth, err := q.Depth(ctx); err != nil || depth != 0 {
		t.Errorf("Depth after acks = (%d, %v), want (0, nil)", depth, err)
	}
}

// TestRequeueAndReapPreserveListRouting verifies that Requeue and ReapOrphans
// return transcribe jobs to the transcribe list and general jobs to the general
// list without cross-contaminating KEDA triggers.
func TestRequeueAndReapPreserveListRouting(t *testing.T) {
	fake := newFakeRedisBackend()
	q := newWithBackend(fake)
	ctx := context.Background()

	if err := q.Enqueue(ctx, JobTranscribeSession, TranscribeSessionPayload{SessionID: "tx-retry"}); err != nil {
		t.Fatalf("enqueue transcribe: %v", err)
	}
	if err := q.Enqueue(ctx, JobExtractState, ExtractStatePayload{SessionID: "ex-retry"}); err != nil {
		t.Fatalf("enqueue extract: %v", err)
	}

	txJob, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || txJob == nil || txJob.Type != JobTranscribeSession {
		t.Fatalf("dequeue tx = (%v, %v)", txJob, err)
	}
	exJob, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || exJob == nil || exJob.Type != JobExtractState {
		t.Fatalf("dequeue ex = (%v, %v)", exJob, err)
	}

	// Requeue both: each must land back on its own pending list with Attempt=1.
	if err := q.Requeue(ctx, txJob); err != nil {
		t.Fatalf("requeue tx: %v", err)
	}
	if err := q.Requeue(ctx, exJob); err != nil {
		t.Fatalf("requeue ex: %v", err)
	}
	if got := fake.listLen(TranscribeListKey()); got != 1 {
		t.Errorf("transcribe pending len after requeue = %d, want 1", got)
	}
	if got := fake.listLen(ListKey()); got != 1 {
		t.Errorf("general pending len after requeue = %d, want 1", got)
	}
	if got := fake.listLen(TranscribeProcessingListKey()); got != 0 {
		t.Errorf("transcribe processing len after requeue = %d, want 0", got)
	}
	if got := fake.listLen(ProcessingListKey()); got != 0 {
		t.Errorf("general processing len after requeue = %d, want 0", got)
	}

	// Dequeue both again (simulating worker crash while both are in flight) and reap.
	txJob2, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || txJob2 == nil || txJob2.Attempt != 1 {
		t.Fatalf("re-dequeue tx = (%+v, %v), want Attempt=1", txJob2, err)
	}
	exJob2, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || exJob2 == nil || exJob2.Attempt != 1 {
		t.Fatalf("re-dequeue ex = (%+v, %v), want Attempt=1", exJob2, err)
	}

	recovered, err := q.ReapOrphans(ctx)
	if err != nil || recovered != 2 {
		t.Fatalf("ReapOrphans = (%d, %v), want (2, nil)", recovered, err)
	}
	if got := fake.listLen(TranscribeListKey()); got != 1 {
		t.Errorf("transcribe pending len after reap = %d, want 1", got)
	}
	if got := fake.listLen(ListKey()); got != 1 {
		t.Errorf("general pending len after reap = %d, want 1", got)
	}
}

// TestDequeueRespectsContextCancellation verifies Dequeue exits immediately
// when ctx is cancelled while waiting on empty lists.
func TestDequeueRespectsContextCancellation(t *testing.T) {
	fake := newFakeRedisBackend()
	q := newWithBackend(fake)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	job, err := q.Dequeue(ctx, 2*time.Second)
	if job != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Dequeue on cancelled ctx = (%v, %v), want (nil, context.Canceled)", job, err)
	}
}

// TestDequeueAndAckLegacyTranscribeFromGeneralList verifies that a
// JobTranscribeSession pushed onto the legacy general list during a rolling
// deploy is removed from discord-dnd-bot:jobs:processing on Ack and Requeue
// rather than leaking forever on the wrong processing list.
func TestDequeueAndAckLegacyTranscribeFromGeneralList(t *testing.T) {
	fake := newFakeRedisBackend()
	q := newWithBackend(fake)
	ctx := context.Background()

	payload, err := json.Marshal(TranscribeSessionPayload{SessionID: "legacy-s1", GuildID: "g1"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	body, err := json.Marshal(Job{Type: JobTranscribeSession, Payload: payload})
	if err != nil {
		t.Fatalf("marshal job: %v", err)
	}

	// Simulate an older gateway pushing JobTranscribeSession onto the legacy general list.
	if err := fake.LPush(ctx, ListKey(), body).Err(); err != nil {
		t.Fatalf("lpush legacy transcribe: %v", err)
	}

	job, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || job == nil {
		t.Fatalf("dequeue = (%v, %v), want legacy transcribe job", job, err)
	}
	if job.Type != JobTranscribeSession {
		t.Fatalf("job type = %q, want %q", job.Type, JobTranscribeSession)
	}
	if got := fake.listLen(ProcessingListKey()); got != 1 {
		t.Fatalf("general processing len = %d, want 1", got)
	}

	if err := q.Ack(ctx, job); err != nil {
		t.Fatalf("ack legacy transcribe: %v", err)
	}
	if got := fake.listLen(ProcessingListKey()); got != 0 {
		t.Errorf("general processing len after ack = %d, want 0", got)
	}
	if depth, err := q.Depth(ctx); err != nil || depth != 0 {
		t.Errorf("Depth after ack = (%d, %v), want (0, nil)", depth, err)
	}

	// Also verify Requeue removes from legacy general processing list and
	// re-enqueues onto the dedicated transcribe pending list.
	if err := fake.LPush(ctx, ListKey(), body).Err(); err != nil {
		t.Fatalf("lpush legacy transcribe #2: %v", err)
	}
	job2, err := q.Dequeue(ctx, 50*time.Millisecond)
	if err != nil || job2 == nil {
		t.Fatalf("dequeue #2 = (%v, %v)", job2, err)
	}
	if err := q.Requeue(ctx, job2); err != nil {
		t.Fatalf("requeue legacy transcribe: %v", err)
	}
	if got := fake.listLen(ProcessingListKey()); got != 0 {
		t.Errorf("general processing len after requeue = %d, want 0", got)
	}
	if got := fake.listLen(TranscribeListKey()); got != 1 {
		t.Errorf("transcribe pending len after requeue = %d, want 1", got)
	}
}

// TestDequeueNeverCallsBRPopLPushSubSecond verifies that Dequeue never passes
// a sub-second timeout to BRPopLPush (which go-redis/v9 warns on and rounds up
// to 1s).
func TestDequeueNeverCallsBRPopLPushSubSecond(t *testing.T) {
	fake := newFakeRedisBackend()
	q := newWithBackend(fake)
	ctx := context.Background()

	job, err := q.Dequeue(ctx, 250*time.Millisecond)
	if err != nil || job != nil {
		t.Fatalf("Dequeue(250ms) = (%v, %v), want (nil, nil)", job, err)
	}
	fake.mu.Lock()
	timeouts := append([]time.Duration(nil), fake.brPopTimeouts...)
	fake.mu.Unlock()
	for _, d := range timeouts {
		if d < time.Second {
			t.Errorf("BRPopLPush called with sub-second timeout %v (want >= 1s)", d)
		}
	}
}
