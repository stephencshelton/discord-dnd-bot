package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/config"
	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

type fakeCopilotStore struct {
	session      *db.CopilotSession
	camp         *db.Campaign
	turns        []db.CopilotTurn
	clocks       []trackers.Clock
	pcs          []db.PlayerCharacter
	vttActors    []vtt.ActorWithLink
	bridgeTokens []vtt.BridgeToken

	recordedTurns []db.CopilotTurn
	recordErr     error
}

func (f *fakeCopilotStore) GetCopilotSession(_ context.Context, id uuid.UUID) (*db.CopilotSession, error) {
	if f.session == nil || f.session.ID != id {
		return nil, db.ErrNotFound
	}
	cp := *f.session
	return &cp, nil
}

func (f *fakeCopilotStore) LoadRecentCopilotTurns(_ context.Context, _ uuid.UUID, afterResetSeq, limit int) ([]db.CopilotTurn, error) {
	var out []db.CopilotTurn
	for _, t := range f.turns {
		if t.TurnSeq > afterResetSeq {
			out = append(out, t)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (f *fakeCopilotStore) RecordCopilotTurn(_ context.Context, turn db.CopilotTurn) error {
	if f.recordErr != nil {
		return f.recordErr
	}
	f.recordedTurns = append(f.recordedTurns, turn)
	f.turns = append(f.turns, turn)
	return nil
}

func (f *fakeCopilotStore) GetCampaign(_ context.Context, id uuid.UUID) (*db.Campaign, error) {
	if f.camp == nil || f.camp.ID != id {
		return nil, db.ErrNotFound
	}
	cp := *f.camp
	return &cp, nil
}

func (f *fakeCopilotStore) ListPCs(_ context.Context, _ uuid.UUID) ([]db.PlayerCharacter, error) {
	return f.pcs, nil
}

func (f *fakeCopilotStore) GetCharacterSnapshotByUser(_ context.Context, _ uuid.UUID, _ string) (*vtt.SheetSnapshot, error) {
	return nil, db.ErrNotFound
}

func (f *fakeCopilotStore) ListCharacterSnapshots(_ context.Context, _ uuid.UUID) ([]vtt.SheetSnapshot, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListVTTActorsWithLinks(_ context.Context, _ uuid.UUID) ([]vtt.ActorWithLink, error) {
	return f.vttActors, nil
}

func (f *fakeCopilotStore) ListBridgeTokens(_ context.Context, _ uuid.UUID) ([]vtt.BridgeToken, error) {
	return f.bridgeTokens, nil
}

func (f *fakeCopilotStore) ListPendingOutboxByActor(_ context.Context, _ uuid.UUID, _ string) ([]vtt.Mutation, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListClocks(_ context.Context, _ uuid.UUID, includeDMOnly bool) ([]trackers.Clock, error) {
	var out []trackers.Clock
	for _, c := range f.clocks {
		if !includeDMOnly && c.Visibility == trackers.VisibilityDMOnly {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeCopilotStore) ListCharacterTrackers(_ context.Context, _ uuid.UUID, _ *uuid.UUID) ([]trackers.CharacterTracker, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListClaimableDropsForUser(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.SealedDrop, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListPlayerDropOptIns(_ context.Context, _ uuid.UUID, _ string) ([]db.PlayerDropOptIn, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListOfferedEventInvitesForUser(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.EventInvite, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListPendingEventInvites(_ context.Context, _ uuid.UUID, _ int) ([]db.EventInvite, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListAsyncEvents(_ context.Context, _ uuid.UUID, _ string, _ int) ([]db.AsyncEvent, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListAllWorldEntities(_ context.Context, _ uuid.UUID) ([]db.WorldEntity, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListWorldFronts(_ context.Context, _ uuid.UUID) ([]db.WorldFront, error) {
	return nil, nil
}

func (f *fakeCopilotStore) ListPendingProposalsForCampaign(_ context.Context, _ uuid.UUID) ([]db.StateProposal, error) {
	return nil, nil
}

func (f *fakeCopilotStore) CreateCopilotPlan(_ context.Context, plan db.CopilotPlan) (*db.CopilotPlan, error) {
	if plan.ID == uuid.Nil {
		plan.ID = uuid.New()
	}
	cp := plan
	return &cp, nil
}

type fakeCopilotAI struct {
	calls []struct {
		model     string
		msgs      []litellm.Message
		tools     []litellm.Tool
		maxTokens int
	}
	responses []litellm.ChatResult
}

func (f *fakeCopilotAI) ChatWithTools(_ context.Context, model string, msgs []litellm.Message, tools []litellm.Tool, maxTokens int) (litellm.ChatResult, error) {
	cpMsgs := make([]litellm.Message, len(msgs))
	copy(cpMsgs, msgs)
	cpTools := make([]litellm.Tool, len(tools))
	copy(cpTools, tools)
	f.calls = append(f.calls, struct {
		model     string
		msgs      []litellm.Message
		tools     []litellm.Tool
		maxTokens int
	}{model: model, msgs: cpMsgs, tools: cpTools, maxTokens: maxTokens})

	idx := len(f.calls) - 1
	if idx < len(f.responses) {
		return f.responses[idx], nil
	}
	return litellm.ChatResult{Content: "fallback reply", FinishReason: "stop"}, nil
}

func newCopilotTestWorker() *Worker {
	w := newTestWorker()
	w.cfg.LiteLLM = config.LiteLLMConfig{
		ChatModel:        "chat-default",
		CopilotModel:     "copilot-pro",
		CopilotMaxTokens: 6000,
	}
	return w
}

// TestHandleCopilotTurnToolLoopPreservesMetadataAndExposesProposePlan verifies
// that the tool-calling loop continues on len(ToolCalls) > 0 regardless of
// FinishReason, preserves ExtraContent/ProviderSpecificFields, keeps tool
// messages ephemeral, exposes propose_plan in the live registry, and appends
// the auto-reset footer to the posted message only.
func TestHandleCopilotTurnToolLoopPreservesMetadataAndExposesProposePlan(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{
			ID:         sessID,
			CampaignID: campID,
			GuildID:    "guild-1",
			ChannelID:  "thread-1",
			UserID:     "dm-1",
			Role:       db.CopilotRoleDM,
			Status:     db.CopilotSessionActive,
			TurnSeq:    1,
		},
		camp: &db.Campaign{
			ID:      campID,
			GuildID: "guild-1",
			Name:    "Iron Frontier",
			System:  "D&D 5e",
			Config:  json.RawMessage(`{}`),
		},
		turns: []db.CopilotTurn{
			{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "What clocks are active?"},
		},
		clocks: []trackers.Clock{
			{Key: "heat", Label: "City Heat", CurrentValue: 3, MaxValue: 6, Visibility: trackers.VisibilityDMOnly},
		},
	}

	extra := json.RawMessage(`{"google":{"thought_signature":"sig-xyz"}}`)
	prov := json.RawMessage(`{"trace_id":"t-123"}`)
	ai := &fakeCopilotAI{
		responses: []litellm.ChatResult{
			{
				// Deliberately FinishReason="stop" with ToolCalls non-empty to
				// prove the loop does NOT gate solely on FinishReason=="tool_calls".
				FinishReason: "stop",
				ToolCalls: []litellm.ToolCall{
					{
						ID:                     "call_1",
						Type:                   "function",
						Function:               litellm.ToolCallFunction{Name: "list_clocks_and_meters", Arguments: `{}`},
						ExtraContent:           extra,
						ProviderSpecificFields: prov,
					},
				},
			},
			{
				FinishReason: "stop",
				Content:      "City Heat is currently at 3/6.",
			},
		},
	}

	var posted []string
	postFn := func(channelID, content string, _ []stagedCopilotPlan) error {
		if channelID != "thread-1" {
			t.Errorf("post channelID = %q, want thread-1", channelID)
		}
		posted = append(posted, content)
		return nil
	}

	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID,
		GuildID:   "guild-1",
		ChannelID: "thread-1",
		UserID:    "dm-1",
		TurnSeq:   1,
		AutoReset: true,
	})

	w := newCopilotTestWorker()
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, postFn, raw); err != nil {
		t.Fatalf("handleCopilotTurnWithDeps unexpected error: %v", err)
	}

	if len(ai.calls) != 2 {
		t.Fatalf("ChatWithTools call count = %d, want 2", len(ai.calls))
	}
	if ai.calls[0].model != "copilot-pro" || ai.calls[0].maxTokens != 6000 {
		t.Errorf("call[0] model=%q maxTokens=%d, want copilot-pro/6000", ai.calls[0].model, ai.calls[0].maxTokens)
	}
	hasProposePlan := false
	for _, tool := range ai.calls[0].tools {
		if tool.Function.Name == "propose_plan" {
			hasProposePlan = true
			break
		}
	}
	if !hasProposePlan {
		t.Fatalf("PR 3 runtime must expose propose_plan in ToolsFor")
	}

	// Verify second call carries the echoed assistant ToolCall with opaque metadata
	// and the ephemeral role="tool" message containing the live clock data.
	secondMsgs := ai.calls[1].msgs
	if len(secondMsgs) < 4 {
		t.Fatalf("second call messages = %d, want >= 4", len(secondMsgs))
	}
	assistantCallMsg := secondMsgs[len(secondMsgs)-2]
	toolResultMsg := secondMsgs[len(secondMsgs)-1]
	if assistantCallMsg.Role != "assistant" || len(assistantCallMsg.ToolCalls) != 1 {
		t.Fatalf("unexpected echoed assistant tool-call message: %+v", assistantCallMsg)
	}
	if string(assistantCallMsg.ToolCalls[0].ExtraContent) != string(extra) {
		t.Errorf("ExtraContent = %s, want %s", assistantCallMsg.ToolCalls[0].ExtraContent, extra)
	}
	if string(assistantCallMsg.ToolCalls[0].ProviderSpecificFields) != string(prov) {
		t.Errorf("ProviderSpecificFields = %s, want %s", assistantCallMsg.ToolCalls[0].ProviderSpecificFields, prov)
	}
	if toolResultMsg.Role != "tool" || toolResultMsg.ToolCallID != "call_1" || !strings.Contains(toolResultMsg.Content, "City Heat") {
		t.Errorf("unexpected tool result message: %+v", toolResultMsg)
	}

	// Only the final assistant reply is persisted (never tool calls/results, never auto-reset footer).
	if len(st.recordedTurns) != 1 {
		t.Fatalf("recordedTurns = %d, want 1", len(st.recordedTurns))
	}
	if st.recordedTurns[0].Role != db.CopilotTurnRoleAssistant || st.recordedTurns[0].TurnSeq != 1 {
		t.Errorf("recorded turn = %+v, want assistant seq=1", st.recordedTurns[0])
	}
	if strings.Contains(st.recordedTurns[0].Content, "idle timeout") {
		t.Errorf("auto-reset footer should not be persisted in copilot_turns: %q", st.recordedTurns[0].Content)
	}

	// Posted Discord reply includes both the answer and the subtle idle-reset footer.
	if len(posted) != 1 || !strings.Contains(posted[0], "City Heat is currently at 3/6.") || !strings.Contains(posted[0], "Started a fresh context window after idle timeout.") {
		t.Errorf("unexpected posted messages: %+v", posted)
	}
}

// TestHandleCopilotTurnIdempotentRetrySkipsDuplicatePost verifies that an
// at-least-once Redis redelivery for a turn_seq that already has an assistant
// row returns nil without invoking the model or posting a duplicate message.
func TestHandleCopilotTurnIdempotentRetrySkipsDuplicatePost(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{
			ID:         sessID,
			CampaignID: campID,
			GuildID:    "guild-1",
			ChannelID:  "thread-1",
			UserID:     "player-1",
			Role:       db.CopilotRolePlayer,
			Status:     db.CopilotSessionActive,
			TurnSeq:    2,
		},
		camp: &db.Campaign{ID: campID, Name: "Test", Config: json.RawMessage(`{}`)},
		turns: []db.CopilotTurn{
			{SessionID: sessID, TurnSeq: 2, Role: db.CopilotTurnRoleUser, Content: "Hello"},
			{SessionID: sessID, TurnSeq: 2, Role: db.CopilotTurnRoleAssistant, Content: "Already answered"},
		},
	}
	ai := &fakeCopilotAI{}
	postCount := 0
	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "player-1", TurnSeq: 2,
	})

	w := newCopilotTestWorker()
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(string, string, []stagedCopilotPlan) error {
		postCount++
		return nil
	}, raw); err != nil {
		t.Fatalf("unexpected error on duplicate turn: %v", err)
	}
	if len(ai.calls) != 0 || postCount != 0 {
		t.Fatalf("duplicate turn invoked ai=%d posts=%d, want 0/0", len(ai.calls), postCount)
	}
}

// TestHandleCopilotTurnClosedSessionNoOp ensures jobs arriving after a session
// is closed return nil cleanly without calling the model or posting.
func TestHandleCopilotTurnClosedSessionNoOp(t *testing.T) {
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{ID: sessID, Status: db.CopilotSessionClosed},
	}
	ai := &fakeCopilotAI{}
	postCount := 0
	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "player-1", TurnSeq: 1,
	})

	w := newCopilotTestWorker()
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(string, string, []stagedCopilotPlan) error {
		postCount++
		return nil
	}, raw); err != nil {
		t.Fatalf("unexpected error on closed session: %v", err)
	}
	if len(ai.calls) != 0 || postCount != 0 {
		t.Fatalf("closed session invoked ai=%d posts=%d, want 0/0", len(ai.calls), postCount)
	}
}

// TestHandleCopilotTurnMaxToolStepsForcesSynthesis verifies that if the model
// requests tool calls for all copilot.MaxToolSteps iterations, the worker runs
// one final synthesis call with tools=nil and posts the resulting reply.
func TestHandleCopilotTurnMaxToolStepsForcesSynthesis(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{
			ID:         sessID,
			CampaignID: campID,
			GuildID:    "guild-1",
			ChannelID:  "thread-1",
			UserID:     "player-1",
			Role:       db.CopilotRolePlayer,
			Status:     db.CopilotSessionActive,
			TurnSeq:    1,
		},
		camp:  &db.Campaign{ID: campID, Name: "Test", Config: json.RawMessage(`{}`)},
		turns: []db.CopilotTurn{{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "Loop test"}},
	}

	responses := make([]litellm.ChatResult, 0, copilot.MaxToolSteps+1)
	for i := 0; i < copilot.MaxToolSteps; i++ {
		responses = append(responses, litellm.ChatResult{
			FinishReason: "tool_calls",
			ToolCalls: []litellm.ToolCall{
				{ID: "c", Type: "function", Function: litellm.ToolCallFunction{Name: "get_my_drops", Arguments: `{}`}},
			},
		})
	}
	responses = append(responses, litellm.ChatResult{
		FinishReason: "stop",
		Content:      "Synthesized final answer.",
	})
	ai := &fakeCopilotAI{responses: responses}

	var posted string
	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "player-1", TurnSeq: 1,
	})

	w := newCopilotTestWorker()
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(_ string, content string, _ []stagedCopilotPlan) error {
		posted = content
		return nil
	}, raw); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(ai.calls) != copilot.MaxToolSteps+1 {
		t.Fatalf("ChatWithTools calls = %d, want %d", len(ai.calls), copilot.MaxToolSteps+1)
	}
	lastCall := ai.calls[len(ai.calls)-1]
	if len(lastCall.tools) != 0 {
		t.Errorf("final synthesis call passed %d tools, want 0 (tools=nil)", len(lastCall.tools))
	}
	if posted != "Synthesized final answer." {
		t.Errorf("posted = %q, want synthesized final answer", posted)
	}
}

