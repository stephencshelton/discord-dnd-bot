package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// reminderStore is the narrow persistence surface needed by the reminder loop.
// *db.Store satisfies it directly; abstracting it enables pure-Go unit tests
// without PostgreSQL.
type reminderStore interface {
	DueReminders(ctx context.Context, now time.Time) ([]db.Reminder, error)
	ClaimReminder(ctx context.Context, id uuid.UUID, expected, next time.Time) (bool, error)
	ResolveNotesChannel(ctx context.Context, guildID string, campaignID uuid.UUID) (string, error)
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	ListSessionsByStatusForCampaign(ctx context.Context, campaignID uuid.UUID, status string, limit int) ([]db.Session, error)
}

// reminderEnqueuer abstracts queue.Queue.Enqueue for pure-Go unit tests.
type reminderEnqueuer interface {
	Enqueue(ctx context.Context, jobType queue.JobType, payload any) error
}

func reminderEnqueuerOrNil(q *queue.Queue) reminderEnqueuer {
	if q == nil {
		return nil
	}
	return q
}

// RunReminderLoop polls for due reminders, posts them to Discord, enqueues an
// idempotent T-24h "Previously On…" pre-session digest when the campaign has at
// least one recorded session, and reschedules each reminder to its next weekly
// occurrence. Runs in the gateway process since that's where the authenticated
// Discord session lives.
//
// Safe across multiple gateway replicas: each reminder is claimed with a
// conditional UPDATE (ClaimReminder) before posting or enqueueing, so only the
// winning replica acts, and a crash mid-claim drops one reminder rather than
// double-posting.
func RunReminderLoop(ctx context.Context, log *slog.Logger, store *db.Store, q *queue.Queue, client *bot.Client, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	log.Info("reminder loop started", "interval", interval.String())
	postFn := func(channelID, content string) error {
		cid, err := snowflake.Parse(channelID)
		if err != nil {
			return fmt.Errorf("parse reminder channel %q: %w", channelID, err)
		}
		_, err = client.Rest.CreateMessage(cid, discord.MessageCreate{Content: content})
		return err
	}
	for {
		select {
		case <-ctx.Done():
			log.Info("reminder loop stopped")
			return
		case <-ticker.C:
			// Recover per tick so a panic in one cycle doesn't kill the loop.
			func() {
				defer func() {
					if r := recover(); r != nil {
						metrics.PanicsRecovered.WithLabelValues("goroutine").Inc()
						log.Error("reminder tick panicked; recovered",
							"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
					}
				}()
				tickRemindersWithDeps(ctx, log, store, reminderEnqueuerOrNil(q), postFn, time.Now().UTC())
			}()
		}
	}
}

func tickRemindersWithDeps(
	ctx context.Context,
	log *slog.Logger,
	store reminderStore,
	q reminderEnqueuer,
	postFn func(channelID, content string) error,
	now time.Time,
) {
	due, err := store.DueReminders(ctx, now)
	if err != nil {
		log.Error("query due reminders", "err", err)
		return
	}
	for _, r := range due {
		next, err := nextRunFromSchedule(r.Schedule, now)
		if err != nil {
			log.Error("parse reminder schedule", "schedule", r.Schedule, "err", err)
			// Bump a week ahead as a fallback so we don't hot-loop on it.
			next = now.AddDate(0, 0, 7)
		}
		// Only the replica whose conditional UPDATE wins proceeds to post.
		claimed, err := store.ClaimReminder(ctx, r.ID, r.NextRun, next)
		if err != nil {
			log.Error("claim reminder", "id", r.ID, "err", err)
			continue
		}
		if !claimed {
			continue // another replica already claimed and will post it
		}

		channelID := r.ChannelID
		// Prefer the campaign's configured notes channel, falling back to the
		// guild's notes channel, and finally to the reminder's own channel.
		if ch, rerr := store.ResolveNotesChannel(ctx, r.GuildID, r.CampaignID); rerr == nil && ch != "" {
			channelID = ch
		}

		msg := "🎲 **Session reminder!** Your next game is coming up. See you at the table!"
		if camp, cerr := store.GetCampaign(ctx, r.CampaignID); cerr == nil && camp != nil {
			msg = fmt.Sprintf("🎲 **%s** — session reminder! Your next game is coming up. See you at the table!", camp.Name)
		}
		if postFn != nil {
			if perr := postFn(channelID, msg); perr != nil {
				log.Error("post reminder", "channel", channelID, "err", perr)
			}
		}

		// Enqueue one idempotent "Previously On…" digest (with episode title
		// card art) when the campaign has at least one completed session.
		if q != nil && strings.TrimSpace(channelID) != "" {
			sessions, serr := store.ListSessionsByStatusForCampaign(ctx, r.CampaignID, "complete", 1)
			if serr != nil {
				log.Warn("reminder previously-on: check completed sessions failed",
					"campaign", r.CampaignID, "err", serr)
				continue
			}
			if len(sessions) == 0 {
				continue
			}
			idemKey := previouslyOnScheduleKey(r.CampaignID, r.NextRun)
			payload := queue.PreviouslyOnPayload{
				GuildID:        r.GuildID,
				CampaignID:     r.CampaignID.String(),
				ChannelID:      channelID,
				IncludeArt:     true,
				IdempotencyKey: idemKey,
			}
			if qerr := q.Enqueue(ctx, queue.JobPreviouslyOn, payload); qerr != nil {
				log.Error("reminder previously-on: enqueue job failed",
					"campaign", r.CampaignID, "channel", channelID, "err", qerr)
			} else {
				log.Info("reminder previously-on: enqueued pre-session digest",
					"campaign", r.CampaignID, "channel", channelID, "idempotency_key", idemKey)
			}
		}
	}
}

// previouslyOnScheduleKey derives a deterministic per-campaign, per-session-date
// deduplication key so a scheduled reminder fires at most one "Previously On…"
// digest per scheduled session.
func previouslyOnScheduleKey(campaignID uuid.UUID, scheduledAt time.Time) string {
	return fmt.Sprintf("previously-on:%s:%s", campaignID.String(), scheduledAt.UTC().Format("2006-01-02"))
}

// nextRunFromSchedule parses a stored schedule string ("weekly:<weekday>:<HH:MM>")
// and returns the next occurrence after `from`.
func nextRunFromSchedule(schedule string, from time.Time) (time.Time, error) {
	// Format weekly:<weekday>:<HH:MM> e.g. "weekly:3:18:30"; split into 3 parts
	// so the clock's colon stays intact.
	parts := strings.SplitN(schedule, ":", 3)
	if len(parts) != 3 || parts[0] != "weekly" {
		return time.Time{}, fmt.Errorf("unsupported schedule %q", schedule)
	}
	weekday, err := strconv.Atoi(parts[1])
	if err != nil || weekday < 0 || weekday > 6 {
		return time.Time{}, fmt.Errorf("invalid weekday in schedule %q", schedule)
	}
	return nextWeekly(from, time.Weekday(weekday), parts[2])
}
