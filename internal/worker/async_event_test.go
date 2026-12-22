package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

// TestExtractHighlightReel verifies the ## Highlight Reel section is extracted
// cleanly without spilling into subsequent headings.
func TestExtractHighlightReel(t *testing.T) {
	notes := "## Recap\nStuff happened.\n\n## Highlight Reel\n- Grog backflipped.\n- Bob cheered.\n\n## Open Threads\nWhat next?"
	got := extractHighlightReel(notes)
	if !strings.Contains(got, "Grog backflipped.") || strings.Contains(got, "What next?") {
		t.Fatalf("extractHighlightReel = %q", got)
	}
	if empty := extractHighlightReel("## Recap\nNo reel here."); empty != "" {
		t.Fatalf("expected empty reel, got %q", empty)
	}
}

// TestHandleAsyncEventTurnPermanentOnInvalidPayload verifies malformed
// payloads, invalid UUIDs, and non-positive turn numbers are classified as
// queue.Permanent so Redis workers do not retry unrecoverable jobs.
func TestHandleAsyncEventTurnPermanentOnInvalidPayload(t *testing.T) {
	w := newTestWorker()
	cases := []json.RawMessage{
		json.RawMessage(`{invalid`),
		json.RawMessage(`{"event_id":"not-a-uuid","turn_number":1}`),
		json.RawMessage(`{"event_id":"11111111-1111-1111-1111-111111111111","turn_number":0}`),
	}
	for _, raw := range cases {
		err := w.handleAsyncEventTurn(context.Background(), raw)
		if !errors.Is(err, queue.ErrPermanent) {
			t.Errorf("handleAsyncEventTurn(%s) err = %v, want queue.ErrPermanent", string(raw), err)
		}
	}
}

// TestFormatFormulaMechanicalSummaryAndReceipt ensures Discord status lines
// clearly report check totals and approval routing.
func TestFormatFormulaMechanicalSummaryAndReceipt(t *testing.T) {
	s := formatFormulaMechanicalSummary(&asyncevents.FormulaResult{
		FormulaKey: "dc",
		StatKey:    "craft",
		Roll:       15,
		StatBonus:  3,
		Total:      18,
		DC:         14,
		Succeeded:  true,
	})
	if !strings.Contains(s, "Success") || !strings.Contains(s, "18 vs DC 14") {
		t.Fatalf("unexpected mechanical summary: %q", s)
	}
	dmFooter := formatReceiptFooter(&asyncevents.OutcomeReceipt{ApprovalMode: campaignpack.ApprovalModeDMReview})
	if !strings.Contains(dmFooter, "/review-session") {
		t.Fatalf("unexpected dm_review footer: %q", dmFooter)
	}
	autoFooter := formatReceiptFooter(&asyncevents.OutcomeReceipt{ApprovalMode: campaignpack.ApprovalModeAuto})
	if !strings.Contains(autoFooter, "auto-approved") {
		t.Fatalf("unexpected auto footer: %q", autoFooter)
	}
}