// TestHandleCopilotTurnInvalidPayloadIsPermanent verifies malformed or
// incomplete job payloads fail with queue.Permanent so Redis retries do not
// loop on bad input.
func TestHandleCopilotTurnInvalidPayloadIsPermanent(t *testing.T) {
	w := newCopilotTestWorker()
	st := &fakeCopilotStore{}
	ai := &fakeCopilotAI{}
	post := func(string, string, []stagedCopilotPlan) error { return nil }

	badPayloads := []string{
		`{not-json`,
		`{"turn_seq":1,"channel_id":"c"}`,
		`{"session_id":"` + uuid.New().String() + `","turn_seq":0,"channel_id":"c"}`,
		`{"session_id":"` + uuid.New().String() + `","turn_seq":1,"channel_id":""}`,
	}
	for _, raw := range badPayloads {
		err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, post, json.RawMessage(raw))
		if !queue.IsPermanent(err) {
			t.Errorf("payload %s: err = %v, want queue.Permanent", raw, err)
		}
	}
}

// TestBuildCopilotMessagesTrimsOldestFirstAndCapsPerTurn verifies that history
// respects both copilot.MaxStoredReplyRunes per turn and copilot.MaxHistoryRunes
// total by dropping oldest turns first while keeping the newest turn.
func TestBuildCopilotMessagesTrimsOldestFirstAndCapsPerTurn(t *testing.T) {
	// 15 turns * 3000 runes = 45,000 runes > MaxHistoryRunes (32,000).
	// Expect the newest 10 turns (30,000 runes) to remain and oldest 5 dropped.
	var turns []db.CopilotTurn
	for i := 1; i <= 15; i++ {
		turns = append(turns, db.CopilotTurn{
			TurnSeq: i,
			Role:    db.CopilotTurnRoleUser,
			Content: strings.Repeat("a", copilot.MaxStoredReplyRunes+500),
		})
	}

	msgs := buildCopilotMessages("sys", turns)
	if len(msgs) != 1+10 {
		t.Fatalf("len(msgs) = %d, want 11 (1 system + 10 newest turns)", len(msgs))
	}
	totalHistoryRunes := 0
	for _, m := range msgs[1:] {
		n := utf8.RuneCountInString(m.Content)
		if n > copilot.MaxStoredReplyRunes {
			t.Errorf("turn rune count = %d, want <= %d", n, copilot.MaxStoredReplyRunes)
		}
		totalHistoryRunes += n
	}
	if totalHistoryRunes > copilot.MaxHistoryRunes {
		t.Errorf("total history runes = %d, want <= %d", totalHistoryRunes, copilot.MaxHistoryRunes)
	}
}

