package gateway

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

type fakeInteractiveRunner struct {
	copilotFn func(ctx context.Context, p queue.CopilotTurnPayload) error
	eventFn   func(ctx context.Context, p queue.AsyncEventTurnPayload) error
}

func (f *fakeInteractiveRunner) RunCopilotTurn(ctx context.Context, p queue.CopilotTurnPayload) error {
	if f.copilotFn != nil {
		return f.copilotFn(ctx, p)
	}
	return nil
}

func (f *fakeInteractiveRunner) RunAsyncEventTurn(ctx context.Context, p queue.AsyncEventTurnPayload) error {
	if f.eventFn != nil {
		return f.eventFn(ctx, p)
	}
	return nil
}

type recordedFallbackJob struct {
	jobType queue.JobType
	payload any
	corrID  string
}

type fakeFallbackEnqueuer struct {
	mu   sync.Mutex
	jobs []recordedFallbackJob
}

func (f *fakeFallbackEnqueuer) Enqueue(ctx context.Context, jobType queue.JobType, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, recordedFallbackJob{
		jobType: jobType,
		payload: payload,
		corrID:  logging.CorrelationIDFromContext(ctx),
	})
	return nil
}

func (f *fakeFallbackEnqueuer) len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.jobs)
}

func (f *fakeFallbackEnqueuer) snapshot() []recordedFallbackJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedFallbackJob, len(f.jobs))
	copy(out, f.jobs)
	return out
}

// TestDispatchCopilotTurnRunsInProcessWithTypingHeartbeat verifies that
// copilot_turn executes in-process on the gateway pool without blocking the
// caller, refreshes typing immediately and periodically while running, stops
// the heartbeat on completion, propagates correlation IDs, and derives its
// deadline from LITELLM_REQUEST_TIMEOUT rather than interactionTimeout.
func TestDispatchCopilotTurnRunsInProcessWithTypingHeartbeat(t *testing.T) {
	var typingCount atomic.Int32
	var lastTypingCh atomic.Value

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})

	var gotDeadline time.Time
	var gotCorrID string
	var gotPayload queue.CopilotTurnPayload

	runner := &fakeInteractiveRunner{
		copilotFn: func(ctx context.Context, p queue.CopilotTurnPayload) error {
			gotDeadline, _ = ctx.Deadline()
			gotCorrID = logging.CorrelationIDFromContext(ctx)
			gotPayload = p
			close(started)
			<-release
			close(done)
			return nil
		},
	}
	fallback := &fakeFallbackEnqueuer{}
	pool := newInteractivePool(2, func(ch string) {
		lastTypingCh.Store(ch)
		typingCount.Add(1)
	})
	pool.typingInterval = 15 * time.Millisecond

	cfg := &config.Config{}
	cfg.LiteLLM.RequestTimeout = 120 * time.Second

	g := &Gateway{
		cfg:           cfg,
		interactive:   runner,
		turns:         pool,
		fallbackQueue: fallback,
	}
	defer pool.Close()

	reqCtx := logging.WithCorrelationID(context.Background(), g.logger(), "corr-copilot-1")
	wantPayload := queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		GuildID:   "guild-1",
		ChannelID: "thread-42",
		UserID:    "user-9",
		TurnSeq:   3,
		AutoReset: true,
	}

	if err := g.dispatchCopilotTurn(reqCtx, wantPayload); err != nil {
		t.Fatalf("dispatchCopilotTurn: %v", err)
	}
	if fallback.len() != 0 {
		t.Fatalf("fallback queue should be unused when pool has capacity, got %d", fallback.len())
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("copilot turn did not start")
	}

	// Wait long enough for at least the initial typing call plus 2 ticks.
	deadline := time.Now().Add(time.Second)
	for typingCount.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := typingCount.Load(); got < 3 {
		t.Errorf("typingCount while running = %d, want >= 3", got)
	}
	if ch, _ := lastTypingCh.Load().(string); ch != "thread-42" {
		t.Errorf("typing channel = %q, want thread-42", ch)
	}

	// Deadline must be derived from LITELLM_REQUEST_TIMEOUT (+ deferredSlack),
	// never bare 15s interactionTimeout.
	rem := time.Until(gotDeadline)
	if rem <= cfg.LiteLLM.RequestTimeout-5*time.Second {
		t.Errorf("turn timeout remaining = %v, want > %v (derived from LITELLM_REQUEST_TIMEOUT)", rem, cfg.LiteLLM.RequestTimeout-5*time.Second)
	}
	if gotCorrID != "corr-copilot-1" {
		t.Errorf("correlation_id = %q, want corr-copilot-1", gotCorrID)
	}
	if gotPayload != wantPayload {
		t.Errorf("payload = %+v, want %+v", gotPayload, wantPayload)
	}

	// Release turn and ensure typing stops cleanly after completion.
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("copilot turn did not finish")
	}
	// Give defer stopTyping() a moment to complete, then snapshot count.
	pool.Close()
	afterDone := typingCount.Load()
	time.Sleep(50 * time.Millisecond)
	if afterWait := typingCount.Load(); afterWait != afterDone {
		t.Errorf("typing continued after turn completion: before=%d after=%d", afterDone, afterWait)
	}
}

