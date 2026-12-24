// Package campaignpack defines the declarative, RPG-system-agnostic campaign
// configuration pack schema, strict JSON parser/validator, and bounded integer
// formula evaluator.
//
// Campaign packs let a DM opt into optional features (modules), define
// reusable personas, bind Discord channels, declare named DC/check formulas,
// and override per-kind approval policies — all persisted in campaigns.config
// as JSONB. An empty pack ({}) keeps every optional module disabled and
// defaults approval policies to dm_review.
package campaignpack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// Schema version and structural bounds. These are safety caps on untrusted
// Discord attachment imports, not operational deployment knobs.
const (
	// SupportedVersion is the current campaign pack schema version. Version 0
	// (omitted in "{}") is normalized to SupportedVersion on parse.
	SupportedVersion = 1

	// MaxPackBytes caps raw serialized pack size (64 KiB) so a large uploaded
	// file cannot bloat gateway memory or PostgreSQL JSONB storage.
	MaxPackBytes = 64 * 1024

	// MaxModules caps the number of feature toggle entries in one pack.
	MaxModules = 64

	// MaxPersonas caps the number of persona definitions in one pack.
	MaxPersonas = 16

	// MaxFormulas caps the number of named arithmetic formulas in one pack.
	MaxFormulas = 64

	// MaxApprovalPolicies caps the number of approval-policy overrides.
	MaxApprovalPolicies = 64

	// MaxEventTypes caps the number of between-session async event definitions
	// in one pack so Discord command summaries stay readable.
	MaxEventTypes = 32

	// MaxEventTurns caps persona-thread turns so a misconfigured pack cannot
	// trigger unbounded LLM token burn.
	MaxEventTurns = 20

	// DefaultFormulaSceneMaxTurns is the single-resolution turn count for
	// formula_scene events when max_turns is omitted.
	DefaultFormulaSceneMaxTurns = 1

	// DefaultPersonaThreadMaxTurns is the default turn cap for persona_thread
	// events when max_turns is omitted.
	DefaultPersonaThreadMaxTurns = 5

	// MaxEventDescriptionLen bounds an event type's short Discord description.
	MaxEventDescriptionLen = 500

	// MaxEventOutcomePromptLen bounds optional rubric/outcome guidance passed
	// to the worker model.
	MaxEventOutcomePromptLen = 1000

	// MaxEventSummaryLen bounds outcome summary templates written to ledger/proposals.
	MaxEventSummaryLen = 300

	// MaxStatusRefLen bounds Foundry status IDs or Compendium ActiveEffect UUIDs
	// (e.g. "Compendium.<pack>.ActiveEffect.<id>") on event outcomes without
	// allowing arbitrary prose.
	MaxStatusRefLen = 256

	// MaxCatalogItems caps storefront item entries in one campaign pack so
	// Discord pagination and JSONB size remain predictable.
	MaxCatalogItems = 128

	// MaxCatalogRecipes caps crafting recipes in one campaign pack.
	MaxCatalogRecipes = 64

	// MaxRecipeInputs caps required inventory ingredients per crafting recipe.
	MaxRecipeInputs = 10

	// MaxCatalogCategoryLen bounds item/recipe category labels used in Discord
	// filters and embed headings.
	MaxCatalogCategoryLen = 64

	// DefaultCatalogSellRatio is the default resale value multiplier (50% of
	// buy price, floored) when CatalogSpec.SellRatio is omitted, matching
	// standard tabletop RPG resale conventions (5e/PF2e/DCC).
	DefaultCatalogSellRatio = 0.5

	// MaxFronts caps the number of off-screen fronts/groups declared in one
	// campaign pack so scheduled ticks and Discord summaries stay bounded.
	MaxFronts = 32

	// MaxFrontTriggerRules caps conditional hook rules on a single front so
	// one tick cannot fan out into unbounded proposals or ledger rows.
	MaxFrontTriggerRules = 8

	// DefaultFrontMaxProgress is the default progress ceiling for a front when
	// max_progress is omitted.
	DefaultFrontMaxProgress = 6

	// MaxFrontProgress caps a front's progress ceiling so progress bars remain
	// meaningful and readable.
	MaxFrontProgress = 100

	// MaxFrontGoalLen bounds a front's goal description.
	MaxFrontGoalLen = 500

	// MaxFrontHookTitleLen bounds a trigger rule's hook title.
	MaxFrontHookTitleLen = 120

	// MaxFrontHookSummaryLen bounds a trigger rule's hook summary.
	MaxFrontHookSummaryLen = 500

	// MaxBroadcastTemplates caps optional background/ambient templates declared
	// on a campaign's broadcast spec so prompt context stays bounded.
	MaxBroadcastTemplates = 16

	// MaxKeyLen bounds map keys (module names, persona keys, formula names,
	// approval policy kinds) so Discord summaries stay readable.
	MaxKeyLen = 64

	// MaxPersonaNameLen bounds a persona's display name (matches Discord's
	// embed author/title readability range).
	MaxPersonaNameLen = 100

	// MaxPersonaInstructionsLen bounds a persona's system instructions so a
	// single persona cannot crowd out campaign context in downstream prompts.
	MaxPersonaInstructionsLen = 2000

	// MaxPersonaStyleLen bounds the optional short style label on a persona.
	MaxPersonaStyleLen = 200

	// MaxPersonaAppearanceLen bounds a persona's optional visual appearance
	// description injected into /art prompts so a single persona cannot crowd
	// out the user's scene description or other matched subjects.
	MaxPersonaAppearanceLen = 1000

	// MaxEmbedColor is the maximum valid 24-bit RGB integer for Discord embeds.
	MaxEmbedColor = 0xFFFFFF

	// MaxChannelIDLen bounds Discord snowflake IDs (64-bit unsigned decimal
	// integers are at most 20 digits; 32 leaves margin without allowing prose).
	MaxChannelIDLen = 32

	// MaxPromptVoiceStyleRunes bounds campaign-wide voice/style preferences so
	// pack prose cannot crowd out grounding rules or session context.
	MaxPromptVoiceStyleRunes = 400

	// MaxPromptArtStyleRunes bounds custom image-generation style hints so the
	// user's scene description remains the dominant part of the art prompt.
	MaxPromptArtStyleRunes = 300

	// MaxPromptFocusRunes bounds per-surface focus guidance (notes_focus,
	// prep_focus, extract_focus) so instructions stay concise and subordinate
	// to core system rules.
	MaxPromptFocusRunes = 600

	// MaxPromptRecapToneRunes bounds /recap tone preferences so recall stays
	// tight within its 120-word budget.
	MaxPromptRecapToneRunes = 300

	// MaxPromptCriticFocusRunes bounds critic filter focus preferences so the
	// editor's selectivity rules stay dominant.
	MaxPromptCriticFocusRunes = 400

	// MinInviteRollChancePercent and MaxInviteRollChancePercent bound the
	// per-PC post-session invite roll probability percentage in [1, 100].
	MinInviteRollChancePercent = 1
	MaxInviteRollChancePercent = 100
)

