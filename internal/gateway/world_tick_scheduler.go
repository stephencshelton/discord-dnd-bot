package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// worldTickBatchLimit bounds how many due fronts each scheduler poll claims and
// enqueues in one cycle.
const worldTickBatchLimit = 50

// worldTickSchedulerStore is the minimal persistence surface needed by the
// background world_tick scheduler. *db.Store satisfies it directly.
type worldTickSchedulerStore interface {
	ClaimDueWorldFronts(ctx context.Context, now time.Time, limit int) ([]db.WorldFront, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
}

// worldTickEnqueuer abstracts queue.Queue.Enqueue for pure-Go unit tests.
type worldTickEnqueuer interface {
	Enqueue(ctx context.Context, jobType queue.JobType, payload any) error
}

// RunWorldTickLoop polls for scheduled due world fronts, claims them atomically
// via ClaimDueWorldFronts (advancing next_tick_at and allocating a unique
// tick_epoch under FOR UPDATE SKIP LOCKED), and enqueues JobWorldTick jobs onto
// Redis for worker execution.
//
// Safe across restarts and multiple replicas: only the winning claim allocates
// a given tick_epoch, and the worker enforces UNIQUE (front_id, tick_epoch).
func RunWorldTickLoop(ctx context.Context, log *slog.Logger, store *db.Store, q *queue.Queue, interval time.Duration) {
	if store == nil || q == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	log.Info("world tick scheduler loop started", "interval", interval.String())
	for {
		select {
		case <-ctx.Done():
			log.Info("world tick scheduler loop stopped")
			return
		case <-ticker.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						metrics.PanicsRecovered.WithLabelValues("goroutine").Inc()
						log.Error("world tick scheduler panicked; recovered",
							"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
					}
				}()
				tickDueWorldFronts(ctx, log, store, q, time.Now().UTC())
			}()
		}
	}
}

func tickDueWorldFronts(ctx context.Context, log *slog.Logger, store worldTickSchedulerStore, q worldTickEnqueuer, now time.Time) {
	claimed, err := store.ClaimDueWorldFronts(ctx, now, worldTickBatchLimit)
	if err != nil {
		log.Error("claim due world fronts", "err", err)
		return
	}
	if len(claimed) == 0 {
		return
	}

	campCache := make(map[uuid.UUID]*db.Campaign)
	for _, f := range claimed {
		camp, ok := campCache[f.CampaignID]
		if !ok {
			c, cerr := store.GetCampaign(ctx, f.CampaignID)
			if cerr != nil {
				log.Error("world tick scheduler: load campaign",
					"campaign", f.CampaignID, "front_id", f.ID, "err", cerr)
				continue
			}
			camp = c
			campCache[f.CampaignID] = camp
		}

		channelID := ""
		if pack, perr := campaignpack.Parse(camp.Config); perr == nil && pack != nil {
			if ch := strings.TrimSpace(pack.Channels.BroadcastChannelID); ch != "" {
				channelID = ch
			} else if ch := strings.TrimSpace(pack.Channels.DowntimeChannelID); ch != "" {
				channelID = ch
			}
		}

		payload := queue.WorldTickPayload{
			CampaignID: f.CampaignID.String(),
			GuildID:    camp.GuildID,
			ChannelID:  channelID,
			FrontID:    f.ID.String(),
			TickEpoch:  f.LastTickEpoch,
		}
		if err := q.Enqueue(ctx, queue.JobWorldTick, payload); err != nil {
			log.Error("world tick scheduler: enqueue job",
				"campaign", f.CampaignID, "front_id", f.ID, "tick_epoch", f.LastTickEpoch, "err", err)
		}
	}
}
