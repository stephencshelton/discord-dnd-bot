package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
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

// TestBuildEventListViewHierarchyVisibilityAndSelectMenu verifies /event list
// renders the Character Status -> Active & Recent Events -> Available Downtime
// hierarchy, sorts active events ahead of terminal history, omits raw UUIDs,
// hides dm_only events from non-DMs (showing 🔒 for DMs), and pairs the embed
// with the evlist:inspect select menu (#93).
func TestBuildEventListViewHierarchyVisibilityAndSelectMenu(t *testing.T) {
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
			"patron_summons": {
				Label:  "Patron Summons",
				Mode:   campaignpack.EventModePersonaThread,
				Access: campaignpack.EventAccessDMOnly,
			},
			"carouse": {
				Label:    "Carouse",
				Mode:     campaignpack.EventModePersonaThread,
				MaxTurns: 5,
			},
		},
	}
	createdOld := time.Date(2026, 4, 1, 18, 0, 0, 0, time.UTC)
	createdNew := time.Date(2026, 4, 2, 18, 0, 0, 0, time.UTC)
	completedID := uuid.New()
	activeID := uuid.New()
	recent := []db.AsyncEvent{
		{
			ID:           completedID,
			EventTypeKey: "craft",
			Status:       "completed",
			TurnCount:    1,
			MaxTurns:     1,
			CreatedAt:    createdNew,
		},
		{
			ID:           activeID,
			EventTypeKey: "carouse",
			Status:       "active",
			ThreadID:     "998877665544",
			TurnCount:    2,
			MaxTurns:     5,
			CreatedAt:    createdOld,
		},
	}
	status := "❤️ hp **28/32**\n💰 120 gp · ⏳ Downtime Actions: **2/3**\n⚠️ Statuses: fatigued"

	// Non-DM view: dm_only hidden in both embed and select menu.
	embed, comps := buildEventListView("Kyonin", pack, recent, nil, status, false)
	if embed.Color != colorIndigo {
		t.Errorf("event list color = 0x%x, want 0x%x", embed.Color, colorIndigo)
	}
	if embed.Title != "🎭 Between-Session Events" {
		t.Errorf("event list title = %q, want %q", embed.Title, "🎭 Between-Session Events")
	}
	assertEmbedWithinDiscordLimits(t, embed)
	if len(embed.Fields) != 3 {
		t.Fatalf("expected 3 fields (Character Status, Active & Recent Events, Available Downtime), got %d: %+v", len(embed.Fields), embed.Fields)
	}
	if embed.Fields[0].Name != "Character Status" || embed.Fields[0].Value != status {
		t.Fatalf("field[0] = %+v, want Character Status", embed.Fields[0])
	}
	if embed.Fields[1].Name != "Active & Recent Events" {
		t.Fatalf("field[1].Name = %q, want Active & Recent Events", embed.Fields[1].Name)
	}
	if embed.Fields[2].Name != "Available Downtime" {
		t.Fatalf("field[2].Name = %q, want Available Downtime", embed.Fields[2].Name)
	}

	// Active event must sort ahead of terminal completed event, and raw UUIDs must not appear.
	recentLines := strings.Split(embed.Fields[1].Value, "\n")
	if len(recentLines) != 2 {
		t.Fatalf("expected 2 recent event lines, got %d:\n%s", len(recentLines), embed.Fields[1].Value)
	}
	if !strings.Contains(recentLines[0], "⏳ **Carouse** (`carouse`)") || !strings.Contains(recentLines[0], "turns 2/5") || !strings.Contains(recentLines[0], "<#998877665544>") {
		t.Errorf("active event should appear first with label, turns, and thread link; got: %s", recentLines[0])
	}
	if !strings.Contains(recentLines[1], "✅ **Workshop Session** (`craft`)") || strings.Contains(recentLines[1], "<#") {
		t.Errorf("completed event without thread should omit <#...>; got: %s", recentLines[1])
	}
	if strings.Contains(embed.Fields[1].Value, activeID.String()) || strings.Contains(embed.Fields[1].Value, completedID.String()) {
		t.Errorf("Active & Recent Events must omit raw UUIDs:\n%s", embed.Fields[1].Value)
	}

	// Available Downtime hides dm_only for non-DM and uses concise costs (stripping "_actions").
	avail := embed.Fields[2].Value
	for _, want := range []string{"`carouse` — **Carouse** · 🧵 5 turns · free", "`craft` — **Workshop Session** · 🎲 roll · 2 downtime, 1 downtime"} {
		if !strings.Contains(avail, want) {
			t.Errorf("Available Downtime missing %q:\n%s", want, avail)
		}
	}
	if strings.Contains(avail, "downtime_actions") {
		t.Errorf("Available Downtime should strip noisy _actions suffix:\n%s", avail)
	}
	if strings.Contains(avail, "patron_summons") || strings.Contains(avail, "Patron Summons") {
		t.Errorf("non-DM Available Downtime must hide dm_only event:\n%s", avail)
	}

	// Select menu must have 2 visible options (carouse, craft) and omit patron_summons.
	if len(comps) != 1 {
		t.Fatalf("non-DM components = %d, want 1 action row", len(comps))
	}
	row := comps[0].(discord.ActionRowComponent)
	menu := row.Components[0].(discord.StringSelectMenuComponent)
	if menu.CustomID != eventListInspectCustomID || menu.Placeholder != "Inspect an activity..." {
		t.Errorf("select menu = (%q, %q), want (%q, %q)", menu.CustomID, menu.Placeholder, eventListInspectCustomID, "Inspect an activity...")
	}
	if len(menu.Options) != 2 || menu.Options[0].Value != "carouse" || menu.Options[1].Value != "craft" {
		t.Fatalf("non-DM select options = %+v, want [carouse, craft]", menu.Options)
	}

	// DM view: dm_only event renders in its own "🔒 Invite-Only Events (DM)" field,
	// never mixed into Available Downtime.
	dmEmbed, dmComps := buildEventListView("Kyonin", pack, recent, nil, status, true)
	assertEmbedWithinDiscordLimits(t, dmEmbed)
	if len(dmEmbed.Fields) != 4 {
		t.Fatalf("DM view expected 4 fields, got %d: %+v", len(dmEmbed.Fields), dmEmbed.Fields)
	}
	if strings.Contains(dmEmbed.Fields[2].Value, "patron_summons") {
		t.Errorf("DM Available Downtime must not mix dm_only events:\n%s", dmEmbed.Fields[2].Value)
	}
	if dmEmbed.Fields[3].Name != "🔒 Invite-Only Events (DM)" {
		t.Fatalf("DM field[3].Name = %q, want %q", dmEmbed.Fields[3].Name, "🔒 Invite-Only Events (DM)")
	}
	if !strings.Contains(dmEmbed.Fields[3].Value, "patron_summons") || !strings.Contains(dmEmbed.Fields[3].Value, "Patron Summons") {
		t.Errorf("DM Invite-Only field missing patron_summons:\n%s", dmEmbed.Fields[3].Value)
	}
	dmMenu := dmComps[0].(discord.ActionRowComponent).Components[0].(discord.StringSelectMenuComponent)
	if len(dmMenu.Options) != 3 || dmMenu.Options[2].Value != "patron_summons" {
		t.Fatalf("DM select options = %+v, want 3 including patron_summons", dmMenu.Options)
	}

	// 0 visible activities omits Action Row 1 completely.
	dmOnlyPack := &campaignpack.Pack{
		Events: map[string]campaignpack.EventTypeSpec{
			"secret": {Label: "Secret", Mode: campaignpack.EventModeFormulaScene, Access: campaignpack.EventAccessDMOnly},
		},
	}
	_, zeroComps := buildEventListView("Kyonin", dmOnlyPack, nil, nil, "", false)
	if len(zeroComps) != 0 {
		t.Errorf("expected 0 components when 0 activities visible, got %d", len(zeroComps))
	}

	unk := formatUnknownEventType("missing", pack.Events)
	if !strings.Contains(unk, "`craft`") {
		t.Fatalf("formatUnknownEventType should list available keys, got: %s", unk)
	}
}

