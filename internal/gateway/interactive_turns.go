package gateway

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

const (
	// maxConcurrentInteractiveTurns caps how many copilot_turn and
	// async_event_turn executions may run concurrently inside the gateway
	// process. Bounding in-process turns protects the gateway's 512Mi memory
	// limit and Discord event responsiveness during bursts; any turn arriving
	// when all slots are busy falls back to the Redis worker queue.
	maxConcurrentInteractiveTurns = 8

	// typingHeartbeatInterval is the refresh period for Discord's channel typing
	// indicator while an interactive turn is running. Discord automatically
	// clears the typing indicator after 10 seconds, so refreshing every 8
	// seconds keeps the indicator steady across multi-step LLM/tool turns.
	typingHeartbeatInterval = 8 * time.Second

	// interactiveShutdownTimeout bounds how long Gateway.Close waits for
	// in-flight interactive turns to finish posting their Discord replies before
	// cancelling their contexts during a rolling deploy or SIGTERM. Derived so
	// worst-case shutdown (20s turn drain + 10s fallback Redis enqueue + 10s
	// Discord gateway close = 40s; voice teardown runs concurrently with turn
	// drain) completes safely inside gateway.terminationGracePeriodSeconds (60s
	// in charts/discord-dnd-bot/values.yaml) without hitting SIGKILL.
	interactiveShutdownTimeout = 20 * time.Second

	// interactiveFallbackEnqueueTimeout bounds the Redis fallback enqueue when
	// an in-process interactive turn fails with a transient error, matching the
	// worker's requeue/ack deadline so a slow Redis cannot stall shutdown.
	interactiveFallbackEnqueueTimeout = 10 * time.Second
)

// interactiveTurnRunner executes interactive turns directly in-process.
// *worker.InteractiveRunner satisfies it in production; unit tests inject a
// deterministic fake.
type interactiveTurnRunner interface {
	RunCopilotTurn(ctx context.Context, p queue.CopilotTurnPayload) error
	RunAsyncEventTurn(ctx context.Context, p queue.AsyncEventTurnPayload) error
}

// interactiveJobEnqueuer is the narrow Redis fallback surface used when the
// gateway's in-process interactive runner is unavailable, saturated, or
// shutting down. *queue.Queue satisfies it directly.
type interactiveJobEnqueuer interface {
	Enqueue(ctx context.Context, jobType queue.JobType, payload any) error
}

// interactivePool manages bounded concurrent execution and graceful shutdown
// for in-process interactive turns (copilot_turn and async_event_turn).
type interactivePool struct {
	sem             chan struct{}
	wg              sync.WaitGroup
	mu              sync.Mutex
	closing         bool
	baseCtx         context.Context
	cancel          context.CancelFunc
	typingInterval  time.Duration
	shutdownTimeout time.Duration
	sendTyping      func(channelID string)
}