// TestHandleCopilotTurnStalePreResetAndMissingUserTurnSkips verifies that:
//  1. A job with TurnSeq <= ContextResetSeq (e.g. redelivered after a manual or
//     idle reset) returns nil with 0 AI calls, 0 recorded turns, and 0 posts.
//  2. A job whose user turn at TurnSeq is missing returns nil with 0 AI calls,
//     0 recorded turns, and 0 posts.
//  3. Back-to-back newer turns (TurnSeq > payload.TurnSeq) are filtered out so
//     Turn 1 never sees or answers Turn 2 prematurely.
func TestHandleCopilotTurnStalePreResetAndMissingUserTurnSkips(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()

	t.Run("stale_turn_predates_context_reset", func(t *testing.T) {
		st := &fakeCopilotStore{
			session: &db.CopilotSession{
				ID:              sessID,
				CampaignID:      campID,
				GuildID:         "guild-1",
				ChannelID:       "thread-1",
				UserID:          "dm-1",
				Role:            db.CopilotRoleDM,
				Status:          db.CopilotSessionActive,
				TurnSeq:         3,
				ContextResetSeq: 3,
			},
			camp: &db.Campaign{ID: campID, Name: "Test", Config: json.RawMessage(`{}`)},
			turns: []db.CopilotTurn{
				{SessionID: sessID, TurnSeq: 2, Role: db.CopilotTurnRoleUser, Content: "old question"},
				{SessionID: sessID, TurnSeq: 2, Role: db.CopilotTurnRoleAssistant, Content: "old answer"},
			},
		}
		ai := &fakeCopilotAI{}
		posts := 0
		raw, _ := json.Marshal(queue.CopilotTurnPayload{
			SessionID: sessID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "dm-1", TurnSeq: 2,
		})
		w := newCopilotTestWorker()
		if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(string, string, []stagedCopilotPlan) error {
			posts++
			return nil
		}, raw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ai.calls) != 0 || len(st.recordedTurns) != 0 || posts != 0 {
			t.Fatalf("stale pre-reset job ran side effects: ai=%d recorded=%d posts=%d, want 0/0/0",
				len(ai.calls), len(st.recordedTurns), posts)
		}
	})

	t.Run("missing_user_turn_skips_cleanly", func(t *testing.T) {
		st := &fakeCopilotStore{
			session: &db.CopilotSession{
				ID:         sessID,
				CampaignID: campID,
				GuildID:    "guild-1",
				ChannelID:  "thread-1",
				UserID:     "dm-1",
				Role:       db.CopilotRoleDM,
				Status:     db.CopilotSessionActive,
				TurnSeq:    2,
			},
			camp: &db.Campaign{ID: campID, Name: "Test", Config: json.RawMessage(`{}`)},
			turns: []db.CopilotTurn{
				{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "turn 1"},
			},
		}
		ai := &fakeCopilotAI{}
		posts := 0
		raw, _ := json.Marshal(queue.CopilotTurnPayload{
			SessionID: sessID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "dm-1", TurnSeq: 2,
		})
		w := newCopilotTestWorker()
		if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(string, string, []stagedCopilotPlan) error {
			posts++
			return nil
		}, raw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ai.calls) != 0 || len(st.recordedTurns) != 0 || posts != 0 {
			t.Fatalf("missing user turn ran side effects: ai=%d recorded=%d posts=%d, want 0/0/0",
				len(ai.calls), len(st.recordedTurns), posts)
		}
	})

	t.Run("filters_future_turns_above_payload_turn_seq", func(t *testing.T) {
		st := &fakeCopilotStore{
			session: &db.CopilotSession{
				ID:         sessID,
				CampaignID: campID,
				GuildID:    "guild-1",
				ChannelID:  "thread-1",
				UserID:     "dm-1",
				Role:       db.CopilotRoleDM,
				Status:     db.CopilotSessionActive,
				TurnSeq:    2,
			},
			camp: &db.Campaign{ID: campID, Name: "Test", Config: json.RawMessage(`{}`)},
			turns: []db.CopilotTurn{
				{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "first question"},
				{SessionID: sessID, TurnSeq: 2, Role: db.CopilotTurnRoleUser, Content: "second future question"},
			},
		}
		ai := &fakeCopilotAI{
			responses: []litellm.ChatResult{{Content: "answer to first", FinishReason: "stop"}},
		}
		raw, _ := json.Marshal(queue.CopilotTurnPayload{
			SessionID: sessID, GuildID: "guild-1", ChannelID: "thread-1", UserID: "dm-1", TurnSeq: 1,
		})
		w := newCopilotTestWorker()
		if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(string, string, []stagedCopilotPlan) error { return nil }, raw); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(ai.calls) != 1 {
			t.Fatalf("ai calls = %d, want 1", len(ai.calls))
		}
		for _, m := range ai.calls[0].msgs {
			if strings.Contains(m.Content, "second future question") {
				t.Fatalf("Turn 1 prompt leaked Turn 2 message: %+v", ai.calls[0].msgs)
			}
		}
	})
}