// TestBuildEventListViewPendingInvitations verifies /event list surfaces a
// player's pending offered dm_only invitations right under Character Status
// (before Active & Recent Events) and attaches evoffer:accept/decline buttons
// capped at maxEventListOfferButtons (2 offers = 4 buttons) on Action Row 2 (#102).
func TestBuildEventListViewPendingInvitations(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Events: map[string]campaignpack.EventTypeSpec{
			"carouse": {Label: "Carouse", Mode: campaignpack.EventModePersonaThread, MaxTurns: 4},
			"show_a":  {Label: "Odette's Talk Show", Mode: campaignpack.EventModePersonaThread, Access: campaignpack.EventAccessDMOnly},
			"show_b":  {Label: "Shadow Broker Desk", Mode: campaignpack.EventModePersonaThread, Access: campaignpack.EventAccessDMOnly},
			"show_c":  {Label: "Late Night Spotlight", Mode: campaignpack.EventModePersonaThread, Access: campaignpack.EventAccessDMOnly},
		},
	}
	now := time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)
	offers := []db.EventInvite{
		{ID: uuid.New(), EventTypeKey: "show_a", TargetUserID: "p1", HookNote: "Audience loved your boss kill.", Status: db.EventInviteStatusOffered, CreatedAt: now},
		{ID: uuid.New(), EventTypeKey: "show_b", TargetUserID: "p1", Status: db.EventInviteStatusOffered, CreatedAt: now.Add(-time.Hour)},
		{ID: uuid.New(), EventTypeKey: "show_c", TargetUserID: "p1", HookNote: "Bonus third offer.", Status: db.EventInviteStatusOffered, CreatedAt: now.Add(-2 * time.Hour)},
	}

	embed, comps := buildEventListView("Kyonin", pack, nil, offers, "❤️ Health **10/10**", false)
	assertEmbedWithinDiscordLimits(t, embed)
	if len(embed.Fields) != 4 {
		t.Fatalf("expected 4 fields (Character Status, Pending Invitations, Active & Recent Events, Available Downtime), got %d: %+v", len(embed.Fields), embed.Fields)
	}
	if embed.Fields[0].Name != "Character Status" {
		t.Errorf("field[0].Name = %q, want Character Status", embed.Fields[0].Name)
	}
	if embed.Fields[1].Name != "📬 Pending Invitations" {
		t.Fatalf("field[1].Name = %q, want 📬 Pending Invitations", embed.Fields[1].Name)
	}
	if embed.Fields[2].Name != "Active & Recent Events" {
		t.Errorf("field[2].Name = %q, want Active & Recent Events", embed.Fields[2].Name)
	}
	for _, want := range []string{
		"• ✨ **Odette's Talk Show**",
		"*Audience loved your boss kill.*",
		fmt.Sprintf("<t:%d:R>", now.Unix()),
		"• ✨ **Shadow Broker Desk**",
		"• ✨ **Late Night Spotlight**",
	} {
		if !strings.Contains(embed.Fields[1].Value, want) {
			t.Errorf("Pending Invitations field missing %q:\n%s", want, embed.Fields[1].Value)
		}
	}

	// Row 1 = Inspect select menu, Row 2 = Accept/Decline buttons for up to 2 offers (4 buttons <= 5).
	if len(comps) != 2 {
		t.Fatalf("expected 2 action rows (select menu + offer buttons), got %d", len(comps))
	}
	row2, ok := comps[1].(discord.ActionRowComponent)
	if !ok {
		t.Fatalf("row 2 is %T, want ActionRowComponent", comps[1])
	}
	if len(row2.Components) != maxEventListOfferButtons*2 {
		t.Fatalf("row 2 button count = %d, want %d", len(row2.Components), maxEventListOfferButtons*2)
	}
	btn0 := row2.Components[0].(discord.ButtonComponent)
	btn1 := row2.Components[1].(discord.ButtonComponent)
	btn2 := row2.Components[2].(discord.ButtonComponent)
	btn3 := row2.Components[3].(discord.ButtonComponent)
	if btn0.CustomID != "evoffer:accept:"+offers[0].ID.String() || !strings.Contains(btn0.Label, "Odette's Talk Show") {
		t.Errorf("btn0 = (%q, %q)", btn0.Label, btn0.CustomID)
	}
	if btn1.CustomID != "evoffer:decline:"+offers[0].ID.String() {
		t.Errorf("btn1 customID = %q", btn1.CustomID)
	}
	if btn2.CustomID != "evoffer:accept:"+offers[1].ID.String() || btn3.CustomID != "evoffer:decline:"+offers[1].ID.String() {
		t.Errorf("offer 2 button IDs = (%q, %q)", btn2.CustomID, btn3.CustomID)
	}
}

