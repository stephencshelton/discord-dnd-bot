package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// sanitizedDrop omits RevealPayload entirely so an unclaimed sealed drop's
// reveal_text or mechanical rewards can never leak to a player before claim.
type sanitizedDrop struct {
	ID            uuid.UUID  `json:"id"`
	Kind          string     `json:"kind"`
	Title         string     `json:"title"`
	PersonaKey    string     `json:"persona_key,omitempty"`
	SealedSummary string     `json:"sealed_summary"`
	OptInTag      string     `json:"opt_in_tag,omitempty"`
	Status        string     `json:"status"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

func sanitizeUnclaimedDrop(d db.SealedDrop) sanitizedDrop {
	return sanitizedDrop{
		ID:            d.ID,
		Kind:          string(d.Kind),
		Title:         d.Title,
		PersonaKey:    d.PersonaKey,
		SealedSummary: d.SealedSummary,
		OptInTag:      d.OptInTag,
		Status:        string(d.Status),
		ExpiresAt:     d.ExpiresAt,
		CreatedAt:     d.CreatedAt,
	}
}

func (r *Registry) registerReadTools() {
	// --- Player + DM read tools ---
	r.register(ToolSpec{
		Name:        "get_my_overview",
		Description: "Return the caller's own character overview, VTT sheet snapshot, personal meters, public campaign clocks, claimable sealed drop summaries, offered event invites, and recent async events.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Handler:     r.handleGetMyOverview,
	})
	r.register(ToolSpec{
		Name:        "list_available_events",
		Description: "List between-session async event types defined in the campaign pack. Players only see player-accessible events; DMs see all events including dm_only.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Handler:     r.handleListAvailableEvents,
	})
	r.register(ToolSpec{
		Name:        "list_shop_catalog",
		Description: "List purchasable storefront items and crafting recipes from the campaign pack, optionally filtered by category.",
		Parameters: json.RawMessage(`{
			"type":"object",
			"properties":{
				"category":{"type":"string","description":"Optional category name filter (case-insensitive)."}
			},
			"additionalProperties":false
		}`),
		Handler: r.handleListShopCatalog,
	})
	r.register(ToolSpec{
		Name:        "get_my_drops",
		Description: "List the caller's claimable sealed drops (sealed summaries only, never unclaimed reveal contents) and opt-in tag preferences.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Handler:     r.handleGetMyDrops,
	})
	r.register(ToolSpec{
		Name:        "list_vtt_actors",
		Description: "List synced external VTT (Foundry) actors and their Discord user links. DMs see all synced actors plus campaign player characters for matching; players see only their own linked actors and unlinked actors.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Handler:     r.handleListVTTActors,
	})

	// --- DM-only read tools ---
	r.register(ToolSpec{
		Name:        "get_campaign_config",
		Description: "Inspect the active campaign's declarative campaign pack configuration, optionally narrowed to a single section.",
		Parameters: json.RawMessage(`{
			"type":"object",
			"properties":{
				"section":{
					"type":"string",
					"enum":["all","modules","personas","channels","formulas","approval_policies","events","catalog","fronts","broadcast","prompts","downtime_budget","invite_roll"],
					"description":"Section of the campaign pack to return (defaults to all)."
				}
			},
			"additionalProperties":false
		}`),
		AllowedRole: RoleDM,
		Handler:     r.handleGetCampaignConfig,
	})
	r.register(ToolSpec{
		Name:        "list_clocks_and_meters",
		Description: "List all campaign clocks (including dm_only clocks) and all player character meters.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		AllowedRole: RoleDM,
		Handler:     r.handleListClocksAndMeters,
	})
	r.register(ToolSpec{
		Name:        "list_world_state",
		Description: "List campaign world entities, off-screen world fronts, VTT character snapshots, and pending state proposals.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		AllowedRole: RoleDM,
		Handler:     r.handleListWorldState,
	})
	r.register(ToolSpec{
		Name:        "list_invites_and_events",
		Description: "List pending DM-review event invites and recent campaign async events across all players.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		AllowedRole: RoleDM,
		Handler:     r.handleListInvitesAndEvents,
	})
	r.register(ToolSpec{
		Name:        "list_vtt_tokens",
		Description: "List VTT bridge token metadata (id, label, active status, created_at, last_used_at, revoked_at) for the active campaign. Token secrets and hashes are never returned.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		AllowedRole: RoleDM,
		Handler:     r.handleListVTTTokens,
	})
}

func (r *Registry) handleGetMyOverview(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	camp, err := r.store.GetCampaign(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("load campaign: %w", err)
	}

	// Hardcode userID to execCtx.ActorUserID — never trust model arguments for identity.
	userID := execCtx.ActorUserID
	pcs, err := r.store.ListPCs(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list player characters: %w", err)
	}
	var myPC *db.PlayerCharacter
	for i := range pcs {
		if pcs[i].DiscordUserID == userID {
			pc := pcs[i]
			myPC = &pc
			break
		}
	}

	var myMeters []trackers.CharacterTracker
	if myPC != nil {
		myMeters, err = r.store.ListCharacterTrackers(ctx, execCtx.CampaignID, &myPC.ID)
		if err != nil {
			return nil, fmt.Errorf("list character trackers: %w", err)
		}
	}

	snap, err := r.store.GetCharacterSnapshotByUser(ctx, execCtx.CampaignID, userID)
	if err != nil && !errors.Is(err, vtt.ErrNotFound) && !errors.Is(err, db.ErrNotFound) {
		return nil, fmt.Errorf("get character snapshot: %w", err)
	}
	var (
		effectiveSnap    *vtt.SheetSnapshot
		pendingSyncCount int
		proj             *vtt.ProjectedSnapshot
	)
	if snap != nil {
		pending, perr := r.store.ListPendingOutboxByActor(ctx, execCtx.CampaignID, snap.ExternalActorID)
		if perr != nil {
			return nil, fmt.Errorf("list pending vtt outbox: %w", perr)
		}
		proj = vtt.ProjectSnapshot(snap, pending)
		effectiveSnap = proj.EffectiveSnapshot()
		pendingSyncCount = proj.PendingSyncCount
	}

	// Hardcode includeDMOnly=false so get_my_overview never leaks DM-only clocks.
	clocks, err := r.store.ListClocks(ctx, execCtx.CampaignID, false)
	if err != nil {
		return nil, fmt.Errorf("list public clocks: %w", err)
	}

	rawDrops, err := r.store.ListClaimableDropsForUser(ctx, execCtx.CampaignID, userID, defaultReadListLimit)
	if err != nil {
		return nil, fmt.Errorf("list claimable drops: %w", err)
	}
	dropsSummary := make([]sanitizedDrop, 0, len(rawDrops))
	for _, d := range rawDrops {
		dropsSummary = append(dropsSummary, sanitizeUnclaimedDrop(d))
	}

	offeredInvites, err := r.store.ListOfferedEventInvitesForUser(ctx, execCtx.CampaignID, userID, defaultReadListLimit)
	if err != nil {
		return nil, fmt.Errorf("list offered event invites: %w", err)
	}

	events, err := r.store.ListAsyncEvents(ctx, execCtx.CampaignID, userID, defaultReadListLimit)
	if err != nil {
		return nil, fmt.Errorf("list async events: %w", err)
	}

	out := map[string]any{
		"campaign": map[string]any{
			"id":      camp.ID,
			"name":    camp.Name,
			"system":  camp.System,
			"premise": camp.Premise,
		},
		"character":              myPC,
		"vtt_snapshot":           effectiveSnap,
		"vtt_pending_sync_count": pendingSyncCount,
		"meters":                 myMeters,
		"public_clocks":          clocks,
		"claimable_drops":        dropsSummary,
		"offered_invites":        offeredInvites,
		"recent_events":          events,
	}
	if proj != nil {
		if len(proj.AvailableCurrencies) > 0 {
			out["vtt_available_currencies"] = proj.AvailableCurrencies
		}
		if len(proj.PendingItemAdditions) > 0 {
			out["vtt_pending_item_additions"] = proj.PendingItemAdditions
		}
		if len(proj.PendingItemRemovals) > 0 {
			out["vtt_pending_item_removals"] = proj.PendingItemRemovals
		}
	}
	return out, nil
}

func (r *Registry) handleListAvailableEvents(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	camp, err := r.store.GetCampaign(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("load campaign: %w", err)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return nil, fmt.Errorf("parse campaign pack: %w", err)
	}

	keys := make([]string, 0, len(pack.Events))
	for k := range pack.Events {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	type eventSummary struct {
		Key          string `json:"key"`
		Label        string `json:"label"`
		Description  string `json:"description,omitempty"`
		Mode         string `json:"mode"`
		Access       string `json:"access"`
		PersonaKey   string `json:"persona_key,omitempty"`
		ClockKey     string `json:"clock_key,omitempty"`
		ClockCost    int64  `json:"clock_cost,omitempty"`
		MeterCostKey string `json:"meter_cost_key,omitempty"`
		MeterCost    int64  `json:"meter_cost,omitempty"`
		CurrencyKey  string `json:"currency_key,omitempty"`
		CurrencyCost int64  `json:"currency_cost,omitempty"`
		MaxTurns     int    `json:"max_turns"`
		ApprovalKind string `json:"approval_kind"`
		DMOnly       bool   `json:"dm_only,omitempty"`
		InviteWeight int    `json:"invite_weight,omitempty"`
		FormulaKey   string `json:"formula_key,omitempty"`
		StatKey      string `json:"stat_key,omitempty"`
	}

	out := make([]eventSummary, 0, len(keys))
	for _, k := range keys {
		spec := pack.Events[k]
		// Players must never see dm_only event definitions.
		if execCtx.Role != RoleDM && spec.IsDMOnly() {
			continue
		}
		out = append(out, eventSummary{
			Key:          k,
			Label:        spec.Label,
			Description:  spec.Description,
			Mode:         string(spec.Mode),
			Access:       string(spec.EffectiveAccess()),
			PersonaKey:   spec.PersonaKey,
			ClockKey:     spec.ClockKey,
			ClockCost:    spec.ClockCost,
			MeterCostKey: spec.MeterCostKey,
			MeterCost:    spec.MeterCost,
			CurrencyKey:  spec.CurrencyKey,
			CurrencyCost: spec.CurrencyCost,
			MaxTurns:     spec.EffectiveMaxTurns(),
			ApprovalKind: spec.EffectiveApprovalKind(),
			DMOnly:       spec.IsDMOnly(),
			InviteWeight: spec.InviteWeight,
			FormulaKey:   spec.FormulaKey,
			StatKey:      spec.StatKey,
		})
	}
	return map[string]any{"events": out}, nil
}

func (r *Registry) handleListShopCatalog(ctx context.Context, execCtx ExecContext, args json.RawMessage) (any, error) {
	var in struct {
		Category string `json:"category"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArguments, err)
	}
	filterCat := strings.ToLower(strings.TrimSpace(in.Category))

	camp, err := r.store.GetCampaign(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("load campaign: %w", err)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return nil, fmt.Errorf("parse campaign pack: %w", err)
	}

	type itemEntry struct {
		Key       string                       `json:"key"`
		Spec      campaignpack.CatalogItemSpec `json:"spec"`
		SellPrice int                          `json:"sell_price"`
	}
	type recipeEntry struct {
		Key  string                         `json:"key"`
		Spec campaignpack.CatalogRecipeSpec `json:"spec"`
	}

	items := make([]itemEntry, 0)
	recipes := make([]recipeEntry, 0)
	sellRatio := campaignpack.DefaultCatalogSellRatio
	if pack.Catalog != nil {
		sellRatio = pack.Catalog.EffectiveSellRatio()
		itemKeys := make([]string, 0, len(pack.Catalog.Items))
		for k := range pack.Catalog.Items {
			itemKeys = append(itemKeys, k)
		}
		slices.Sort(itemKeys)
		for _, k := range itemKeys {
			spec := pack.Catalog.Items[k]
			if filterCat != "" && !strings.EqualFold(strings.TrimSpace(spec.Category), filterCat) {
				continue
			}
			items = append(items, itemEntry{
				Key:       k,
				Spec:      spec,
				SellPrice: spec.EffectiveSellPrice(sellRatio),
			})
		}

		recipeKeys := make([]string, 0, len(pack.Catalog.Recipes))
		for k := range pack.Catalog.Recipes {
			recipeKeys = append(recipeKeys, k)
		}
		slices.Sort(recipeKeys)
		for _, k := range recipeKeys {
			spec := pack.Catalog.Recipes[k]
			if filterCat != "" && !strings.EqualFold(strings.TrimSpace(spec.Category), filterCat) {
				continue
			}
			recipes = append(recipes, recipeEntry{Key: k, Spec: spec})
		}
	}

	return map[string]any{
		"sell_ratio": sellRatio,
		"items":      items,
		"recipes":    recipes,
	}, nil
}

