// Package queue is a minimal Redis-backed job queue handing work from the
// gateway (which must stay responsive to Discord) to the worker pool (slow AI
// work). Redis lists keep the two deployments decoupled, scaling
// independently in Kubernetes.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
)

// JobType enumerates the kinds of asynchronous work the worker performs.
type JobType string

const (
	// JobTranscribeSession: transcribe recorded audio then generate session notes.
	JobTranscribeSession JobType = "transcribe_session"
	// JobGenerateArt: produce AI scene art from a prompt.
	JobGenerateArt JobType = "generate_art"
	// JobReindexCampaign: (re)embed all completed session notes for a campaign
	// so grounded /ask retrieval works over historical sessions.
	JobReindexCampaign JobType = "reindex_campaign"
	// JobExtractState: after a session's notes are generated, propose campaign
	// world-state changes for DM review. Runs as its own job (decoupled from
	// transcription) so a failure here never fails the session and it can be
	// retried/reprocessed independently.
	JobExtractState JobType = "extract_state"
	// JobEmbedCanon: (re)embed a single canon record (a world entity or player
	// character) so grounded /ask retrieval can surface curated campaign facts
	// alongside session transcripts. Enqueued whenever such a record is created
	// or updated; a delete removes the embedding directly (no AI call needed).
	JobEmbedCanon JobType = "embed_canon"
	// JobAsyncEventTurn: resolve a between-session formula_scene narration or
	// one turn of a turn-bounded persona_thread (#47). Runs in-process on the
	// gateway's bounded interactive pool by default; Redis + worker serve as
	// the overflow, transient-retry, and rolling-deploy fallback path.
	JobAsyncEventTurn JobType = "async_event_turn"
	// JobWorldTick: advance one off-screen campaign front/group (#50). Runs
	// deterministically first and summarizes via LLM in the worker so the
	// gateway scheduler and /world tick never block on AI calls.
	JobWorldTick JobType = "world_tick"
	// JobGenerateBroadcast: synthesize a scheduled or manual in-world campaign
	// broadcast from modular grounded inputs (#51), routing to DM review or
	// publishing to Discord + optional outbound webhook idempotently per window.
	JobGenerateBroadcast JobType = "generate_broadcast"
	// JobCopilotTurn: execute one conversational /copilot tool-calling turn
	// (#105). Runs in-process on the gateway's bounded interactive pool by
	// default; Redis + worker serve as the overflow, transient-retry, and
	// rolling-deploy fallback path.
	JobCopilotTurn JobType = "copilot_turn"
	// JobPreviouslyOn: generate and post a "Previously On…" pre-session
	// cold-open digest (and optionally enqueue a multimodal episode title card)
	// grounded in the latest session notes and between-session activity (#132).
	JobPreviouslyOn JobType = "previously_on"
)

// Job is a unit of asynchronous work. Payload is type-specific JSON.
type Job struct {
	Type    JobType         `json:"type"`
	Payload json.RawMessage `json:"payload"`
	// CorrelationID ties this job back to the gateway interaction that enqueued
	// it, so logs across gateway -> queue -> worker can be joined. Optional.
	CorrelationID string `json:"correlation_id,omitempty"`
	// Attempt counts how many times this job has been dequeued for processing.
	// It starts at 0 on first enqueue and is incremented each time the worker
	// requeues the job after a retryable failure. It bounds retries so a job
	// that keeps failing can't loop forever.
	Attempt int `json:"attempt,omitempty"`

	// raw is the exact serialized bytes of this job as they live on the Redis
	// processing list (set by Dequeue). Ack/Requeue use it to LREM the precise
	// element. Not serialized — it's transient in-process bookkeeping.
	raw string `json:"-"`
	// processingKey records the exact processing list Dequeue moved this job
	// onto (general vs transcribe). Recording the actual list prevents a
	// rolling-deploy leak where a legacy JobTranscribeSession dequeued from
	// discord-dnd-bot:jobs lands on discord-dnd-bot:jobs:processing and would
	// otherwise be acked against discord-dnd-bot:jobs:transcribe:processing.
	processingKey string `json:"-"`
}