// TestDispatchAsyncEventTurnRunsInProcessWithTypingHeartbeat verifies that
// async_event_turn executes in-process with typing feedback on the event's
// channel/thread and completes cleanly without touching the fallback queue.
func TestDispatchAsyncEventTurnRunsInProcessWithTypingHeartbeat(t *testing.T) {
	var typingCount atomic.Int32
	finished := make(chan queue.AsyncEventTurnPayload, 1)

	runner := &fakeInteractiveRunner{
		eventFn: func(_ context.Context, p queue.AsyncEventTurnPayload) error {
			time.Sleep(35 * time.Millisecond)
			finished <- p
			return nil
		},
	}
	fallback := &fakeFallbackEnqueuer{}
	pool := newInteractivePool(2, func(string) {
		typingCount.Add(1)
	})
	pool.typingInterval = 15 * time.Millisecond

	g := &Gateway{
		interactive:   runner,
		turns:         pool,
		fallbackQueue: fallback,
	}

	want := queue.AsyncEventTurnPayload{
		EventID:    uuid.New().String(),
		GuildID:    "guild-1",
		ChannelID:  "event-thread-7",
		TurnNumber: 2,
		Resolve:    false,
	}
	if err := g.dispatchAsyncEventTurn(context.Background(), want); err != nil {
		t.Fatalf("dispatchAsyncEventTurn: %v", err)
	}

	select {
	case got := <-finished:
		if got != want {
			t.Errorf("payload = %+v, want %+v", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("async_event_turn did not complete")
	}
	pool.Close()

	if typingCount.Load() < 2 {
		t.Errorf("typingCount = %d, want >= 2 (immediate + at least one heartbeat tick)", typingCount.Load())
	}
	if fallback.len() != 0 {
		t.Errorf("fallback queue len = %d, want 0", fallback.len())
	}
}

// TestInteractivePoolSaturationFallsBackToQueue verifies that when the bounded
// concurrency pool is full, additional interactive turns fall back immediately
// to Redis instead of blocking Discord's event loop or dropping work.
func TestInteractivePoolSaturationFallsBackToQueue(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	runner := &fakeInteractiveRunner{
		copilotFn: func(_ context.Context, _ queue.CopilotTurnPayload) error {
			close(started)
			<-release
			return nil
		},
	}
	fallback := &fakeFallbackEnqueuer{}
	pool := newInteractivePool(1, nil)

	g := &Gateway{
		interactive:   runner,
		turns:         pool,
		fallbackQueue: fallback,
	}

	// Occupy the single pool slot.
	if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-1",
		TurnSeq:   1,
	}); err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first turn did not start")
	}

	// Second turn sees a saturated pool and must fall back to Redis immediately.
	evPayload := queue.AsyncEventTurnPayload{
		EventID:    uuid.New().String(),
		ChannelID:  "ch-2",
		TurnNumber: 1,
	}
	if err := g.dispatchAsyncEventTurn(context.Background(), evPayload); err != nil {
		t.Fatalf("second dispatch: %v", err)
	}

	jobs := fallback.snapshot()
	if len(jobs) != 1 || jobs[0].jobType != queue.JobAsyncEventTurn {
		t.Fatalf("fallback jobs = %+v, want 1 async_event_turn", jobs)
	}

	close(release)
	pool.Close()
}

// TestInteractiveNilRunnerFallsBackToQueue verifies that a Gateway with no
// interactive runner wired (e.g. unit tests without LiteLLM) falls back cleanly
// to the Redis queue for both copilot_turn and async_event_turn.
func TestInteractiveNilRunnerFallsBackToQueue(t *testing.T) {
	fallback := &fakeFallbackEnqueuer{}
	g := &Gateway{fallbackQueue: fallback}

	if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-1",
		TurnSeq:   1,
	}); err != nil {
		t.Fatalf("dispatchCopilotTurn fallback: %v", err)
	}
	if err := g.dispatchAsyncEventTurn(context.Background(), queue.AsyncEventTurnPayload{
		EventID:    uuid.New().String(),
		ChannelID:  "ch-2",
		TurnNumber: 1,
	}); err != nil {
		t.Fatalf("dispatchAsyncEventTurn fallback: %v", err)
	}

	jobs := fallback.snapshot()
	if len(jobs) != 2 || jobs[0].jobType != queue.JobCopilotTurn || jobs[1].jobType != queue.JobAsyncEventTurn {
		t.Fatalf("fallback jobs = %+v, want [copilot_turn, async_event_turn]", jobs)
	}
}

