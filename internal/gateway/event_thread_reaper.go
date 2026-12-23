package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
)

const (
	// EventThreadReaperInterval is the sweep cadence for the background event
	// thread archiver. Sweeping every 15 minutes keeps the Discord sidebar tidy
	// within ~15m of the 24h window without adding unnecessary DB or REST load.
	EventThreadReaperInterval = 15 * time.Minute

	// eventThreadArchiveAfter is the grace period after an async event reaches
	// a terminal state (completed, cancelled, expired) before the reaper
	// explicitly archives its Discord thread so players have a full day to read
	// the ending while active threads do not clutter the sidebar forever.
	eventThreadArchiveAfter = 24 * time.Hour

	// eventThreadReaperBatchLimit caps how many terminal event threads are
	// archived per sweep to stay well inside Discord's global REST rate limit.
	eventThreadReaperBatchLimit = 25
)

var errInvalidThreadSnowflake = errors.New("invalid Discord thread snowflake")

// eventThreadReaperStore is the minimal persistence surface needed by the
// background event thread reaper. *db.Store satisfies it directly.
type eventThreadReaperStore interface {
	ListArchivableAsyncEventThreads(ctx context.Context, cutoff time.Time, limit int) ([]db.AsyncEvent, error)
	MarkAsyncEventThreadArchived(ctx context.Context, id uuid.UUID) error
}

// eventThreadArchiver abstracts the Discord thread-archive REST call for
// pure-Go unit tests. Threads are only ever archived, never deleted.
type eventThreadArchiver interface {
	ArchiveThread(ctx context.Context, threadID string) error
}

type discordThreadArchiver struct {
	channels rest.Channels
}

func (a discordThreadArchiver) ArchiveThread(_ context.Context, threadID string) error {
	tid, err := snowflake.Parse(strings.TrimSpace(threadID))
	if err != nil {
		return fmt.Errorf("%w %q: %w", errInvalidThreadSnowflake, threadID, err)
	}
	archived := true
	_, err = a.channels.UpdateChannel(tid, discord.GuildThreadUpdate{
		Archived: &archived,
	})
	return err
}

// isThreadAlreadyGoneOrArchived reports whether a Discord REST error means the
// thread is already deleted, archived, locked, or unparseable, so the reaper
// should mark it done rather than retrying forever.
func isThreadAlreadyGoneOrArchived(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errInvalidThreadSnowflake) {
		return true
	}
	var rerr *rest.Error
	if !errors.As(err, &rerr) {
		return false
	}
	if rerr.Response != nil && rerr.Response.StatusCode == http.StatusNotFound {
		return true
	}
	switch rerr.Code {
	case rest.JSONErrorCodeUnknownChannel,
		rest.JSONErrorCodeOperationOnArchivedThread,
		rest.JSONErrorCodeThreadLocked:
		return true
	default:
		return false
	}
}

// RunEventThreadReaperLoop periodically archives Discord threads belonging to
// terminal async events (completed, cancelled, expired) whose updated_at is
// older than 24 hours. Threads are archived — never deleted — so RP history
// remains searchable in Discord's Archived Threads tab (#94).
func RunEventThreadReaperLoop(ctx context.Context, log *slog.Logger, store *db.Store, client *bot.Client, interval time.Duration) {
	if store == nil || client == nil {
		return
	}
	if interval <= 0 {
		interval = EventThreadReaperInterval
	}
	archiver := discordThreadArchiver{channels: client.Rest}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	log.Info("event thread reaper loop started", "interval", interval.String())
	for {
		select {
		case <-ctx.Done():
			log.Info("event thread reaper loop stopped")
			return
		case <-ticker.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						metrics.PanicsRecovered.WithLabelValues("goroutine").Inc()
						log.Error("event thread reaper panicked; recovered",
							"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
					}
				}()
				reapExpiredEventThreads(ctx, log, store, archiver, time.Now().UTC())
			}()
		}
	}
}

func reapExpiredEventThreads(
	ctx context.Context,
	log *slog.Logger,
	store eventThreadReaperStore,
	archiver eventThreadArchiver,
	now time.Time,
) {
	if log == nil {
		log = slog.Default()
	}
	cutoff := now.Add(-eventThreadArchiveAfter)
	events, err := store.ListArchivableAsyncEventThreads(ctx, cutoff, eventThreadReaperBatchLimit)
	if err != nil {
		log.Error("event thread reaper: list archivable threads", "err", err)
		return
	}
	for _, ev := range events {
		if ctx.Err() != nil {
			return
		}
		err := archiver.ArchiveThread(ctx, ev.ThreadID)
		if err != nil && !isThreadAlreadyGoneOrArchived(err) {
			log.Warn("event thread reaper: archive thread failed; will retry",
				"event_id", ev.ID, "thread_id", ev.ThreadID, "err", err)
			continue
		}
		if err != nil {
			log.Info("event thread reaper: thread already gone or archived; marking complete",
				"event_id", ev.ID, "thread_id", ev.ThreadID, "err", err)
		}
		if merr := store.MarkAsyncEventThreadArchived(ctx, ev.ID); merr != nil {
			log.Error("event thread reaper: mark thread archived failed",
				"event_id", ev.ID, "thread_id", ev.ThreadID, "err", merr)
		}
	}
}
