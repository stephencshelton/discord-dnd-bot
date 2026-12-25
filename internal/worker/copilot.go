package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/copilot"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

const (
	// copilotAutoResetFooter is appended to the Discord reply when the gateway
	// automatically advanced context_reset_seq after IdleResetTTL elapsed.
	copilotAutoResetFooter = "\n\n_↻ Started a fresh context window after idle timeout._"

	// copilotTruncatedNotice mirrors the gateway's markTruncated cue when a
	// model reply hits max_tokens so the user knows the response was cut short.
	copilotTruncatedNotice = "\n\n*(Response hit the output token limit and may be incomplete.)*"

	// copilotEmptyReplyFallback guarantees Discord never rejects an empty
	// message create if a model emits neither content nor tool calls.
	copilotEmptyReplyFallback = "I couldn't produce a reply for that request. Please try rephrasing."

	// Action Plan Card visual constants matching the gateway's Amber pending
	// state and copilot:<action>:<plan_uuid> button routing convention.
	copilotPlanEmbedColorPending = 0xf59e0b
	copilotPlanEmbedTitle        = "📋 Action Plan"
	copilotPlanEmbedFooter       = "Expires in 15m · Click Approve & Run to execute"
	copilotPlanApprovePrefix     = "copilot:approve:"
	copilotPlanCancelPrefix      = "copilot:cancel:"
)

// stagedCopilotPlan holds the validated plan metadata captured when a model
// successfully invokes propose_plan during a copilot turn, so the worker can
// attach an interactive Action Plan Card to its Discord postback.
type stagedCopilotPlan struct {
	ID           uuid.UUID
	Summary      string
	Actions      []copilot.PlanAction
	StepPreviews []string
}

// copilotStore is the narrow persistence interface needed by handleCopilotTurn.
// *db.Store satisfies it directly; unit tests inject an in-memory fake.
type copilotStore interface {
	copilot.Store
	GetCopilotSession(ctx context.Context, id uuid.UUID) (*db.CopilotSession, error)
	LoadRecentCopilotTurns(ctx context.Context, sessionID uuid.UUID, afterResetSeq, limit int) ([]db.CopilotTurn, error)
	RecordCopilotTurn(ctx context.Context, turn db.CopilotTurn) error
}

var _ copilotStore = (*db.Store)(nil)

// copilotChatClient is the narrow AI interface needed by the copilot loop.
// *litellm.Client satisfies it directly; unit tests inject a deterministic fake.
type copilotChatClient interface {
	ChatWithTools(ctx context.Context, model string, msgs []litellm.Message, tools []litellm.Tool, maxTokens int) (litellm.ChatResult, error)
}

var _ copilotChatClient = (*litellm.Client)(nil)

func (w *Worker) handleCopilotTurn(ctx context.Context, raw json.RawMessage) error {
	return w.handleCopilotTurnWithDeps(ctx, w.store, w.ai, w.postCopilotReply, raw)
}

func (w *Worker) postCopilotReply(channelID, content string, plans []stagedCopilotPlan) error {
	chunks := discordfmt.ChunkMarkdown(content, discordfmt.ChunkLimit)
	if len(chunks) == 0 {
		chunks = []string{copilotEmptyReplyFallback}
	}
	for i, chunk := range chunks {
		msg := discord.NewMessageCreate().WithContent(chunk)
		// Attach the first Action Plan Card directly to the final prose chunk
		// so the confirmation buttons sit right below the model's explanation.
		if i == len(chunks)-1 && len(plans) > 0 {
			embed, comps := buildCopilotPlanCard(plans[0])
			msg.Embeds = []discord.Embed{embed}
			msg.Components = comps
		}
		if err := w.sendMessage(channelID, msg); err != nil {
			return err
		}
	}
	for _, extra := range plans[min(1, len(plans)):] {
		embed, comps := buildCopilotPlanCard(extra)
		msg := discord.MessageCreate{
			Embeds:     []discord.Embed{embed},
			Components: comps,
		}
		if err := w.sendMessage(channelID, msg); err != nil {
			return err
		}
	}
	return nil
}

