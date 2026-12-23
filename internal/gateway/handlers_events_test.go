package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// TestParseEventButtonCustomID verifies strict parsing of ev:<verb>:<uuid>
// button IDs so malformed or unrelated component IDs are ignored safely.
func TestParseEventButtonCustomID(t *testing.T) {
	id := uuid.New()
	verb, gotID, ok := parseEventButtonCustomID("ev:resolve:" + id.String())
	if !ok || verb != "resolve" || gotID != id {
		t.Fatalf("parse resolve = (%q, %v, %v), want (resolve, %v, true)", verb, gotID, ok, id)
	}
	verb, gotID, ok = parseEventButtonCustomID("ev:cancel:" + id.String())
	if !ok || verb != "cancel" || gotID != id {
		t.Fatalf("parse cancel = (%q, %v, %v), want (cancel, %v, true)", verb, gotID, ok, id)
	}
	for _, bad := range []string{"", "ev:unknown:" + id.String(), "ev:resolve:not-a-uuid", "rev:approve:" + id.String()} {
		if _, _, ok := parseEventButtonCustomID(bad); ok {
			t.Errorf("parseEventButtonCustomID(%q) = true, want false", bad)
		}
	}
}

// TestBuildEventListEmbedAndUnknownType verifies /event list renders an indigo
// embed with configured event types, relative <t:UNIX:R> timestamps, clickable
// <#thread_id> links, and stays strictly within Discord embed limits.
func TestBuildEventListEmbedAndUnknownType(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Events: map[string]campaignpack.EventTypeSpec{
			"craft": {
				Label:     "Workshop Session",
				Mode:      campaignpack.EventModeFormulaScene,
				ClockKey:  "downtime",
				ClockCost: 2,
			},
		},
	}
	created := time.Date(2026, 4, 1, 18, 0, 0, 0, time.UTC)
	recent := []db.AsyncEvent{
		{
			ID:           uuid.New(),
			EventTypeKey: "craft",
			Status:       "completed",
			ThreadID:     "998877665544",
			TurnCount:    1,
			MaxTurns:     1,
			CreatedAt:    created,
		},
	}
	embed := buildEventListEmbed("Kyonin", pack, recent)
	if embed.Color != colorIndigo {
		t.Errorf("event list color = 0x%x, want 0x%x", embed.Color, colorIndigo)
	}
	assertEmbedWithinDiscordLimits(t, embed)

	var joined strings.Builder
	for _, f := range embed.Fields {
		joined.WriteString(f.Name + "\n" + f.Value + "\n")
	}
	out := joined.String()
	wantTS := fmt.Sprintf("<t:%d:R>", created.Unix())
	for _, want := range []string{"`craft`", "Workshop Session", "cost 2 downtime", wantTS, "<#998877665544>"} {
		if !strings.Contains(out, want) {
			t.Errorf("event list embed missing %q:\n%s", want, out)
		}
	}
	unk := formatUnknownEventType("missing", pack.Events)
	if !strings.Contains(unk, "`craft`") {
		t.Fatalf("formatUnknownEventType should list available keys, got: %s", unk)
	}
}

// TestBuildEventListEmbedBoundsLargeLists guards that many configured event
// types and recent events stay within Discord's 25-field, 1024-char field, and
// 6000-char aggregate embed limits.
func TestBuildEventListEmbedBoundsLargeLists(t *testing.T) {
	events := make(map[string]campaignpack.EventTypeSpec, 30)
	for i := 0; i < 30; i++ {
		events[fmt.Sprintf("ev_%02d", i)] = campaignpack.EventTypeSpec{
			Label:       fmt.Sprintf("Event %02d", i),
			Mode:        campaignpack.EventModePersonaThread,
			Description: strings.Repeat("Long downtime description. ", 10),
		}
	}
	recent := make([]db.AsyncEvent, 0, 30)
	for i := 0; i < 30; i++ {
		recent = append(recent, db.AsyncEvent{
			ID:           uuid.New(),
			EventTypeKey: fmt.Sprintf("ev_%02d", i),
			Status:       "active",
			ThreadID:     "1234567890",
			TurnCount:    1,
			MaxTurns:     5,
			CreatedAt:    time.Now().UTC(),
		})
	}
	embed := buildEventListEmbed("Kyonin", &campaignpack.Pack{Events: events}, recent)
	assertEmbedWithinDiscordLimits(t, embed)
}
