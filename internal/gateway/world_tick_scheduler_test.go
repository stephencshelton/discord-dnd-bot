package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

type fakeWorldTickSchedulerStore struct {
	claimed []db.WorldFront
	camps   map[uuid.UUID]*db.Campaign
}

func (f *fakeWorldTickSchedulerStore) ClaimDueWorldFronts(_ context.Context, _ time.Time, _ int) ([]db.WorldFront, error) {
	out := f.claimed
	// Clear claimed after first poll to mirror conditional UPDATE claiming each due slot once.
	f.claimed = nil
	return out, nil
}

func (f *fakeWorldTickSchedulerStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	c, ok := f.camps[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	return c, nil
}

type fakeWorldTickEnqueuer struct {
	jobTypes []queue.JobType
	payloads []queue.WorldTickPayload
}

func (f *fakeWorldTickEnqueuer) Enqueue(_ context.Context, jobType queue.JobType, payload any) error {
	f.jobTypes = append(f.jobTypes, jobType)
	if p, ok := payload.(queue.WorldTickPayload); ok {
		f.payloads = append(f.payloads, p)
	}
	return nil
}

// TestTickDueWorldFrontsEnqueuesClaimedOnce verifies the scheduler claims due
// fronts, resolves broadcast/downtime channels from the campaign pack, enqueues
// JobWorldTick with the allocated TickEpoch, and does not double-enqueue on a
// second poll.
func TestTickDueWorldFrontsEnqueuesClaimedOnce(t *testing.T) {
	campID := uuid.New()
	frontID := uuid.New()
	store := &fakeWorldTickSchedulerStore{
		claimed: []db.WorldFront{
			{
				ID:            frontID,
				CampaignID:    campID,
				Key:           "guild_a",
				Name:          "Guild A",
				LastTickEpoch: 4,
			},
		},
		camps: map[uuid.UUID]*db.Campaign{
			campID: {
				ID:      campID,
				GuildID: "999",
				Name:    "Test Camp",
				Config:  json.RawMessage(`{"channels":{"broadcast_channel_id":"777888999"}}`),
			},
		},
	}
	q := &fakeWorldTickEnqueuer{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	tickDueWorldFronts(context.Background(), log, store, q, time.Now().UTC())
	if len(q.payloads) != 1 {
		t.Fatalf("enqueued count = %d, want 1", len(q.payloads))
	}
	if q.jobTypes[0] != queue.JobWorldTick {
		t.Errorf("jobType = %q, want %q", q.jobTypes[0], queue.JobWorldTick)
	}
	got := q.payloads[0]
	if got.FrontID != frontID.String() || got.CampaignID != campID.String() || got.GuildID != "999" || got.ChannelID != "777888999" || got.TickEpoch != 4 {
		t.Fatalf("unexpected payload: %+v", got)
	}

	// Second poll sees no remaining due fronts.
	tickDueWorldFronts(context.Background(), log, store, q, time.Now().UTC())
	if len(q.payloads) != 1 {
		t.Fatalf("second poll enqueued duplicates: count = %d, want 1", len(q.payloads))
	}
}