func (j *Job) ackProcessingKey() string {
	if j != nil && j.processingKey != "" {
		return j.processingKey
	}
	if j == nil {
		return processingKey
	}
	return processingKeyFor(j.Type)
}

// TranscribeSessionPayload carries the session to process.
type TranscribeSessionPayload struct {
	SessionID string `json:"session_id"`
	GuildID   string `json:"guild_id"`
}

// GenerateArtPayload carries an art request. CampaignID snapshots the resolved
// campaign at command time so the worker loads that exact campaign's style and
// reference portraits even if the guild's active campaign changes before the
// job runs; empty CampaignID falls back to GetActiveCampaign for legacy jobs.
type GenerateArtPayload struct {
	GuildID    string `json:"guild_id"`
	ChannelID  string `json:"channel_id"`
	UserID     string `json:"user_id"`
	CampaignID string `json:"campaign_id,omitempty"`
	Prompt     string `json:"prompt"`
}

// ReindexCampaignPayload carries a request to (re)embed a campaign's completed
// session notes for grounded /ask retrieval.
type ReindexCampaignPayload struct {
	CampaignID string `json:"campaign_id"`
	GuildID    string `json:"guild_id"`
	ChannelID  string `json:"channel_id"` // where to post a completion notice
}

// ExtractStatePayload carries a request to extract proposed campaign-state
// changes from a completed session's transcript + notes.
type ExtractStatePayload struct {
	SessionID string `json:"session_id"`
	GuildID   string `json:"guild_id"`
	// Notify, when true, posts a short DM/channel nudge that proposals are ready
	// to review. Set for the automatic post-session run; a manual reprocess can
	// leave it false.
	Notify bool `json:"notify,omitempty"`
}

// EmbedCanonPayload carries a request to (re)embed a single canon record for
// grounded /ask retrieval.
type EmbedCanonPayload struct {
	CampaignID string `json:"campaign_id"`
	// SourceKind is "entity" (world_entities) or "character" (player_characters).
	SourceKind string `json:"source_kind"`
	SourceID   string `json:"source_id"`
}

// AsyncEventTurnPayload requests worker execution for one turn or final
// resolution of a between-session async event (#47). TurnNumber makes the job
// idempotent under at-least-once Redis delivery.
type AsyncEventTurnPayload struct {
	EventID    string `json:"event_id"`
	GuildID    string `json:"guild_id"`
	ChannelID  string `json:"channel_id"`
	TurnNumber int    `json:"turn_number"`
	Resolve    bool   `json:"resolve,omitempty"`
}

// WorldTickPayload requests worker execution for one allocated tick of an
// off-screen campaign front (#50). (FrontID, TickEpoch) uniquely identifies
// the tick so at-least-once Redis retries are strictly idempotent.
type WorldTickPayload struct {
	CampaignID string `json:"campaign_id"`
	GuildID    string `json:"guild_id"`
	ChannelID  string `json:"channel_id,omitempty"`
	FrontID    string `json:"front_id"`
	TickEpoch  int64  `json:"tick_epoch"`
}

// GenerateBroadcastPayload requests worker generation of one in-world campaign
// broadcast (#51). (CampaignID, WindowKey) uniquely identifies the broadcast
// window so at-least-once Redis retries never double-post or double-fire
// outbound webhooks.
type GenerateBroadcastPayload struct {
	CampaignID string `json:"campaign_id"`
	GuildID    string `json:"guild_id"`
	ChannelID  string `json:"channel_id,omitempty"`
	WindowKey  string `json:"window_key"`
	Force      bool   `json:"force,omitempty"`
}

