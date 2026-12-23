package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/disgoorg/disgo/rest"

	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// InteractiveRunner executes interactive turns (copilot_turn and
// async_event_turn) directly in-process for the gateway while sharing the exact
// same turn implementation as Worker. Keeping one shared owner avoids code
// duplication while Worker continues to handle any in-flight queued jobs during
// rolling deploys or when the gateway's bounded pool falls back to Redis.
type InteractiveRunner struct {
	w *Worker
}

// NewInteractiveRunner constructs an in-process runner for interactive turns
// using the caller's existing Discord REST client (e.g. gateway's disgo
// client.Rest). It does not allocate a Redis queue, transcription client, or
// object-storage client.
func NewInteractiveRunner(
	cfg *config.Config,
	log *slog.Logger,
	store *db.Store,
	ai *litellm.Client,
	discordRest rest.Rest,
) *InteractiveRunner {
	return &InteractiveRunner{
		w: &Worker{
			cfg:     cfg,
			log:     log,
			store:   store,
			ai:      ai,
			discord: discordRest,
		},
	}
}

// RunCopilotTurn executes a single copilot_turn payload directly.
func (r *InteractiveRunner) RunCopilotTurn(ctx context.Context, p queue.CopilotTurnPayload) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return queue.Permanent(fmt.Errorf("encode copilot_turn payload: %w", err))
	}
	return r.w.handleCopilotTurn(ctx, raw)
}

// RunAsyncEventTurn executes a single async_event_turn payload directly.
func (r *InteractiveRunner) RunAsyncEventTurn(ctx context.Context, p queue.AsyncEventTurnPayload) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return queue.Permanent(fmt.Errorf("encode async_event_turn payload: %w", err))
	}
	return r.w.handleAsyncEventTurn(ctx, raw)
}