// ApprovalMode controls whether a proposed campaign-state or action change
// requires explicit DM approval or may be applied automatically.
type ApprovalMode string

const (
	// ApprovalModeDMReview requires a human DM to approve the proposal before
	// it touches canon. This is the safe default.
	ApprovalModeDMReview ApprovalMode = "dm_review"

	// ApprovalModeAuto allows the configured action/proposal kind to proceed
	// without manual DM review.
	ApprovalModeAuto ApprovalMode = "auto"
)

// ValidApprovalMode reports whether m is a recognized approval mode.
func ValidApprovalMode(m ApprovalMode) bool {
	return m == ApprovalModeDMReview || m == ApprovalModeAuto
}

// Persona describes an optional voice/persona configuration for a campaign
// surface. Any prompt builder that injects Persona.Instructions or
// Persona.Style must still fence untrusted user/transcript inputs separately.
type Persona struct {
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
	Style        string `json:"style,omitempty"`
	Appearance   string `json:"appearance,omitempty"`
	Color        int    `json:"color,omitempty"`
}

// ChannelBindings holds optional Discord channel IDs bound to specific
// campaign workflows. Empty strings mean unbound.
type ChannelBindings struct {
	BroadcastChannelID string `json:"broadcast_channel_id,omitempty"`
	DowntimeChannelID  string `json:"downtime_channel_id,omitempty"`
	AuditLogChannelID  string `json:"audit_log_channel_id,omitempty"`
}

// EventMode selects how a between-session async event resolves.
type EventMode string

const (
	// EventModeFormulaScene resolves a deterministic check (named pack formula
	// + character stat + d20) with bounded outcomes and optional persona narration.
	EventModeFormulaScene EventMode = "formula_scene"

	// EventModePersonaThread runs a turn-bounded Discord thread exchange with
	// a configured persona before resolving bounded outcomes.
	EventModePersonaThread EventMode = "persona_thread"
)

// ValidEventMode reports whether m is a recognized async event mode.
func ValidEventMode(m EventMode) bool {
	return m == EventModeFormulaScene || m == EventModePersonaThread
}

// EventAccess controls who may initiate an async event via /event start vs
// /event invite.
type EventAccess string

const (
	// EventAccessPlayer allows any player in the server to initiate the event
	// with /event start (default when access is omitted).
	EventAccessPlayer EventAccess = "player"

	// EventAccessDMOnly restricts initiation to a DM / server manager via
	// /event invite (or /event start with Manage Server).
	EventAccessDMOnly EventAccess = "dm_only"
)

// ValidEventAccess reports whether a is empty (defaults to player) or a
// recognized EventAccess value.
func ValidEventAccess(a EventAccess) bool {
	return a == "" || a == EventAccessPlayer || a == EventAccessDMOnly
}

// EventOutcomeSpec defines the bounded mechanical and ledger effects of an
// event outcome branch (e.g., success vs. failure). All fields are optional so
// a campaign can emit ledger-only notes, meter deltas, currency deltas, VTT
// item grants, or VTT status/condition toggles.
type EventOutcomeSpec struct {
	LedgerSummary string `json:"ledger_summary,omitempty"`
	MeterKey      string `json:"meter_key,omitempty"`
	MeterDelta    int64  `json:"meter_delta,omitempty"`
	CurrencyKey   string `json:"currency_key,omitempty"`
	CurrencyDelta int64  `json:"currency_delta,omitempty"`
	GrantItemRef  string `json:"grant_item_ref,omitempty"`
	ApplyStatus   string `json:"apply_status,omitempty"`
	RemoveStatus  string `json:"remove_status,omitempty"`
}

// DowntimeBudgetSpec declares an optional per-character downtime action budget
// meter that refills automatically when a session completes (and on demand via
// /meter refill). Campaigns choose their own system-agnostic meter key and
// display label.
type DowntimeBudgetSpec struct {
	MeterKey     string `json:"meter_key"`
	Label        string `json:"label,omitempty"`
	RefillAmount int64  `json:"refill_amount"`
	MaxAmount    int64  `json:"max_amount,omitempty"`
}

// EffectiveLabel returns Label when non-empty, falling back to MeterKey.
func (d DowntimeBudgetSpec) EffectiveLabel() string {
	if l := strings.TrimSpace(d.Label); l != "" {
		return l
	}
	return strings.TrimSpace(d.MeterKey)
}

// InviteRollSpec configures optional post-session weighted random invite
// rolls for dm_only events (#89). Each active PC rolls ChancePercent (1..100)
// to receive one weighted suggestion; MaxPerSession caps total rolled invites
// per session (0 means no extra cap beyond the party size).
type InviteRollSpec struct {
	ChancePercent int `json:"chance_percent"`
	MaxPerSession int `json:"max_per_session,omitempty"`
}

// EventTypeSpec declares one reusable between-session async activity in a
// campaign pack. Zero hardcoded setting flavor lives in the engine; campaigns
// populate this map with their own activities, costs, formulas, and personas.
type EventTypeSpec struct {
	Label          string            `json:"label"`
	Description    string            `json:"description,omitempty"`
	Mode           EventMode         `json:"mode"`
	Access         EventAccess       `json:"access,omitempty"`
	InviteWeight   int               `json:"invite_weight,omitempty"`
	PersonaKey     string            `json:"persona_key,omitempty"`
	ClockKey       string            `json:"clock_key,omitempty"`
	ClockCost      int64             `json:"clock_cost,omitempty"`
	MeterCostKey   string            `json:"meter_cost_key,omitempty"`
	MeterCost      int64             `json:"meter_cost,omitempty"`
	CurrencyKey    string            `json:"currency_key,omitempty"`
	CurrencyCost   int64             `json:"currency_cost,omitempty"`
	FormulaKey     string            `json:"formula_key,omitempty"`
	StatKey        string            `json:"stat_key,omitempty"`
	MaxTurns       int               `json:"max_turns,omitempty"`
	ApprovalKind   string            `json:"approval_kind,omitempty"`
	OutcomePrompt  string            `json:"outcome_prompt,omitempty"`
	SuccessOutcome *EventOutcomeSpec `json:"success_outcome,omitempty"`
	FailureOutcome *EventOutcomeSpec `json:"failure_outcome,omitempty"`
}

// EffectiveMaxTurns returns the bounded turn limit for this event type.
func (e EventTypeSpec) EffectiveMaxTurns() int {
	if e.MaxTurns > 0 {
		return e.MaxTurns
	}
	if e.Mode == EventModePersonaThread {
		return DefaultPersonaThreadMaxTurns
	}
	return DefaultFormulaSceneMaxTurns
}

// EffectiveApprovalKind returns the approval policy kind checked via
// Pack.ApprovalModeFor, defaulting to "async_event".
func (e EventTypeSpec) EffectiveApprovalKind() string {
	if k := strings.TrimSpace(e.ApprovalKind); k != "" {
		return k
	}
	return "async_event"
}