// TestBuildEventListEmbedBoundsLargeLists guards that many configured event
// types and recent events stay within Discord's 25-field, 1024-char field,
// 25-option select menu, and 6000-char aggregate embed limits.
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
	embed, comps := buildEventListView("Kyonin", &campaignpack.Pack{Events: events}, recent, nil, "", false)
	assertEmbedWithinDiscordLimits(t, embed)
	if len(comps) != 1 {
		t.Fatalf("expected 1 select action row, got %d", len(comps))
	}
	menu := comps[0].(discord.ActionRowComponent).Components[0].(discord.StringSelectMenuComponent)
	if len(menu.Options) != maxDiscordSelectOptions {
		t.Errorf("select options = %d, want capped at %d", len(menu.Options), maxDiscordSelectOptions)
	}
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

// TestParseEventInviteButtonCustomID verifies strict parsing of
// evinv:<dispatch|reject>:<uuid> button IDs so malformed or unrelated IDs are
// ignored safely.
func TestParseEventInviteButtonCustomID(t *testing.T) {
	id := uuid.New()
	verb, gotID, ok := parseEventInviteButtonCustomID("evinv:dispatch:" + id.String())
	if !ok || verb != "dispatch" || gotID != id {
		t.Fatalf("parse dispatch = (%q, %v, %v), want (dispatch, %v, true)", verb, gotID, ok, id)
	}
	verb, gotID, ok = parseEventInviteButtonCustomID("evinv:reject:" + id.String())
	if !ok || verb != "reject" || gotID != id {
		t.Fatalf("parse reject = (%q, %v, %v), want (reject, %v, true)", verb, gotID, ok, id)
	}
	for _, bad := range []string{"", "evinv:unknown:" + id.String(), "evinv:dispatch:not-a-uuid", "ev:resolve:" + id.String()} {
		if _, _, ok := parseEventInviteButtonCustomID(bad); ok {
			t.Errorf("parseEventInviteButtonCustomID(%q) = true, want false", bad)
		}
	}
}