// TestHandleCopilotTurnProposePlanAttachesActionPlanCard verifies that a
// successful propose_plan tool call during handleCopilotTurn captures the
// persisted plan ID + actions and renders an Amber Action Plan Card embed with
// numbered steps and copilot:approve:<id> / copilot:cancel:<id> buttons.
func TestHandleCopilotTurnProposePlanAttachesActionPlanCard(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{
			ID:         sessID,
			CampaignID: campID,
			GuildID:    "guild-1",
			ChannelID:  "thread-plan",
			UserID:     "dm-1",
			Role:       db.CopilotRoleDM,
			Status:     db.CopilotSessionActive,
			TurnSeq:    1,
		},
		camp: &db.Campaign{
			ID:      campID,
			GuildID: "guild-1",
			Name:    "Iron Frontier",
			System:  "D&D 5e",
			Config:  json.RawMessage(`{}`),
		},
		turns: []db.CopilotTurn{
			{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "Add a City Heat clock and enable catalog."},
		},
	}

	planArgs := `{"summary":"Create City Heat clock and enable catalog","actions":[{"kind":"set_clock","params":{"key":"heat","label":"City Heat","max_value":6}},{"kind":"toggle_module","params":{"module":"catalog","enabled":true}}]}`
	ai := &fakeCopilotAI{
		responses: []litellm.ChatResult{
			{
				FinishReason: "tool_calls",
				ToolCalls: []litellm.ToolCall{
					{
						ID:       "call_plan",
						Type:     "function",
						Function: litellm.ToolCallFunction{Name: "propose_plan", Arguments: planArgs},
					},
				},
			},
			{
				FinishReason: "stop",
				Content:      "I've staged the changes below — click Approve & Run when ready.",
			},
		},
	}

	var (
		gotContent string
		gotPlans   []stagedCopilotPlan
	)
	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID,
		GuildID:   "guild-1",
		ChannelID: "thread-plan",
		UserID:    "dm-1",
		TurnSeq:   1,
	})

	w := newCopilotTestWorker()
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(_ string, content string, plans []stagedCopilotPlan) error {
		gotContent = content
		gotPlans = plans
		return nil
	}, raw); err != nil {
		t.Fatalf("handleCopilotTurnWithDeps error: %v", err)
	}

	if !strings.Contains(gotContent, "Approve & Run") {
		t.Errorf("posted content = %q, want Approve & Run mention", gotContent)
	}
	if len(gotPlans) != 1 {
		t.Fatalf("stagedPlans count = %d, want 1", len(gotPlans))
	}
	if gotPlans[0].ID == uuid.Nil {
		t.Fatal("stagedPlan ID should be non-nil UUID")
	}

	embed, comps := buildCopilotPlanCard(gotPlans[0])
	if embed.Title != "📋 Action Plan" {
		t.Errorf("embed.Title = %q, want 📋 Action Plan", embed.Title)
	}
	if embed.Color != 0xf59e0b {
		t.Errorf("embed.Color = 0x%x, want 0xf59e0b (amber)", embed.Color)
	}
	for _, want := range []string{
		"Create City Heat clock and enable catalog",
		"1. Set clock `heat` (City Heat, max 6)",
		"2. Enable module `catalog`",
	} {
		if !strings.Contains(embed.Description, want) {
			t.Errorf("embed.Description missing %q:\n%s", want, embed.Description)
		}
	}
	if embed.Footer == nil || embed.Footer.Text != "Expires in 15m · Click Approve & Run to execute" {
		t.Errorf("embed.Footer = %+v, want expiry footer", embed.Footer)
	}
	if len(comps) != 1 {
		t.Fatalf("len(comps) = %d, want 1 action row", len(comps))
	}
	row, ok := comps[0].(discord.ActionRowComponent)
	if !ok || len(row.Components) != 2 {
		t.Fatalf("unexpected action row: %+v", comps[0])
	}
	approveBtn, ok1 := row.Components[0].(discord.ButtonComponent)
	cancelBtn, ok2 := row.Components[1].(discord.ButtonComponent)
	if !ok1 || !ok2 {
		t.Fatalf("action row children must be buttons: %+v", row.Components)
	}
	if approveBtn.CustomID != "copilot:approve:"+gotPlans[0].ID.String() {
		t.Errorf("approveBtn.CustomID = %q, want copilot:approve:%s", approveBtn.CustomID, gotPlans[0].ID)
	}
	if cancelBtn.CustomID != "copilot:cancel:"+gotPlans[0].ID.String() {
		t.Errorf("cancelBtn.CustomID = %q, want copilot:cancel:%s", cancelBtn.CustomID, gotPlans[0].ID)
	}
}