// EffectiveAccess returns the resolved access policy for this event type,
// defaulting empty to EventAccessPlayer.
func (e EventTypeSpec) EffectiveAccess() EventAccess {
	if e.Access == EventAccessDMOnly {
		return EventAccessDMOnly
	}
	return EventAccessPlayer
}

// IsDMOnly reports whether this event type requires Manage Server / DM
// permission to initiate.
func (e EventTypeSpec) IsDMOnly() bool {
	return e.EffectiveAccess() == EventAccessDMOnly
}

// CatalogItemSpec declares a purchasable item in a campaign's between-session
// storefront (#48). Zero hardcoded item lists live in the bot; campaigns author
// their own items in the pack.
type CatalogItemSpec struct {
	Name           string `json:"name"`
	Category       string `json:"category,omitempty"`
	Description    string `json:"description,omitempty"`
	CurrencyKey    string `json:"currency_key,omitempty"`
	Price          int64  `json:"price,omitempty"`
	SellPrice      *int   `json:"sell_price,omitempty"`
	ClockKey       string `json:"clock_key,omitempty"`
	ClockCost      int64  `json:"clock_cost,omitempty"`
	StockLimit     int    `json:"stock_limit,omitempty"`
	PerPlayerLimit int    `json:"per_player_limit,omitempty"`
	VTTItemRef     string `json:"vtt_item_ref"`
	Quantity       int    `json:"quantity,omitempty"`
}

// EffectiveQuantity returns the item stack size granted per purchase (default 1).
func (i CatalogItemSpec) EffectiveQuantity() int {
	if i.Quantity > 0 {
		return i.Quantity
	}
	return 1
}

// EffectiveSellPrice returns the unit resale value for this item. An explicit
// SellPrice always wins (with 0 marking the item unsellable). Otherwise, when
// Price > 0, it returns floor(Price * sellRatio), falling back to
// DefaultCatalogSellRatio when sellRatio is negative (unset). Returns 0 when
// the resulting value is non-positive (item cannot be sold).
func (i CatalogItemSpec) EffectiveSellPrice(sellRatio float64) int {
	if i.SellPrice != nil {
		if *i.SellPrice <= 0 {
			return 0
		}
		return *i.SellPrice
	}
	if i.Price <= 0 {
		return 0
	}
	ratio := sellRatio
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return 0
	}
	if ratio < 0 {
		ratio = DefaultCatalogSellRatio
	}
	val := int(math.Floor(float64(i.Price) * ratio))
	if val <= 0 {
		return 0
	}
	return val
}

// RecipeInputSpec declares one required VTT inventory item for a crafting recipe.
type RecipeInputSpec struct {
	Name     string `json:"name"`
	Quantity int64  `json:"quantity"`
}

// CatalogRecipeSpec declares a deterministic crafting exchange in a campaign
// pack (#48).
type CatalogRecipeSpec struct {
	Name           string            `json:"name"`
	Category       string            `json:"category,omitempty"`
	Description    string            `json:"description,omitempty"`
	Inputs         []RecipeInputSpec `json:"inputs,omitempty"`
	CurrencyKey    string            `json:"currency_key,omitempty"`
	CurrencyCost   int64             `json:"currency_cost,omitempty"`
	ClockKey       string            `json:"clock_key,omitempty"`
	ClockCost      int64             `json:"clock_cost,omitempty"`
	FormulaKey     string            `json:"formula_key,omitempty"`
	StatKey        string            `json:"stat_key,omitempty"`
	StockLimit     int               `json:"stock_limit,omitempty"`
	PerPlayerLimit int               `json:"per_player_limit,omitempty"`
	OutputItemRef  string            `json:"output_item_ref"`
	OutputQuantity int               `json:"output_quantity,omitempty"`
}

// EffectiveOutputQuantity returns the item stack size granted per craft (default 1).
func (r CatalogRecipeSpec) EffectiveOutputQuantity() int {
	if r.OutputQuantity > 0 {
		return r.OutputQuantity
	}
	return 1
}

// CatalogSpec groups optional storefront items and crafting recipes for a
// campaign pack.
type CatalogSpec struct {
	SellRatio *float64                     `json:"sell_ratio,omitempty"`
	Items     map[string]CatalogItemSpec   `json:"items,omitempty"`
	Recipes   map[string]CatalogRecipeSpec `json:"recipes,omitempty"`
}

// EffectiveSellRatio returns the catalog's configured resale multiplier,
// defaulting to DefaultCatalogSellRatio (0.5) when SellRatio is omitted.
// An explicit 0.0 disables default resale for items without an explicit SellPrice.
func (c *CatalogSpec) EffectiveSellRatio() float64 {
	if c == nil || c.SellRatio == nil {
		return DefaultCatalogSellRatio
	}
	return *c.SellRatio
}

// FrontTriggerKind identifies when a front's conditional trigger rule fires.
type FrontTriggerKind string

const (
	// FrontTriggerStalledFor fires when a front's consecutive stalled tick
	// count reaches or exceeds Threshold.
	FrontTriggerStalledFor FrontTriggerKind = "stalled_for"

	// FrontTriggerProgressAt fires when a tick moves a front's progress across
	// Threshold (previous_progress < Threshold && new_progress >= Threshold).
	FrontTriggerProgressAt FrontTriggerKind = "progress_at"

	// FrontTriggerStatusIs fires when a tick transitions a front into Status
	// (previous_status != Status && new_status == Status).
	FrontTriggerStatusIs FrontTriggerKind = "status_is"
)

// ValidFrontTriggerKind reports whether k is a recognized front trigger rule kind.
func ValidFrontTriggerKind(k FrontTriggerKind) bool {
	return k == FrontTriggerStalledFor || k == FrontTriggerProgressAt || k == FrontTriggerStatusIs
}

// validFrontTriggerStatus reports whether s is a recognized world front status
// value for status_is trigger rules.
func validFrontTriggerStatus(s string) bool {
	switch s {
	case "advancing", "stalled", "crisis", "completed":
		return true
	default:
		return false
	}
}

// FrontTriggerRuleSpec declares one conditional hook rule on a campaign front.
type FrontTriggerRuleSpec struct {
	Kind        FrontTriggerKind `json:"kind"`
	Threshold   int              `json:"threshold,omitempty"`
	Status      string           `json:"status,omitempty"`
	HookTitle   string           `json:"hook_title"`
	HookSummary string           `json:"hook_summary,omitempty"`
}

// FrontSpec declares an off-screen front/group in a campaign pack (#50).
// Zero hardcoded setting flavor lives in the simulator; campaigns author their
// own fronts, formulas, schedules, and trigger rules here.
type FrontSpec struct {
	Name                  string                 `json:"name"`
	Goal                  string                 `json:"goal,omitempty"`
	MaxProgress           int                    `json:"max_progress,omitempty"`
	DifficultyFormula     string                 `json:"difficulty_formula,omitempty"`
	Modifier              int                    `json:"modifier,omitempty"`
	ScheduleIntervalHours int                    `json:"schedule_interval_hours,omitempty"`
	TriggerRules          []FrontTriggerRuleSpec `json:"trigger_rules,omitempty"`
}

