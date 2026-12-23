package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

// Plan action kind constants. Each kind belongs strictly to either RolePlayer
// or RoleDM and is enforced on every propose_plan call.
const (
	// Player-allowed action kinds.
	ActionShopBuy      = "shop_buy"
	ActionShopCraft    = "shop_craft"
	ActionStartEvent   = "start_event"
	ActionClaimDrop    = "claim_drop"
	ActionSetDropOptIn = "set_drop_opt_in"

	// DM-allowed action kinds.
	ActionUpsertPersona    = "upsert_persona"
	ActionUpsertEvent      = "upsert_event"
	ActionEditPrompts      = "edit_prompts"
	ActionEditBroadcast    = "edit_broadcast"
	ActionToggleModule     = "toggle_module"
	ActionSetApproval      = "set_approval"
	ActionSetClock         = "set_clock"
	ActionTickClock        = "tick_clock"
	ActionResetClock       = "reset_clock"
	ActionAdjustMeter      = "adjust_meter"
	ActionSendDrop         = "send_drop"
	ActionInviteEvent      = "invite_event"
	ActionTriggerWorldTick = "trigger_world_tick"
	ActionTriggerBroadcast = "trigger_broadcast"
)

var playerActionKinds = map[string]bool{
	ActionShopBuy:      true,
	ActionShopCraft:    true,
	ActionStartEvent:   true,
	ActionClaimDrop:    true,
	ActionSetDropOptIn: true,
}

var dmActionKinds = map[string]bool{
	ActionUpsertPersona:    true,
	ActionUpsertEvent:      true,
	ActionEditPrompts:      true,
	ActionEditBroadcast:    true,
	ActionToggleModule:     true,
	ActionSetApproval:      true,
	ActionSetClock:         true,
	ActionTickClock:        true,
	ActionResetClock:       true,
	ActionAdjustMeter:      true,
	ActionSendDrop:         true,
	ActionInviteEvent:      true,
	ActionTriggerWorldTick: true,
	ActionTriggerBroadcast: true,
}

// AllowedActionForRole reports whether actionKind is permitted for role.
func AllowedActionForRole(role Role, actionKind string) bool {
	switch role {
	case RolePlayer:
		return playerActionKinds[actionKind]
	case RoleDM:
		return dmActionKinds[actionKind]
	default:
		return false
	}
}

func (r *Registry) registerPlanTools() {
	r.register(ToolSpec{
		Name: "propose_plan",
		Description: "Validate and stage up to 5 role-authorized actions into a pending execution plan for explicit user confirmation. " +
			"Mutations are never applied immediately; invalid parameters or campaign pack schema errors are returned without persisting a plan.",
		Parameters: json.RawMessage(`{
			"type":"object",
			"required":["summary","actions"],
			"properties":{
				"summary":{"type":"string","description":"Short human-readable summary of what this plan will do."},
				"actions":{
					"type":"array",
					"minItems":1,
					"maxItems":5,
					"items":{
						"type":"object",
						"required":["kind","params"],
						"properties":{
							"kind":{"type":"string","description":"Role-authorized action kind."},
							"params":{"type":"object","description":"Action-specific parameters."}
						},
						"additionalProperties":false
					}
				}
			},
			"additionalProperties":false
		}`),
		Handler: r.handleProposePlan,
	})
}

type proposePlanInput struct {
	Summary string       `json:"summary"`
	Actions []PlanAction `json:"actions"`
}