// TestBuildEventInviteReviewViewBoundsAndControls verifies the DM invite review
// card renders empty and populated states cleanly, stays within Discord's
// 5-action-row and embed limits, and emits valid Dispatch/Reject button IDs.
func TestBuildEventInviteReviewViewBoundsAndControls(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Events: map[string]campaignpack.EventTypeSpec{
			"patron_summons": {
				Label:        "Patron Summons",
				Description:  "A private audience with your patron in the velvet parlor where favors and debts are weighed.",
				Mode:         campaignpack.EventModePersonaThread,
				Access:       campaignpack.EventAccessDMOnly,
				InviteWeight: 2,
			},
		},
	}

	// Empty state returns zero components and an "All caught up" description.
	emptyEmbed, emptyComps := buildEventInviteReviewView("Kyonin", pack, nil, "❌ Rejected invite.")
	assertEmbedWithinDiscordLimits(t, emptyEmbed)
	if len(emptyComps) != 0 {
		t.Fatalf("empty review view components = %d, want 0", len(emptyComps))
	}
	if !strings.Contains(emptyEmbed.Description, "All caught up") {
		t.Errorf("empty review description missing caught-up message: %q", emptyEmbed.Description)
	}

	// 6 pending invites must be capped at maxPendingInvitesDisplayed (4) rows.
	now := time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)
	pending := make([]db.EventInvite, 6)
	for i := range pending {
		pending[i] = db.EventInvite{
			ID:            uuid.New(),
			EventTypeKey:  "patron_summons",
			TargetUserID:  fmt.Sprintf("1000%d", i),
			CharacterName: fmt.Sprintf("Hero %d %s", i+1, strings.Repeat("x", 60)),
			HookNote:      "Negotiated with the harbor guildmaster.",
			Status:        db.EventInviteStatusPending,
			CreatedAt:     now,
		}
	}

	embed, comps := buildEventInviteReviewView("Kyonin", pack, pending, "🎲 Rolled 6 new invite suggestion(s).")
	assertEmbedWithinDiscordLimits(t, embed)
	if len(comps) != maxPendingInvitesDisplayed {
		t.Fatalf("review view action rows = %d, want %d", len(comps), maxPendingInvitesDisplayed)
	}
	if !strings.Contains(embed.Description, "Showing **4** of **6**") {
		t.Errorf("review description should note capped count, got: %q", embed.Description)
	}
	// Each invite field must surface both the event's 1-line premise and the
	// session hook note (#102) without repeating the raw event key (#112).
	if len(embed.Fields) == 0 || !strings.Contains(embed.Fields[0].Value, "*A private audience with your patron") || !strings.Contains(embed.Fields[0].Value, "> Negotiated with the harbor guildmaster.") {
		t.Errorf("invite review field should show both event description premise and hook note, got:\n%s", embed.Fields[0].Value)
	}
	if strings.Contains(embed.Fields[0].Value, "Event: `patron_summons`") {
		t.Errorf("invite review field should not repeat raw Event key when field title has label, got:\n%s", embed.Fields[0].Value)
	}
	for i, comp := range comps {
		row, ok := comp.(discord.ActionRowComponent)
		if !ok {
			t.Fatalf("component[%d] is %T, want ActionRowComponent", i, comp)
		}
		if len(row.Components) != 2 {
			t.Fatalf("row[%d] button count = %d, want 2 (Dispatch + Reject)", i, len(row.Components))
		}
		btnDispatch := row.Components[0].(discord.ButtonComponent)
		btnReject := row.Components[1].(discord.ButtonComponent)
		if len([]rune(btnDispatch.Label)) > maxInviteButtonLabelRunes {
			t.Errorf("dispatch button label exceeds %d runes: %q", maxInviteButtonLabelRunes, btnDispatch.Label)
		}
		if verb, id, ok := parseEventInviteButtonCustomID(btnDispatch.CustomID); !ok || verb != "dispatch" || id != pending[i].ID {
			t.Errorf("row[%d] dispatch custom ID = %q, want dispatch:%s", i, btnDispatch.CustomID, pending[i].ID)
		}
		if verb, id, ok := parseEventInviteButtonCustomID(btnReject.CustomID); !ok || verb != "reject" || id != pending[i].ID {
			t.Errorf("row[%d] reject custom ID = %q, want reject:%s", i, btnReject.CustomID, pending[i].ID)
		}
	}
}