func buildCopilotPlanCard(plan stagedCopilotPlan) (discord.Embed, []discord.LayoutComponent) {
	var b strings.Builder
	if s := strings.TrimSpace(plan.Summary); s != "" {
		b.WriteString(s)
	}
	if len(plan.Actions) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		for i, act := range plan.Actions {
			step := ""
			if i < len(plan.StepPreviews) {
				step = strings.TrimSpace(plan.StepPreviews[i])
			}
			if step == "" {
				step = copilot.FormatActionStep(act)
			}
			fmt.Fprintf(&b, "%d. %s\n", i+1, step)
		}
	}
	desc := discordfmt.Truncate(strings.TrimSpace(b.String()), discordfmt.EmbedDescriptionLimit)
	embed := discord.Embed{
		Title:       copilotPlanEmbedTitle,
		Color:       copilotPlanEmbedColorPending,
		Description: desc,
		Footer: &discord.EmbedFooter{
			Text: copilotPlanEmbedFooter,
		},
	}
	comps := []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewSuccessButton("✅ Approve & Run", copilotPlanApprovePrefix+plan.ID.String()),
			discord.NewDangerButton("❌ Cancel", copilotPlanCancelPrefix+plan.ID.String()),
		),
	}
	return embed, comps
}

func parseStagedPlanFromToolCall(argsJSON, resultJSON string) (stagedCopilotPlan, bool) {
	var res struct {
		PlanID       uuid.UUID `json:"plan_id"`
		Summary      string    `json:"summary"`
		StepPreviews []string  `json:"step_previews"`
	}
	if err := json.Unmarshal([]byte(resultJSON), &res); err != nil || res.PlanID == uuid.Nil {
		return stagedCopilotPlan{}, false
	}
	var args struct {
		Summary string               `json:"summary"`
		Actions []copilot.PlanAction `json:"actions"`
	}
	_ = json.Unmarshal([]byte(argsJSON), &args)
	summary := strings.TrimSpace(res.Summary)
	if summary == "" {
		summary = strings.TrimSpace(args.Summary)
	}
	return stagedCopilotPlan{
		ID:           res.PlanID,
		Summary:      summary,
		Actions:      args.Actions,
		StepPreviews: res.StepPreviews,
	}, true
}