func (r *Registry) handleProposePlan(ctx context.Context, execCtx ExecContext, args json.RawMessage) (any, error) {
	var in proposePlanInput
	if err := decodeStrictJSON(args, &in); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArguments, err)
	}
	in.Summary = strings.TrimSpace(in.Summary)
	if in.Summary == "" {
		return nil, fmt.Errorf("%w: summary is required", ErrInvalidArguments)
	}
	if n := utf8.RuneCountInString(in.Summary); n > MaxPlanSummaryRunes {
		return nil, fmt.Errorf("%w: summary exceeds max length (%d > %d)", ErrInvalidArguments, n, MaxPlanSummaryRunes)
	}
	if len(in.Actions) == 0 {
		return nil, fmt.Errorf("%w: at least 1 action is required", ErrInvalidArguments)
	}
	if len(in.Actions) > MaxPlanActions {
		return nil, fmt.Errorf("%w: too many actions (%d > %d)", ErrInvalidArguments, len(in.Actions), MaxPlanActions)
	}

	camp, err := r.store.GetCampaign(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("load campaign: %w", err)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return nil, fmt.Errorf("parse campaign pack: %w", err)
	}

	packMutated := false
	for idx, act := range in.Actions {
		if !AllowedActionForRole(execCtx.Role, act.Kind) {
			return nil, fmt.Errorf("%w: action[%d] kind %q is not permitted for role %q",
				ErrUnauthorized, idx, act.Kind, execCtx.Role)
		}
		if len(bytes.TrimSpace(act.Params)) == 0 {
			return nil, fmt.Errorf("%w: action[%d] (%s): params object is required", ErrInvalidArguments, idx, act.Kind)
		}
		mutated, err := validateAndDryRunAction(pack, act)
		if err != nil {
			return nil, fmt.Errorf("%w: action[%d] (%s): %w", ErrInvalidArguments, idx, act.Kind, err)
		}
		if mutated {
			packMutated = true
		}
	}

	// Dry-run the full resulting campaign pack through Pack.Marshal() (which
	// runs campaignpack.Validate and checks MaxPackBytes) before persisting.
	if packMutated {
		if _, err := pack.Marshal(); err != nil {
			return nil, fmt.Errorf("%w: campaign pack dry-run failed: %w", ErrInvalidArguments, err)
		}
	}

	actionsJSON, err := json.Marshal(in.Actions)
	if err != nil {
		return nil, fmt.Errorf("marshal plan actions: %w", err)
	}

	now := r.now()
	configHash := ConfigHash(camp.Config)
	plan, err := r.store.CreateCopilotPlan(ctx, db.CopilotPlan{
		SessionID:   execCtx.SessionID,
		CampaignID:  execCtx.CampaignID,
		GuildID:     execCtx.GuildID,
		ActorUserID: execCtx.ActorUserID,
		Role:        string(execCtx.Role),
		Summary:     in.Summary,
		Actions:     actionsJSON,
		ConfigHash:  configHash,
		Status:      db.CopilotPlanStatusPending,
		ExpiresAt:   now.Add(PlanTTL),
	})
	if err != nil {
		return nil, fmt.Errorf("persist copilot plan: %w", err)
	}

	return map[string]any{
		"plan_id":      plan.ID,
		"summary":      plan.Summary,
		"action_count": len(in.Actions),
		"config_hash":  plan.ConfigHash,
		"status":       plan.Status,
		"expires_at":   plan.ExpiresAt,
	}, nil
}

