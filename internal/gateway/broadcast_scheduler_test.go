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

type fakeBroadcastSchedulerStore struct {
	claimed   []db.BroadcastSchedule
	campaigns map[uuid.UUID]*db.Campaign
}

func (f *fakeBroadcastSchedulerStore) ClaimDueBroadcasts(_ context.Context, _ time.Time, _ int) ([]db.BroadcastSchedule, error) {
	out := f.claimed
	f.claimed = nil // second poll sees empty — simulates FOR UPDATE SKIP LOCKED claim advancing next_run_at
	return out, nil
}

func (f *fakeBroadcastSchedulerStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	c, ok := f.campaigns[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	return c, nil
}

type fakeBroadcastEnqueuer struct {
	jobs []struct {
		jobType queue.JobType
		payload queue.GenerateBroadcastPayload
	}
}

func (f *fakeBroadcastEnqueuer) Enqueue(_ context.Context, jobType queue.JobType, payload any) error {
	p, _ := payload.(queue.GenerateBroadcastPayload)
	f.jobs = append(f.jobs, struct {
		jobType queue.JobType
		payload queue.GenerateBroadcastPayload
	}{jobType: jobType, payload: p})
	return nil
}

// TestTickDueBroadcastsEnqueuesClaimedOnce verifies the broadcast scheduler
// enqueues one JobGenerateBroadcast per claimed schedule with the allocated
// window key and configured broadcast_channel_id, and does not double-enqueue
// on subsequent ticks.
func TestTickDueBroadcastsEnqueuesClaimedOnce(t *testing.T) {
	campID := uuid.New()
	store := &fakeBroadcastSchedulerStore{
		claimed: []db.BroadcastSchedule{
			{CampaignID: campID, IntervalHours: 168, LastWindowEpoch: 4},
		},
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {
				ID:      campID,
				GuildID: "guild-1",
				Name:    "Camp",
				Config:  json.RawMessage(`{"version":1,"channels":{"broadcast_channel_id":"555123"}}`),
			},
		},
	}
	enq := &fakeBroadcastEnqueuer{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	tickDueBroadcasts(context.Background(), log, store, enq, now)
	tickDueBroadcasts(context.Background(), log, store, enq, now)

	if len(enq.jobs) != 1 {
		t.Fatalf("enqueued jobs = %d, want 1", len(enq.jobs))
	}
	got := enq.jobs[0]
	if got.jobType != queue.JobGenerateBroadcast {
		t.Errorf("jobType = %q, want %q", got.jobType, queue.JobGenerateBroadcast)
	}
	if got.payload.CampaignID != campID.String() || got.payload.GuildID != "guild-1" ||
		got.payload.ChannelID != "555123" || got.payload.WindowKey != "epoch-4" {
		t.Errorf("unexpected payload: %+v", got.payload)
	}
}
