package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/catalog"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/drops"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Plan action kind constants. Each kind belongs strictly to either RolePlayer
// or RoleDM and is enforced on every propose_plan call.
const (
	// Shared (role-scoped) action kinds.
	ActionLinkVTTActor = "link_vtt_actor"

	// Player-allowed action kinds.
	ActionShopBuy      = "shop_buy"
	ActionShopSell     = "shop_sell"
	ActionShopUse      = "shop_use"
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
	// #nosec G101 -- Action kind enum name, not a hardcoded credential.
	ActionManageVTTToken = "manage_vtt_token"

	// MaxShopBuyQuantity caps a single shop_buy action's quantity so one
	// approved plan step cannot trigger an unbounded loop of sequential
	// catalog_orders transactions against Discord's interaction budget.
	MaxShopBuyQuantity = 10

	// maxBridgeTokenLabelRunes bounds bridge token labels so Action Plan Cards,
	// receipts, and ephemeral copy notices stay concise and legible.
	maxBridgeTokenLabelRunes = 100

	// maxStepPreviewRunes bounds optional free-text snippets (hook notes,
	// reasons) inside FormatActionStep so Action Plan Card lines stay compact.
	maxStepPreviewRunes = 60
)

var configActionKinds = map[string]bool{
	ActionUpsertPersona: true,
	ActionUpsertEvent:   true,
	ActionEditPrompts:   true,
	ActionEditBroadcast: true,
	ActionToggleModule:  true,
	ActionSetApproval:   true,
}

// IsConfigAction reports whether actionKind mutates the campaign pack JSON.
func IsConfigAction(actionKind string) bool {
	return configActionKinds[actionKind]
}

// PlanHasConfigAction reports whether any action in actions mutates the
// campaign pack JSON (requiring optimistic concurrency verification via
// config_hash before execution).
func PlanHasConfigAction(actions []PlanAction) bool {
	for _, a := range actions {
		if IsConfigAction(a.Kind) {
			return true
		}
	}
	return false
}

// PlanNeedsBroadcastSync reports whether any action in actions modifies
// broadcast settings or module toggles, requiring SyncBroadcastSchedule after
// persisting the updated campaign pack.
func PlanNeedsBroadcastSync(actions []PlanAction) bool {
	for _, a := range actions {
		if a.Kind == ActionEditBroadcast || a.Kind == ActionToggleModule {
			return true
		}
	}
	return false
}