func (w *Worker) handleCopilotTurnWithDeps(
	ctx context.Context,
	store copilotStore,
	ai copilotChatClient,
	postFn func(channelID, content string, plans []stagedCopilotPlan) error,
	raw json.RawMessage,
) error {
	log := logging.FromContext(ctx, w.log)

	var p queue.CopilotTurnPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return queue.Permanent(fmt.Errorf("decode copilot_turn payload: %w", err))
	}
	if p.SessionID == uuid.Nil {
		return queue.Permanent(fmt.Errorf("invalid copilot_turn payload: missing session_id"))
	}
	if p.TurnSeq < 1 {
		return queue.Permanent(fmt.Errorf("invalid copilot_turn payload: turn_seq %d < 1", p.TurnSeq))
	}
	channelID := strings.TrimSpace(p.ChannelID)
	if channelID == "" {
		return queue.Permanent(fmt.Errorf("invalid copilot_turn payload: missing channel_id"))
	}

	sess, err := store.GetCopilotSession(ctx, p.SessionID)
	if errors.Is(err, db.ErrNotFound) || sess == nil {
		log.Info("copilot session missing; skipping job", "session_id", p.SessionID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load copilot session %s: %w", p.SessionID, err)
	}
	if sess.Status != db.CopilotSessionActive {
		log.Info("copilot session not active; skipping job", "session_id", sess.ID, "status", sess.Status)
		return nil
	}
	// Guard against stale or redelivered jobs whose turn predates a manual or
	// idle context reset: LoadRecentCopilotTurns only loads turn_seq >
	// context_reset_seq, so without this check a redelivered pre-reset job
	// would bypass the assistant-row idempotency check and re-run the model.
	if p.TurnSeq <= sess.ContextResetSeq {
		log.Info("copilot turn predates context reset; skipping stale job",
			"session_id", sess.ID, "turn_seq", p.TurnSeq, "context_reset_seq", sess.ContextResetSeq)
		return nil
	}

	role := copilot.Role(sess.Role)
	if !copilot.ValidRole(role) {
		return queue.Permanent(fmt.Errorf("copilot session %s has invalid role %q", sess.ID, sess.Role))
	}

	rawTurns, err := store.LoadRecentCopilotTurns(ctx, sess.ID, sess.ContextResetSeq, copilot.MaxHistoryTurns)
	if err != nil {
		return fmt.Errorf("load copilot turns for session %s: %w", sess.ID, err)
	}

	// Exclude any turns newer than p.TurnSeq so rapid back-to-back messages
	// cannot cause an earlier job (Turn N) to see or answer Turn N+1 prematurely.
	turns := make([]db.CopilotTurn, 0, len(rawTurns))
	hasUserTurn := false
	for _, t := range rawTurns {
		if t.TurnSeq > p.TurnSeq {
			continue
		}
		// Idempotency guard: if an assistant reply for this exact turn_seq was
		// already persisted (which only happens after posting to Discord
		// succeeded), return nil without calling the model or posting again.
		if t.TurnSeq == p.TurnSeq && t.Role == db.CopilotTurnRoleAssistant {
			log.Info("copilot turn already answered; skipping duplicate job",
				"session_id", sess.ID, "turn_seq", p.TurnSeq)
			return nil
		}
		if t.TurnSeq == p.TurnSeq && t.Role == db.CopilotTurnRoleUser {
			hasUserTurn = true
		}
		turns = append(turns, t)
	}
	if !hasUserTurn {
		log.Info("copilot user turn missing for turn_seq; skipping job",
			"session_id", sess.ID, "turn_seq", p.TurnSeq)
		return nil
	}

	camp, err := store.GetCampaign(ctx, sess.CampaignID)
	if errors.Is(err, db.ErrNotFound) || camp == nil {
		return queue.Permanent(fmt.Errorf("campaign %s not found for copilot session %s", sess.CampaignID, sess.ID))
	}
	if err != nil {
		return fmt.Errorf("load campaign %s: %w", sess.CampaignID, err)
	}

	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		log.Warn("parse campaign pack for copilot turn; using empty pack", "campaign", camp.ID, "err", err)
		pack = &campaignpack.Pack{}
	}

	sysPrompt := buildCopilotSystemPrompt(camp, pack, role, sess.PersonaKey)
	msgs := buildCopilotMessages(sysPrompt, turns)

	reg := copilot.NewRegistry(store, nil)
	tools := reg.ToolsFor(role)
	execCtx := copilot.ExecContext{
		CampaignID:  sess.CampaignID,
		GuildID:     sess.GuildID,
		ActorUserID: sess.UserID,
		Role:        role,
		SessionID:   sess.ID,
	}

	model := w.cfg.LiteLLM.CopilotModelRoute()
	maxTokens := w.cfg.LiteLLM.CopilotTokens()

	var (
		finalRes       litellm.ChatResult
		exhaustedSteps = true
		stagedPlans    []stagedCopilotPlan
	)
	for step := 0; step < copilot.MaxToolSteps; step++ {
		res, err := ai.ChatWithTools(ctx, model, msgs, tools, maxTokens)
		if err != nil {
			return fmt.Errorf("copilot chat step %d: %w", step, err)
		}
		// Continue strictly on len(res.ToolCalls) > 0 rather than FinishReason:
		// some providers emit finish_reason="stop" alongside tool_calls.
		if len(res.ToolCalls) == 0 {
			finalRes = res
			exhaustedSteps = false
			break
		}

		// Preserve ToolCalls verbatim (including ExtraContent and
		// ProviderSpecificFields for thought_signature continuity). Tool
		// interactions stay ephemeral in memory and are never persisted to
		// copilot_turns.
		msgs = append(msgs, litellm.Message{
			Role:      "assistant",
			Content:   res.Content,
			ToolCalls: res.ToolCalls,
		})
		for _, tc := range res.ToolCalls {
			toolContent, toolErr := reg.Execute(ctx, execCtx, tc)
			if toolErr != nil {
				log.Warn("copilot tool execution failed",
					"session_id", sess.ID, "tool", tc.Function.Name, "err", toolErr)
				errBody, _ := json.Marshal(map[string]string{"error": toolErr.Error()})
				toolContent = string(errBody)
			} else if tc.Function.Name == "propose_plan" {
				if staged, ok := parseStagedPlanFromToolCall(tc.Function.Arguments, toolContent); ok {
					stagedPlans = append(stagedPlans, staged)
				}
			}
			msgs = append(msgs, litellm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    toolContent,
			})
		}
	}

	if exhaustedSteps {
		res, err := ai.ChatWithTools(ctx, model, msgs, nil, maxTokens)
		if err != nil {
			return fmt.Errorf("copilot final synthesis: %w", err)
		}
		finalRes = res
	}

	replyText := strings.TrimSpace(finalRes.Content)
	if replyText == "" {
		replyText = copilotEmptyReplyFallback
	}
	if finalRes.Truncated {
		replyText += copilotTruncatedNotice
	}

	postText := replyText
	if p.AutoReset {
		postText += copilotAutoResetFooter
	}
	// Post to Discord before persisting the assistant turn. Because the
	// idempotency guard above skips retries once an assistant row exists for
	// p.TurnSeq, persisting first would permanently drop the reply and any
	// staged Action Plan Cards when Discord returns a transient 502/429.
	if err := postFn(channelID, postText, stagedPlans); err != nil {
		return fmt.Errorf("post copilot reply to channel %s: %w", channelID, err)
	}

	storedContent := truncateCopilotRunes(replyText, copilot.MaxStoredReplyRunes)
	if err := store.RecordCopilotTurn(ctx, db.CopilotTurn{
		SessionID: sess.ID,
		TurnSeq:   p.TurnSeq,
		Role:      db.CopilotTurnRoleAssistant,
		Content:   storedContent,
	}); err != nil {
		// The reply is already visible in Discord; log and return nil instead
		// of triggering a retry that would spam duplicate Discord messages.
		log.Warn("copilot reply posted to Discord but failed to persist assistant turn",
			"session_id", sess.ID, "turn_seq", p.TurnSeq, "channel_id", channelID, "err", err)
		return nil
	}
	return nil
}