// EffectiveMaxProgress returns the front's progress ceiling, defaulting to
// DefaultFrontMaxProgress when unset.
func (f FrontSpec) EffectiveMaxProgress() int {
	if f.MaxProgress > 0 {
		return f.MaxProgress
	}
	return DefaultFrontMaxProgress
}

// BroadcastSpec declares optional in-world broadcast generator settings in a
// campaign pack (#51). Zero hardcoded setting flavor lives in the engine;
// campaigns supply their own persona, title, cadence, and ambient templates.
type BroadcastSpec struct {
	PersonaKey            string   `json:"persona_key,omitempty"`
	Title                 string   `json:"title,omitempty"`
	ScheduleIntervalHours int      `json:"schedule_interval_hours,omitempty"`
	BackgroundTemplates   []string `json:"background_templates,omitempty"`
	IncludeFronts         bool     `json:"include_fronts,omitempty"`
}

// PromptTuning holds optional per-campaign prompt style and focus preferences
// stored inside a campaign pack. Every field is optional; empty values leave
// the bot's default prompts byte-for-byte unchanged. Callers inject these
// strictly subordinate to grounding, no-invention, heading, JSON schema, and
// untrusted-data rules.
type PromptTuning struct {
	VoiceStyle   string `json:"voice_style,omitempty"`
	ArtStyle     string `json:"art_style,omitempty"`
	NotesFocus   string `json:"notes_focus,omitempty"`
	PrepFocus    string `json:"prep_focus,omitempty"`
	RecapTone    string `json:"recap_tone,omitempty"`
	ExtractFocus string `json:"extract_focus,omitempty"`
	CriticFocus  string `json:"critic_focus,omitempty"`
}

// IsEmpty reports whether t is nil or has no non-whitespace tuning fields set.
func (t *PromptTuning) IsEmpty() bool {
	if t == nil {
		return true
	}
	return strings.TrimSpace(t.VoiceStyle) == "" &&
		strings.TrimSpace(t.ArtStyle) == "" &&
		strings.TrimSpace(t.NotesFocus) == "" &&
		strings.TrimSpace(t.PrepFocus) == "" &&
		strings.TrimSpace(t.RecapTone) == "" &&
		strings.TrimSpace(t.ExtractFocus) == "" &&
		strings.TrimSpace(t.CriticFocus) == ""
}

// Pack is the root declarative configuration stored in campaigns.config.
type Pack struct {
	Version          int                      `json:"version,omitempty"`
	Modules          map[string]bool          `json:"modules,omitempty"`
	Personas         map[string]Persona       `json:"personas,omitempty"`
	Channels         ChannelBindings          `json:"channels,omitempty"`
	Formulas         map[string]string        `json:"formulas,omitempty"`
	ApprovalPolicies map[string]ApprovalMode  `json:"approval_policies,omitempty"`
	Events           map[string]EventTypeSpec `json:"events,omitempty"`
	Catalog          *CatalogSpec             `json:"catalog,omitempty"`
	Fronts           map[string]FrontSpec     `json:"fronts,omitempty"`
	Broadcast        *BroadcastSpec           `json:"broadcast,omitempty"`
	Prompts          *PromptTuning            `json:"prompts,omitempty"`
	DowntimeBudget   *DowntimeBudgetSpec      `json:"downtime_budget,omitempty"`
	InviteRoll       *InviteRollSpec          `json:"invite_roll,omitempty"`
}

// Default returns a valid empty v1 campaign pack.
func Default() *Pack {
	return &Pack{Version: SupportedVersion}
}