var playerActionKinds = map[string]bool{
	ActionShopBuy:      true,
	ActionShopSell:     true,
	ActionShopUse:      true,
	ActionShopCraft:    true,
	ActionStartEvent:   true,
	ActionClaimDrop:    true,
	ActionSetDropOptIn: true,
	ActionLinkVTTActor: true,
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
	ActionLinkVTTActor:     true,
	ActionManageVTTToken:   true,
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

// AllowedActionsForRole returns the sorted list of action kinds permitted for
// role, derived directly from the RBAC maps so tool schemas, error messages,
// and runtime checks share a single source of truth.
func AllowedActionsForRole(role Role) []string {
	var src map[string]bool
	switch role {
	case RolePlayer:
		src = playerActionKinds
	case RoleDM:
		src = dmActionKinds
	default:
		return nil
	}
	out := make([]string, 0, len(src))
	for k := range src {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

const (
	proposePlanBaseDescription = "Validate and stage up to 5 role-authorized actions into a pending execution plan for explicit user confirmation. " +
		"Mutations are never applied immediately; invalid parameters or campaign pack schema errors are returned without persisting a plan."

	proposePlanDMParamRef = " Action params by kind: " +
		"upsert_persona:{key,persona:{name,instructions,style?,appearance?,color?}}; " +
		"upsert_event:{key,event:{label,mode,description?,access?,persona_key?,max_turns?,clock_key?,clock_cost?,meter_cost_key?,meter_cost?,currency_key?,currency_cost?,formula_key?,stat_key?,approval_kind?,success_outcome?,failure_outcome?}}; " +
		"edit_prompts:{voice_style?,art_style?,notes_focus?,prep_focus?,recap_tone?,extract_focus?,critic_focus?}; " +
		"edit_broadcast:{persona_key?,title?,schedule_interval_hours?,background_templates?,include_fronts?}; " +
		"toggle_module:{module,enabled}; " +
		"set_approval:{kind,mode}; " +
		"set_clock:{key,label,max_value,unit?,current_value?,direction?,hard_capped?,visibility?}; " +
		"tick_clock:{key,delta,reason?}; " +
		"reset_clock:{key,reason?}; " +
		"adjust_meter:{character_name? or character_id?,key,delta,label?,reason?}; " +
		"send_drop:{recipient_user_id,kind,title,sealed_summary,reveal_payload:{reveal_text,...},persona_key?,opt_in_tag?}; " +
		"invite_event:{event_key,target_user_id,hook_note?}; " +
		"trigger_world_tick:{front_key?}; " +
		"trigger_broadcast:{note?}; " +
		"link_vtt_actor:{external_actor_id,discord_user_id?,player_character_id?,is_primary?,unlink?}; " +
		"manage_vtt_token:{operation:\"create\"|\"revoke\",label?,token_id?}."

	proposePlanPlayerParamRef = " Action params by kind: " +
		"shop_buy:{item_key,quantity?}; " +
		"shop_sell:{item_key,quantity?}; " +
		"shop_use:{item_key,quantity?}; " +
		"shop_craft:{recipe_key}; " +
		"start_event:{event_key,note?}; " +
		"claim_drop:{drop_id,decision:\"open\"|\"accept\"|\"decline\"}; " +
		"set_drop_opt_in:{opt_in_tag,enabled}; " +
		"link_vtt_actor:{external_actor_id,is_primary?}."
)

func proposePlanDefinitionForRole(role Role) (string, json.RawMessage) {
	desc := proposePlanBaseDescription
	switch role {
	case RoleDM:
		desc += proposePlanDMParamRef
	case RolePlayer:
		desc += proposePlanPlayerParamRef
	}

	kindProp := map[string]any{
		"type":        "string",
		"description": "Role-authorized action kind.",
	}
	if allowed := AllowedActionsForRole(role); len(allowed) > 0 {
		kindProp["enum"] = allowed
	}

	schema := map[string]any{
		"type":     "object",
		"required": []string{"summary", "actions"},
		"properties": map[string]any{
			"summary": map[string]any{
				"type":        "string",
				"description": "Short human-readable summary of what this plan will do.",
			},
			"actions": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": MaxPlanActions,
				"items": map[string]any{
					"type":     "object",
					"required": []string{"kind", "params"},
					"properties": map[string]any{
						"kind": kindProp,
						"params": map[string]any{
							"type":        "object",
							"description": "Action-specific parameters matching the chosen kind.",
						},
					},
					"additionalProperties": false,
				},
			},
		},
		"additionalProperties": false,
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		// Schema is built exclusively from static JSON-safe maps/slices; panic
		// surfaces any programmer bug immediately in unit tests.
		panic(fmt.Sprintf("marshal propose_plan schema for role %q: %v", role, err))
	}
	return desc, json.RawMessage(raw)
}

func (r *Registry) registerPlanTools() {
	r.register(ToolSpec{
		Name:              "propose_plan",
		Description:       proposePlanBaseDescription,
		DefinitionForRole: proposePlanDefinitionForRole,
		Handler:           r.handleProposePlan,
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
	plannedRemovals := make(map[string]int64)
	stepPreviews := make([]string, 0, len(in.Actions))
	for idx, act := range in.Actions {
		if !AllowedActionForRole(execCtx.Role, act.Kind) {
			return nil, fmt.Errorf("%w: action[%d] kind %q is not permitted for role %q (allowed kinds: %s)",
				ErrUnauthorized, idx, act.Kind, execCtx.Role, strings.Join(AllowedActionsForRole(execCtx.Role), ", "))
		}
		if len(bytes.TrimSpace(act.Params)) == 0 {
			return nil, fmt.Errorf("%w: action[%d] (%s): params object is required", ErrInvalidArguments, idx, act.Kind)
		}
		mutated, err := r.validateAndDryRunAction(ctx, execCtx, pack, act, plannedRemovals)
		if err != nil {
			if errors.Is(err, ErrUnauthorized) {
				return nil, fmt.Errorf("action[%d] (%s): %w", idx, act.Kind, err)
			}
			return nil, fmt.Errorf("%w: action[%d] (%s): %w", ErrInvalidArguments, idx, act.Kind, err)
		}
		if mutated {
			packMutated = true
		}
		stepPreviews = append(stepPreviews, FormatActionStepWithPack(act, pack))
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
		"plan_id":       plan.ID,
		"summary":       plan.Summary,
		"action_count":  len(in.Actions),
		"step_previews": stepPreviews,
		"config_hash":   plan.ConfigHash,
		"status":        plan.Status,
		"expires_at":    plan.ExpiresAt,
	}, nil
}

// validateAndDryRunAction validates one action's parameters and, for
// campaignpack mutations, applies the change onto the scratch pack so the
// combined pack can be validated via pack.Marshal(). Returns true when pack was
// modified.
func (r *Registry) validateAndDryRunAction(ctx context.Context, execCtx ExecContext, pack *campaignpack.Pack, act PlanAction, plannedRemovals map[string]int64) (bool, error) {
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
		if p.Quantity > MaxShopBuyQuantity {
			return false, fmt.Errorf("quantity must be <= %d", MaxShopBuyQuantity)
		}
		return false, nil

	case ActionShopSell:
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
		spec, ok := pack.Catalog.Items[key]
		if !ok {
			return false, fmt.Errorf("item_key %q does not exist in campaign catalog", key)
		}
		if p.Quantity < 0 {
			return false, fmt.Errorf("quantity must be >= 1 when specified")
		}
		if p.Quantity > MaxShopBuyQuantity {
			return false, fmt.Errorf("quantity must be <= %d", MaxShopBuyQuantity)
		}
		qty := p.Quantity
		if qty == 0 {
			qty = 1
		}
		unitSell := spec.EffectiveSellPrice(pack.Catalog.EffectiveSellRatio())
		if unitSell <= 0 || strings.TrimSpace(spec.CurrencyKey) == "" {
			return false, fmt.Errorf("item %q cannot be sold", spec.Name)
		}
		snap, err := r.store.GetCharacterSnapshotByUser(ctx, execCtx.CampaignID, execCtx.ActorUserID)
		if errors.Is(err, vtt.ErrNotFound) || (err == nil && snap == nil) {
			return false, catalog.ErrNoSyncedSheet
		}
		if err != nil {
			return false, fmt.Errorf("load character snapshot: %w", err)
		}
		pendingMuts, err := r.store.ListPendingOutboxByActor(ctx, execCtx.CampaignID, snap.ExternalActorID)
		if err != nil {
			return false, fmt.Errorf("list pending outbox mutations: %w", err)
		}
		pendingRemoved := pendingRemovedFromMutations(pendingMuts)
		for k, rem := range plannedRemovals {
			pendingRemoved[k] += rem
		}
		if err := catalog.ValidateSellInventory(snap, spec.Name, qty, pendingRemoved); err != nil {
			return false, err
		}
		if plannedRemovals != nil {
			plannedRemovals[strings.ToLower(strings.TrimSpace(spec.Name))] += int64(qty)
		}
		return false, nil

	case ActionShopUse:
		var p struct {
			ItemKey  string `json:"item_key,omitempty"`
			Item     string `json:"item,omitempty"`
			Quantity int    `json:"quantity,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		if !pack.ModuleEnabled("catalog") {
			return false, fmt.Errorf("the catalog storefront module is disabled")
		}
		rawItem := strings.TrimSpace(p.ItemKey)
		if rawItem == "" {
			rawItem = strings.TrimSpace(p.Item)
		}
		if rawItem == "" {
			return false, fmt.Errorf("item_key (or item) is required")
		}
		if p.Quantity < 0 {
			return false, fmt.Errorf("quantity must be >= 1 when specified")
		}
		if p.Quantity > MaxShopBuyQuantity {
			return false, fmt.Errorf("quantity must be <= %d", MaxShopBuyQuantity)
		}
		qty := p.Quantity
		if qty == 0 {
			qty = 1
		}
		snap, err := r.store.GetCharacterSnapshotByUser(ctx, execCtx.CampaignID, execCtx.ActorUserID)
		if errors.Is(err, vtt.ErrNotFound) || (err == nil && snap == nil) {
			return false, catalog.ErrNoSyncedSheet
		}
		if err != nil {
			return false, fmt.Errorf("load character snapshot: %w", err)
		}
		pendingMuts, err := r.store.ListPendingOutboxByActor(ctx, execCtx.CampaignID, snap.ExternalActorID)
		if err != nil {
			return false, fmt.Errorf("list pending outbox mutations: %w", err)
		}
		pendingRemoved := pendingRemovedFromMutations(pendingMuts)
		for k, rem := range plannedRemovals {
			pendingRemoved[k] += rem
		}
		_, itemName, _ := catalog.ResolveOwnedItem(pack, snap, rawItem)
		if err := catalog.ValidateUseInventory(snap, itemName, qty, pendingRemoved); err != nil {
			return false, err
		}
		if plannedRemovals != nil {
			plannedRemovals[strings.ToLower(strings.TrimSpace(itemName))] += int64(qty)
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
	case ActionUpsertPersona, ActionUpsertEvent, ActionEditPrompts, ActionEditBroadcast, ActionToggleModule, ActionSetApproval:
		if _, err := ApplyConfigAction(pack, act); err != nil {
			return false, err
		}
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

	case ActionLinkVTTActor:
		var p struct {
			ExternalActorID   string `json:"external_actor_id"`
			DiscordUserID     string `json:"discord_user_id,omitempty"`
			PlayerCharacterID string `json:"player_character_id,omitempty"`
			IsPrimary         *bool  `json:"is_primary,omitempty"`
			Unlink            bool   `json:"unlink,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		actorID := strings.TrimSpace(p.ExternalActorID)
		if actorID == "" {
			return false, fmt.Errorf("external_actor_id is required")
		}
		targetUserID := strings.TrimSpace(p.DiscordUserID)
		pcIDStr := strings.TrimSpace(p.PlayerCharacterID)
		var parsedPCID uuid.UUID
		if pcIDStr != "" {
			id, err := uuid.Parse(pcIDStr)
			if err != nil {
				return false, fmt.Errorf("player_character_id must be a valid UUID")
			}
			parsedPCID = id
		}

		if execCtx.Role == RolePlayer {
			if p.Unlink {
				return false, fmt.Errorf("%w: players cannot unlink VTT actors", ErrUnauthorized)
			}
			if targetUserID != "" && targetUserID != execCtx.ActorUserID {
				return false, fmt.Errorf("%w: players can only link VTT actors to themselves", ErrUnauthorized)
			}
			actors, err := r.store.ListVTTActorsWithLinks(ctx, execCtx.CampaignID)
			if err != nil {
				return false, fmt.Errorf("list vtt actors: %w", err)
			}
			found := false
			for _, a := range actors {
				if a.Snapshot.ExternalActorID != actorID {
					continue
				}
				found = true
				ownerID, _ := EffectiveActorOwner(a)
				// Anti-hijack guard: players may only claim unlinked actors or
				// update their own already-linked actors (e.g. toggling is_primary).
				if ownerID != "" && ownerID != execCtx.ActorUserID {
					return false, fmt.Errorf("%w: VTT actor %q is already linked to another player", ErrUnauthorized, actorID)
				}
				break
			}
			if !found {
				return false, fmt.Errorf("VTT actor %q was not found in this campaign", actorID)
			}
			if parsedPCID != uuid.Nil {
				pcs, err := r.store.ListPCs(ctx, execCtx.CampaignID)
				if err != nil {
					return false, fmt.Errorf("list player characters: %w", err)
				}
				ownsPC := false
				for _, pc := range pcs {
					if pc.ID == parsedPCID && pc.DiscordUserID == execCtx.ActorUserID {
						ownsPC = true
						break
					}
				}
				if !ownsPC {
					return false, fmt.Errorf("%w: player_character_id %q does not belong to caller", ErrUnauthorized, pcIDStr)
				}
			}
			return false, nil
		}

		// RoleDM validation.
		if p.Unlink {
			if targetUserID != "" {
				return false, fmt.Errorf("discord_user_id must be omitted when unlink is true")
			}
			if pcIDStr != "" {
				return false, fmt.Errorf("player_character_id must be omitted when unlink is true")
			}
			return false, nil
		}
		if targetUserID == "" {
			return false, fmt.Errorf("discord_user_id is required when linking a VTT actor as DM")
		}
		actors, err := r.store.ListVTTActorsWithLinks(ctx, execCtx.CampaignID)
		if err != nil {
			return false, fmt.Errorf("list vtt actors: %w", err)
		}
		found := false
		for _, a := range actors {
			if a.Snapshot.ExternalActorID == actorID {
				found = true
				break
			}
		}
		if !found {
			return false, fmt.Errorf("VTT actor %q was not found in this campaign", actorID)
		}
		return false, nil

	case ActionManageVTTToken:
		if execCtx.Role != RoleDM {
			return false, fmt.Errorf("%w: manage_vtt_token is restricted to DM Copilot", ErrUnauthorized)
		}
		var p struct {
			Operation string `json:"operation"`
			Label     string `json:"label,omitempty"`
			TokenID   string `json:"token_id,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return false, err
		}
		op := strings.ToLower(strings.TrimSpace(p.Operation))
		switch op {
		case "create":
			label := strings.TrimSpace(p.Label)
			if label == "" {
				return false, fmt.Errorf("label is required when operation is create")
			}
			if n := utf8.RuneCountInString(label); n > maxBridgeTokenLabelRunes {
				return false, fmt.Errorf("label exceeds max length (%d > %d)", n, maxBridgeTokenLabelRunes)
			}
			if strings.TrimSpace(p.TokenID) != "" {
				return false, fmt.Errorf("token_id must be omitted when operation is create")
			}
		case "revoke":
			if _, err := uuid.Parse(strings.TrimSpace(p.TokenID)); err != nil {
				return false, fmt.Errorf("token_id must be a valid UUID when operation is revoke")
			}
		default:
			return false, fmt.Errorf("operation must be \"create\" or \"revoke\"")
		}
		return false, nil

	default:
		return false, fmt.Errorf("unsupported action kind %q", act.Kind)
	}
}

// ApplyConfigAction applies a single campaign-config PlanAction onto pack and
// returns a concise human-readable receipt describing the mutation. Shared by
// propose_plan dry-run validation and live gateway plan execution so both paths
// enforce identical field semantics.
func ApplyConfigAction(pack *campaignpack.Pack, act PlanAction) (string, error) {
	switch act.Kind {
	case ActionUpsertPersona:
		var p struct {
			Key     string `json:"key"`
			Persona struct {
				Name         string  `json:"name"`
				Instructions string  `json:"instructions"`
				Style        string  `json:"style,omitempty"`
				Appearance   *string `json:"appearance,omitempty"`
				Color        int     `json:"color,omitempty"`
			} `json:"persona"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return "", err
		}
		key := strings.TrimSpace(p.Key)
		if key == "" {
			return "", fmt.Errorf("key is required")
		}
		if pack.Personas == nil {
			pack.Personas = make(map[string]campaignpack.Persona)
		}
		appearance := ""
		if existing, ok := pack.Personas[key]; ok {
			appearance = existing.Appearance
		}
		if p.Persona.Appearance != nil {
			appearance = *p.Persona.Appearance
		}
		pack.Personas[key] = campaignpack.Persona{
			Name:         p.Persona.Name,
			Instructions: p.Persona.Instructions,
			Style:        p.Persona.Style,
			Appearance:   appearance,
			Color:        p.Persona.Color,
		}
		if name := strings.TrimSpace(p.Persona.Name); name != "" {
			return fmt.Sprintf("Updated persona `%s` (%s)", key, name), nil
		}
		return fmt.Sprintf("Updated persona `%s`", key), nil

	case ActionUpsertEvent:
		var p struct {
			Key   string                     `json:"key"`
			Event campaignpack.EventTypeSpec `json:"event"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return "", err
		}
		key := strings.TrimSpace(p.Key)
		if key == "" {
			return "", fmt.Errorf("key is required")
		}
		if pack.Events == nil {
			pack.Events = make(map[string]campaignpack.EventTypeSpec)
		}
		pack.Events[key] = p.Event
		if label := strings.TrimSpace(p.Event.Label); label != "" {
			return fmt.Sprintf("Updated event `%s` (%s)", key, label), nil
		}
		return fmt.Sprintf("Updated event `%s`", key), nil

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
			return "", err
		}
		if p.VoiceStyle == nil && p.ArtStyle == nil && p.NotesFocus == nil &&
			p.PrepFocus == nil && p.RecapTone == nil && p.ExtractFocus == nil && p.CriticFocus == nil {
			return "", fmt.Errorf("at least one prompt tuning field must be specified")
		}
		if pack.Prompts == nil {
			pack.Prompts = &campaignpack.PromptTuning{}
		}
		var updated []string
		if p.VoiceStyle != nil {
			pack.Prompts.VoiceStyle = *p.VoiceStyle
			updated = append(updated, "voice_style")
		}
		if p.ArtStyle != nil {
			pack.Prompts.ArtStyle = *p.ArtStyle
			updated = append(updated, "art_style")
		}
		if p.NotesFocus != nil {
			pack.Prompts.NotesFocus = *p.NotesFocus
			updated = append(updated, "notes_focus")
		}
		if p.PrepFocus != nil {
			pack.Prompts.PrepFocus = *p.PrepFocus
			updated = append(updated, "prep_focus")
		}
		if p.RecapTone != nil {
			pack.Prompts.RecapTone = *p.RecapTone
			updated = append(updated, "recap_tone")
		}
		if p.ExtractFocus != nil {
			pack.Prompts.ExtractFocus = *p.ExtractFocus
			updated = append(updated, "extract_focus")
		}
		if p.CriticFocus != nil {
			pack.Prompts.CriticFocus = *p.CriticFocus
			updated = append(updated, "critic_focus")
		}
		return fmt.Sprintf("Updated prompt tuning (%s)", strings.Join(updated, ", ")), nil

	case ActionEditBroadcast:
		var p struct {
			PersonaKey            *string   `json:"persona_key,omitempty"`
			Title                 *string   `json:"title,omitempty"`
			ScheduleIntervalHours *int      `json:"schedule_interval_hours,omitempty"`
			BackgroundTemplates   *[]string `json:"background_templates,omitempty"`
			IncludeFronts         *bool     `json:"include_fronts,omitempty"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return "", err
		}
		if p.PersonaKey == nil && p.Title == nil && p.ScheduleIntervalHours == nil &&
			p.BackgroundTemplates == nil && p.IncludeFronts == nil {
			return "", fmt.Errorf("at least one broadcast field must be specified")
		}
		if pack.Broadcast == nil {
			pack.Broadcast = &campaignpack.BroadcastSpec{}
		}
		var updated []string
		if p.PersonaKey != nil {
			pack.Broadcast.PersonaKey = *p.PersonaKey
			updated = append(updated, "persona_key")
		}
		if p.Title != nil {
			pack.Broadcast.Title = *p.Title
			updated = append(updated, "title")
		}
		if p.ScheduleIntervalHours != nil {
			pack.Broadcast.ScheduleIntervalHours = *p.ScheduleIntervalHours
			updated = append(updated, "schedule_interval_hours")
		}
		if p.BackgroundTemplates != nil {
			pack.Broadcast.BackgroundTemplates = *p.BackgroundTemplates
			updated = append(updated, "background_templates")
		}
		if p.IncludeFronts != nil {
			pack.Broadcast.IncludeFronts = *p.IncludeFronts
			updated = append(updated, "include_fronts")
		}
		return fmt.Sprintf("Updated broadcast settings (%s)", strings.Join(updated, ", ")), nil

	case ActionToggleModule:
		var p struct {
			Module  string `json:"module"`
			Enabled *bool  `json:"enabled"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return "", err
		}
		mod := strings.TrimSpace(p.Module)
		if mod == "" {
			return "", fmt.Errorf("module is required")
		}
		if p.Enabled == nil {
			return "", fmt.Errorf("enabled boolean is required")
		}
		if pack.Modules == nil {
			pack.Modules = make(map[string]bool)
		}
		pack.Modules[mod] = *p.Enabled
		state := "disabled"
		if *p.Enabled {
			state = "enabled"
		}
		return fmt.Sprintf("Set module `%s` to %s", mod, state), nil

	case ActionSetApproval:
		var p struct {
			Kind string                    `json:"kind"`
			Mode campaignpack.ApprovalMode `json:"mode"`
		}
		if err := decodeStrictJSON(act.Params, &p); err != nil {
			return "", err
		}
		kind := strings.TrimSpace(p.Kind)
		if kind == "" {
			return "", fmt.Errorf("kind is required")
		}
		if pack.ApprovalPolicies == nil {
			pack.ApprovalPolicies = make(map[string]campaignpack.ApprovalMode)
		}
		pack.ApprovalPolicies[kind] = p.Mode
		return fmt.Sprintf("Set approval policy `%s` → `%s`", kind, p.Mode), nil

	default:
		return "", fmt.Errorf("action kind %q is not a campaign config action", act.Kind)
	}
}

// FormatActionStepWithPack renders a concise, human-readable one-line
// description of a PlanAction using campaign pack metadata when available
// (avoiding raw item slugs on Action Plan Cards).
func FormatActionStepWithPack(act PlanAction, pack *campaignpack.Pack) string {
	if act.Kind == ActionShopSell && pack != nil && pack.Catalog != nil {
		var p struct {
			ItemKey  string `json:"item_key"`
			Quantity int    `json:"quantity"`
		}
		if json.Unmarshal(act.Params, &p) == nil {
			key := strings.TrimSpace(p.ItemKey)
			if spec, ok := pack.Catalog.Items[key]; ok {
				qty := p.Quantity
				if qty <= 0 {
					qty = 1
				}
				total := int64(spec.EffectiveSellPrice(pack.Catalog.EffectiveSellRatio())) * int64(qty)
				if total > 0 && strings.TrimSpace(spec.CurrencyKey) != "" {
					if qty > 1 {
						return fmt.Sprintf("Sell %d× %s for %d %s", qty, spec.Name, total, spec.CurrencyKey)
					}
					return fmt.Sprintf("Sell %s for %d %s", spec.Name, total, spec.CurrencyKey)
				}
				if qty > 1 {
					return fmt.Sprintf("Sell %d× %s", qty, spec.Name)
				}
				return fmt.Sprintf("Sell %s", spec.Name)
			}
		}
	}
	if act.Kind == ActionShopUse {
		var p struct {
			ItemKey  string `json:"item_key"`
			Item     string `json:"item"`
			Quantity int    `json:"quantity"`
		}
		if json.Unmarshal(act.Params, &p) == nil {
			raw := strings.TrimSpace(p.ItemKey)
			if raw == "" {
				raw = strings.TrimSpace(p.Item)
			}
			if raw != "" {
				qty := p.Quantity
				if qty <= 0 {
					qty = 1
				}
				_, displayName, _ := catalog.ResolveOwnedItem(pack, nil, raw)
				return fmt.Sprintf("Use %d× %s", qty, displayName)
			}
		}
	}
	return FormatActionStep(act)
}

// pendingRemovedFromMutations aggregates pending or dispatched remove_item and
// use_item quantities by normalized lowercase item name so dry-run inventory
// checks match the transactional store guard.
func pendingRemovedFromMutations(muts []vtt.Mutation) map[string]int64 {
	out := make(map[string]int64)
	for _, m := range muts {
		if m.Kind != vtt.MutationRemoveItem && m.Kind != vtt.MutationUseItem {
			continue
		}
		if m.Status != vtt.StatusPending && m.Status != vtt.StatusDispatched {
			continue
		}
		name, _ := m.Payload["name"].(string)
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			continue
		}
		var qty int64
		switch v := m.Payload["quantity"].(type) {
		case int:
			qty = int64(v)
		case int64:
			qty = v
		case float64:
			qty = int64(v)
		}
		if qty > 0 {
			out[key] += qty
		}
	}
	return out
}

// FormatActionStep renders a concise, human-readable one-line description of a
// PlanAction for Action Plan Cards in Discord.
func FormatActionStep(act PlanAction) string {
	switch act.Kind {
	case ActionShopBuy:
		var p struct {
			ItemKey  string `json:"item_key"`
			Quantity int    `json:"quantity"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.ItemKey) != "" {
			if p.Quantity > 1 {
				return fmt.Sprintf("Buy %dx `%s`", p.Quantity, strings.TrimSpace(p.ItemKey))
			}
			return fmt.Sprintf("Buy `%s`", strings.TrimSpace(p.ItemKey))
		}
	case ActionShopSell:
		var p struct {
			ItemKey  string `json:"item_key"`
			Quantity int    `json:"quantity"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.ItemKey) != "" {
			if p.Quantity > 1 {
				return fmt.Sprintf("Sell %d× `%s`", p.Quantity, strings.TrimSpace(p.ItemKey))
			}
			return fmt.Sprintf("Sell `%s`", strings.TrimSpace(p.ItemKey))
		}
	case ActionShopUse:
		var p struct {
			ItemKey  string `json:"item_key"`
			Item     string `json:"item"`
			Quantity int    `json:"quantity"`
		}
		if json.Unmarshal(act.Params, &p) == nil {
			raw := strings.TrimSpace(p.ItemKey)
			if raw == "" {
				raw = strings.TrimSpace(p.Item)
			}
			if raw != "" {
				qty := p.Quantity
				if qty <= 0 {
					qty = 1
				}
				return fmt.Sprintf("Use %d× %s", qty, raw)
			}
		}
	case ActionShopCraft:
		var p struct {
			RecipeKey string `json:"recipe_key"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.RecipeKey) != "" {
			return fmt.Sprintf("Craft `%s`", strings.TrimSpace(p.RecipeKey))
		}
	case ActionStartEvent:
		var p struct {
			EventKey string `json:"event_key"`
			Note     string `json:"note"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.EventKey) != "" {
			if note := strings.TrimSpace(p.Note); note != "" {
				return fmt.Sprintf("Start event `%s` (%s)", strings.TrimSpace(p.EventKey), truncateRunes(note, maxStepPreviewRunes))
			}
			return fmt.Sprintf("Start event `%s`", strings.TrimSpace(p.EventKey))
		}
	case ActionClaimDrop:
		var p struct {
			DropID   string `json:"drop_id"`
			Decision string `json:"decision"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.DropID) != "" {
			dec := strings.TrimSpace(p.Decision)
			if dec == "" {
				dec = "claim"
			}
			return fmt.Sprintf("%s sealed drop `%s`", dec, strings.TrimSpace(p.DropID))
		}
	case ActionSetDropOptIn:
		var p struct {
			OptInTag string `json:"opt_in_tag"`
			Enabled  *bool  `json:"enabled"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.OptInTag) != "" && p.Enabled != nil {
			verb := "Disable"
			if *p.Enabled {
				verb = "Enable"
			}
			return fmt.Sprintf("%s drop opt-in `%s`", verb, strings.TrimSpace(p.OptInTag))
		}
	case ActionUpsertPersona:
		var p struct {
			Key     string               `json:"key"`
			Persona campaignpack.Persona `json:"persona"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Key) != "" {
			if name := strings.TrimSpace(p.Persona.Name); name != "" {
				return fmt.Sprintf("Upsert persona `%s` (%s)", strings.TrimSpace(p.Key), name)
			}
			return fmt.Sprintf("Upsert persona `%s`", strings.TrimSpace(p.Key))
		}
	case ActionUpsertEvent:
		var p struct {
			Key   string                     `json:"key"`
			Event campaignpack.EventTypeSpec `json:"event"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Key) != "" {
			if label := strings.TrimSpace(p.Event.Label); label != "" {
				return fmt.Sprintf("Upsert event `%s` (%s)", strings.TrimSpace(p.Key), label)
			}
			return fmt.Sprintf("Upsert event `%s`", strings.TrimSpace(p.Key))
		}
	case ActionEditPrompts:
		return "Update campaign prompt tuning"
	case ActionEditBroadcast:
		return "Update broadcast configuration"
	case ActionToggleModule:
		var p struct {
			Module  string `json:"module"`
			Enabled *bool  `json:"enabled"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Module) != "" && p.Enabled != nil {
			verb := "Disable"
			if *p.Enabled {
				verb = "Enable"
			}
			return fmt.Sprintf("%s module `%s`", verb, strings.TrimSpace(p.Module))
		}
	case ActionSetApproval:
		var p struct {
			Kind string `json:"kind"`
			Mode string `json:"mode"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Kind) != "" {
			return fmt.Sprintf("Set approval policy `%s` → `%s`", strings.TrimSpace(p.Kind), strings.TrimSpace(p.Mode))
		}
	case ActionSetClock:
		var p struct {
			Key      string `json:"key"`
			Label    string `json:"label"`
			MaxValue int64  `json:"max_value"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Key) != "" {
			return fmt.Sprintf("Set clock `%s` (%s, max %d)", strings.TrimSpace(p.Key), strings.TrimSpace(p.Label), p.MaxValue)
		}
	case ActionTickClock:
		var p struct {
			Key    string `json:"key"`
			Delta  int64  `json:"delta"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Key) != "" {
			base := fmt.Sprintf("Tick clock `%s` by `%+d`", strings.TrimSpace(p.Key), p.Delta)
			if r := strings.TrimSpace(p.Reason); r != "" {
				return fmt.Sprintf("%s (%s)", base, truncateRunes(r, maxStepPreviewRunes))
			}
			return base
		}
	case ActionResetClock:
		var p struct {
			Key    string `json:"key"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Key) != "" {
			base := fmt.Sprintf("Reset clock `%s`", strings.TrimSpace(p.Key))
			if r := strings.TrimSpace(p.Reason); r != "" {
				return fmt.Sprintf("%s (%s)", base, truncateRunes(r, maxStepPreviewRunes))
			}
			return base
		}
	case ActionAdjustMeter:
		var p struct {
			CharacterID   string `json:"character_id"`
			CharacterName string `json:"character_name"`
			Key           string `json:"key"`
			Delta         int64  `json:"delta"`
			Reason        string `json:"reason"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Key) != "" {
			target := strings.TrimSpace(p.CharacterName)
			if target == "" {
				target = strings.TrimSpace(p.CharacterID)
			}
			base := fmt.Sprintf("Adjust meter `%s` for %s by `%+d`", strings.TrimSpace(p.Key), target, p.Delta)
			if r := strings.TrimSpace(p.Reason); r != "" {
				return fmt.Sprintf("%s (%s)", base, truncateRunes(r, maxStepPreviewRunes))
			}
			return base
		}
	case ActionSendDrop:
		var p struct {
			RecipientUserID string `json:"recipient_user_id"`
			Kind            string `json:"kind"`
			Title           string `json:"title"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.Title) != "" {
			return fmt.Sprintf("Send sealed %s **%s** to <@%s>", strings.TrimSpace(p.Kind), strings.TrimSpace(p.Title), strings.TrimSpace(p.RecipientUserID))
		}
	case ActionInviteEvent:
		var p struct {
			EventKey     string `json:"event_key"`
			TargetUserID string `json:"target_user_id"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.EventKey) != "" {
			return fmt.Sprintf("Invite <@%s> to event `%s`", strings.TrimSpace(p.TargetUserID), strings.TrimSpace(p.EventKey))
		}
	case ActionTriggerWorldTick:
		var p struct {
			FrontKey string `json:"front_key"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.FrontKey) != "" {
			return fmt.Sprintf("Trigger world tick for front `%s`", strings.TrimSpace(p.FrontKey))
		}
		return "Trigger world tick for all active fronts"
	case ActionTriggerBroadcast:
		return "Trigger in-world broadcast"
	case ActionLinkVTTActor:
		var p struct {
			ExternalActorID string `json:"external_actor_id"`
			DiscordUserID   string `json:"discord_user_id"`
			IsPrimary       *bool  `json:"is_primary"`
			Unlink          bool   `json:"unlink"`
		}
		if json.Unmarshal(act.Params, &p) == nil && strings.TrimSpace(p.ExternalActorID) != "" {
			actorID := strings.TrimSpace(p.ExternalActorID)
			if p.Unlink {
				return fmt.Sprintf("Unlink VTT actor `%s`", actorID)
			}
			primarySuffix := ""
			if p.IsPrimary == nil || *p.IsPrimary {
				primarySuffix = " (primary)"
			}
			if uid := strings.TrimSpace(p.DiscordUserID); uid != "" {
				return fmt.Sprintf("Link VTT actor `%s` to <@%s>%s", actorID, uid, primarySuffix)
			}
			return fmt.Sprintf("Link VTT actor `%s` to your account%s", actorID, primarySuffix)
		}
	case ActionManageVTTToken:
		var p struct {
			Operation string `json:"operation"`
			Label     string `json:"label"`
			TokenID   string `json:"token_id"`
		}
		if json.Unmarshal(act.Params, &p) == nil {
			switch strings.ToLower(strings.TrimSpace(p.Operation)) {
			case "create":
				if label := strings.TrimSpace(p.Label); label != "" {
					return fmt.Sprintf("Mint VTT bridge token **%s** (delivered privately)", label)
				}
				return "Mint VTT bridge token (delivered privately)"
			case "revoke":
				if tid := strings.TrimSpace(p.TokenID); tid != "" {
					return fmt.Sprintf("Revoke VTT bridge token `%s`", tid)
				}
				return "Revoke VTT bridge token"
			}
		}
	}
	return fmt.Sprintf("Run `%s`", act.Kind)
}

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}
