package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/disgoorg/disgo/rest"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

type fakeEventThreadReaperStore struct {
	events    []db.AsyncEvent
	gotCutoff time.Time
	gotLimit  int
	markedIDs []uuid.UUID
	listErr   error
}

func (f *fakeEventThreadReaperStore) ListArchivableAsyncEventThreads(_ context.Context, cutoff time.Time, limit int) ([]db.AsyncEvent, error) {
	f.gotCutoff = cutoff
	f.gotLimit = limit
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.events, nil
}

func (f *fakeEventThreadReaperStore) MarkAsyncEventThreadArchived(_ context.Context, id uuid.UUID) error {
	f.markedIDs = append(f.markedIDs, id)
	return nil
}

type fakeEventThreadArchiver struct {
	errsByThread map[string]error
	archived     []string
}

func (f *fakeEventThreadArchiver) ArchiveThread(_ context.Context, threadID string) error {
	f.archived = append(f.archived, threadID)
	return f.errsByThread[threadID]
}

// TestReapExpiredEventThreads verifies the 24h thread reaper archives eligible
// threads, marks 404/already-archived/locked/invalid threads done so they do
// not retry forever, and leaves transient failures unmarked for retry.
func TestReapExpiredEventThreads(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	evOK := db.AsyncEvent{ID: uuid.New(), ThreadID: "1001", Status: "completed"}
	ev404 := db.AsyncEvent{ID: uuid.New(), ThreadID: "1002", Status: "cancelled"}
	evAlreadyArchived := db.AsyncEvent{ID: uuid.New(), ThreadID: "1003", Status: "expired"}
	evLocked := db.AsyncEvent{ID: uuid.New(), ThreadID: "1004", Status: "completed"}
	evInvalidID := db.AsyncEvent{ID: uuid.New(), ThreadID: "not-a-snowflake", Status: "completed"}
	evTransient := db.AsyncEvent{ID: uuid.New(), ThreadID: "1005", Status: "completed"}

	store := &fakeEventThreadReaperStore{
		events: []db.AsyncEvent{evOK, ev404, evAlreadyArchived, evLocked, evInvalidID, evTransient},
	}
	archiver := &fakeEventThreadArchiver{
		errsByThread: map[string]error{
			"1002":            &rest.Error{Response: &http.Response{StatusCode: http.StatusNotFound}},
			"1003":            &rest.Error{Code: rest.JSONErrorCodeOperationOnArchivedThread},
			"1004":            &rest.Error{Code: rest.JSONErrorCodeThreadLocked},
			"not-a-snowflake": errInvalidThreadSnowflake,
			"1005":            &rest.Error{Response: &http.Response{StatusCode: http.StatusTooManyRequests}},
		},
	}

	reapExpiredEventThreads(context.Background(), slog.Default(), store, archiver, now)

	wantCutoff := now.Add(-eventThreadArchiveAfter)
	if !store.gotCutoff.Equal(wantCutoff) {
		t.Errorf("cutoff = %v, want %v", store.gotCutoff, wantCutoff)
	}
	if store.gotLimit != eventThreadReaperBatchLimit {
		t.Errorf("limit = %d, want %d", store.gotLimit, eventThreadReaperBatchLimit)
	}
	if len(archiver.archived) != 6 {
		t.Fatalf("archived attempts = %d, want 6", len(archiver.archived))
	}

	marked := map[uuid.UUID]bool{}
	for _, id := range store.markedIDs {
		marked[id] = true
	}
	for _, wantMarked := range []uuid.UUID{evOK.ID, ev404.ID, evAlreadyArchived.ID, evLocked.ID, evInvalidID.ID} {
		if !marked[wantMarked] {
			t.Errorf("event %s should have been marked thread_archived=true", wantMarked)
		}
	}
	if marked[evTransient.ID] {
		t.Errorf("event %s with transient 429 error must NOT be marked archived", evTransient.ID)
	}
}

// TestIsThreadAlreadyGoneOrArchived guards exact error classification so
// unknown/archived/locked threads stop retrying while transient errors retry.
func TestIsThreadAlreadyGoneOrArchived(t *testing.T) {
	permanent := []error{
		errInvalidThreadSnowflake,
		&rest.Error{Response: &http.Response{StatusCode: http.StatusNotFound}},
		&rest.Error{Code: rest.JSONErrorCodeUnknownChannel},
		&rest.Error{Code: rest.JSONErrorCodeOperationOnArchivedThread},
		&rest.Error{Code: rest.JSONErrorCodeThreadLocked},
	}
	for _, err := range permanent {
		if !isThreadAlreadyGoneOrArchived(err) {
			t.Errorf("isThreadAlreadyGoneOrArchived(%v) = false, want true", err)
		}
	}

	transient := []error{
		nil,
		errors.New("connection reset"),
		&rest.Error{Response: &http.Response{StatusCode: http.StatusInternalServerError}},
		&rest.Error{Response: &http.Response{StatusCode: http.StatusTooManyRequests}},
	}
	for _, err := range transient {
		if isThreadAlreadyGoneOrArchived(err) {
			t.Errorf("isThreadAlreadyGoneOrArchived(%v) = true, want false", err)
		}
	}
}