// validateAndDryRunAction validates one action's parameters and, for
// campaignpack mutations, applies the change onto the scratch pack so the
// combined pack can be validated via pack.Marshal(). Returns true when pack was
// modified.
func validateAndDryRunAction(pack *campaignpack.Pack, act PlanAction) (bool, error) {
	switch act.Kind {
	// --- Player actions ---
	case ActionShopBuy:
		var p struct {
			ItemKey  string `json:"item_key"`
			Quantity int    `json:"quantity,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		key := strings.TrimSpace(p.ItemKey)
		if key == "" {
			return false, fmt.Errorf("item_key is required")
		}
		if pack.Catalog == nil || len(pack.Catalog.Items) == 0 {
			return false, fmt.Errorf("campaign catalog has no items")
		}
		if _, ok := pack.Catalog.Items[key]; !ok {
			return false, fmt.Errorf("item_key %q does not exist in campaign catalog", key)
		}
		if p.Quantity < 0 {
			return false, fmt.Errorf("quantity must be >= 1 when specified")
		}
		return false, nil

	case ActionShopCraft:
		var p struct {
			RecipeKey string `json:"recipe_key"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		key := strings.TrimSpace(p.RecipeKey)
		if key == "" {
			return false, fmt.Errorf("recipe_key is required")
		}
		if pack.Catalog == nil || len(pack.Catalog.Recipes) == 0 {
			return false, fmt.Errorf("campaign catalog has no recipes")
		}
		if _, ok := pack.Catalog.Recipes[key]; !ok {
			return false, fmt.Errorf("recipe_key %q does not exist in campaign catalog", key)
		}
		return false, nil

	case ActionStartEvent:
		var p struct {
			EventKey string `json:"event_key"`
			Note     string `json:"note,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		key := strings.TrimSpace(p.EventKey)
		if key == "" {
			return false, fmt.Errorf("event_key is required")
		}
		spec, ok := pack.Events[key]
		if !ok {
			return false, fmt.Errorf("event_key %q is not defined in campaign pack", key)
		}
		if spec.IsDMOnly() {
			return false, fmt.Errorf("event_key %q is dm_only and cannot be started by a player", key)
		}
		return false, nil

	case ActionClaimDrop:
		var p struct {
			DropID   string `json:"drop_id"`
			Decision string `json:"decision"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if _, err := uuid.Parse(strings.TrimSpace(p.DropID)); err != nil {
			return false, fmt.Errorf("drop_id must be a valid UUID")
		}
		switch strings.ToLower(strings.TrimSpace(p.Decision)) {
		case "open", "accept", "decline":
		default:
			return false, fmt.Errorf("decision must be one of open, accept, or decline")
		}
		return false, nil

	case ActionSetDropOptIn:
		var p struct {
			OptInTag string `json:"opt_in_tag"`
			Enabled  *bool  `json:"enabled"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		tag := strings.TrimSpace(p.OptInTag)
		if tag == "" {
			return false, fmt.Errorf("opt_in_tag is required")
		}
		if err := drops.ValidateOptInTag(tag); err != nil {
			return false, err
		}
		if p.Enabled == nil {
			return false, fmt.Errorf("enabled boolean is required")
		}
		return false, nil

	// --- DM campaignpack mutations (dry-run on scratch pack) ---
	case ActionUpsertPersona:
		var p struct {
			Key     string               `json:"key"`
			Persona campaignpack.Persona `json:"persona"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		key := strings.TrimSpace(p.Key)
		if key == "" {
			return false, fmt.Errorf("key is required")
		}
		if pack.Personas == nil {
			pack.Personas = make(map[string]campaignpack.Persona)
		}
		pack.Personas[key] = p.Persona
		return true, nil

	case ActionUpsertEvent:
		var p struct {
			Key   string                     `json:"key"`
			Event campaignpack.EventTypeSpec `json:"event"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		key := strings.TrimSpace(p.Key)
		if key == "" {
			return false, fmt.Errorf("key is required")
		}
		if pack.Events == nil {
			pack.Events = make(map[string]campaignpack.EventTypeSpec)
		}
		pack.Events[key] = p.Event
		return true, nil

	case ActionEditPrompts:
		var p struct {
			VoiceStyle   *string `json:"voice_style,omitempty"`
			ArtStyle     *string `json:"art_style,omitempty"`
			NotesFocus   *string `json:"notes_focus,omitempty"`
			PrepFocus    *string `json:"prep_focus,omitempty"`
			RecapTone    *string `json:"recap_tone,omitempty"`
			ExtractFocus *string `json:"extract_focus,omitempty"`
			CriticFocus  *string `json:"critic_focus,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if p.VoiceStyle == nil && p.ArtStyle == nil && p.NotesFocus == nil &&
			p.PrepFocus == nil && p.RecapTone == nil && p.ExtractFocus == nil && p.CriticFocus == nil {
			return false, fmt.Errorf("at least one prompt tuning field must be specified")
		}
		if pack.Prompts == nil {
			pack.Prompts = &campaignpack.PromptTuning{}
		}
		if p.VoiceStyle != nil {
			pack.Prompts.VoiceStyle = *p.VoiceStyle
		}
		if p.ArtStyle != nil {
			pack.Prompts.ArtStyle = *p.ArtStyle
		}
		if p.NotesFocus != nil {
			pack.Prompts.NotesFocus = *p.NotesFocus
		}
		if p.PrepFocus != nil {
			pack.Prompts.PrepFocus = *p.PrepFocus
		}
		if p.RecapTone != nil {
			pack.Prompts.RecapTone = *p.RecapTone
		}
		if p.ExtractFocus != nil {
			pack.Prompts.ExtractFocus = *p.ExtractFocus
		}
		if p.CriticFocus != nil {
			pack.Prompts.CriticFocus = *p.CriticFocus
		}
		return true, nil

	case ActionEditBroadcast:
		var p struct {
			PersonaKey            *string   `json:"persona_key,omitempty"`
			Title                 *string   `json:"title,omitempty"`
			ScheduleIntervalHours *int      `json:"schedule_interval_hours,omitempty"`
			BackgroundTemplates   *[]string `json:"background_templates,omitempty"`
			IncludeFronts         *bool     `json:"include_fronts,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if p.PersonaKey == nil && p.Title == nil && p.ScheduleIntervalHours == nil &&
			p.BackgroundTemplates == nil && p.IncludeFronts == nil {
			return false, fmt.Errorf("at least one broadcast field must be specified")
		}
		if pack.Broadcast == nil {
			pack.Broadcast = &campaignpack.BroadcastSpec{}
		}
		if p.PersonaKey != nil {
			pack.Broadcast.PersonaKey = *p.PersonaKey
		}
		if p.Title != nil {
			pack.Broadcast.Title = *p.Title
		}
		if p.ScheduleIntervalHours != nil {
			pack.Broadcast.ScheduleIntervalHours = *p.ScheduleIntervalHours
		}
		if p.BackgroundTemplates != nil {
			pack.Broadcast.BackgroundTemplates = *p.BackgroundTemplates
		}
		if p.IncludeFronts != nil {
			pack.Broadcast.IncludeFronts = *p.IncludeFronts
		}
		return true, nil

	case ActionToggleModule:
		var p struct {
			Module  string `json:"module"`
			Enabled *bool  `json:"enabled"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		mod := strings.TrimSpace(p.Module)
		if mod == "" {
			return false, fmt.Errorf("module is required")
		}
		if p.Enabled == nil {
			return false, fmt.Errorf("enabled boolean is required")
		}
		if pack.Modules == nil {
			pack.Modules = make(map[string]bool)
		}
		pack.Modules[mod] = *p.Enabled
		return true, nil

	case ActionSetApproval:
		var p struct {
			Kind string                    `json:"kind"`
			Mode campaignpack.ApprovalMode `json:"mode"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		kind := strings.TrimSpace(p.Kind)
		if kind == "" {
			return false, fmt.Errorf("kind is required")
		}
		if pack.ApprovalPolicies == nil {
			pack.ApprovalPolicies = make(map[string]campaignpack.ApprovalMode)
		}
		pack.ApprovalPolicies[kind] = p.Mode
		return true, nil

	// --- DM operational actions ---
	case ActionSetClock:
		var p struct {
			Key          string              `json:"key"`
			Label        string              `json:"label"`
			Unit         string              `json:"unit,omitempty"`
			MaxValue     int64               `json:"max_value"`
			CurrentValue *int64              `json:"current_value,omitempty"`
			Direction    trackers.Direction  `json:"direction,omitempty"`
			HardCapped   bool                `json:"hard_capped,omitempty"`
			Visibility   trackers.Visibility `json:"visibility,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		dir := p.Direction
		if dir == "" {
			dir = trackers.DirectionCountUp
		}
		vis := p.Visibility
		if vis == "" {
			vis = trackers.VisibilityPublic
		}
		cur := int64(0)
		if p.CurrentValue != nil {
			cur = *p.CurrentValue
		} else if dir == trackers.DirectionCountDown {
			cur = p.MaxValue
		}
		clk := trackers.Clock{
			Key:          strings.TrimSpace(p.Key),
			Label:        strings.TrimSpace(p.Label),
			Unit:         strings.TrimSpace(p.Unit),
			CurrentValue: cur,
			MaxValue:     p.MaxValue,
			Direction:    dir,
			HardCapped:   p.HardCapped,
			Visibility:   vis,
		}
		if err := trackers.ValidateClock(clk); err != nil {
			return false, err
		}
		return false, nil

	case ActionTickClock:
		var p struct {
			Key    string `json:"key"`
			Delta  int64  `json:"delta"`
			Reason string `json:"reason,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if strings.TrimSpace(p.Key) == "" {
			return false, fmt.Errorf("key is required")
		}
		if p.Delta == 0 {
			return false, fmt.Errorf("delta must be non-zero")
		}
		return false, nil

	case ActionResetClock:
		var p struct {
			Key    string `json:"key"`
			Reason string `json:"reason,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if strings.TrimSpace(p.Key) == "" {
			return false, fmt.Errorf("key is required")
		}
		return false, nil

	case ActionAdjustMeter:
		var p struct {
			CharacterID   string `json:"character_id,omitempty"`
			CharacterName string `json:"character_name,omitempty"`
			Key           string `json:"key"`
			Label         string `json:"label,omitempty"`
			Delta         int64  `json:"delta"`
			Reason        string `json:"reason,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if strings.TrimSpace(p.CharacterID) == "" && strings.TrimSpace(p.CharacterName) == "" {
			return false, fmt.Errorf("character_id or character_name is required")
		}
		if strings.TrimSpace(p.CharacterID) != "" {
			if _, err := uuid.Parse(strings.TrimSpace(p.CharacterID)); err != nil {
				return false, fmt.Errorf("character_id must be a valid UUID")
			}
		}
		if strings.TrimSpace(p.Key) == "" {
			return false, fmt.Errorf("key is required")
		}
		if p.Delta == 0 {
			return false, fmt.Errorf("delta must be non-zero")
		}
		return false, nil

	case ActionSendDrop:
		var p struct {
			RecipientUserID string              `json:"recipient_user_id"`
			Kind            drops.Kind          `json:"kind"`
			Title           string              `json:"title"`
			SealedSummary   string              `json:"sealed_summary"`
			RevealPayload   drops.RevealPayload `json:"reveal_payload"`
			PersonaKey      string              `json:"persona_key,omitempty"`
			OptInTag        string              `json:"opt_in_tag,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if err := drops.ValidateDrop(p.RecipientUserID, p.Kind, p.Title, p.SealedSummary, p.OptInTag, p.RevealPayload); err != nil {
			return false, err
		}
		if pk := strings.TrimSpace(p.PersonaKey); pk != "" {
			if _, ok := pack.Personas[pk]; !ok {
				return false, fmt.Errorf("persona_key %q is not defined in campaign pack", pk)
			}
		}
		return false, nil

	case ActionInviteEvent:
		var p struct {
			EventKey     string `json:"event_key"`
			TargetUserID string `json:"target_user_id"`
			HookNote     string `json:"hook_note,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		key := strings.TrimSpace(p.EventKey)
		if key == "" {
			return false, fmt.Errorf("event_key is required")
		}
		if _, ok := pack.Events[key]; !ok {
			return false, fmt.Errorf("event_key %q is not defined in campaign pack", key)
		}
		if strings.TrimSpace(p.TargetUserID) == "" {
			return false, fmt.Errorf("target_user_id is required")
		}
		return false, nil

	case ActionTriggerWorldTick:
		var p struct {
			FrontKey string `json:"front_key,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if fk := strings.TrimSpace(p.FrontKey); fk != "" {
			if _, ok := pack.Fronts[fk]; !ok {
				return false, fmt.Errorf("front_key %q is not defined in campaign pack", fk)
			}
		}
		return false, nil

	case ActionTriggerBroadcast:
		var p struct {
			Note string `json:"note,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		return false, nil

	default:
		return false, fmt.Errorf("unsupported action kind %q", act.Kind)
	}
}

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}