// TestHandleCopilotTurnDMVTTLinkingWorkflow verifies the end-to-end worker loop
// for DM Copilot VTT actor linking and bridge token minting: calling
// list_vtt_actors, staging a plan with link_vtt_actor + manage_vtt_token, and
// rendering the interactive Action Plan Card.
func TestHandleCopilotTurnDMVTTLinkingWorkflow(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{
			ID:         sessID,
			CampaignID: campID,
			GuildID:    "guild-1",
			ChannelID:  "thread-vtt",
			UserID:     "dm-1",
			Role:       db.CopilotRoleDM,
			Status:     db.CopilotSessionActive,
			TurnSeq:    1,
		},
		camp: &db.Campaign{
			ID:      campID,
			GuildID: "guild-1",
			Name:    "Spore War",
			System:  "Pathfinder 2e",
			Config:  json.RawMessage(`{"version":1}`),
		},
		pcs: []db.PlayerCharacter{
			{ID: uuid.New(), CampaignID: campID, Name: "Throk Bloodrend", DiscordUserID: "player-1"},
		},
		vttActors: []vtt.ActorWithLink{
			{Snapshot: vtt.SheetSnapshot{CampaignID: campID, ExternalActorID: "actor-throk", Name: "Throk Bloodrend", ActorType: "character"}},
		},
		turns: []db.CopilotTurn{
			{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "Link Throk and create a bridge token"},
		},
	}

	ai := &fakeCopilotAI{
		responses: []litellm.ChatResult{
			{
				FinishReason: "tool_calls",
				ToolCalls: []litellm.ToolCall{
					{
						ID:       "call_list_actors",
						Type:     "function",
						Function: litellm.ToolCallFunction{Name: "list_vtt_actors", Arguments: `{}`},
					},
				},
			},
			{
				FinishReason: "tool_calls",
				ToolCalls: []litellm.ToolCall{
					{
						ID:   "call_propose_vtt",
						Type: "function",
						Function: litellm.ToolCallFunction{
							Name: "propose_plan",
							Arguments: `{
								"summary": "Link Throk Bloodrend and mint Foundry bridge token",
								"actions": [
									{"kind": "link_vtt_actor", "params": {"external_actor_id": "actor-throk", "discord_user_id": "player-1", "is_primary": true}},
									{"kind": "manage_vtt_token", "params": {"operation": "create", "label": "spore-war-eks"}}
								]
							}`,
						},
					},
				},
			},
			{
				FinishReason: "stop",
				Content:      "Ready to link Throk Bloodrend and mint the bridge token — click Approve & Run below.",
			},
		},
	}

	var gotPlans []stagedCopilotPlan
	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID,
		GuildID:   "guild-1",
		ChannelID: "thread-vtt",
		UserID:    "dm-1",
		TurnSeq:   1,
	})

	w := newCopilotTestWorker()
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(_ string, _ string, plans []stagedCopilotPlan) error {
		gotPlans = plans
		return nil
	}, raw); err != nil {
		t.Fatalf("handleCopilotTurnWithDeps error: %v", err)
	}
	if len(gotPlans) != 1 {
		t.Fatalf("stagedPlans count = %d, want 1", len(gotPlans))
	}
	embed, _ := buildCopilotPlanCard(gotPlans[0])
	for _, want := range []string{
		"1. Link VTT actor `actor-throk` to <@player-1> (primary)",
		"2. Mint VTT bridge token **spore-war-eks** (delivered privately)",
	} {
		if !strings.Contains(embed.Description, want) {
			t.Errorf("embed.Description missing %q:\n%s", want, embed.Description)
		}
	}
}