// Parse decodes a strict JSON campaign pack, rejecting unknown fields, trailing
// data, oversized payloads, and schema violations. Empty or whitespace-only
// input is treated as an empty v1 pack for backward compatibility with existing
// campaign rows.
func Parse(data []byte) (*Pack, error) {
	if len(data) > MaxPackBytes {
		return nil, fmt.Errorf("campaign pack exceeds max size (%d > %d bytes)", len(data), MaxPackBytes)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return Default(), nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("decode campaign pack: root value must be a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()

	var p Pack
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("decode campaign pack: %w", err)
	}
	// Reject trailing tokens (e.g. two concatenated JSON objects).
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("decode campaign pack: unexpected trailing JSON data")
		}
		return nil, fmt.Errorf("decode campaign pack: trailing data: %w", err)
	}

	if p.Version == 0 {
		p.Version = SupportedVersion
	}
	if err := Validate(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Validate checks all schema invariants on p.
func Validate(p *Pack) error {
	if p == nil {
		return errors.New("campaign pack is nil")
	}
	if p.Version != 0 && p.Version != SupportedVersion {
		return fmt.Errorf("unsupported campaign pack version %d (supported: %d)", p.Version, SupportedVersion)
	}

	if len(p.Modules) > MaxModules {
		return fmt.Errorf("too many modules (%d > %d)", len(p.Modules), MaxModules)
	}
	for _, k := range sortedKeys(p.Modules) {
		if err := validateKey("module", k); err != nil {
			return err
		}
	}

	if len(p.Personas) > MaxPersonas {
		return fmt.Errorf("too many personas (%d > %d)", len(p.Personas), MaxPersonas)
	}
	for _, k := range sortedKeys(p.Personas) {
		if err := validateKey("persona", k); err != nil {
			return err
		}
		if err := validatePersona(k, p.Personas[k]); err != nil {
			return err
		}
	}

	if err := validateChannelID("broadcast_channel_id", p.Channels.BroadcastChannelID); err != nil {
		return err
	}
	if err := validateChannelID("downtime_channel_id", p.Channels.DowntimeChannelID); err != nil {
		return err
	}
	if err := validateChannelID("audit_log_channel_id", p.Channels.AuditLogChannelID); err != nil {
		return err
	}

	if len(p.Formulas) > MaxFormulas {
		return fmt.Errorf("too many formulas (%d > %d)", len(p.Formulas), MaxFormulas)
	}
	for _, k := range sortedKeys(p.Formulas) {
		if err := validateKey("formula", k); err != nil {
			return err
		}
		expr := p.Formulas[k]
		if err := ValidateExpression(expr); err != nil {
			return fmt.Errorf("formula %q: %w", k, err)
		}
	}

	if len(p.ApprovalPolicies) > MaxApprovalPolicies {
		return fmt.Errorf("too many approval policies (%d > %d)", len(p.ApprovalPolicies), MaxApprovalPolicies)
	}
	for _, k := range sortedKeys(p.ApprovalPolicies) {
		if err := validateKey("approval policy", k); err != nil {
			return err
		}
		mode := p.ApprovalPolicies[k]
		if !ValidApprovalMode(mode) {
			return fmt.Errorf("approval policy %q: invalid mode %q (want %q or %q)",
				k, mode, ApprovalModeDMReview, ApprovalModeAuto)
		}
	}

	if len(p.Events) > MaxEventTypes {
		return fmt.Errorf("too many event types (%d > %d)", len(p.Events), MaxEventTypes)
	}
	for _, k := range sortedKeys(p.Events) {
		if err := validateKey("event", k); err != nil {
			return err
		}
		if err := validateEventType(p, k, p.Events[k]); err != nil {
			return err
		}
	}

	if p.Catalog != nil {
		if err := validateCatalog(p, p.Catalog); err != nil {
			return err
		}
	}

	if len(p.Fronts) > MaxFronts {
		return fmt.Errorf("too many fronts (%d > %d)", len(p.Fronts), MaxFronts)
	}
	for _, k := range sortedKeys(p.Fronts) {
		if err := validateKey("front", k); err != nil {
			return err
		}
		if err := validateFront(p, k, p.Fronts[k]); err != nil {
			return err
		}
	}

	if p.Broadcast != nil {
		if err := validateBroadcast(p, p.Broadcast); err != nil {
			return err
		}
	}

	if p.Prompts != nil {
		if err := validatePromptTuning(p.Prompts); err != nil {
			return err
		}
	}

	if p.DowntimeBudget != nil {
		if err := validateDowntimeBudget(p.DowntimeBudget); err != nil {
			return err
		}
	}

	if p.InviteRoll != nil {
		if err := validateInviteRoll(p.InviteRoll); err != nil {
			return err
		}
	}

	return nil
}

// Marshal validates p and encodes it as canonical JSON suitable for storage in
// campaigns.config.
func (p *Pack) Marshal() (json.RawMessage, error) {
	if p == nil {
		p = Default()
	}
	cp := *p
	if cp.Version == 0 {
		cp.Version = SupportedVersion
	}
	if err := Validate(&cp); err != nil {
		return nil, err
	}
	data, err := json.Marshal(&cp)
	if err != nil {
		return nil, fmt.Errorf("marshal campaign pack: %w", err)
	}
	if len(data) > MaxPackBytes {
		return nil, fmt.Errorf("campaign pack exceeds max size (%d > %d bytes)", len(data), MaxPackBytes)
	}
	return json.RawMessage(data), nil
}

// ModuleEnabled reports whether the named optional module is enabled. Unset
// modules and nil packs always return false.
func (p *Pack) ModuleEnabled(name string) bool {
	if p == nil || p.Modules == nil {
		return false
	}
	return p.Modules[name]
}

// ApprovalModeFor returns the configured approval mode for kind, falling back
// to defaultMode when unset, and to ApprovalModeDMReview if defaultMode is
// empty or invalid.
func (p *Pack) ApprovalModeFor(kind string, defaultMode ApprovalMode) ApprovalMode {
	if p != nil && p.ApprovalPolicies != nil {
		if mode, ok := p.ApprovalPolicies[kind]; ok && ValidApprovalMode(mode) {
			return mode
		}
	}
	if ValidApprovalMode(defaultMode) {
		return defaultMode
	}
	return ApprovalModeDMReview
}

// EvalFormula evaluates a named formula from the pack using vars.
func (p *Pack) EvalFormula(name string, vars map[string]int) (int, error) {
	if p == nil || p.Formulas == nil {
		return 0, fmt.Errorf("formula %q not found", name)
	}
	expr, ok := p.Formulas[name]
	if !ok {
		return 0, fmt.Errorf("formula %q not found", name)
	}
	return EvalExpression(expr, vars)
}

func validateKey(kind, key string) error {
	if key == "" {
		return fmt.Errorf("%s key must not be empty", kind)
	}
	if len(key) > MaxKeyLen {
		return fmt.Errorf("%s key %q exceeds max length (%d > %d)", kind, key, len(key), MaxKeyLen)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '_' || c == '-' || c == '.'
		if !isAlpha && !isDigit && !isPunct {
			return fmt.Errorf("%s key %q contains invalid character %q (allowed: a-z, A-Z, 0-9, _, -, .)", kind, key, c)
		}
	}
	return nil
}

func validatePersona(key string, p Persona) error {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return fmt.Errorf("persona %q: name must not be empty", key)
	}
	if n := utf8.RuneCountInString(p.Name); n > MaxPersonaNameLen {
		return fmt.Errorf("persona %q: name exceeds max length (%d > %d)", key, n, MaxPersonaNameLen)
	}
	instructions := strings.TrimSpace(p.Instructions)
	if instructions == "" {
		return fmt.Errorf("persona %q: instructions must not be empty", key)
	}
	if n := utf8.RuneCountInString(p.Instructions); n > MaxPersonaInstructionsLen {
		return fmt.Errorf("persona %q: instructions exceed max length (%d > %d)", key, n, MaxPersonaInstructionsLen)
	}
	if n := utf8.RuneCountInString(p.Style); n > MaxPersonaStyleLen {
		return fmt.Errorf("persona %q: style exceeds max length (%d > %d)", key, n, MaxPersonaStyleLen)
	}
	if n := utf8.RuneCountInString(p.Appearance); n > MaxPersonaAppearanceLen {
		return fmt.Errorf("persona %q: appearance exceeds max length (%d > %d)", key, n, MaxPersonaAppearanceLen)
	}
	if p.Color < 0 || p.Color > MaxEmbedColor {
		return fmt.Errorf("persona %q: color %d out of range [0, %d]", key, p.Color, MaxEmbedColor)
	}
	return nil
}

func validateChannelID(field, id string) error {
	if id == "" {
		return nil
	}
	if len(id) > MaxChannelIDLen {
		return fmt.Errorf("channels.%s exceeds max length (%d > %d)", field, len(id), MaxChannelIDLen)
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return fmt.Errorf("channels.%s %q must be a numeric Discord snowflake ID", field, id)
		}
	}
	return nil
}

