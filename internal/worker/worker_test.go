package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

func counterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather prometheus metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if len(m.GetLabel()) != len(labels) {
				continue
			}
			matched := true
			for _, lp := range m.GetLabel() {
				if labels[lp.GetName()] != lp.GetValue() {
					matched = false
					break
				}
			}
			if matched {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestWorker() *Worker {
	return &Worker{
		cfg: &config.Config{
			Worker: config.WorkerConfig{
				JobTimeout:           30 * time.Second,
				TranscribeJobTimeout: 10 * time.Minute,
				MaxRetries:           3,
			},
		},
		log:      discardLogger(),
		handlers: make(map[queue.JobType]JobHandler),
	}
}

// TestRegisterDefaultHandlersCoversAllJobTypes ensures every built-in
// queue.JobType is registered in the worker registry so no job type is
// accidentally dropped when replacing the central switch.
func TestRegisterDefaultHandlersCoversAllJobTypes(t *testing.T) {
	w := newTestWorker()
	w.registerDefaultHandlers()

	wantTypes := []queue.JobType{
		queue.JobTranscribeSession,
		queue.JobGenerateArt,
		queue.JobReindexCampaign,
		queue.JobExtractState,
		queue.JobEmbedCanon,
		queue.JobAsyncEventTurn,
		queue.JobWorldTick,
		queue.JobGenerateBroadcast,
		queue.JobCopilotTurn,
		queue.JobPreviouslyOn,
	}
	for _, jt := range wantTypes {
		if _, ok := w.handlers[jt]; !ok {
			t.Errorf("default handler missing for job type %q", jt)
		}
	}
	if len(w.handlers) != len(wantTypes) {
		t.Errorf("registered handler count = %d, want %d", len(w.handlers), len(wantTypes))
	}
}

// TestWorkerRegistryDispatch verifies a registered JobHandler receives the
// context and job payload and that its returned error propagates faithfully.
func TestWorkerRegistryDispatch(t *testing.T) {
	w := newTestWorker()
	const customType queue.JobType = "test_custom_job"

	var gotPayload string
	if err := w.Register(customType, func(_ context.Context, job *queue.Job) error {
		gotPayload = string(job.Payload)
		return nil
	}); err != nil {
		t.Fatalf("Register(%q) unexpected error: %v", customType, err)
	}

	err := w.dispatch(context.Background(), &queue.Job{
		Type:    customType,
		Payload: json.RawMessage(`{"ok":true}`),
	})
	if err != nil {
		t.Fatalf("dispatch returned unexpected error: %v", err)
	}
	if gotPayload != `{"ok":true}` {
		t.Fatalf("handler received payload %q, want %q", gotPayload, `{"ok":true}`)
	}

	const failingType queue.JobType = "test_failing_job"
	sentinel := errors.New("transient boom")
	if err := w.Register(failingType, func(_ context.Context, _ *queue.Job) error {
		return sentinel
	}); err != nil {
		t.Fatalf("Register(%q) unexpected error: %v", failingType, err)
	}
	gotErr := w.dispatch(context.Background(), &queue.Job{Type: failingType})
	if !errors.Is(gotErr, sentinel) {
		t.Fatalf("dispatch error = %v, want %v", gotErr, sentinel)
	}
	if queue.IsPermanent(gotErr) {
		t.Error("transient handler error should not be marked permanent")
	}
}

// TestWorkerDispatchUnknownJobTypeIsPermanent guards that an unrecognized job
// type returns an error wrapped with queue.Permanent so the worker drops it
// immediately instead of retrying a type it can never execute.
func TestWorkerDispatchUnknownJobTypeIsPermanent(t *testing.T) {
	w := newTestWorker()
	w.registerDefaultHandlers()

	err := w.dispatch(context.Background(), &queue.Job{Type: queue.JobType("nonexistent_job")})
	if err == nil {
		t.Fatal("expected error for unknown job type, got nil")
	}
	if !queue.IsPermanent(err) {
		t.Fatalf("unknown job type error %q must satisfy queue.IsPermanent == true", err)
	}
}

// TestWorkerRegisterRejectsDuplicatesAndInvalidArgs ensures duplicate
// registration fails without overwriting the existing handler, and empty type /
// nil handler are rejected.
func TestWorkerRegisterRejectsDuplicatesAndInvalidArgs(t *testing.T) {
	w := newTestWorker()

	if err := w.Register("", func(_ context.Context, _ *queue.Job) error { return nil }); err == nil {
		t.Error("expected error for empty job type")
	}
	if err := w.Register("valid_type", nil); err == nil {
		t.Error("expected error for nil handler")
	}

	called := ""
	if err := w.Register("dup_type", func(_ context.Context, _ *queue.Job) error {
		called = "first"
		return nil
	}); err != nil {
		t.Fatalf("first Register failed: %v", err)
	}
	if err := w.Register("dup_type", func(_ context.Context, _ *queue.Job) error {
		called = "second"
		return nil
	}); err == nil {
		t.Fatal("expected error on duplicate registration, got nil")
	}

	if err := w.dispatch(context.Background(), &queue.Job{Type: "dup_type"}); err != nil {
		t.Fatalf("dispatch after rejected duplicate failed: %v", err)
	}
	if called != "first" {
		t.Fatalf("duplicate Register overwrote handler: called = %q, want %q", called, "first")
	}
}

// TestWorkerJobTimeoutSelection confirms transcription jobs get the longer
// TranscribeJobTimeout while all other job types use JobTimeout.
func TestWorkerJobTimeoutSelection(t *testing.T) {
	w := newTestWorker()
	if got := w.jobTimeout(queue.JobTranscribeSession); got != 10*time.Minute {
		t.Errorf("jobTimeout(transcribe_session) = %v, want 10m", got)
	}
	for _, jt := range []queue.JobType{
		queue.JobGenerateArt,
		queue.JobReindexCampaign,
		queue.JobExtractState,
		queue.JobEmbedCanon,
		queue.JobAsyncEventTurn,
		queue.JobWorldTick,
		queue.JobGenerateBroadcast,
		queue.JobCopilotTurn,
		queue.JobPreviouslyOn,
	} {
		if got := w.jobTimeout(jt); got != 30*time.Second {
			t.Errorf("jobTimeout(%q) = %v, want 30s", jt, got)
		}
	}
}

// TestWorkerProcessPanicRecovery verifies a panicking registered job handler is
// recovered by Worker.process and recorded in PanicsRecovered("job") and
// JobsProcessed(type, "panic").
func TestWorkerProcessPanicRecovery(t *testing.T) {
	w := newTestWorker()
	const panicType queue.JobType = "test_panic_job"
	if err := w.Register(panicType, func(_ context.Context, _ *queue.Job) error {
		panic("handler crashed")
	}); err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	_ = metrics.PanicsRecovered.WithLabelValues("job")
	_ = metrics.JobsProcessed.WithLabelValues(string(panicType), "panic")
	panicsBefore := counterValue(t, "discord_dnd_bot_panics_recovered_total", map[string]string{"site": "job"})
	processedBefore := counterValue(t, "discord_dnd_bot_jobs_processed_total", map[string]string{"type": string(panicType), "status": "panic"})

	w.process(context.Background(), &queue.Job{Type: panicType})

	if delta := counterValue(t, "discord_dnd_bot_panics_recovered_total", map[string]string{"site": "job"}) - panicsBefore; delta != 1 {
		t.Errorf("PanicsRecovered(job) delta = %v, want 1", delta)
	}
	if delta := counterValue(t, "discord_dnd_bot_jobs_processed_total", map[string]string{"type": string(panicType), "status": "panic"}) - processedBefore; delta != 1 {
		t.Errorf("JobsProcessed(%q, panic) delta = %v, want 1", panicType, delta)
	}
}

// TestNewWiresTranscribeBaseURL verifies that Worker.New forwards
// cfg.LiteLLM.TranscribeBaseURL to its dedicated transcribeAI client (and does
// not leak the LiteLLM API key to the separate STT host).
func TestNewWiresTranscribeBaseURL(t *testing.T) {
	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected transcription request sent to main LiteLLM base URL: %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer mainSrv.Close()

	var sttHits int
	var gotAuth string
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sttHits++
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"hello tavern"}`))
	}))
	defer sttSrv.Close()

	cfg := &config.Config{
		LiteLLM: config.LiteLLMConfig{
			BaseURL:           mainSrv.URL,
			TranscribeBaseURL: sttSrv.URL,
			APIKey:            "secret-litellm-key",
		},
		Worker: config.WorkerConfig{
			JobTimeout:           30 * time.Second,
			TranscribeJobTimeout: 5 * time.Second,
		},
	}

	w, err := New(cfg, discardLogger(), nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	got, err := w.transcribeAI.Transcribe(context.Background(), "Systran/faster-whisper-small", "clip.wav", "", strings.NewReader("RIFF"))
	if err != nil {
		t.Fatalf("transcribeAI.Transcribe() unexpected error: %v", err)
	}
	if got != "hello tavern" {
		t.Fatalf("transcript = %q, want %q", got, "hello tavern")
	}
	if sttHits != 1 {
		t.Fatalf("sttHits = %d, want 1", sttHits)
	}
	if gotAuth != "" {
		t.Fatalf("Authorization header leaked to dedicated STT host: %q", gotAuth)
	}
}