// CopilotTurnPayload requests worker execution of one /copilot turn (#105).
// (SessionID, TurnSeq) uniquely identifies the turn so at-least-once Redis
// retries never post duplicate replies to Discord.
type CopilotTurnPayload struct {
	SessionID uuid.UUID `json:"session_id"`
	GuildID   string    `json:"guild_id"`
	ChannelID string    `json:"channel_id"`
	UserID    string    `json:"user_id"`
	TurnSeq   int       `json:"turn_seq"`
	AutoReset bool      `json:"auto_reset,omitempty"`
}

// PreviouslyOnPayload requests worker generation of a "Previously On…"
// pre-session cold-open digest (#132). RequestedBy is empty for scheduled T-24h
// runs (so 0-session campaigns skip silently) and set to the invoking Discord
// user ID for on-demand /broadcast previously-on runs. IdempotencyKey dedupes
// at-least-once Redis retries and repeated scheduled triggers.
type PreviouslyOnPayload struct {
	GuildID        string `json:"guild_id"`
	CampaignID     string `json:"campaign_id"`
	ChannelID      string `json:"channel_id"`
	RequestedBy    string `json:"requested_by,omitempty"`
	IncludeArt     bool   `json:"include_art,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

const (
	// queueKey is the main pending-jobs list for general worker jobs (LPUSH to
	// enqueue, the tail is consumed oldest-first).
	queueKey = "discord-dnd-bot:jobs"
	// transcribeQueueKey is the dedicated pending-jobs list for voice
	// transcription (JobTranscribeSession). Isolating transcription onto its own
	// list lets KEDA scale the GPU STT deployment strictly on voice-transcription
	// demand without waking a GPU node for art, embedding, or state extraction.
	transcribeQueueKey = queueKey + ":transcribe"
	// processingKey holds general jobs a worker has dequeued but not yet
	// finished. A job is atomically moved here by Dequeue (RPOPLPUSH/BRPOPLPUSH)
	// and removed by Ack once it completes (success or terminal drop). This is
	// the "reliable queue" pattern: if a worker is hard-killed mid-job, the job
	// survives here and the reaper returns it to the general queue, so a job is
	// never silently lost.
	processingKey = "discord-dnd-bot:jobs:processing"
	// transcribeProcessingKey holds in-flight JobTranscribeSession jobs. Keeping
	// transcribe in-flight bookkeeping separate from general processingKey lets
	// KEDA keep the GPU STT deployment alive during long transcriptions without
	// ever waking STT for non-transcription jobs.
	transcribeProcessingKey = transcribeQueueKey + ":processing"

	// idempotencyKeyPrefix namespaces SETNX job-deduplication keys so they
	// never collide with queue list keys.
	idempotencyKeyPrefix = "discord-dnd-bot:idem:"

	// dequeuePollSlice bounds each blocking BRPOPLPUSH slice when Dequeue waits
	// across both the transcribe and general lists. Redis BRPOPLPUSH takes
	// whole seconds and go-redis/v9 warns and rounds up any non-zero timeout
	// below 1s, so 1s is the minimum clean blocking slice.
	dequeuePollSlice = time.Second
)

// ListKey returns the Redis list key used for general pending jobs.
func ListKey() string { return queueKey }

// TranscribeListKey returns the dedicated Redis list key used for
// JobTranscribeSession jobs (watched by KEDA for GPU STT autoscaling).
func TranscribeListKey() string { return transcribeQueueKey }

// ProcessingListKey returns the Redis list key holding in-flight general jobs.
func ProcessingListKey() string { return processingKey }

// TranscribeProcessingListKey returns the Redis list key holding in-flight
// JobTranscribeSession jobs.
func TranscribeProcessingListKey() string { return transcribeProcessingKey }

func queueKeyFor(jobType JobType) string {
	if jobType == JobTranscribeSession {
		return transcribeQueueKey
	}
	return queueKey
}

func processingKeyFor(jobType JobType) string {
	if jobType == JobTranscribeSession {
		return transcribeProcessingKey
	}
	return processingKey
}

// ErrPermanent wraps a job failure that must NOT be retried — the input is
// fundamentally bad (unparseable payload, missing session, no audio captured,
// empty transcript) so re-running the job would only fail again. Handlers wrap
// such errors with Permanent(); the worker checks with errors.Is and skips the
// requeue. Everything else (transient LiteLLM/storage/network errors) is treated
// as retryable.
var ErrPermanent = errors.New("permanent job failure")

// Permanent marks err as a non-retryable failure. It returns nil when err is nil
// so it can wrap a call site cheaply. Use it in a job handler for failures where
// retrying is pointless (bad input, missing data).
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrPermanent, err)
}

// IsPermanent reports whether err (or anything it wraps) is a permanent,
// non-retryable failure.
func IsPermanent(err error) bool { return errors.Is(err, ErrPermanent) }

// redisBackend is the narrow subset of *redis.Client used by Queue. Abstracting
// it lets pure-Go unit tests verify transcribe vs general routing, priority
// dequeue, requeue, ack, depth, and orphan reaping without a live Redis server.
type redisBackend interface {
	Ping(ctx context.Context) *redis.StatusCmd
	Close() error
	LLen(ctx context.Context, key string) *redis.IntCmd
	LPush(ctx context.Context, key string, values ...any) *redis.IntCmd
	LRem(ctx context.Context, key string, count int64, value any) *redis.IntCmd
	RPopLPush(ctx context.Context, source, destination string) *redis.StringCmd
	BRPopLPush(ctx context.Context, source, destination string, timeout time.Duration) *redis.StringCmd
	SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
}

var _ redisBackend = (*redis.Client)(nil)

// Queue wraps a Redis client.
type Queue struct {
	rdb redisBackend
}

// New connects to Redis.
func New(cfg config.RedisConfig) *Queue {
	return &Queue{rdb: redis.NewClient(&redis.Options{
		Addr:     cfg.Addr,
		Password: cfg.Password,
		DB:       cfg.DB,
	})}
}

// newWithBackend builds a Queue backed by a test double.
func newWithBackend(rdb redisBackend) *Queue {
	return &Queue{rdb: rdb}
}

// Ping verifies connectivity (used by health checks).
func (q *Queue) Ping(ctx context.Context) error { return q.rdb.Ping(ctx).Err() }

// Close releases the client.
func (q *Queue) Close() error { return q.rdb.Close() }

// ClaimIdempotencyKey atomically claims key in Redis via SETNX with ttl so
// at-least-once job retries or duplicate scheduled enqueues never double-post.
// Empty keys are treated as unguarded (returns true, nil).
func (q *Queue) ClaimIdempotencyKey(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if key == "" {
		return true, nil
	}
	ok, err := q.rdb.SetNX(ctx, idempotencyKeyPrefix+key, "1", ttl).Result()
	if err != nil {
		metrics.ComponentError("redis", "claim_idempotency")
		return false, err
	}
	return ok, nil
}

// ReleaseIdempotencyKey deletes a previously claimed idempotency key so a
// retryable failure before delivery can be retried cleanly.
func (q *Queue) ReleaseIdempotencyKey(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	if err := q.rdb.Del(ctx, idempotencyKeyPrefix+key).Err(); err != nil {
		metrics.ComponentError("redis", "release_idempotency")
		return err
	}
	return nil
}

// Depth returns the number of jobs currently OUTSTANDING across both the
// general and transcribe queues — pending plus in-flight (on their respective
// processing lists). Used to export a backlog gauge for dashboards and
// autoscaling. Counting in-flight jobs matters: a long-running job leaves the
// pending list the instant it's dequeued, so pending-only depth would read zero
// while work is still happening and mislead scale-down.
func (q *Queue) Depth(ctx context.Context) (int64, error) {
	var total int64
	for _, key := range []string{queueKey, transcribeQueueKey, processingKey, transcribeProcessingKey} {
		n, err := q.rdb.LLen(ctx, key).Result()
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// Enqueue pushes a typed job. The gateway calls this; it returns immediately.
// JobTranscribeSession is automatically routed to the dedicated transcribe list
// so GPU STT autoscaling only triggers on voice transcription work; all other
// job types go to the general list. A correlation ID (from ctx, if present) is
// stamped onto the job so the resulting worker processing can be traced back to
// the originating request.
func (q *Queue) Enqueue(ctx context.Context, jobType JobType, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	body, err := json.Marshal(Job{
		Type:          jobType,
		Payload:       raw,
		CorrelationID: logging.CorrelationIDFromContext(ctx),
	})
	if err != nil {
		return err
	}
	if err := q.rdb.LPush(ctx, queueKeyFor(jobType), body).Err(); err != nil {
		metrics.ComponentError("redis", "enqueue")
		return err
	}
	metrics.JobsEnqueued.WithLabelValues(string(jobType)).Inc()
	return nil
}

// Requeue returns a previously-dequeued job to its matching pending queue
// (transcribe vs general) with its Attempt counter incremented, so a transient
// failure can be retried. It also removes the job's in-flight copy from its
// processing list (the reliable-queue bookkeeping), so the job exists in
// exactly one place afterward. The job goes to the head (LPush) so it's picked
// up again promptly.
func (q *Queue) Requeue(ctx context.Context, job *Job) error {
	// Remove the in-flight copy first (best-effort; if this fails the reaper
	// would eventually re-queue the same job, which retry logic tolerates).
	if job.raw != "" {
		if err := q.rdb.LRem(ctx, job.ackProcessingKey(), 1, job.raw).Err(); err != nil {
			metrics.ComponentError("redis", "requeue_ack")
		}
	}
	job.Attempt++
	body, err := json.Marshal(job)
	if err != nil {
		return err
	}
	if err := q.rdb.LPush(ctx, queueKeyFor(job.Type), body).Err(); err != nil {
		metrics.ComponentError("redis", "requeue")
		return err
	}
	metrics.JobsRetried.WithLabelValues(string(job.Type)).Inc()
	return nil
}

// Ack removes a finished job's in-flight copy from its processing list. It MUST
// be called once a job reaches a terminal state (success, or a permanent/
// exhausted-retries drop) so the reliable queue doesn't later re-run it via the
// reaper. Idempotent and best-effort: a job with no recorded raw body (e.g. an
// externally-injected job) is a no-op.
func (q *Queue) Ack(ctx context.Context, job *Job) error {
	if job == nil || job.raw == "" {
		return nil
	}
	if err := q.rdb.LRem(ctx, job.ackProcessingKey(), 1, job.raw).Err(); err != nil {
		metrics.ComponentError("redis", "ack")
		return err
	}
	return nil
}

// Dequeue blocks up to timeout for the next job, atomically moving it from its
// pending queue to its matching processing list (RPOPLPUSH/BRPOPLPUSH). It
// checks the dedicated transcribe list first (non-blocking) so voice
// transcription is never starved behind background jobs, then checks the
// general list, and if both are empty polls both in short blocking slices until
// timeout or ctx cancellation. The job stays on its processing list — visible
// to Depth and recoverable by the reaper — until the worker calls Ack (done) or
// Requeue (retry). Returns (nil, nil) on timeout.
func (q *Queue) Dequeue(ctx context.Context, timeout time.Duration) (*Job, error) {
	// Fast non-blocking pass: always prefer transcribe over general so voice
	// transcription is not starved behind background work.
	if job, ok, err := q.tryPop(ctx, transcribeQueueKey, transcribeProcessingKey); ok || err != nil {
		return job, err
	}
	if job, ok, err := q.tryPop(ctx, queueKey, processingKey); ok || err != nil {
		return job, err
	}
	if timeout <= 0 {
		return nil, nil
	}

	deadline := time.Now().Add(timeout)
	// Alternate short blocking waits between transcribe and general so a job
	// arriving on either list wakes the worker promptly without starving the
	// other list.
	pairs := [][2]string{
		{transcribeQueueKey, transcribeProcessingKey},
		{queueKey, processingKey},
	}
	for idx := 0; ; idx = (idx + 1) % len(pairs) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rem := time.Until(deadline)
		if rem < dequeuePollSlice {
			// Avoid calling BRPopLPush with a sub-second timeout (go-redis/v9
			// logs a warning and rounds up to 1s). Do one final non-blocking
			// check on both lists before returning timeout.
			if job, ok, err := q.tryPop(ctx, transcribeQueueKey, transcribeProcessingKey); ok || err != nil {
				return job, err
			}
			if job, ok, err := q.tryPop(ctx, queueKey, processingKey); ok || err != nil {
				return job, err
			}
			return nil, nil
		}
		src, dst := pairs[idx][0], pairs[idx][1]
		body, err := q.rdb.BRPopLPush(ctx, src, dst, dequeuePollSlice).Result()
		if err == redis.Nil {
			continue
		}
		if err != nil {
			// A cancelled context during shutdown is expected, not an error worth
			// counting as a component failure.
			if ctx.Err() == nil {
				metrics.ComponentError("redis", "dequeue")
			}
			return nil, err
		}
		return q.decodeDequeued(ctx, dst, body)
	}
}

func (q *Queue) tryPop(ctx context.Context, src, dst string) (*Job, bool, error) {
	body, err := q.rdb.RPopLPush(ctx, src, dst).Result()
	if err == redis.Nil {
		return nil, false, nil
	}
	if err != nil {
		if ctx.Err() == nil {
			metrics.ComponentError("redis", "dequeue")
		}
		return nil, false, err
	}
	job, err := q.decodeDequeued(ctx, dst, body)
	return job, true, err
}

func (q *Queue) decodeDequeued(ctx context.Context, procKey, body string) (*Job, error) {
	var job Job
	if err := json.Unmarshal([]byte(body), &job); err != nil {
		metrics.ComponentError("redis", "dequeue_decode")
		// Remove the un-decodable element so it doesn't wedge the processing list.
		_ = q.rdb.LRem(ctx, procKey, 1, body).Err()
		return nil, err
	}
	job.raw = body // remember the exact bytes so Ack/Requeue can LREM this element
	job.processingKey = procKey
	return &job, nil
}

// ReapOrphans returns every job left on both processing lists (general and
// transcribe) to their corresponding pending queues. A job lands there when a
// worker dies mid-processing (hard kill, node loss) without Ack/Requeue.
// Because the worker fleet is small (default max 1 replica) and drains
// in-flight jobs on graceful shutdown, anything still on a processing list at
// reap time is genuinely orphaned, so moving it all back to pending is safe and
// recovers otherwise-lost work. Call on worker startup (and optionally
// periodically). Returns how many jobs were recovered.
//
// NOTE: with multiple concurrently-running workers this would also re-queue
// jobs another worker is actively processing; that's acceptable only because
// the worker runs at low/one replica and every handler is idempotent (dedup on
// transcribe/extract/embed). If the worker fleet is ever scaled to many always-
// on replicas, switch to a per-job visibility-timeout reaper instead.
func (q *Queue) ReapOrphans(ctx context.Context) (int, error) {
	recovered := 0
	pairs := [][2]string{
		{transcribeProcessingKey, transcribeQueueKey},
		{processingKey, queueKey},
	}
	for _, pair := range pairs {
		src, dst := pair[0], pair[1]
		for {
			// Atomically move one element from processing back to its pending head.
			body, err := q.rdb.RPopLPush(ctx, src, dst).Result()
			if err == redis.Nil {
				break // processing list drained
			}
			if err != nil {
				metrics.ComponentError("redis", "reap")
				return recovered, err
			}
			recovered++
			metrics.JobsRetried.WithLabelValues("reaped").Inc()
			_ = body
		}
	}
	return recovered, nil
}