func validateEventType(p *Pack, key string, e EventTypeSpec) error {
	if strings.TrimSpace(e.Label) == "" {
		return fmt.Errorf("event %q: label must not be empty", key)
	}
	if n := utf8.RuneCountInString(e.Label); n > MaxPersonaNameLen {
		return fmt.Errorf("event %q: label exceeds max length (%d > %d)", key, n, MaxPersonaNameLen)
	}
	if n := utf8.RuneCountInString(e.Description); n > MaxEventDescriptionLen {
		return fmt.Errorf("event %q: description exceeds max length (%d > %d)", key, n, MaxEventDescriptionLen)
	}
	if !ValidEventMode(e.Mode) {
		return fmt.Errorf("event %q: invalid mode %q (want %q or %q)", key, e.Mode, EventModeFormulaScene, EventModePersonaThread)
	}
	if !ValidEventAccess(e.Access) {
		return fmt.Errorf("event %q: invalid access %q (want %q or %q)", key, e.Access, EventAccessPlayer, EventAccessDMOnly)
	}
	if e.InviteWeight < 0 {
		return fmt.Errorf("event %q: invite_weight must be >= 0 (got %d)", key, e.InviteWeight)
	}
	if e.PersonaKey != "" {
		if err := validateKey("event persona", e.PersonaKey); err != nil {
			return fmt.Errorf("event %q: %w", key, err)
		}
		if _, ok := p.Personas[e.PersonaKey]; !ok {
			return fmt.Errorf("event %q: persona_key %q is not defined in personas", key, e.PersonaKey)
		}
	}
	if e.ClockCost < 0 {
		return fmt.Errorf("event %q: clock_cost must be >= 0 (got %d)", key, e.ClockCost)
	}
	if e.ClockCost > 0 && strings.TrimSpace(e.ClockKey) == "" {
		return fmt.Errorf("event %q: clock_key is required when clock_cost > 0", key)
	}
	if e.ClockKey != "" {
		if err := validateKey("event clock", e.ClockKey); err != nil {
			return fmt.Errorf("event %q: %w", key, err)
		}
	}
	if e.MeterCost < 0 {
		return fmt.Errorf("event %q: meter_cost must be >= 0 (got %d)", key, e.MeterCost)
	}
	if e.MeterCost > 0 && strings.TrimSpace(e.MeterCostKey) == "" {
		return fmt.Errorf("event %q: meter_cost_key is required when meter_cost > 0", key)
	}
	if e.MeterCostKey != "" {
		if err := validateKey("event meter_cost_key", e.MeterCostKey); err != nil {
			return fmt.Errorf("event %q: %w", key, err)
		}
	}
	if e.CurrencyCost < 0 {
		return fmt.Errorf("event %q: currency_cost must be >= 0 (got %d)", key, e.CurrencyCost)
	}
	if e.CurrencyCost > 0 && strings.TrimSpace(e.CurrencyKey) == "" {
		return fmt.Errorf("event %q: currency_key is required when currency_cost > 0", key)
	}
	if e.CurrencyKey != "" {
		if err := validateKey("event currency", e.CurrencyKey); err != nil {
			return fmt.Errorf("event %q: %w", key, err)
		}
	}
	if e.FormulaKey != "" {
		if err := validateKey("event formula", e.FormulaKey); err != nil {
			return fmt.Errorf("event %q: %w", key, err)
		}
		if _, ok := p.Formulas[e.FormulaKey]; !ok {
			return fmt.Errorf("event %q: formula_key %q is not defined in formulas", key, e.FormulaKey)
		}
	}
	if e.StatKey != "" {
		if err := validateKey("event stat", e.StatKey); err != nil {
			return fmt.Errorf("event %q: %w", key, err)
		}
	}
	if e.MaxTurns < 0 || e.MaxTurns > MaxEventTurns {
		return fmt.Errorf("event %q: max_turns %d out of range [0, %d]", key, e.MaxTurns, MaxEventTurns)
	}
	if e.ApprovalKind != "" {
		if err := validateKey("event approval_kind", e.ApprovalKind); err != nil {
			return fmt.Errorf("event %q: %w", key, err)
		}
	}
	if n := utf8.RuneCountInString(e.OutcomePrompt); n > MaxEventOutcomePromptLen {
		return fmt.Errorf("event %q: outcome_prompt exceeds max length (%d > %d)", key, n, MaxEventOutcomePromptLen)
	}
	if err := validateEventOutcome(key, "success_outcome", e.SuccessOutcome); err != nil {
		return err
	}
	if err := validateEventOutcome(key, "failure_outcome", e.FailureOutcome); err != nil {
		return err
	}
	return nil
}

func validateEventOutcome(eventKey, field string, o *EventOutcomeSpec) error {
	if o == nil {
		return nil
	}
	if n := utf8.RuneCountInString(o.LedgerSummary); n > MaxEventSummaryLen {
		return fmt.Errorf("event %q: %s.ledger_summary exceeds max length (%d > %d)", eventKey, field, n, MaxEventSummaryLen)
	}
	if o.MeterDelta != 0 && strings.TrimSpace(o.MeterKey) == "" {
		return fmt.Errorf("event %q: %s.meter_key is required when meter_delta != 0", eventKey, field)
	}
	if o.MeterKey != "" {
		if err := validateKey("event outcome meter", o.MeterKey); err != nil {
			return fmt.Errorf("event %q: %s: %w", eventKey, field, err)
		}
	}
	if o.CurrencyDelta != 0 && strings.TrimSpace(o.CurrencyKey) == "" {
		return fmt.Errorf("event %q: %s.currency_key is required when currency_delta != 0", eventKey, field)
	}
	if o.CurrencyKey != "" {
		if err := validateKey("event outcome currency", o.CurrencyKey); err != nil {
			return fmt.Errorf("event %q: %s: %w", eventKey, field, err)
		}
	}
	if len(o.GrantItemRef) > MaxKeyLen {
		return fmt.Errorf("event %q: %s.grant_item_ref exceeds max length (%d > %d)", eventKey, field, len(o.GrantItemRef), MaxKeyLen)
	}
	if err := validateStatusRef(eventKey, field, "apply_status", o.ApplyStatus); err != nil {
		return err
	}
	if err := validateStatusRef(eventKey, field, "remove_status", o.RemoveStatus); err != nil {
		return err
	}
	return nil
}

func validateStatusRef(eventKey, outcomeField, statusField, val string) error {
	if val == "" {
		return nil
	}
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("event %q: %s.%s must not be whitespace-only", eventKey, outcomeField, statusField)
	}
	if len(val) > MaxStatusRefLen {
		return fmt.Errorf("event %q: %s.%s exceeds max length (%d > %d)", eventKey, outcomeField, statusField, len(val), MaxStatusRefLen)
	}
	return nil
}

func validateDowntimeBudget(d *DowntimeBudgetSpec) error {
	if err := validateKey("downtime_budget meter_key", d.MeterKey); err != nil {
		return err
	}
	if n := utf8.RuneCountInString(d.Label); n > MaxPersonaNameLen {
		return fmt.Errorf("downtime_budget: label exceeds max length (%d > %d)", n, MaxPersonaNameLen)
	}
	if d.RefillAmount <= 0 {
		return fmt.Errorf("downtime_budget: refill_amount must be > 0 (got %d)", d.RefillAmount)
	}
	if d.MaxAmount < 0 {
		return fmt.Errorf("downtime_budget: max_amount must be >= 0 (got %d)", d.MaxAmount)
	}
	if d.MaxAmount > 0 && d.MaxAmount < d.RefillAmount {
		return fmt.Errorf("downtime_budget: max_amount (%d) must be >= refill_amount (%d)", d.MaxAmount, d.RefillAmount)
	}
	return nil
}

func validateInviteRoll(ir *InviteRollSpec) error {
	if ir.ChancePercent < MinInviteRollChancePercent || ir.ChancePercent > MaxInviteRollChancePercent {
		return fmt.Errorf("invite_roll: chance_percent %d out of range [%d, %d]",
			ir.ChancePercent, MinInviteRollChancePercent, MaxInviteRollChancePercent)
	}
	if ir.MaxPerSession < 0 {
		return fmt.Errorf("invite_roll: max_per_session must be >= 0 (got %d)", ir.MaxPerSession)
	}
	return nil
}