// TestEventRollInvitesRegisteredInCommandSpecs verifies /event roll-invites
// with its optional boolean reroll parameter is registered in allCommandSpecs.
func TestEventRollInvitesRegisteredInCommandSpecs(t *testing.T) {
	for _, sp := range allCommandSpecs() {
		if sp.def.Name != "event" {
			continue
		}
		for _, opt := range sp.def.Options {
			sub, ok := opt.(discord.ApplicationCommandOptionSubCommand)
			if !ok || sub.Name != "roll-invites" {
				continue
			}
			for _, subOpt := range sub.Options {
				if bOpt, ok := subOpt.(discord.ApplicationCommandOptionBool); ok && bOpt.Name == "reroll" {
					return
				}
			}
			t.Fatal("/event roll-invites missing boolean option 'reroll'")
		}
		t.Fatal("/event missing subcommand 'roll-invites'")
	}
	t.Fatal("command 'event' not found in allCommandSpecs")
}

// TestInviteBelongsToGuildRejectsCrossGuildAndDM verifies cross-guild ownership
// enforcement so a manager in Guild A cannot dispatch, reject, or view Guild B's
// pending event invites.
func TestInviteBelongsToGuildRejectsCrossGuildAndDM(t *testing.T) {
	campA := &db.Campaign{ID: uuid.New(), GuildID: "guild-a"}
	if !inviteBelongsToGuild(campA, "guild-a") {
		t.Error("matching guild should be allowed")
	}
	if inviteBelongsToGuild(campA, "guild-b") {
		t.Error("mismatched guild must be rejected")
	}
	if inviteBelongsToGuild(campA, "") || inviteBelongsToGuild(campA, "   ") {
		t.Error("empty/DM guild must be rejected")
	}
	if inviteBelongsToGuild(nil, "guild-a") {
		t.Error("nil campaign must be rejected")
	}
}

