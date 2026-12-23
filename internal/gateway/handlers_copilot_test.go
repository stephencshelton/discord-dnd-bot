package gateway

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

type fakeCopilotGatewayStore struct {
	byID      map[uuid.UUID]*db.CopilotSession
	byChannel map[string]*db.CopilotSession

	resetCalls     []uuid.UUID
	closeCalls     []uuid.UUID
	reserveIdleTTL time.Duration
	autoResetNext  bool
	recordedTurns  []db.CopilotTurn
}

func newFakeCopilotGatewayStore(sess *db.CopilotSession) *fakeCopilotGatewayStore {
	s := &fakeCopilotGatewayStore{
		byID:      make(map[uuid.UUID]*db.CopilotSession),
		byChannel: make(map[string]*db.CopilotSession),
	}
	if sess != nil {
		cp := *sess
		s.byID[cp.ID] = &cp
		if cp.Status == db.CopilotSessionActive {
			s.byChannel[cp.ChannelID] = &cp
		}
	}
	return s
}

func (f *fakeCopilotGatewayStore) GetCopilotSession(_ context.Context, id uuid.UUID) (*db.CopilotSession, error) {
	s, ok := f.byID[id]
	if !ok {
		return nil, db.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (f *fakeCopilotGatewayStore) GetActiveCopilotSessionByChannel(_ context.Context, channelID string) (*db.CopilotSession, error) {
	s, ok := f.byChannel[channelID]
	if !ok || s.Status != db.CopilotSessionActive {
		return nil, db.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (f *fakeCopilotGatewayStore) ResetCopilotContext(_ context.Context, sessionID uuid.UUID) (*db.CopilotSession, error) {
	s, ok := f.byID[sessionID]
	if !ok {
		return nil, db.ErrNotFound
	}
	s.ContextResetSeq = s.TurnSeq
	f.resetCalls = append(f.resetCalls, sessionID)
	cp := *s
	return &cp, nil
}

func (f *fakeCopilotGatewayStore) CloseCopilotSession(_ context.Context, id uuid.UUID) error {
	s, ok := f.byID[id]
	if !ok {
		return db.ErrNotFound
	}
	s.Status = db.CopilotSessionClosed
	delete(f.byChannel, s.ChannelID)
	f.closeCalls = append(f.closeCalls, id)
	return nil
}

func (f *fakeCopilotGatewayStore) ReserveCopilotTurn(_ context.Context, sessionID uuid.UUID, idleTTL time.Duration) (*db.CopilotSession, int, bool, error) {
	s, ok := f.byID[sessionID]
	if !ok {
		return nil, 0, false, db.ErrNotFound
	}
	f.reserveIdleTTL = idleTTL
	s.TurnSeq++
	autoReset := f.autoResetNext
	if autoReset {
		s.ContextResetSeq = s.TurnSeq - 1
	}
	cp := *s
	return &cp, s.TurnSeq, autoReset, nil
}

func (f *fakeCopilotGatewayStore) RecordCopilotTurn(_ context.Context, turn db.CopilotTurn) error {
	f.recordedTurns = append(f.recordedTurns, turn)
	return nil
}

type fakeCopilotEnqueuer struct {
	jobs []struct {
		jobType queue.JobType
		payload queue.CopilotTurnPayload
	}
}

func (f *fakeCopilotEnqueuer) Enqueue(_ context.Context, jobType queue.JobType, payload any) error {
	p := payload.(queue.CopilotTurnPayload)
	f.jobs = append(f.jobs, struct {
		jobType queue.JobType
		payload queue.CopilotTurnPayload
	}{jobType: jobType, payload: p})
	return nil
}

// TestCopilotCommandIsDMCapable verifies /copilot is registered as a DM-capable
// global command so players can launch Player Concierge sessions in DMs.
func TestCopilotCommandIsDMCapable(t *testing.T) {
	dmSet := dmCapableCommands()
	if _, ok := dmSet["copilot"]; !ok {
		t.Fatal("/copilot must be in dmCapableCommands() for DM player concierge mode")
	}
}

// TestParseCopilotButtonCustomID verifies round-trip parsing and rejects
// malformed prefixes, unknown actions, and non-UUID IDs.
func TestParseCopilotButtonCustomID(t *testing.T) {
	id := uuid.New()
	for _, action := range []string{copilotActionReset, copilotActionClose, copilotActionApprove, copilotActionCancel} {
		cid := copilotButtonCustomID(action, id)
		gotAction, gotID, ok := parseCopilotButtonCustomID(cid)
		if !ok || gotAction != action || gotID != id {
			t.Fatalf("parseCopilotButtonCustomID(%q) = (%q, %s, %v), want (%q, %s, true)",
				cid, gotAction, gotID, ok, action, id)
		}
	}
	for _, bad := range []string{"", "copilot:unknown:" + id.String(), "other:reset:" + id.String(), "copilot:reset:not-a-uuid"} {
		if _, _, ok := parseCopilotButtonCustomID(bad); ok {
			t.Errorf("parseCopilotButtonCustomID(%q) succeeded, want false", bad)
		}
	}
}

// TestCopilotResetAndCloseOwnership guards that only the session owner can
// reset or close a session via slash commands or buttons, and that closing in
// a guild returns the thread ID for 1h auto-archive.
func TestCopilotResetAndCloseOwnership(t *testing.T) {
	sessID := uuid.New()
	sess := &db.CopilotSession{
		ID:        sessID,
		GuildID:   "guild-1",
		ChannelID: "thread-42",
		UserID:    "owner-1",
		Role:      db.CopilotRoleDM,
		Status:    db.CopilotSessionActive,
		TurnSeq:   3,
	}
	st := newFakeCopilotGatewayStore(sess)

	// Non-owner reset rejected.
	msg, err := resetCopilotSessionByChannel(context.Background(), st, "thread-42", "intruder-2")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(msg, "Only the user") || len(st.resetCalls) != 0 {
		t.Fatalf("non-owner reset should be rejected; msg=%q resets=%d", msg, len(st.resetCalls))
	}

	// Owner reset succeeds.
	msg, err = resetCopilotSessionByChannel(context.Background(), st, "thread-42", "owner-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(msg, "Context cleared") || len(st.resetCalls) != 1 {
		t.Fatalf("owner reset failed; msg=%q resets=%d", msg, len(st.resetCalls))
	}

	allowGuild1 := func(gid string) bool { return gid == "guild-1" }

	// Wrong channel or wrong guild or disallowed guild rejected without mutating DB.
	msg, archID, err := executeCopilotButtonAction(context.Background(), st, allowGuild1, copilotActionClose, sessID, "owner-1", "other-thread", "guild-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if archID != "" || len(st.closeCalls) != 0 || !strings.Contains(msg, "session channel") {
		t.Fatalf("channel mismatch button close should be rejected; msg=%q arch=%q closes=%d", msg, archID, len(st.closeCalls))
	}

	msg, archID, err = executeCopilotButtonAction(context.Background(), st, allowGuild1, copilotActionClose, sessID, "owner-1", "thread-42", "other-guild")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if archID != "" || len(st.closeCalls) != 0 || !strings.Contains(msg, "session channel") {
		t.Fatalf("guild mismatch button close should be rejected; msg=%q arch=%q closes=%d", msg, archID, len(st.closeCalls))
	}

	msg, archID, err = executeCopilotButtonAction(context.Background(), st, func(string) bool { return false }, copilotActionClose, sessID, "owner-1", "thread-42", "guild-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if archID != "" || len(st.closeCalls) != 0 || !strings.Contains(msg, "not configured") {
		t.Fatalf("disallowed guild button close should be rejected; msg=%q arch=%q closes=%d", msg, archID, len(st.closeCalls))
	}

	// Non-owner button close rejected.
	msg, archID, err = executeCopilotButtonAction(context.Background(), st, allowGuild1, copilotActionClose, sessID, "intruder-2", "thread-42", "guild-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if archID != "" || len(st.closeCalls) != 0 || !strings.Contains(msg, "Only the user") {
		t.Fatalf("non-owner button close should be rejected; msg=%q arch=%q closes=%d", msg, archID, len(st.closeCalls))
	}

	// Owner button close succeeds and schedules thread auto-archive in guild.
	msg, archID, err = executeCopilotButtonAction(context.Background(), st, allowGuild1, copilotActionClose, sessID, "owner-1", "thread-42", "guild-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if archID != "thread-42" || len(st.closeCalls) != 1 || !strings.Contains(msg, "closed") {
		t.Fatalf("owner button close failed; msg=%q arch=%q closes=%d", msg, archID, len(st.closeCalls))
	}

	// Re-clicking button on closed session is a clean no-op.
	msg, archID, err = executeCopilotButtonAction(context.Background(), st, allowGuild1, copilotActionReset, sessID, "owner-1", "thread-42", "guild-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if archID != "" || !strings.Contains(msg, "already closed") {
		t.Fatalf("closed session button click = (%q, %q), want already closed", msg, archID)
	}
}

// TestHandleCopilotMessageCoreRoutingAndBounds verifies incoming message
// handling: non-copilot channels fall through, bots/non-owners/empty messages
// are ignored, owner messages are bounded to MaxUserInputRunes, ReserveCopilotTurn
// uses IdleResetTTL, and JobCopilotTurn is enqueued with AutoReset preserved.
func TestHandleCopilotMessageCoreRoutingAndBounds(t *testing.T) {
	sessID := uuid.New()
	sess := &db.CopilotSession{
		ID:        sessID,
		GuildID:   "guild-1",
		ChannelID: "thread-99",
		UserID:    "player-1",
		Role:      db.CopilotRolePlayer,
		Status:    db.CopilotSessionActive,
		TurnSeq:   0,
	}
	st := newFakeCopilotGatewayStore(sess)
	st.autoResetNext = true
	enq := &fakeCopilotEnqueuer{}
	typingCalls := 0
	sendTyping := func() { typingCalls++ }
	allowAll := func(string) bool { return true }

	// Unrelated channel falls through (handled=false).
	if handled := handleCopilotMessageCore(context.Background(), st, enq, allowAll, sendTyping, "other-ch", "player-1", false, "hi", nil); handled {
		t.Fatal("non-copilot channel should return handled=false")
	}

	// Bot and non-owner messages are claimed (handled=true) without enqueueing.
	if handled := handleCopilotMessageCore(context.Background(), st, enq, allowAll, sendTyping, "thread-99", "player-1", true, "bot msg", nil); !handled {
		t.Fatal("bot message in copilot channel should return handled=true")
	}
	if handled := handleCopilotMessageCore(context.Background(), st, enq, allowAll, sendTyping, "thread-99", "other-user", false, "intruder", nil); !handled {
		t.Fatal("non-owner message in copilot channel should return handled=true")
	}
	if handled := handleCopilotMessageCore(context.Background(), st, enq, allowAll, sendTyping, "thread-99", "player-1", false, "   ", nil); !handled {
		t.Fatal("empty message in copilot channel should return handled=true")
	}
	if len(enq.jobs) != 0 || len(st.recordedTurns) != 0 {
		t.Fatalf("ignored messages should not enqueue or record turns: jobs=%d turns=%d", len(enq.jobs), len(st.recordedTurns))
	}

	// Over-length owner message is capped to MaxUserInputRunes and enqueued.
	longInput := strings.Repeat("x", copilot.MaxUserInputRunes+250)
	if handled := handleCopilotMessageCore(context.Background(), st, enq, allowAll, sendTyping, "thread-99", "player-1", false, longInput, nil); !handled {
		t.Fatal("owner message in copilot channel should return handled=true")
	}
	if st.reserveIdleTTL != copilot.IdleResetTTL {
		t.Errorf("ReserveCopilotTurn idleTTL = %v, want %v", st.reserveIdleTTL, copilot.IdleResetTTL)
	}
	if typingCalls != 1 {
		t.Errorf("typingCalls = %d, want 1", typingCalls)
	}
	if len(st.recordedTurns) != 1 {
		t.Fatalf("recordedTurns = %d, want 1", len(st.recordedTurns))
	}
	if n := utf8.RuneCountInString(st.recordedTurns[0].Content); n != copilot.MaxUserInputRunes {
		t.Errorf("recorded user turn length = %d runes, want %d", n, copilot.MaxUserInputRunes)
	}
	if len(enq.jobs) != 1 {
		t.Fatalf("enqueued jobs = %d, want 1", len(enq.jobs))
	}
	got := enq.jobs[0]
	if got.jobType != queue.JobCopilotTurn {
		t.Errorf("jobType = %q, want %q", got.jobType, queue.JobCopilotTurn)
	}
	if got.payload.SessionID != sessID || got.payload.TurnSeq != 1 || !got.payload.AutoReset {
		t.Errorf("unexpected payload: %+v", got.payload)
	}
}

// TestCopilotWelcomeEmbedAndPersonaFormat guards the welcome embed rendering
// and unknown-persona error message formatting.
func TestCopilotWelcomeEmbedAndPersonaFormat(t *testing.T) {
	dmEmbed := copilotWelcomeEmbed("Sunless Frontier", db.CopilotRoleDM, "")
	if !strings.Contains(dmEmbed.Title, "DM Copilot") {
		t.Errorf("DM welcome title = %q, want DM Copilot", dmEmbed.Title)
	}
	pEmbed := copilotWelcomeEmbed("Sunless Frontier", db.CopilotRolePlayer, "The Broker")
	if !strings.Contains(pEmbed.Title, "The Broker") {
		t.Errorf("Player persona welcome title = %q, want The Broker", pEmbed.Title)
	}
	errMsg := formatUnknownCopilotPersona("ghost", map[string]campaignpack.Persona{
		"broker": {Name: "The Broker"},
		"scribe": {Name: "The Scribe"},
	})
	if !strings.Contains(errMsg, "`broker`, `scribe`") {
		t.Errorf("unknown persona message = %q, want sorted available keys", errMsg)
	}
}

// TestResolveCopilotPersona guards that /copilot start resolves exact keys,
// case-insensitive keys, display names, and autocomplete display labels
// ("Name (key)") to the canonical persona slug key.
func TestResolveCopilotPersona(t *testing.T) {
	personas := map[string]campaignpack.Persona{
		"zev":    {Name: "Zev (Borant PR Agent)"},
		"broker": {Name: "The Broker"},
	}
	for _, input := range []string{"zev", "ZEV", "Zev (Borant PR Agent)", "Zev (Borant PR Agent) (zev)"} {
		key, p, ok := resolveCopilotPersona(input, personas)
		if !ok || key != "zev" || p.Name != "Zev (Borant PR Agent)" {
			t.Errorf("resolveCopilotPersona(%q) = (%q, %q, %v), want (zev, Zev (Borant PR Agent), true)", input, key, p.Name, ok)
		}
	}
	if _, _, ok := resolveCopilotPersona("ghost", personas); ok {
		t.Error("resolveCopilotPersona(ghost) = true, want false")
	}
}