// TestInteractivePoolCloseDrainsAndRejectsNewTurns verifies graceful shutdown:
// Close waits for in-flight turns to complete, and dispatches arriving after
// Close fall back to Redis instead of spawning untracked goroutines.
func TestInteractivePoolCloseDrainsAndRejectsNewTurns(t *testing.T) {
	started := make(chan struct{})
	var completed atomic.Bool

	runner := &fakeInteractiveRunner{
		copilotFn: func(_ context.Context, _ queue.CopilotTurnPayload) error {
			close(started)
			time.Sleep(40 * time.Millisecond)
			completed.Store(true)
			return nil
		},
	}
	fallback := &fakeFallbackEnqueuer{}
	pool := newInteractivePool(2, nil)
	g := &Gateway{
		interactive:   runner,
		turns:         pool,
		fallbackQueue: fallback,
	}

	if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-1",
		TurnSeq:   1,
	}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	<-started

	// Close must wait for the in-flight turn to finish.
	pool.Close()
	if !completed.Load() {
		t.Error("Close returned before in-flight interactive turn completed")
	}

	// Any turn arriving after Close must fall back to Redis.
	if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-2",
		TurnSeq:   2,
	}); err != nil {
		t.Fatalf("post-close dispatch: %v", err)
	}
	if fallback.len() != 1 {
		t.Errorf("post-close fallback len = %d, want 1", fallback.len())
	}
}

// TestInteractiveTurnPanicRecovered verifies that a panicking interactive turn
// is recovered safely and frees its concurrency slot for subsequent turns.
func TestInteractiveTurnPanicRecovered(t *testing.T) {
	var calls atomic.Int32
	secondDone := make(chan struct{})

	runner := &fakeInteractiveRunner{
		copilotFn: func(_ context.Context, _ queue.CopilotTurnPayload) error {
			if calls.Add(1) == 1 {
				panic("simulated model panic")
			}
			close(secondDone)
			return nil
		},
	}
	fallback := &fakeFallbackEnqueuer{}
	pool := newInteractivePool(1, nil)
	g := &Gateway{
		interactive:   runner,
		turns:         pool,
		fallbackQueue: fallback,
	}
	defer pool.Close()

	if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-1",
		TurnSeq:   1,
	}); err != nil {
		t.Fatalf("first dispatch: %v", err)
	}

	// Poll until the slot is freed after panic recovery, then submit a second turn.
	deadline := time.Now().Add(time.Second)
	for {
		if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
			SessionID: uuid.New(),
			ChannelID: "ch-1",
			TurnSeq:   2,
		}); err != nil {
			t.Fatalf("second dispatch: %v", err)
		}
		select {
		case <-secondDone:
			return
		case <-time.After(15 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("semaphore slot was not released after panic recovery")
			}
		}
	}
}