// TestInviteDispatchIdempotencyKeyDistinctPerAttempt verifies that retrying
// Dispatch on the same invite after a reverted failure uses a distinct
// per-interaction idempotency key so CreateAsyncEvent does not collide with an
// earlier cancelled attempt.
func TestInviteDispatchIdempotencyKeyDistinctPerAttempt(t *testing.T) {
	invID := uuid.New()
	k1 := inviteDispatchIdempotencyKey(invID, "111111111")
	k2 := inviteDispatchIdempotencyKey(invID, "222222222")
	if k1 == k2 {
		t.Fatalf("distinct dispatch attempts produced identical key %q", k1)
	}
	if k1 != inviteDispatchIdempotencyKey(invID, "111111111") {
		t.Fatalf("same invite + interaction should produce deterministic key, got %q", k1)
	}
	if !strings.HasPrefix(k1, "invite:"+invID.String()+":") {
		t.Errorf("key %q missing expected invite:<uuid>: prefix", k1)
	}
}

// TestBuildEventDetailEmbedAndBackRow verifies the Event Detail View used by
// both the /event list Inspect select menu and /event info type:<key> renders
// title (with 🔒 for dm_only), persona host/color, costs, formula, stakes, and
// footer within Discord embed limits.
func TestBuildEventDetailEmbedAndBackRow(t *testing.T) {
	pack := &campaignpack.Pack{
		Version: campaignpack.SupportedVersion,
		Personas: map[string]campaignpack.Persona{
			"broker": {Name: "The Gilded Broker", Color: 0x3b82f6},
		},
		Formulas: map[string]string{
			"street_dc": "12 + level",
		},
	}
	spec := campaignpack.EventTypeSpec{
		Label:        "Back-Alley Audience",
		Description:  "Meet the syndicate broker under lantern-light.",
		Mode:         campaignpack.EventModePersonaThread,
		Access:       campaignpack.EventAccessDMOnly,
		PersonaKey:   "broker",
		MeterCostKey: "downtime_actions",
		MeterCost:    1,
		CurrencyKey:  "gp",
		CurrencyCost: 25,
		FormulaKey:   "street_dc",
		StatKey:      "cha",
		MaxTurns:     4,
		SuccessOutcome: &campaignpack.EventOutcomeSpec{
			LedgerSummary: "Secured harbor pass",
			CurrencyKey:   "gp",
			CurrencyDelta: 50,
		},
		FailureOutcome: &campaignpack.EventOutcomeSpec{
			LedgerSummary: "Rumor spreads on the docks",
			ApplyStatus:   "Watched",
		},
	}

	embed := buildEventDetailEmbed("Kyonin", pack, "back_alley", spec)
	assertEmbedWithinDiscordLimits(t, embed)
	if embed.Title != "🎭 Back-Alley Audience 🔒" {
		t.Errorf("detail title = %q, want %q", embed.Title, "🎭 Back-Alley Audience 🔒")
	}
	if embed.Color != 0x3b82f6 {
		t.Errorf("detail color = 0x%x, want persona color 0x3b82f6", embed.Color)
	}
	if embed.Description != spec.Description {
		t.Errorf("detail description = %q, want %q", embed.Description, spec.Description)
	}
	if embed.Footer == nil || embed.Footer.Text != "Key: back_alley · Kyonin" {
		t.Errorf("detail footer = %+v, want %q", embed.Footer, "Key: back_alley · Kyonin")
	}

	var joined strings.Builder
	for _, f := range embed.Fields {
		joined.WriteString(f.Name + ":" + f.Value + "\n")
	}
	out := joined.String()
	for _, want := range []string{
		"Mode:🧵 Persona Thread (4 turns)",
		"Host:The Gilded Broker",
		"Costs:1 downtime_actions, 25 gp",
		"Formula:`street_dc` (`12 + level`) · stat `cha`",
		"✅ On Success:Secured harbor pass · +50 gp",
		"❌ On Failure:Rumor spreads on the docks · Applies: `Watched`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("detail embed missing %q:\n%s", want, out)
		}
	}

	backRow := eventListBackActionRow()
	if len(backRow) != 1 {
		t.Fatalf("backRow len = %d, want 1", len(backRow))
	}
	btn := backRow[0].(discord.ActionRowComponent).Components[0].(discord.ButtonComponent)
	if btn.CustomID != eventListBackCustomID || btn.Label != "⬅️ Back to List" {
		t.Errorf("back button = (%q, %q), want (%q, %q)", btn.CustomID, btn.Label, eventListBackCustomID, "⬅️ Back to List")
	}
}