func validateCatalog(p *Pack, c *CatalogSpec) error {
	if c.SellRatio != nil {
		r := *c.SellRatio
		if math.IsNaN(r) || math.IsInf(r, 0) || r < 0 || r > 1 {
			return fmt.Errorf("catalog: sell_ratio must be between 0 and 1 (got %v)", r)
		}
	}
	if len(c.Items) > MaxCatalogItems {
		return fmt.Errorf("too many catalog items (%d > %d)", len(c.Items), MaxCatalogItems)
	}
	for _, k := range sortedKeys(c.Items) {
		if err := validateKey("catalog item", k); err != nil {
			return err
		}
		it := c.Items[k]
		if strings.TrimSpace(it.Name) == "" {
			return fmt.Errorf("catalog item %q: name must not be empty", k)
		}
		if n := utf8.RuneCountInString(it.Name); n > MaxPersonaNameLen {
			return fmt.Errorf("catalog item %q: name exceeds max length (%d > %d)", k, n, MaxPersonaNameLen)
		}
		if n := utf8.RuneCountInString(it.Category); n > MaxCatalogCategoryLen {
			return fmt.Errorf("catalog item %q: category exceeds max length (%d > %d)", k, n, MaxCatalogCategoryLen)
		}
		if n := utf8.RuneCountInString(it.Description); n > MaxEventDescriptionLen {
			return fmt.Errorf("catalog item %q: description exceeds max length (%d > %d)", k, n, MaxEventDescriptionLen)
		}
		if it.Price < 0 {
			return fmt.Errorf("catalog item %q: price must be >= 0 (got %d)", k, it.Price)
		}
		if it.SellPrice != nil && *it.SellPrice < 0 {
			return fmt.Errorf("catalog item %q: sell_price must be >= 0 (got %d)", k, *it.SellPrice)
		}
		if (it.Price > 0 || (it.SellPrice != nil && *it.SellPrice > 0)) && strings.TrimSpace(it.CurrencyKey) == "" {
			return fmt.Errorf("catalog item %q: currency_key is required when price or sell_price > 0", k)
		}
		if it.CurrencyKey != "" {
			if err := validateKey("catalog item currency", it.CurrencyKey); err != nil {
				return fmt.Errorf("catalog item %q: %w", k, err)
			}
		}
		if it.ClockCost < 0 {
			return fmt.Errorf("catalog item %q: clock_cost must be >= 0 (got %d)", k, it.ClockCost)
		}
		if it.ClockCost > 0 && strings.TrimSpace(it.ClockKey) == "" {
			return fmt.Errorf("catalog item %q: clock_key is required when clock_cost > 0", k)
		}
		if it.ClockKey != "" {
			if err := validateKey("catalog item clock", it.ClockKey); err != nil {
				return fmt.Errorf("catalog item %q: %w", k, err)
			}
		}
		if it.StockLimit < 0 || it.PerPlayerLimit < 0 {
			return fmt.Errorf("catalog item %q: stock_limit and per_player_limit must be >= 0", k)
		}
		if it.Quantity < 0 {
			return fmt.Errorf("catalog item %q: quantity must be >= 0 (got %d)", k, it.Quantity)
		}
		if strings.TrimSpace(it.VTTItemRef) == "" {
			return fmt.Errorf("catalog item %q: vtt_item_ref must not be empty", k)
		}
		if len(it.VTTItemRef) > MaxKeyLen {
			return fmt.Errorf("catalog item %q: vtt_item_ref exceeds max length (%d > %d)", k, len(it.VTTItemRef), MaxKeyLen)
		}
	}

	if len(c.Recipes) > MaxCatalogRecipes {
		return fmt.Errorf("too many catalog recipes (%d > %d)", len(c.Recipes), MaxCatalogRecipes)
	}
	for _, k := range sortedKeys(c.Recipes) {
		if err := validateKey("catalog recipe", k); err != nil {
			return err
		}
		r := c.Recipes[k]
		if strings.TrimSpace(r.Name) == "" {
			return fmt.Errorf("catalog recipe %q: name must not be empty", k)
		}
		if n := utf8.RuneCountInString(r.Name); n > MaxPersonaNameLen {
			return fmt.Errorf("catalog recipe %q: name exceeds max length (%d > %d)", k, n, MaxPersonaNameLen)
		}
		if n := utf8.RuneCountInString(r.Category); n > MaxCatalogCategoryLen {
			return fmt.Errorf("catalog recipe %q: category exceeds max length (%d > %d)", k, n, MaxCatalogCategoryLen)
		}
		if n := utf8.RuneCountInString(r.Description); n > MaxEventDescriptionLen {
			return fmt.Errorf("catalog recipe %q: description exceeds max length (%d > %d)", k, n, MaxEventDescriptionLen)
		}
		if len(r.Inputs) > MaxRecipeInputs {
			return fmt.Errorf("catalog recipe %q: too many inputs (%d > %d)", k, len(r.Inputs), MaxRecipeInputs)
		}
		for idx, in := range r.Inputs {
			if strings.TrimSpace(in.Name) == "" {
				return fmt.Errorf("catalog recipe %q: inputs[%d].name must not be empty", k, idx)
			}
			if in.Quantity <= 0 {
				return fmt.Errorf("catalog recipe %q: inputs[%d].quantity must be > 0 (got %d)", k, idx, in.Quantity)
			}
		}
		if r.CurrencyCost < 0 {
			return fmt.Errorf("catalog recipe %q: currency_cost must be >= 0 (got %d)", k, r.CurrencyCost)
		}
		if r.CurrencyCost > 0 && strings.TrimSpace(r.CurrencyKey) == "" {
			return fmt.Errorf("catalog recipe %q: currency_key is required when currency_cost > 0", k)
		}
		if r.CurrencyKey != "" {
			if err := validateKey("catalog recipe currency", r.CurrencyKey); err != nil {
				return fmt.Errorf("catalog recipe %q: %w", k, err)
			}
		}
		if r.ClockCost < 0 {
			return fmt.Errorf("catalog recipe %q: clock_cost must be >= 0 (got %d)", k, r.ClockCost)
		}
		if r.ClockCost > 0 && strings.TrimSpace(r.ClockKey) == "" {
			return fmt.Errorf("catalog recipe %q: clock_key is required when clock_cost > 0", k)
		}
		if r.ClockKey != "" {
			if err := validateKey("catalog recipe clock", r.ClockKey); err != nil {
				return fmt.Errorf("catalog recipe %q: %w", k, err)
			}
		}
		if r.FormulaKey != "" {
			if err := validateKey("catalog recipe formula", r.FormulaKey); err != nil {
				return fmt.Errorf("catalog recipe %q: %w", k, err)
			}
			if _, ok := p.Formulas[r.FormulaKey]; !ok {
				return fmt.Errorf("catalog recipe %q: formula_key %q is not defined in formulas", k, r.FormulaKey)
			}
		}
		if r.StatKey != "" {
			if err := validateKey("catalog recipe stat", r.StatKey); err != nil {
				return fmt.Errorf("catalog recipe %q: %w", k, err)
			}
		}
		if r.StockLimit < 0 || r.PerPlayerLimit < 0 {
			return fmt.Errorf("catalog recipe %q: stock_limit and per_player_limit must be >= 0", k)
		}
		if r.OutputQuantity < 0 {
			return fmt.Errorf("catalog recipe %q: output_quantity must be >= 0 (got %d)", k, r.OutputQuantity)
		}
		if strings.TrimSpace(r.OutputItemRef) == "" {
			return fmt.Errorf("catalog recipe %q: output_item_ref must not be empty", k)
		}
		if len(r.OutputItemRef) > MaxKeyLen {
			return fmt.Errorf("catalog recipe %q: output_item_ref exceeds max length (%d > %d)", k, len(r.OutputItemRef), MaxKeyLen)
		}
	}
	return nil
}