func newInteractivePool(maxConcurrent int, sendTyping func(channelID string)) *interactivePool {
	if maxConcurrent < 1 {
		maxConcurrent = maxConcurrentInteractiveTurns
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	return &interactivePool{
		sem:             make(chan struct{}, maxConcurrent),
		baseCtx:         baseCtx,
		cancel:          cancel,
		typingInterval:  typingHeartbeatInterval,
		shutdownTimeout: interactiveShutdownTimeout,
		sendTyping:      sendTyping,
	}
}

// trySubmit claims a concurrency slot without blocking and launches fn on a
// background goroutine with a typing heartbeat on channelID. Returns false if
// the pool is closing or saturated so the caller can fall back to Redis.
func (p *interactivePool) trySubmit(
	reqCtx context.Context,
	jobType queue.JobType,
	fallbackPayload any,
	channelID string,
	timeout time.Duration,
	logPrefix string,
	g *Gateway,
	fn func(ctx context.Context) error,
) bool {
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return false
	}
	select {
	case p.sem <- struct{}{}:
		p.wg.Add(1)
	default:
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()

	corrID := logging.CorrelationIDFromContext(reqCtx)
	if corrID == "" {
		corrID = logging.NewCorrelationID()
	}
	baseLog := g.logger()
	turnLog := baseLog.With(
		logging.CorrelationIDField, corrID,
		"job_type", string(jobType),
		"execution", "gateway",
	)

	go func() {
		defer p.wg.Done()
		defer func() { <-p.sem }()

		start := time.Now()
		turnCtx, cancel := context.WithTimeout(p.baseCtx, timeout)
		defer cancel()
		turnCtx = logging.WithLogger(logging.WithCorrelationID(turnCtx, baseLog, corrID), turnLog)

		stopTyping := startTypingHeartbeat(turnCtx, channelID, p.typingInterval, p.sendTyping)
		defer stopTyping()

		status := "ok"
		defer func() {
			if r := recover(); r != nil {
				status = "panic"
				metrics.PanicsRecovered.WithLabelValues("interactive_turn").Inc()
				turnLog.Error("interactive turn panicked; recovered",
					"turn", logPrefix,
					"panic", fmt.Sprintf("%v", r),
					"stack", string(debug.Stack()))
			}
			metrics.JobsProcessed.WithLabelValues(string(jobType), status).Inc()
			dur := time.Since(start)
			metrics.JobDuration.WithLabelValues(string(jobType)).Observe(dur.Seconds())
			turnLog.Info("interactive turn finished", "status", status, "duration_ms", dur.Milliseconds())
		}()

		turnLog.Info("interactive turn started")
		if err := fn(turnCtx); err != nil {
			status = "error"
			turnLog.Error("interactive turn failed", "turn", logPrefix, "err", err)
			// Recover transient LiteLLM/Discord blips by handing the turn off to
			// the Redis worker queue's existing retry loop. Permanent failures
			// (invalid payload, missing campaign, bad role) are never enqueued.
			if !queue.IsPermanent(err) {
				if enq := g.interactiveFallbackQueue(); enq != nil {
					fctx, fcancel := context.WithTimeout(
						logging.WithCorrelationID(context.WithoutCancel(p.baseCtx), baseLog, corrID),
						interactiveFallbackEnqueueTimeout,
					)
					if ferr := enq.Enqueue(fctx, jobType, fallbackPayload); ferr != nil {
						turnLog.Error("fallback enqueue after transient interactive turn failure failed", "turn", logPrefix, "err", ferr)
					} else {
						turnLog.Warn("enqueued interactive turn to worker queue for retry after transient failure", "turn", logPrefix)
					}
					fcancel()
				}
			}
		}
	}()

	return true
}

// Close stops accepting new in-process turns and waits up to shutdownTimeout
// for in-flight turns to finish before cancelling them.
func (p *interactivePool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closing {
		p.mu.Unlock()
		return
	}
	p.closing = true
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	timeout := p.shutdownTimeout
	if timeout <= 0 {
		timeout = interactiveShutdownTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		p.cancel()
		<-done
	}
	p.cancel()
}

// startTypingHeartbeat sends a Discord typing indicator immediately and
// refreshes it every interval until stop() is called or ctx is cancelled.
// Calling stop() waits for the heartbeat goroutine to exit so no goroutines
// leak after a turn completes.
func startTypingHeartbeat(ctx context.Context, channelID string, interval time.Duration, sendTyping func(string)) func() {
	if sendTyping == nil || strings.TrimSpace(channelID) == "" {
		return func() {}
	}
	if interval <= 0 {
		interval = typingHeartbeatInterval
	}

	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	// Fire immediately so the user sees typing feedback right away instead of
	// waiting for the first 8-second tick.
	sendTyping(channelID)

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				sendTyping(channelID)
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

func (g *Gateway) sendChannelTyping(channelID string) {
	if g.client == nil || strings.TrimSpace(channelID) == "" {
		return
	}
	cid, err := snowflake.Parse(channelID)
	if err != nil {
		return
	}
	_ = g.client.Rest.SendTyping(cid)
}

func (g *Gateway) interactiveFallbackQueue() interactiveJobEnqueuer {
	if g.fallbackQueue != nil {
		return g.fallbackQueue
	}
	if g.queue != nil {
		return g.queue
	}
	return nil
}

// canRunInteractive reports whether the gateway currently has an active
// in-process interactive runner configured.
func (g *Gateway) canRunInteractive() bool {
	return g.interactive != nil && g.turns != nil
}

// copilotTurnTimeout sizes the deadline for multi-step /copilot tool-calling
// turns (up to copilot.MaxToolSteps + 1 sequential LLM calls). It prefers
// WORKER_JOB_TIMEOUT (default 15m) so multi-step loops don't prematurely time
// out at a single-request LITELLM_REQUEST_TIMEOUT, falling back to
// deferredTimeout() when Worker.JobTimeout is unset (e.g. unit tests).
func (g *Gateway) copilotTurnTimeout() time.Duration {
	if g.cfg != nil && g.cfg.Worker.JobTimeout > 0 {
		return g.cfg.Worker.JobTimeout
	}
	return g.deferredTimeout()
}

// dispatchCopilotTurn runs a copilot_turn in-process on the gateway's bounded
// pool with a typing heartbeat, returning immediately so Discord's event loop
// never blocks. If the in-process runner is unavailable, saturated, or shutting
// down, it falls back to enqueuing the job onto Redis for the worker.
func (g *Gateway) dispatchCopilotTurn(ctx context.Context, p queue.CopilotTurnPayload) error {
	if g.canRunInteractive() {
		if g.turns.trySubmit(ctx, queue.JobCopilotTurn, p, p.ChannelID, g.copilotTurnTimeout(), "copilot_turn", g, func(turnCtx context.Context) error {
			return g.interactive.RunCopilotTurn(turnCtx, p)
		}) {
			return nil
		}
	}
	if enq := g.interactiveFallbackQueue(); enq != nil {
		return enq.Enqueue(ctx, queue.JobCopilotTurn, p)
	}
	return fmt.Errorf("no interactive runner or fallback queue available for copilot_turn")
}

// dispatchAsyncEventTurn runs an async_event_turn in-process on the gateway's
// bounded pool with a typing heartbeat, returning immediately so Discord's
// 3-second interaction window and event loop never block. If the in-process
// runner is unavailable, saturated, or shutting down, it falls back to
// enqueuing the job onto Redis for the worker.
func (g *Gateway) dispatchAsyncEventTurn(ctx context.Context, p queue.AsyncEventTurnPayload) error {
	if g.canRunInteractive() {
		if g.turns.trySubmit(ctx, queue.JobAsyncEventTurn, p, p.ChannelID, g.deferredTimeout(), "async_event_turn", g, func(turnCtx context.Context) error {
			return g.interactive.RunAsyncEventTurn(turnCtx, p)
		}) {
			return nil
		}
	}
	if enq := g.interactiveFallbackQueue(); enq != nil {
		return enq.Enqueue(ctx, queue.JobAsyncEventTurn, p)
	}
	return fmt.Errorf("no interactive runner or fallback queue available for async_event_turn")
}
