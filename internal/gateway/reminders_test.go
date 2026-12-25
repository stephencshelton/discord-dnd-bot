package gateway

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

type fakeReminderStore struct {
	due          []db.Reminder
	claimOK      bool
	claimedIDs   map[uuid.UUID]bool
	notesChannel map[uuid.UUID]string
	campaigns    map[uuid.UUID]*db.Campaign
	sessions     map[uuid.UUID][]db.Session
}

func (f *fakeReminderStore) DueReminders(_ context.Context, _ time.Time) ([]db.Reminder, error) {
	return append([]db.Reminder(nil), f.due...), nil
}

func (f *fakeReminderStore) ClaimReminder(_ context.Context, id uuid.UUID, _, _ time.Time) (bool, error) {
	if !f.claimOK {
		return false, nil
	}
	if f.claimedIDs == nil {
		f.claimedIDs = make(map[uuid.UUID]bool)
	}
	if f.claimedIDs[id] {
		return false, nil
	}
	f.claimedIDs[id] = true
	return true, nil
}

func (f *fakeReminderStore) ResolveNotesChannel(_ context.Context, _ string, campaignID uuid.UUID) (string, error) {
	return f.notesChannel[campaignID], nil
}

func (f *fakeReminderStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	c, ok := f.campaigns[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	return c, nil
}

func (f *fakeReminderStore) ListSessionsByStatusForCampaign(_ context.Context, campaignID uuid.UUID, _ string, _ int) ([]db.Session, error) {
	return append([]db.Session(nil), f.sessions[campaignID]...), nil
}

type fakeReminderEnqueuer struct {
	jobs []struct {
		jobType queue.JobType
		payload queue.PreviouslyOnPayload
	}
}

func (f *fakeReminderEnqueuer) Enqueue(_ context.Context, jobType queue.JobType, payload any) error {
	p, _ := payload.(queue.PreviouslyOnPayload)
	f.jobs = append(f.jobs, struct {
		jobType queue.JobType
		payload queue.PreviouslyOnPayload
	}{jobType: jobType, payload: p})
	return nil
}

// TestTickRemindersEnqueuesPreviouslyOnWhenCampaignHasSessions verifies that a
// claimed due reminder posts to the resolved notes channel and enqueues one
// idempotent JobPreviouslyOn (IncludeArt: true, date-scoped IdempotencyKey)
// when the campaign has at least one completed session.
func TestTickRemindersEnqueuesPreviouslyOnWhenCampaignHasSessions(t *testing.T) {
	campID := uuid.New()
	remID := uuid.New()
	scheduledAt := time.Date(2026, 4, 12, 18, 0, 0, 0, time.UTC)

	st := &fakeReminderStore{
		due: []db.Reminder{
			{
				ID:         remID,
				CampaignID: campID,
				GuildID:    "guild-1",
				ChannelID:  "chan-fallback",
				Schedule:   "weekly:0:18:00",
				NextRun:    scheduledAt,
			},
		},
		claimOK: true,
		notesChannel: map[uuid.UUID]string{
			campID: "chan-notes",
		},
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {ID: campID, GuildID: "guild-1", Name: "Ashen Crown"},
		},
		sessions: map[uuid.UUID][]db.Session{
			campID: {{ID: uuid.New(), CampaignID: campID, Status: "complete"}},
		},
	}
	enq := &fakeReminderEnqueuer{}
	var posted []struct{ ch, msg string }
	postFn := func(ch, msg string) error {
		posted = append(posted, struct{ ch, msg string }{ch: ch, msg: msg})
		return nil
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	tickRemindersWithDeps(context.Background(), log, st, enq, postFn, scheduledAt.Add(time.Minute))
	// Second tick must not double-post or double-enqueue because ClaimReminder returns false.
	tickRemindersWithDeps(context.Background(), log, st, enq, postFn, scheduledAt.Add(2*time.Minute))

	if len(posted) != 1 {
		t.Fatalf("posted count = %d, want 1", len(posted))
	}
	if posted[0].ch != "chan-notes" {
		t.Errorf("posted channel = %q, want chan-notes", posted[0].ch)
	}
	if len(enq.jobs) != 1 {
		t.Fatalf("enqueued jobs = %d, want 1", len(enq.jobs))
	}
	got := enq.jobs[0]
	if got.jobType != queue.JobPreviouslyOn {
		t.Errorf("jobType = %q, want %q", got.jobType, queue.JobPreviouslyOn)
	}
	wantKey := "previously-on:" + campID.String() + ":2026-04-12"
	if got.payload.GuildID != "guild-1" ||
		got.payload.CampaignID != campID.String() ||
		got.payload.ChannelID != "chan-notes" ||
		got.payload.RequestedBy != "" ||
		!got.payload.IncludeArt ||
		got.payload.IdempotencyKey != wantKey {
		t.Errorf("unexpected previously_on payload: %+v", got.payload)
	}
}

// TestTickRemindersSkipsPreviouslyOnWhenZeroSessions ensures campaigns with no
// completed sessions still receive their reminder message without enqueuing a
// Previously On digest job.
func TestTickRemindersSkipsPreviouslyOnWhenZeroSessions(t *testing.T) {
	campID := uuid.New()
	scheduledAt := time.Date(2026, 4, 12, 18, 0, 0, 0, time.UTC)

	st := &fakeReminderStore{
		due: []db.Reminder{
			{
				ID:         uuid.New(),
				CampaignID: campID,
				GuildID:    "guild-1",
				ChannelID:  "chan-1",
				Schedule:   "weekly:0:18:00",
				NextRun:    scheduledAt,
			},
		},
		claimOK: true,
		campaigns: map[uuid.UUID]*db.Campaign{
			campID: {ID: campID, GuildID: "guild-1", Name: "Session Zero"},
		},
	}
	enq := &fakeReminderEnqueuer{}
	var posted int
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	tickRemindersWithDeps(context.Background(), log, st, enq, func(_, _ string) error {
		posted++
		return nil
	}, scheduledAt.Add(time.Minute))

	if posted != 1 {
		t.Errorf("posted = %d, want 1", posted)
	}
	if len(enq.jobs) != 0 {
		t.Errorf("enqueued jobs = %d, want 0 when campaign has no completed sessions", len(enq.jobs))
	}
}

// TestTickRemindersSkipsUnclaimedReminder verifies that if another gateway
// replica wins ClaimReminder, this replica neither posts nor enqueues.
func TestTickRemindersSkipsUnclaimedReminder(t *testing.T) {
	campID := uuid.New()
	scheduledAt := time.Date(2026, 4, 12, 18, 0, 0, 0, time.UTC)

	st := &fakeReminderStore{
		due: []db.Reminder{
			{ID: uuid.New(), CampaignID: campID, GuildID: "guild-1", ChannelID: "chan-1", Schedule: "weekly:0:18:00", NextRun: scheduledAt},
		},
		claimOK: false,
		sessions: map[uuid.UUID][]db.Session{
			campID: {{ID: uuid.New(), CampaignID: campID, Status: "complete"}},
		},
	}
	enq := &fakeReminderEnqueuer{}
	var posted int
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	tickRemindersWithDeps(context.Background(), log, st, enq, func(_, _ string) error {
		posted++
		return nil
	}, scheduledAt.Add(time.Minute))

	if posted != 0 || len(enq.jobs) != 0 {
		t.Errorf("unclaimed reminder acted: posted=%d enqueued=%d, want 0, 0", posted, len(enq.jobs))
	}
}