// TestEventInfoRegisteredInCommandSpecs verifies /event info with required
// autocomplete string option 'type' is registered in allCommandSpecs.
func TestEventInfoRegisteredInCommandSpecs(t *testing.T) {
	for _, sp := range allCommandSpecs() {
		if sp.def.Name != "event" {
			continue
		}
		for _, opt := range sp.def.Options {
			sub, ok := opt.(discord.ApplicationCommandOptionSubCommand)
			if !ok || sub.Name != "info" {
				continue
			}
			for _, subOpt := range sub.Options {
				if sOpt, ok := subOpt.(discord.ApplicationCommandOptionString); ok && sOpt.Name == "type" {
					if !sOpt.Required || !sOpt.Autocomplete {
						t.Fatalf("/event info type: Required=%v Autocomplete=%v, want true/true", sOpt.Required, sOpt.Autocomplete)
					}
					return
				}
			}
			t.Fatal("/event info missing string option 'type'")
		}
		t.Fatal("/event missing subcommand 'info'")
	}
	t.Fatal("command 'event' not found in allCommandSpecs")
}

// TestParseEventOfferButtonCustomIDAndPlayerOwnership verifies strict parsing
// of evoffer:<accept|decline>:<uuid> custom IDs and target-player ownership
// enforcement so bystanders cannot accept or decline another player's offer.
func TestParseEventOfferButtonCustomIDAndPlayerOwnership(t *testing.T) {
	id := uuid.New()
	verb, gotID, ok := parseEventOfferButtonCustomID("evoffer:accept:" + id.String())
	if !ok || verb != "accept" || gotID != id {
		t.Fatalf("parse accept = (%q, %v, %v), want (accept, %v, true)", verb, gotID, ok, id)
	}
	verb, gotID, ok = parseEventOfferButtonCustomID("evoffer:decline:" + id.String())
	if !ok || verb != "decline" || gotID != id {
		t.Fatalf("parse decline = (%q, %v, %v), want (decline, %v, true)", verb, gotID, ok, id)
	}
	for _, bad := range []string{"", "evoffer:reject:" + id.String(), "evoffer:accept:not-a-uuid", "evinv:dispatch:" + id.String()} {
		if _, _, ok := parseEventOfferButtonCustomID(bad); ok {
			t.Errorf("parseEventOfferButtonCustomID(%q) = true, want false", bad)
		}
	}

	inv := &db.EventInvite{ID: id, TargetUserID: "player-42"}
	if !inviteBelongsToPlayer(inv, "player-42") {
		t.Error("target player should be allowed")
	}
	if inviteBelongsToPlayer(inv, "other-99") {
		t.Error("non-target player must be rejected")
	}
	if inviteBelongsToPlayer(inv, "") || inviteBelongsToPlayer(nil, "player-42") {
		t.Error("empty user or nil invite must be rejected")
	}
}

