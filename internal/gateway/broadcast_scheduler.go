package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/broadcast"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// broadcastBatchLimit bounds how many due campaign broadcasts each scheduler
// poll claims and enqueues in one cycle.
const broadcastBatchLimit = 50

// broadcastSchedulerStore is the minimal persistence surface needed by the
// background broadcast scheduler. *db.Store satisfies it directly.
type broadcastSchedulerStore interface {
	ClaimDueBroadcasts(ctx context.Context, now time.Time, limit int) ([]db.BroadcastSchedule, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
}

// broadcastEnqueuer abstracts queue.Queue.Enqueue for pure-Go unit tests.
type broadcastEnqueuer interface {
	Enqueue(ctx context.Context, jobType queue.JobType, payload any) error
}

// RunBroadcastLoop polls for scheduled due campaign broadcasts, claims them
// atomically via ClaimDueBroadcasts (advancing next_run_at and allocating a
// unique last_window_epoch under FOR UPDATE SKIP LOCKED), and enqueues
// JobGenerateBroadcast jobs onto Redis for worker execution.
//
// Safe across restarts and multiple replicas: only the winning claim allocates
// a given window epoch, and the worker enforces UNIQUE (campaign_id, window_key).
func RunBroadcastLoop(ctx context.Context, log *slog.Logger, store *db.Store, q *queue.Queue, interval time.Duration) {
	if store == nil || q == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	log.Info("broadcast scheduler loop started", "interval", interval.String())
	for {
		select {
		case <-ctx.Done():
			log.Info("broadcast scheduler loop stopped")
			return
		case <-ticker.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						metrics.PanicsRecovered.WithLabelValues("goroutine").Inc()
						log.Error("broadcast scheduler panicked; recovered",
							"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
					}
				}()
				tickDueBroadcasts(ctx, log, store, q, time.Now().UTC())
			}()
		}
	}
}

func tickDueBroadcasts(ctx context.Context, log *slog.Logger, store broadcastSchedulerStore, q broadcastEnqueuer, now time.Time) {
	claimed, err := store.ClaimDueBroadcasts(ctx, now, broadcastBatchLimit)
	if err != nil {
		log.Error("claim due broadcasts", "err", err)
		return
	}
	if len(claimed) == 0 {
		return
	}

	for _, sched := range claimed {
		camp, cerr := store.GetCampaign(ctx, sched.CampaignID)
		if cerr != nil {
			log.Error("broadcast scheduler: load campaign",
				"campaign", sched.CampaignID, "window_epoch", sched.LastWindowEpoch, "err", cerr)
			continue
		}

		channelID := ""
		if pack, perr := campaignpack.Parse(camp.Config); perr == nil && pack != nil {
			channelID = strings.TrimSpace(pack.Channels.BroadcastChannelID)
		}

		payload := queue.GenerateBroadcastPayload{
			CampaignID: sched.CampaignID.String(),
			GuildID:    camp.GuildID,
			ChannelID:  channelID,
			WindowKey:  broadcast.WindowKey(sched.LastWindowEpoch),
		}
		if err := q.Enqueue(ctx, queue.JobGenerateBroadcast, payload); err != nil {
			log.Error("broadcast scheduler: enqueue job",
				"campaign", sched.CampaignID, "window_key", payload.WindowKey, "err", err)
		}
	}
}