func (r *Registry) handleGetMyDrops(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	// Always scope to execCtx.ActorUserID and sanitize every unclaimed drop.
	rawDrops, err := r.store.ListClaimableDropsForUser(ctx, execCtx.CampaignID, execCtx.ActorUserID, defaultReadListLimit)
	if err != nil {
		return nil, fmt.Errorf("list claimable drops: %w", err)
	}
	sanitized := make([]sanitizedDrop, 0, len(rawDrops))
	for _, d := range rawDrops {
		sanitized = append(sanitized, sanitizeUnclaimedDrop(d))
	}

	optIns, err := r.store.ListPlayerDropOptIns(ctx, execCtx.CampaignID, execCtx.ActorUserID)
	if err != nil {
		return nil, fmt.Errorf("list drop opt-ins: %w", err)
	}

	return map[string]any{
		"drops":   sanitized,
		"opt_ins": optIns,
	}, nil
}

func (r *Registry) handleGetCampaignConfig(ctx context.Context, execCtx ExecContext, args json.RawMessage) (any, error) {
	var in struct {
		Section string `json:"section"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArguments, err)
	}
	section := strings.ToLower(strings.TrimSpace(in.Section))
	if section == "" {
		section = "all"
	}

	camp, err := r.store.GetCampaign(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("load campaign: %w", err)
	}
	pack, err := campaignpack.Parse(camp.Config)
	if err != nil {
		return nil, fmt.Errorf("parse campaign pack: %w", err)
	}

	switch section {
	case "all":
		return map[string]any{"section": "all", "config_hash": ConfigHash(camp.Config), "pack": pack}, nil
	case "modules":
		return map[string]any{"section": section, "modules": pack.Modules}, nil
	case "personas":
		return map[string]any{"section": section, "personas": pack.Personas}, nil
	case "channels":
		return map[string]any{"section": section, "channels": pack.Channels}, nil
	case "formulas":
		return map[string]any{"section": section, "formulas": pack.Formulas}, nil
	case "approval_policies":
		return map[string]any{"section": section, "approval_policies": pack.ApprovalPolicies}, nil
	case "events":
		return map[string]any{"section": section, "events": pack.Events}, nil
	case "catalog":
		return map[string]any{"section": section, "catalog": pack.Catalog}, nil
	case "fronts":
		return map[string]any{"section": section, "fronts": pack.Fronts}, nil
	case "broadcast":
		return map[string]any{"section": section, "broadcast": pack.Broadcast}, nil
	case "prompts":
		return map[string]any{"section": section, "prompts": pack.Prompts}, nil
	case "downtime_budget":
		return map[string]any{"section": section, "downtime_budget": pack.DowntimeBudget}, nil
	case "invite_roll":
		return map[string]any{"section": section, "invite_roll": pack.InviteRoll}, nil
	default:
		return nil, fmt.Errorf("%w: unknown config section %q", ErrInvalidArguments, in.Section)
	}
}

func (r *Registry) handleListClocksAndMeters(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	clocks, err := r.store.ListClocks(ctx, execCtx.CampaignID, true)
	if err != nil {
		return nil, fmt.Errorf("list clocks: %w", err)
	}
	meters, err := r.store.ListCharacterTrackers(ctx, execCtx.CampaignID, nil)
	if err != nil {
		return nil, fmt.Errorf("list character trackers: %w", err)
	}
	pcs, err := r.store.ListPCs(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list player characters: %w", err)
	}
	pcNames := make(map[uuid.UUID]string, len(pcs))
	for _, pc := range pcs {
		pcNames[pc.ID] = pc.Name
	}

	type meterView struct {
		CharacterID   uuid.UUID `json:"character_id"`
		CharacterName string    `json:"character_name,omitempty"`
		Key           string    `json:"key"`
		Label         string    `json:"label"`
		Value         int64     `json:"value"`
		MinValue      *int64    `json:"min_value,omitempty"`
		MaxValue      *int64    `json:"max_value,omitempty"`
	}
	meterViews := make([]meterView, 0, len(meters))
	for _, m := range meters {
		meterViews = append(meterViews, meterView{
			CharacterID:   m.CharacterID,
			CharacterName: pcNames[m.CharacterID],
			Key:           m.Key,
			Label:         m.Label,
			Value:         m.Value,
			MinValue:      m.MinValue,
			MaxValue:      m.MaxValue,
		})
	}

	return map[string]any{
		"clocks": clocks,
		"meters": meterViews,
	}, nil
}

func (r *Registry) handleListWorldState(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	entities, err := r.store.ListAllWorldEntities(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list world entities: %w", err)
	}
	fronts, err := r.store.ListWorldFronts(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list world fronts: %w", err)
	}
	snapshots, err := r.store.ListCharacterSnapshots(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list character snapshots: %w", err)
	}
	proposals, err := r.store.ListPendingProposalsForCampaign(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list pending proposals: %w", err)
	}

	return map[string]any{
		"entities":          entities,
		"fronts":            fronts,
		"snapshots":         snapshots,
		"pending_proposals": proposals,
	}, nil
}

func (r *Registry) handleListInvitesAndEvents(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	invites, err := r.store.ListPendingEventInvites(ctx, execCtx.CampaignID, defaultReadListLimit)
	if err != nil {
		return nil, fmt.Errorf("list pending event invites: %w", err)
	}
	events, err := r.store.ListAsyncEvents(ctx, execCtx.CampaignID, "", defaultReadListLimit)
	if err != nil {
		return nil, fmt.Errorf("list async events: %w", err)
	}
	return map[string]any{
		"pending_invites": invites,
		"async_events":    events,
	}, nil
}

// EffectiveActorOwner resolves the effective Discord user linked to a synced
// VTT actor: an explicit vtt_actor_links row takes precedence over the legacy
// snapshot discord_user_id column.
func EffectiveActorOwner(a vtt.ActorWithLink) (discordUserID string, explicitLink bool) {
	if a.Link != nil {
		return strings.TrimSpace(a.Link.DiscordUserID), true
	}
	return strings.TrimSpace(a.Snapshot.DiscordUserID), false
}

type vttActorView struct {
	ExternalActorID   string     `json:"external_actor_id"`
	ActorName         string     `json:"actor_name"`
	ActorType         string     `json:"actor_type,omitempty"`
	DiscordUserID     string     `json:"discord_user_id,omitempty"`
	PlayerCharacterID *uuid.UUID `json:"player_character_id,omitempty"`
	IsPrimary         bool       `json:"is_primary,omitempty"`
	ExplicitLink      bool       `json:"explicit_link"`
	SyncedAt          time.Time  `json:"synced_at,omitempty"`
}

type vttPlayerCharacterRef struct {
	ID            uuid.UUID `json:"id"`
	Name          string    `json:"name"`
	DiscordUserID string    `json:"discord_user_id,omitempty"`
	Class         string    `json:"class,omitempty"`
	Race          string    `json:"race,omitempty"`
	Level         int       `json:"level,omitempty"`
}

func (r *Registry) handleListVTTActors(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	actors, err := r.store.ListVTTActorsWithLinks(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list vtt actors: %w", err)
	}

	views := make([]vttActorView, 0, len(actors))
	for _, a := range actors {
		ownerID, explicit := EffectiveActorOwner(a)
		// RolePlayer must never see another player's linked actors or Discord
		// user IDs — return only actors already linked to the caller plus
		// currently unlinked actors available for self-linking.
		if execCtx.Role != RoleDM && ownerID != "" && ownerID != execCtx.ActorUserID {
			continue
		}
		v := vttActorView{
			ExternalActorID: a.Snapshot.ExternalActorID,
			ActorName:       a.Snapshot.Name,
			ActorType:       a.Snapshot.ActorType,
			DiscordUserID:   ownerID,
			ExplicitLink:    explicit,
			SyncedAt:        a.Snapshot.SyncedAt,
		}
		if a.Link != nil {
			v.PlayerCharacterID = a.Link.PlayerCharacterID
			v.IsPrimary = a.Link.IsPrimary
		}
		views = append(views, v)
	}

	if execCtx.Role != RoleDM {
		return map[string]any{
			"actors": views,
		}, nil
	}

	pcs, err := r.store.ListPCs(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list player characters: %w", err)
	}
	pcRefs := make([]vttPlayerCharacterRef, 0, len(pcs))
	for _, pc := range pcs {
		pcRefs = append(pcRefs, vttPlayerCharacterRef{
			ID:            pc.ID,
			Name:          pc.Name,
			DiscordUserID: pc.DiscordUserID,
			Class:         pc.Class,
			Race:          pc.Race,
			Level:         pc.Level,
		})
	}
	return map[string]any{
		"actors":            views,
		"player_characters": pcRefs,
	}, nil
}

// vttBridgeTokenView intentionally omits TokenHash and any secret material so
// bridge token metadata can be inspected safely by DM Copilot.
type vttBridgeTokenView struct {
	ID         uuid.UUID  `json:"id"`
	Label      string     `json:"label"`
	Active     bool       `json:"active"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

func (r *Registry) handleListVTTTokens(ctx context.Context, execCtx ExecContext, _ json.RawMessage) (any, error) {
	if execCtx.Role != RoleDM {
		return nil, fmt.Errorf("%w: list_vtt_tokens requires role %q", ErrUnauthorized, RoleDM)
	}
	tokens, err := r.store.ListBridgeTokens(ctx, execCtx.CampaignID)
	if err != nil {
		return nil, fmt.Errorf("list vtt bridge tokens: %w", err)
	}
	views := make([]vttBridgeTokenView, 0, len(tokens))
	for _, tok := range tokens {
		views = append(views, vttBridgeTokenView{
			ID:         tok.ID,
			Label:      tok.Label,
			Active:     tok.RevokedAt == nil,
			CreatedAt:  tok.CreatedAt,
			LastUsedAt: tok.LastUsedAt,
			RevokedAt:  tok.RevokedAt,
		})
	}
	return map[string]any{
		"tokens": views,
	}, nil
}