func buildCopilotSystemPrompt(camp *db.Campaign, pack *campaignpack.Pack, role copilot.Role, personaKey string) string {
	if role == copilot.RoleDM {
		return prompts.CopilotDMSystem(camp.Name, camp.System, camp.Premise)
	}
	var persona *campaignpack.Persona
	if key := strings.TrimSpace(personaKey); key != "" && pack != nil && pack.Personas != nil {
		if p, ok := pack.Personas[key]; ok {
			pCopy := p
			persona = &pCopy
		}
	}
	return prompts.CopilotPlayerSystem(camp.Name, camp.System, camp.Premise, persona, packVoiceStyle(pack))
}

// buildCopilotMessages constructs the system prompt followed by chronological
// history turns trimmed oldest-first to copilot.MaxHistoryRunes, with each
// stored turn capped to copilot.MaxStoredReplyRunes.
func buildCopilotMessages(sysPrompt string, turns []db.CopilotTurn) []litellm.Message {
	prepared := make([]litellm.Message, 0, len(turns))
	runeCounts := make([]int, 0, len(turns))
	for _, t := range turns {
		content := strings.TrimSpace(t.Content)
		if content == "" {
			continue
		}
		content = truncateCopilotRunes(content, copilot.MaxStoredReplyRunes)
		var role string
		switch t.Role {
		case db.CopilotTurnRoleUser:
			role = "user"
		case db.CopilotTurnRoleAssistant:
			role = "assistant"
		case db.CopilotTurnRoleSystemReceipt:
			role = "assistant"
			content = "[Action Receipt] " + content
		default:
			continue
		}
		prepared = append(prepared, litellm.Message{Role: role, Content: content})
		runeCounts = append(runeCounts, utf8.RuneCountInString(content))
	}

	// Keep the newest turns that fit within copilot.MaxHistoryRunes (trimming
	// oldest-first). Always retain at least the newest single turn so the
	// current user prompt is never dropped.
	startIdx := len(prepared)
	totalRunes := 0
	for i := len(prepared) - 1; i >= 0; i-- {
		if totalRunes+runeCounts[i] > copilot.MaxHistoryRunes && startIdx < len(prepared) {
			break
		}
		totalRunes += runeCounts[i]
		startIdx = i
	}

	msgs := make([]litellm.Message, 0, 1+len(prepared)-startIdx)
	msgs = append(msgs, litellm.Message{Role: "system", Content: sysPrompt})
	if startIdx < len(prepared) {
		msgs = append(msgs, prepared[startIdx:]...)
	}
	return msgs
}

func truncateCopilotRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes])
}
