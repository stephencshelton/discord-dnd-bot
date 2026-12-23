package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/asyncevents"
	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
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
				Label:        "Workshop Session",
				Mode:         campaignpack.EventModeFormulaScene,
				ClockKey:     "downtime",
				ClockCost:    2,
				MeterCostKey: "downtime_actions",
				MeterCost:    1,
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
	status := "hp **28/32** · 120 gp\nStatuses: fatigued · Downtime Actions: **2/3**"
	embed := buildEventListEmbed("Kyonin", pack, recent, status)
	if embed.Color != colorIndigo {
		t.Errorf("event list color = 0x%x, want 0x%x", embed.Color, colorIndigo)
	}
	assertEmbedWithinDiscordLimits(t, embed)
	if len(embed.Fields) == 0 || embed.Fields[0].Name != "Character Status" || embed.Fields[0].Value != status {
		t.Fatalf("expected Character Status as first embed field, got %+v", embed.Fields)
	}

	var joined strings.Builder
	for _, f := range embed.Fields {
		joined.WriteString(f.Name + "\n" + f.Value + "\n")
	}
	out := joined.String()
	wantTS := fmt.Sprintf("<t:%d:R>", created.Unix())
	for _, want := range []string{"`craft`", "Workshop Session", "cost 2 downtime", "cost 1 downtime_actions", wantTS, "<#998877665544>"} {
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
	embed := buildEventListEmbed("Kyonin", &campaignpack.Pack{Events: events}, recent, "")
	assertEmbedWithinDiscordLimits(t, embed)
}

// TestCheckEventStartAccessEnforcesDMOnly verifies that dm_only events reject
// non-manager players on /event start with an actionable /event invite message,
// while allowing managers and player-access events through.
func TestCheckEventStartAccessEnforcesDMOnly(t *testing.T) {
	dmSpec := campaignpack.EventTypeSpec{
		Label:  "Patron Summons",
		Mode:   campaignpack.EventModePersonaThread,
		Access: campaignpack.EventAccessDMOnly,
	}
	if msg := checkEventStartAccess(dmSpec, false); !strings.Contains(msg, "Patron Summons") || !strings.Contains(msg, "/event invite") {
		t.Errorf("non-DM checkEventStartAccess(dm_only) = %q, want rejection mentioning label and /event invite", msg)
	}
	if msg := checkEventStartAccess(dmSpec, true); msg != "" {
		t.Errorf("DM checkEventStartAccess(dm_only) = %q, want empty (allowed)", msg)
	}

	playerSpec := campaignpack.EventTypeSpec{
		Label: "Workshop",
		Mode:  campaignpack.EventModeFormulaScene,
	}
	if msg := checkEventStartAccess(playerSpec, false); msg != "" {
		t.Errorf("non-DM checkEventStartAccess(player) = %q, want empty (allowed)", msg)
	}
}

// TestValidateEventInviteTargetRejectsBotsAndMissing verifies /event invite
// rejects missing user options, empty IDs, and bot accounts while accepting
// normal player targets.
func TestValidateEventInviteTargetRejectsBotsAndMissing(t *testing.T) {
	if msg := validateEventInviteTarget(userInfo{}, false); msg == "" {
		t.Error("missing user option should be rejected")
	}
	if msg := validateEventInviteTarget(userInfo{ID: "   "}, true); msg == "" {
		t.Error("empty user ID should be rejected")
	}
	if msg := validateEventInviteTarget(userInfo{ID: "12345", DisplayName: "Bot", Bot: true}, true); !strings.Contains(strings.ToLower(msg), "bot") {
		t.Errorf("bot target rejection = %q, want message mentioning bots", msg)
	}
	if msg := validateEventInviteTarget(userInfo{ID: "12345", DisplayName: "Alice", Bot: false}, true); msg != "" {
		t.Errorf("valid player target returned unexpected error: %q", msg)
	}
}

// TestFormatEventStartConfirmationMentionsInvitedPlayer verifies /event invite
// confirmations mention the invited player and link the thread channel.
func TestFormatEventStartConfirmationMentionsInvitedPlayer(t *testing.T) {
	ev := &db.AsyncEvent{ID: uuid.New(), MaxTurns: 5}
	threadSpec := campaignpack.EventTypeSpec{Label: "Patron Summons", Mode: campaignpack.EventModePersonaThread}
	msg := formatEventStartConfirmation(threadSpec, ev, "998877", eventStartTarget{
		userID:      "424242",
		displayName: "Alice",
		invitedByID: "111111",
	})
	for _, want := range []string{"<@424242>", "Patron Summons", "<#998877>", "Invited"} {
		if !strings.Contains(msg, want) {
			t.Errorf("invite persona_thread confirmation missing %q: %s", want, msg)
		}
	}

	formulaSpec := campaignpack.EventTypeSpec{Label: "Solo Trial", Mode: campaignpack.EventModeFormulaScene}
	fmsg := formatEventStartConfirmation(formulaSpec, ev, "998877", eventStartTarget{
		userID:      "424242",
		displayName: "Alice",
		invitedByID: "111111",
	})
	if !strings.Contains(fmsg, "<@424242>") || !strings.Contains(fmsg, "Solo Trial") {
		t.Errorf("invite formula_scene confirmation = %q, want mention and label", fmsg)
	}
}

// TestFormatCostErrorMeterAndNoCharacter verifies actionable user-facing error
// messages when a player lacks sufficient downtime budget or has no linked PC.
func TestFormatCostErrorMeterAndNoCharacter(t *testing.T) {
	spec := campaignpack.EventTypeSpec{
		Label:        "Carouse",
		MeterCostKey: "downtime_actions",
		MeterCost:    1,
	}
	msg := formatCostError(spec, trackers.ErrInsufficientMeter)
	if !strings.Contains(msg, "downtime_actions") || !strings.Contains(msg, "Carouse") {
		t.Errorf("insufficient meter msg = %q, want meter key and label", msg)
	}
	noCharMsg := formatCostError(spec, asyncevents.ErrNoCharacter)
	if !strings.Contains(noCharMsg, "/character add") || !strings.Contains(noCharMsg, "downtime_actions") {
		t.Errorf("no character msg = %q, want /character add guidance", noCharMsg)
	}
}