// TestHandleCopilotTurnPostFailureDoesNotPersistAndRetriesCleanly verifies that
// a transient Discord post error (e.g. 502/429) on attempt 1 does NOT persist
// the assistant turn in Postgres — so attempt 2 is not skipped by the
// idempotency guard and successfully delivers both the reply and the staged
// Action Plan Card, while a subsequent redelivery (attempt 3) is still a no-op.
func TestHandleCopilotTurnPostFailureDoesNotPersistAndRetriesCleanly(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{
			ID:         sessID,
			CampaignID: campID,
			GuildID:    "guild-1",
			ChannelID:  "thread-retry",
			UserID:     "dm-1",
			Role:       db.CopilotRoleDM,
			Status:     db.CopilotSessionActive,
			TurnSeq:    1,
		},
		camp: &db.Campaign{
			ID:      campID,
			GuildID: "guild-1",
			Name:    "Iron Frontier",
			System:  "D&D 5e",
			Config:  json.RawMessage(`{}`),
		},
		turns: []db.CopilotTurn{
			{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "Add a City Heat clock."},
		},
	}

	planArgs := `{"summary":"Create City Heat clock","actions":[{"kind":"set_clock","params":{"key":"heat","label":"City Heat","max_value":6}}]}`
	toolStep := litellm.ChatResult{
		FinishReason: "tool_calls",
		ToolCalls: []litellm.ToolCall{
			{
				ID:       "call_plan",
				Type:     "function",
				Function: litellm.ToolCallFunction{Name: "propose_plan", Arguments: planArgs},
			},
		},
	}
	finalStep := litellm.ChatResult{
		FinishReason: "stop",
		Content:      "Staged the City Heat clock — click Approve & Run below.",
	}
	ai := &fakeCopilotAI{
		responses: []litellm.ChatResult{
			// Attempt 1
			toolStep,
			finalStep,
			// Attempt 2
			toolStep,
			finalStep,
		},
	}

	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID,
		GuildID:   "guild-1",
		ChannelID: "thread-retry",
		UserID:    "dm-1",
		TurnSeq:   1,
	})

	var (
		postAttempts  int
		postedContent string
		postedPlans   []stagedCopilotPlan
	)
	postFn := func(_ string, content string, plans []stagedCopilotPlan) error {
		postAttempts++
		if postAttempts == 1 {
			return errors.New("discord 502 bad gateway")
		}
		postedContent = content
		postedPlans = plans
		return nil
	}

	w := newCopilotTestWorker()

	// Attempt 1: transient Discord failure must return a retryable error and
	// MUST NOT persist the assistant turn in Postgres.
	err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, postFn, raw)
	if err == nil {
		t.Fatal("attempt 1: expected transient post error, got nil")
	}
	if queue.IsPermanent(err) {
		t.Fatalf("attempt 1: expected retryable error, got permanent: %v", err)
	}
	if len(st.recordedTurns) != 0 {
		t.Fatalf("attempt 1: assistant turn must not be persisted when postFn fails, got %d recorded turns", len(st.recordedTurns))
	}

	// Attempt 2: retry must re-run, post both the reply and the Action Plan Card,
	// and persist the assistant turn once delivery succeeds.
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, postFn, raw); err != nil {
		t.Fatalf("attempt 2: unexpected error: %v", err)
	}
	if postAttempts != 2 {
		t.Fatalf("postAttempts = %d, want 2", postAttempts)
	}
	if !strings.Contains(postedContent, "City Heat clock") {
		t.Errorf("attempt 2 posted content = %q, want reply text", postedContent)
	}
	if len(postedPlans) != 1 || postedPlans[0].ID == uuid.Nil {
		t.Fatalf("attempt 2 postedPlans = %+v, want 1 staged Action Plan Card with non-nil ID", postedPlans)
	}
	if len(st.recordedTurns) != 1 || st.recordedTurns[0].Role != db.CopilotTurnRoleAssistant || st.recordedTurns[0].TurnSeq != 1 {
		t.Fatalf("recordedTurns = %+v, want 1 assistant turn for seq=1", st.recordedTurns)
	}

	// Attempt 3: redelivery after successful post+persist must be an idempotent no-op.
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, postFn, raw); err != nil {
		t.Fatalf("attempt 3: unexpected error: %v", err)
	}
	if postAttempts != 2 {
		t.Errorf("attempt 3 should not re-post after persist; postAttempts = %d, want 2", postAttempts)
	}
}