// TestInteractiveTurnTransientErrorFallsBackPermanentDoesNot verifies that a
// transient in-process turn failure enqueues the turn onto the Redis fallback
// queue (preserving correlation ID) so the worker retries it, whereas a
// queue.Permanent failure is dropped without enqueueing.
func TestInteractiveTurnTransientErrorFallsBackPermanentDoesNot(t *testing.T) {
	runner := &fakeInteractiveRunner{
		copilotFn: func(_ context.Context, p queue.CopilotTurnPayload) error {
			if p.TurnSeq == 1 {
				return errors.New("litellm 503 service unavailable")
			}
			return queue.Permanent(errors.New("invalid copilot role"))
		},
		eventFn: func(_ context.Context, p queue.AsyncEventTurnPayload) error {
			if p.TurnNumber == 1 {
				return errors.New("discord 502 bad gateway")
			}
			return queue.Permanent(errors.New("event not found"))
		},
	}
	fallback := &fakeFallbackEnqueuer{}
	pool := newInteractivePool(4, nil)
	g := &Gateway{
		interactive:   runner,
		turns:         pool,
		fallbackQueue: fallback,
	}

	ctx1 := logging.WithCorrelationID(context.Background(), g.logger(), "corr-transient-copilot")
	ctx2 := logging.WithCorrelationID(context.Background(), g.logger(), "corr-transient-event")

	// Transient failures should enqueue to fallback.
	if err := g.dispatchCopilotTurn(ctx1, queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-1",
		TurnSeq:   1,
	}); err != nil {
		t.Fatalf("dispatch transient copilot: %v", err)
	}
	if err := g.dispatchAsyncEventTurn(ctx2, queue.AsyncEventTurnPayload{
		EventID:    uuid.New().String(),
		ChannelID:  "ch-2",
		TurnNumber: 1,
	}); err != nil {
		t.Fatalf("dispatch transient event: %v", err)
	}

	// Permanent failures must NOT enqueue to fallback.
	if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-3",
		TurnSeq:   2,
	}); err != nil {
		t.Fatalf("dispatch permanent copilot: %v", err)
	}
	if err := g.dispatchAsyncEventTurn(context.Background(), queue.AsyncEventTurnPayload{
		EventID:    uuid.New().String(),
		ChannelID:  "ch-4",
		TurnNumber: 2,
	}); err != nil {
		t.Fatalf("dispatch permanent event: %v", err)
	}

	// Wait for all 4 turns to finish cleanly.
	pool.Close()

	jobs := fallback.snapshot()
	if len(jobs) != 2 {
		t.Fatalf("fallback jobs = %d (%+v), want exactly 2 (only transient failures)", len(jobs), jobs)
	}
	seen := make(map[queue.JobType]string, len(jobs))
	for _, j := range jobs {
		seen[j.jobType] = j.corrID
	}
	if seen[queue.JobCopilotTurn] != "corr-transient-copilot" {
		t.Errorf("copilot fallback corrID = %q, want corr-transient-copilot", seen[queue.JobCopilotTurn])
	}
	if seen[queue.JobAsyncEventTurn] != "corr-transient-event" {
		t.Errorf("event fallback corrID = %q, want corr-transient-event", seen[queue.JobAsyncEventTurn])
	}
}

// TestCopilotTurnTimeoutUsesWorkerJobTimeout verifies that multi-step copilot
// turns use Worker.JobTimeout when configured and fall back to deferredTimeout
// when unset.
func TestCopilotTurnTimeoutUsesWorkerJobTimeout(t *testing.T) {
	cfg := &config.Config{}
	cfg.LiteLLM.RequestTimeout = 120 * time.Second
	cfg.Worker.JobTimeout = 15 * time.Minute

	g := &Gateway{cfg: cfg}
	if got := g.copilotTurnTimeout(); got != 15*time.Minute {
		t.Errorf("copilotTurnTimeout() with JobTimeout=15m = %v, want 15m", got)
	}

	cfg.Worker.JobTimeout = 0
	if got, want := g.copilotTurnTimeout(), g.deferredTimeout(); got != want {
		t.Errorf("copilotTurnTimeout() with JobTimeout=0 = %v, want %v", got, want)
	}
}

// TestGatewayShutdownBudgetFitsGracePeriod protects the shutdown timeout
// derivation: 20s interactive turn drain + 10s fallback Redis enqueue + 10s
// Discord close = 40s worst-case, staying well inside the 60s Kubernetes
// terminationGracePeriodSeconds configured in charts/discord-dnd-bot/values.yaml.
func TestGatewayShutdownBudgetFitsGracePeriod(t *testing.T) {
	if interactiveShutdownTimeout != 20*time.Second {
		t.Errorf("interactiveShutdownTimeout = %v, want 20s", interactiveShutdownTimeout)
	}
	worstCase := interactiveShutdownTimeout + interactiveFallbackEnqueueTimeout + discordCloseTimeout
	if worstCase > 40*time.Second {
		t.Errorf("worst-case gateway shutdown budget = %v, want <= 40s (must fit inside 60s terminationGracePeriodSeconds)", worstCase)
	}
}

// TestGatewayCloseDrainsInteractiveTurns verifies Gateway.Close drains in-flight
// interactive turns cleanly even when voice/client are nil in unit tests.
func TestGatewayCloseDrainsInteractiveTurns(t *testing.T) {
	started := make(chan struct{})
	var completed atomic.Bool

	runner := &fakeInteractiveRunner{
		copilotFn: func(_ context.Context, _ queue.CopilotTurnPayload) error {
			close(started)
			time.Sleep(25 * time.Millisecond)
			completed.Store(true)
			return nil
		},
	}
	pool := newInteractivePool(2, nil)
	g := &Gateway{
		interactive: runner,
		turns:       pool,
	}

	if err := g.dispatchCopilotTurn(context.Background(), queue.CopilotTurnPayload{
		SessionID: uuid.New(),
		ChannelID: "ch-close",
		TurnSeq:   1,
	}); err != nil {
		t.Fatalf("dispatchCopilotTurn: %v", err)
	}
	<-started

	if err := g.Close(); err != nil {
		t.Fatalf("Gateway.Close: %v", err)
	}
	if !completed.Load() {
		t.Error("Gateway.Close returned before in-flight interactive turn finished")
	}
}