// TestBuildEventOfferMessageAndTransitions verifies the player-facing Show
// Offer Card pings outside the embed, applies persona color (or amber fallback),
// renders Accept/Decline buttons, and formats accepted (green) and declined
// (slate) in-place card updates within Discord limits.
func TestBuildEventOfferMessageAndTransitions(t *testing.T) {
	invID := uuid.New()
	inv := db.EventInvite{
		ID:           invID,
		EventTypeKey: "patron_summons",
		TargetUserID: "555001",
		HookNote:     "A wax-sealed raven arrives at dawn.",
	}
	pack := &campaignpack.Pack{
		Personas: map[string]campaignpack.Persona{
			"patron": {Name: "Lady Vesper", Color: 0x9333ea},
		},
	}
	spec := campaignpack.EventTypeSpec{
		Label:       "Patron Summons",
		Description: "Answer the summons in the private parlor.",
		Mode:        campaignpack.EventModePersonaThread,
		Access:      campaignpack.EventAccessDMOnly,
		PersonaKey:  "patron",
		MaxTurns:    5,
		SuccessOutcome: &campaignpack.EventOutcomeSpec{
			LedgerSummary: "Gained patron favor",
		},
	}

	content, embed, comps := buildEventOfferMessage(pack, inv, spec, "GameMaster")
	assertEmbedWithinDiscordLimits(t, embed)
	if content != "🎬 <@555001> — You've been invited to **Patron Summons**!" {
		t.Errorf("offer content = %q", content)
	}
	if embed.Color != 0x9333ea {
		t.Errorf("offer color = 0x%x, want persona color 0x9333ea", embed.Color)
	}
	if embed.Author == nil || embed.Author.Name != "🎭 Hosted by Lady Vesper" {
		t.Errorf("offer author = %+v, want Hosted by Lady Vesper", embed.Author)
	}
	if embed.Title != "✨ Invitation: Patron Summons" {
		t.Errorf("offer title = %q", embed.Title)
	}
	if !strings.Contains(embed.Description, "> A wax-sealed raven arrives at dawn.") || !strings.Contains(embed.Description, spec.Description) {
		t.Errorf("offer description = %q, want hook quote + spec description", embed.Description)
	}
	if embed.Footer == nil || embed.Footer.Text != "Invited by GameMaster · Single-use offer" {
		t.Errorf("offer footer = %+v", embed.Footer)
	}
	if len(comps) != 1 {
		t.Fatalf("offer components = %d, want 1 row", len(comps))
	}
	row := comps[0].(discord.ActionRowComponent)
	if len(row.Components) != 2 {
		t.Fatalf("offer row buttons = %d, want 2", len(row.Components))
	}
	accBtn := row.Components[0].(discord.ButtonComponent)
	decBtn := row.Components[1].(discord.ButtonComponent)
	if accBtn.CustomID != "evoffer:accept:"+invID.String() || decBtn.CustomID != "evoffer:decline:"+invID.String() {
		t.Errorf("offer button IDs = (%q, %q)", accBtn.CustomID, decBtn.CustomID)
	}

	// Fallback amber color when persona has no color.
	_, amberEmbed, _ := buildEventOfferMessage(&campaignpack.Pack{}, inv, campaignpack.EventTypeSpec{
		Label: "Quick Summons",
		Mode:  campaignpack.EventModeFormulaScene,
	}, "DM")
	if amberEmbed.Color != colorAmber {
		t.Errorf("fallback offer color = 0x%x, want colorAmber 0x%x", amberEmbed.Color, colorAmber)
	}

	// Accepted card (persona_thread -> thread opened, green).
	accEmbed := buildEventOfferAcceptedEmbed(pack, inv, spec, &db.AsyncEvent{ThreadID: "777888"}, "111222")
	assertEmbedWithinDiscordLimits(t, accEmbed)
	if accEmbed.Color != colorGreen || accEmbed.Title != "✅ Accepted: Patron Summons" || !strings.Contains(accEmbed.Description, "🧵 Thread opened: <#777888>") {
		t.Errorf("accepted thread embed = %+v", accEmbed)
	}

	// Accepted card (formula_scene -> resolving now, green).
	formulaSpec := campaignpack.EventTypeSpec{Label: "Solo Trial", Mode: campaignpack.EventModeFormulaScene}
	accFormula := buildEventOfferAcceptedEmbed(pack, inv, formulaSpec, nil, "")
	if accFormula.Color != colorGreen || !strings.Contains(accFormula.Description, "🎲 Resolving now...") {
		t.Errorf("accepted formula embed = %+v", accFormula)
	}

	// Declined card (slate 0x64748b).
	decEmbed := buildEventOfferDeclinedEmbed(pack, inv, spec)
	assertEmbedWithinDiscordLimits(t, decEmbed)
	if decEmbed.Color != colorSlate || decEmbed.Title != "❌ Declined: Patron Summons" {
		t.Errorf("declined embed = %+v, want colorSlate and Declined title", decEmbed)
	}
}

// TestEventListAndOfferRoutesRegistered verifies registerDefaultRoutes binds
// the evlist select menu, evlist button, and evoffer button prefixes.
func TestEventListAndOfferRoutesRegistered(t *testing.T) {
	g := &Gateway{router: newEventRouter()}
	g.registerDefaultRoutes()
	if g.router.matchSelectMenu(eventListInspectCustomID) == nil {
		t.Errorf("select menu route %q not registered", eventListInspectCustomID)
	}
	if g.router.matchButton(eventListBackCustomID) == nil {
		t.Errorf("button route %q not registered", eventListBackCustomID)
	}
	if g.router.matchButton("evoffer:accept:"+uuid.New().String()) == nil {
		t.Errorf("button route %q not registered", "evoffer:accept:<uuid>")
	}
}