func validateFront(p *Pack, key string, f FrontSpec) error {
	if strings.TrimSpace(f.Name) == "" {
		return fmt.Errorf("front %q: name must not be empty", key)
	}
	if n := utf8.RuneCountInString(f.Name); n > MaxPersonaNameLen {
		return fmt.Errorf("front %q: name exceeds max length (%d > %d)", key, n, MaxPersonaNameLen)
	}
	if n := utf8.RuneCountInString(f.Goal); n > MaxFrontGoalLen {
		return fmt.Errorf("front %q: goal exceeds max length (%d > %d)", key, n, MaxFrontGoalLen)
	}
	if f.MaxProgress < 0 || f.MaxProgress > MaxFrontProgress {
		return fmt.Errorf("front %q: max_progress %d out of range [0, %d]", key, f.MaxProgress, MaxFrontProgress)
	}
	if f.DifficultyFormula != "" {
		if err := validateKey("front difficulty_formula", f.DifficultyFormula); err != nil {
			return fmt.Errorf("front %q: %w", key, err)
		}
		if _, ok := p.Formulas[f.DifficultyFormula]; !ok {
			return fmt.Errorf("front %q: difficulty_formula %q is not defined in formulas", key, f.DifficultyFormula)
		}
	}
	if f.ScheduleIntervalHours < 0 {
		return fmt.Errorf("front %q: schedule_interval_hours must be >= 0 (got %d)", key, f.ScheduleIntervalHours)
	}
	if len(f.TriggerRules) > MaxFrontTriggerRules {
		return fmt.Errorf("front %q: too many trigger_rules (%d > %d)", key, len(f.TriggerRules), MaxFrontTriggerRules)
	}
	maxProg := f.EffectiveMaxProgress()
	for idx, r := range f.TriggerRules {
		if !ValidFrontTriggerKind(r.Kind) {
			return fmt.Errorf("front %q: trigger_rules[%d]: invalid kind %q", key, idx, r.Kind)
		}
		switch r.Kind {
		case FrontTriggerStalledFor:
			if r.Threshold < 1 {
				return fmt.Errorf("front %q: trigger_rules[%d]: threshold must be >= 1 for %q (got %d)", key, idx, r.Kind, r.Threshold)
			}
		case FrontTriggerProgressAt:
			if r.Threshold < 1 || r.Threshold > maxProg {
				return fmt.Errorf("front %q: trigger_rules[%d]: threshold %d out of range [1, %d] for %q", key, idx, r.Threshold, maxProg, r.Kind)
			}
		case FrontTriggerStatusIs:
			if !validFrontTriggerStatus(r.Status) {
				return fmt.Errorf("front %q: trigger_rules[%d]: invalid status %q for %q", key, idx, r.Status, r.Kind)
			}
		}
		if strings.TrimSpace(r.HookTitle) == "" {
			return fmt.Errorf("front %q: trigger_rules[%d]: hook_title must not be empty", key, idx)
		}
		if n := utf8.RuneCountInString(r.HookTitle); n > MaxFrontHookTitleLen {
			return fmt.Errorf("front %q: trigger_rules[%d]: hook_title exceeds max length (%d > %d)", key, idx, n, MaxFrontHookTitleLen)
		}
		if n := utf8.RuneCountInString(r.HookSummary); n > MaxFrontHookSummaryLen {
			return fmt.Errorf("front %q: trigger_rules[%d]: hook_summary exceeds max length (%d > %d)", key, idx, n, MaxFrontHookSummaryLen)
		}
	}
	return nil
}

func validateBroadcast(p *Pack, b *BroadcastSpec) error {
	if b.PersonaKey != "" {
		if err := validateKey("broadcast persona", b.PersonaKey); err != nil {
			return fmt.Errorf("broadcast: %w", err)
		}
		if _, ok := p.Personas[b.PersonaKey]; !ok {
			return fmt.Errorf("broadcast: persona_key %q is not defined in personas", b.PersonaKey)
		}
	}
	if n := utf8.RuneCountInString(b.Title); n > MaxPersonaNameLen {
		return fmt.Errorf("broadcast: title exceeds max length (%d > %d)", n, MaxPersonaNameLen)
	}
	if b.ScheduleIntervalHours < 0 {
		return fmt.Errorf("broadcast: schedule_interval_hours must be >= 0 (got %d)", b.ScheduleIntervalHours)
	}
	if len(b.BackgroundTemplates) > MaxBroadcastTemplates {
		return fmt.Errorf("broadcast: too many background_templates (%d > %d)", len(b.BackgroundTemplates), MaxBroadcastTemplates)
	}
	for idx, tmpl := range b.BackgroundTemplates {
		if strings.TrimSpace(tmpl) == "" {
			return fmt.Errorf("broadcast: background_templates[%d] must not be empty", idx)
		}
		if n := utf8.RuneCountInString(tmpl); n > MaxEventDescriptionLen {
			return fmt.Errorf("broadcast: background_templates[%d] exceeds max length (%d > %d)", idx, n, MaxEventDescriptionLen)
		}
	}
	return nil
}

func validatePromptTuning(pt *PromptTuning) error {
	checks := []struct {
		field string
		val   string
		max   int
	}{
		{"voice_style", pt.VoiceStyle, MaxPromptVoiceStyleRunes},
		{"art_style", pt.ArtStyle, MaxPromptArtStyleRunes},
		{"notes_focus", pt.NotesFocus, MaxPromptFocusRunes},
		{"prep_focus", pt.PrepFocus, MaxPromptFocusRunes},
		{"recap_tone", pt.RecapTone, MaxPromptRecapToneRunes},
		{"extract_focus", pt.ExtractFocus, MaxPromptFocusRunes},
		{"critic_focus", pt.CriticFocus, MaxPromptCriticFocusRunes},
	}
	for _, c := range checks {
		if n := utf8.RuneCountInString(c.val); n > c.max {
			return fmt.Errorf("prompts.%s exceeds max length (%d > %d)", c.field, n, c.max)
		}
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
