// Package fronts implements the generic, RPG-system-agnostic off-screen
// front/group simulator (#50).
//
// Each campaign front tracks progress toward an off-screen goal, resolves
// deterministic ticks against an optional campaignpack formula + d20 roll,
// transitions status cleanly (advancing -> stalled -> crisis / completed),
// evaluates conditional trigger rules into story hooks, and routes emitted
// hooks according to the campaign's approval policy (dm_review proposals vs.
// auto campaign_ledger entries). Zero setting-specific flavor lives here.
package fronts

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
)

// Fixed simulation mechanics and routing constants (not deployment knobs).
const (
	// TickDieSides is the standard d20 roll used to resolve an off-screen front tick.
	TickDieSides = 20

	// DefaultDC is the target difficulty class when a front omits
	// difficulty_formula.
	DefaultDC = 12

	// CritBeatMargin is the margin over DC (or a natural 20) that upgrades a
	// normal success (+1) to a critical advance (+2).
	CritBeatMargin = 5

	// SuccessDelta is the progress gained on a standard successful tick.
	SuccessDelta = 1

	// CritSuccessDelta is the progress gained on a natural 20 or beating DC by
	// at least CritBeatMargin.
	CritSuccessDelta = 2

	// CrisisStalledThreshold is the number of consecutive failed ticks before a
	// stalled front escalates into crisis status.
	CrisisStalledThreshold = 3

	// ApprovalKindWorldTick is the campaignpack.ApprovalPolicies key controlling
	// whether triggered front hooks require DM approval (default: dm_review) or
	// auto-write to campaign_ledger.
	ApprovalKindWorldTick = "world_tick"

	// ProposalKindWorldTick is the proposal_kind used when emitting hooks under
	// dm_review mode (built-in ledger kind so /review-session handles it directly).
	ProposalKindWorldTick = proposals.KindLedger

	// deterministicProposalConfidence marks hooks produced by the deterministic
	// tick engine as full confidence (1.0) in state_proposals.
	deterministicProposalConfidence = 1.0
)

// Status represents a world front's lifecycle state.
type Status string

const (
	StatusAdvancing Status = "advancing"
	StatusStalled   Status = "stalled"
	StatusCrisis    Status = "crisis"
	StatusCompleted Status = "completed"
)

// ValidStatus reports whether s is a recognized world front status.
func ValidStatus(s Status) bool {
	switch s {
	case StatusAdvancing, StatusStalled, StatusCrisis, StatusCompleted:
		return true
	default:
		return false
	}
}

// TriggerRule defines one conditional hook rule on a front. Its JSON tags match
// campaignpack.FrontTriggerRuleSpec so pack specs and persisted JSONB rules
// share one wire format.
type TriggerRule struct {
	Kind        campaignpack.FrontTriggerKind `json:"kind"`
	Threshold   int                           `json:"threshold,omitempty"`
	Status      string                        `json:"status,omitempty"`
	HookTitle   string                        `json:"hook_title"`
	HookSummary string                        `json:"hook_summary,omitempty"`
}

// Front is the domain model for an off-screen campaign front/group.
type Front struct {
	ID                    uuid.UUID
	CampaignID            uuid.UUID
	Key                   string
	Name                  string
	Goal                  string
	Progress              int
	MaxProgress           int
	Status                Status
	DifficultyFormula     string
	Modifier              int
	StalledTicks          int
	TriggerRules          []TriggerRule
	ScheduleIntervalHours int
	NextTickAt            *time.Time
	LastTickEpoch         int64
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// TriggeredHook records one trigger rule that fired on a tick.
type TriggeredHook struct {
	RuleKind    campaignpack.FrontTriggerKind `json:"rule_kind"`
	HookTitle   string                        `json:"hook_title"`
	HookSummary string                        `json:"hook_summary,omitempty"`
}

// TickOutcome captures the complete deterministic result of resolving one tick
// on a Front before any LLM prose summarization.
type TickOutcome struct {
	Roll                 int             `json:"roll"`
	Modifier             int             `json:"modifier"`
	Total                int             `json:"total"`
	DC                   int             `json:"dc"`
	Delta                int             `json:"delta"`
	PreviousProgress     int             `json:"previous_progress"`
	NewProgress          int             `json:"new_progress"`
	PreviousStatus       Status          `json:"previous_status"`
	NewStatus            Status          `json:"new_status"`
	PreviousStalledTicks int             `json:"previous_stalled_ticks"`
	NewStalledTicks      int             `json:"new_stalled_ticks"`
	TriggeredHooks       []TriggeredHook `json:"triggered_hooks,omitempty"`
}

// MechanicalSummary renders a deterministic, human-readable one-line summary of
// the tick outcome for prompts, audit logs, and Discord embeds.
func (o *TickOutcome) MechanicalSummary() string {
	if o == nil {
		return ""
	}
	verdict := "Stalled"
	switch {
	case o.Delta >= CritSuccessDelta:
		verdict = "Critical advance"
	case o.Delta > 0:
		verdict = "Advanced"
	}
	return fmt.Sprintf(
		"%s (d20=%d %+d = %d vs DC %d, delta %+d; progress %d -> %d, status %s -> %s, stalled %d)",
		verdict, o.Roll, o.Modifier, o.Total, o.DC, o.Delta,
		o.PreviousProgress, o.NewProgress, o.PreviousStatus, o.NewStatus, o.NewStalledTicks,
	)
}

// Roller returns a uniform integer in [1, sides]. Tests inject a deterministic
// roller; production defaults to CryptoRoller.
type Roller func(sides int) (int, error)

// CryptoRoller draws an unbiased integer in [1, sides] using crypto/rand.
func CryptoRoller(sides int) (int, error) {
	if sides < 1 {
		return 0, fmt.Errorf("fronts: roller sides must be >= 1 (got %d)", sides)
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(sides)))
	if err != nil {
		return 0, fmt.Errorf("fronts: crypto roll: %w", err)
	}
	return int(n.Int64()) + 1, nil
}