// TestHandleCopilotTurnPersistFailureAfterPostDoesNotRetry verifies that if
// RecordCopilotTurn fails AFTER the reply was already posted to Discord, the
// handler logs and returns nil rather than returning an error that would spam
// duplicate Discord messages on retry.
func TestHandleCopilotTurnPersistFailureAfterPostDoesNotRetry(t *testing.T) {
	campID := uuid.New()
	sessID := uuid.New()
	st := &fakeCopilotStore{
		session: &db.CopilotSession{
			ID:         sessID,
			CampaignID: campID,
			GuildID:    "guild-1",
			ChannelID:  "thread-db-err",
			UserID:     "player-1",
			Role:       db.CopilotRolePlayer,
			Status:     db.CopilotSessionActive,
			TurnSeq:    1,
		},
		camp: &db.Campaign{
			ID:      campID,
			GuildID: "guild-1",
			Name:    "Iron Frontier",
			System:  "D&D 5e",
			Config:  json.RawMessage(`{}`),
		},
		turns: []db.CopilotTurn{
			{SessionID: sessID, TurnSeq: 1, Role: db.CopilotTurnRoleUser, Content: "Hi"},
		},
		recordErr: errors.New("postgres connection reset"),
	}
	ai := &fakeCopilotAI{
		responses: []litellm.ChatResult{
			{FinishReason: "stop", Content: "Hello adventurer!"},
		},
	}
	raw, _ := json.Marshal(queue.CopilotTurnPayload{
		SessionID: sessID,
		GuildID:   "guild-1",
		ChannelID: "thread-db-err",
		UserID:    "player-1",
		TurnSeq:   1,
	})

	postCount := 0
	w := newCopilotTestWorker()
	if err := w.handleCopilotTurnWithDeps(context.Background(), st, ai, func(string, string, []stagedCopilotPlan) error {
		postCount++
		return nil
	}, raw); err != nil {
		t.Fatalf("expected nil after successful Discord post even when DB persist fails, got: %v", err)
	}
	if postCount != 1 {
		t.Errorf("postCount = %d, want 1", postCount)
	}
}