// ResolveTick deterministically resolves one tick for front using pack's
// optional difficulty formula, vars, and rollFn (defaulting to CryptoRoller).
func ResolveTick(
	pack *campaignpack.Pack,
	front Front,
	vars map[string]int,
	rollFn Roller,
) (*TickOutcome, error) {
	if rollFn == nil {
		rollFn = CryptoRoller
	}

	maxProgress := front.MaxProgress
	if maxProgress < 1 {
		maxProgress = campaignpack.DefaultFrontMaxProgress
	}

	prevStatus := front.Status
	if !ValidStatus(prevStatus) {
		prevStatus = StatusAdvancing
	}
	prevProgress := front.Progress
	if prevProgress < 0 {
		prevProgress = 0
	}
	if prevProgress > maxProgress {
		prevProgress = maxProgress
	}

	dc := DefaultDC
	if formula := strings.TrimSpace(front.DifficultyFormula); formula != "" {
		if pack == nil {
			return nil, fmt.Errorf("fronts: campaign pack is required to evaluate difficulty_formula %q", formula)
		}
		evalDC, err := pack.EvalFormula(formula, vars)
		if err != nil {
			return nil, fmt.Errorf("fronts: evaluate difficulty_formula %q: %w", formula, err)
		}
		dc = evalDC
	}

	roll, err := rollFn(TickDieSides)
	if err != nil {
		return nil, err
	}
	if roll < 1 || roll > TickDieSides {
		return nil, fmt.Errorf("fronts: roll %d out of range [1, %d]", roll, TickDieSides)
	}

	total := roll + front.Modifier
	delta := 0
	if total >= dc {
		delta = SuccessDelta
		if roll == TickDieSides || total >= dc+CritBeatMargin {
			delta = CritSuccessDelta
		}
	}

	newProgress := prevProgress + delta
	if newProgress < 0 {
		newProgress = 0
	}
	if newProgress > maxProgress {
		newProgress = maxProgress
	}

	var (
		newStatus       Status
		newStalledTicks int
	)
	switch {
	case newProgress >= maxProgress:
		newStatus = StatusCompleted
		newStalledTicks = 0
	case delta > 0:
		newStatus = StatusAdvancing
		newStalledTicks = 0
	default:
		newStalledTicks = front.StalledTicks + 1
		if newStalledTicks >= CrisisStalledThreshold {
			newStatus = StatusCrisis
		} else {
			newStatus = StatusStalled
		}
	}

	var triggered []TriggeredHook
	for _, rule := range front.TriggerRules {
		if evaluateRule(rule, prevProgress, newProgress, prevStatus, newStatus, newStalledTicks) {
			triggered = append(triggered, TriggeredHook{
				RuleKind:    rule.Kind,
				HookTitle:   rule.HookTitle,
				HookSummary: rule.HookSummary,
			})
		}
	}

	return &TickOutcome{
		Roll:                 roll,
		Modifier:             front.Modifier,
		Total:                total,
		DC:                   dc,
		Delta:                delta,
		PreviousProgress:     prevProgress,
		NewProgress:          newProgress,
		PreviousStatus:       prevStatus,
		NewStatus:            newStatus,
		PreviousStalledTicks: front.StalledTicks,
		NewStalledTicks:      newStalledTicks,
		TriggeredHooks:       triggered,
	}, nil
}

func evaluateRule(
	rule TriggerRule,
	prevProgress, newProgress int,
	prevStatus, newStatus Status,
	newStalledTicks int,
) bool {
	switch rule.Kind {
	case campaignpack.FrontTriggerStalledFor:
		return rule.Threshold > 0 && newStalledTicks >= rule.Threshold
	case campaignpack.FrontTriggerProgressAt:
		return rule.Threshold > 0 && newProgress >= rule.Threshold && prevProgress < rule.Threshold
	case campaignpack.FrontTriggerStatusIs:
		return rule.Status != "" && string(newStatus) == rule.Status && string(prevStatus) != rule.Status
	default:
		return false
	}
}

// ApprovalMode returns the effective approval policy for world_tick hook
// emission, defaulting to campaignpack.ApprovalModeDMReview when unset.
func ApprovalMode(pack *campaignpack.Pack) campaignpack.ApprovalMode {
	return pack.ApprovalModeFor(ApprovalKindWorldTick, campaignpack.ApprovalModeDMReview)
}

// HookStore is the minimal persistence surface needed to emit triggered front
// hooks under either dm_review or auto approval mode. *db.Store satisfies it
// directly; abstracting it keeps unit tests pure Go.
type HookStore interface {
	CreateStateProposal(ctx context.Context, p db.StateProposal) (*db.StateProposal, error)
	InsertLedgerEntry(ctx context.Context, entry db.LedgerEntry) (*db.LedgerEntry, error)
}

// EmitReceipt summarizes what EmitHooks persisted for one tick.
type EmitReceipt struct {
	ApprovalMode  campaignpack.ApprovalMode
	ProposalIDs   []uuid.UUID
	LedgerEntryID []uuid.UUID
}

// BuildHookRecords constructs the exact state_proposals (for dm_review) or
// campaign_ledger entries (for auto) corresponding to outcome.TriggeredHooks
// without performing I/O. Callers that commit tick rows and hook records in a
// single database transaction pass these slices straight to
// db.Store.RecordWorldFrontTick so hooks can never be lost or duplicated on
// crash/retry.
func BuildHookRecords(
	pack *campaignpack.Pack,
	front Front,
	tickEpoch int64,
	outcome *TickOutcome,
	summary string,
) (campaignpack.ApprovalMode, []db.StateProposal, []db.LedgerEntry) {
	mode := ApprovalMode(pack)
	if outcome == nil || len(outcome.TriggeredHooks) == 0 {
		return mode, nil, nil
	}

	var (
		props   []db.StateProposal
		ledgers []db.LedgerEntry
	)
	mechEvidence := outcome.MechanicalSummary()
	for _, hook := range outcome.TriggeredHooks {
		hookSummary := strings.TrimSpace(hook.HookSummary)
		if hookSummary == "" {
			hookSummary = strings.TrimSpace(summary)
		}
		if hookSummary == "" {
			hookSummary = mechEvidence
		}

		payload := map[string]any{
			"front_id":     front.ID.String(),
			"front_key":    front.Key,
			"front_name":   front.Name,
			"tick_epoch":   tickEpoch,
			"rule_kind":    string(hook.RuleKind),
			"progress":     outcome.NewProgress,
			"max_progress": front.MaxProgress,
			"status":       string(outcome.NewStatus),
		}

		switch mode {
		case campaignpack.ApprovalModeAuto:
			ledgers = append(ledgers, db.LedgerEntry{
				CampaignID: front.CampaignID,
				Kind:       ProposalKindWorldTick,
				Title:      hook.HookTitle,
				Summary:    hookSummary,
				Evidence:   mechEvidence,
				Payload:    payload,
				ApprovedBy: "auto",
			})
		default:
			props = append(props, db.StateProposal{
				CampaignID:   front.CampaignID,
				ProposalKind: ProposalKindWorldTick,
				Action:       db.ActionCreateEntity,
				EntityKind:   db.KindHook,
				EntityName:   hook.HookTitle,
				Patch: map[string]any{
					"title":        hook.HookTitle,
					"summary":      hookSummary,
					"front_key":    front.Key,
					"front_name":   front.Name,
					"tick_epoch":   tickEpoch,
					"rule_kind":    string(hook.RuleKind),
					"new_status":   string(outcome.NewStatus),
					"new_progress": outcome.NewProgress,
				},
				Explanation: hookSummary,
				Evidence:    mechEvidence,
				Confidence:  deterministicProposalConfidence,
				Status:      db.ProposalPending,
			})
		}
	}
	return mode, props, ledgers
}

// EmitHooks persists any triggered hooks from outcome according to the
// campaign's approval policy for "world_tick". Under dm_review (default), each
// hook becomes a pending state_proposal (proposal_kind="ledger") for DM review
// in /review-session; under auto, each hook is written directly to
// campaign_ledger.
func EmitHooks(
	ctx context.Context,
	store HookStore,
	pack *campaignpack.Pack,
	front Front,
	tickEpoch int64,
	outcome *TickOutcome,
	summary string,
) (*EmitReceipt, error) {
	mode, props, ledgers := BuildHookRecords(pack, front, tickEpoch, outcome, summary)
	receipt := &EmitReceipt{ApprovalMode: mode}

	for _, e := range ledgers {
		entry, err := store.InsertLedgerEntry(ctx, e)
		if err != nil {
			return receipt, fmt.Errorf("insert auto world_tick ledger entry for %q: %w", e.Title, err)
		}
		receipt.LedgerEntryID = append(receipt.LedgerEntryID, entry.ID)
	}
	for _, p := range props {
		prop, err := store.CreateStateProposal(ctx, p)
		if err != nil {
			return receipt, fmt.Errorf("create dm_review world_tick proposal for %q: %w", p.EntityName, err)
		}
		receipt.ProposalIDs = append(receipt.ProposalIDs, prop.ID)
	}

	return receipt, nil
}
