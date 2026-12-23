// Package asyncevents implements the generic, RPG-system-agnostic between-session
// async event and activity engine (#47).
//
// Campaigns declare event types in their campaignpack.Pack (either deterministic
// formula_scene checks or turn-bounded persona_thread exchanges). This package
// owns the event state machine, formula resolution, atomic cost gating/refund
// helpers, and approval-aware outcome routing (dm_review proposal vs. auto
// ledger/tracker/VTT mutation). Zero setting-specific flavor lives here.
package asyncevents

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Protocol and lifecycle bounds (fixed invariants, not deployment tuning knobs).
const (
	// DefaultExpiration bounds how long an uncompleted async event stays open
	// before automatic expiration so abandoned threads never linger forever.
	DefaultExpiration = 48 * time.Hour

	// FormulaCheckDieSides is the standard d20 roll used by formula_scene
	// checks against a campaignpack DC formula.
	FormulaCheckDieSides = 20

	// MaxPlayerTurnLen bounds a single player message persisted in
	// async_event_turns so oversized Discord messages cannot bloat prompts.
	MaxPlayerTurnLen = 2000

	// ProposalKindEventOutcome is the default proposal_kind emitted when an
	// event runs under dm_review approval mode. Uses the built-in ledger kind
	// so /review-session can approve it out of the box.
	ProposalKindEventOutcome = proposals.KindLedger
)

// Sentinel errors returned by the async event state machine and coordinators.
var (
	ErrInvalidTransition = errors.New("asyncevents: invalid status transition")
	ErrTurnLimitReached  = errors.New("asyncevents: turn limit reached")
	ErrEventExpired      = errors.New("asyncevents: event expired")
	ErrEventNotFound     = errors.New("asyncevents: event not found")
	ErrUnauthorizedUser  = errors.New("asyncevents: only the event owner may participate")
	ErrNoCharacter       = errors.New("asyncevents: no linked player character found")
)

// Status represents an async event's lifecycle state.
type Status string

const (
	StatusPending   Status = "pending"
	StatusActive    Status = "active"
	StatusResolving Status = "resolving"
	StatusCompleted Status = "completed"
	StatusExpired   Status = "expired"
	StatusCancelled Status = "cancelled"
)

// ValidStatus reports whether s is a recognized event status.
func ValidStatus(s Status) bool {
	switch s {
	case StatusPending, StatusActive, StatusResolving, StatusCompleted, StatusExpired, StatusCancelled:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a final state that cannot transition further.
func (s Status) IsTerminal() bool {
	return s == StatusCompleted || s == StatusExpired || s == StatusCancelled
}

// CanTransition reports whether moving from -> to is permitted by the state machine.
func CanTransition(from, to Status) bool {
	if from == to || !ValidStatus(from) || !ValidStatus(to) {
		return false
	}
	switch from {
	case StatusPending:
		return to == StatusActive || to == StatusResolving || to == StatusCancelled || to == StatusExpired
	case StatusActive:
		return to == StatusResolving || to == StatusCompleted || to == StatusCancelled || to == StatusExpired
	case StatusResolving:
		return to == StatusCompleted || to == StatusCancelled || to == StatusExpired
	default:
		return false
	}
}

// TurnRole identifies who authored a recorded turn in async_event_turns.
type TurnRole string

const (
	TurnRoleSystem  TurnRole = "system"
	TurnRolePlayer  TurnRole = "player"
	TurnRolePersona TurnRole = "persona"
)

// ValidTurnRole reports whether r is a recognized turn role.
func ValidTurnRole(r TurnRole) bool {
	return r == TurnRoleSystem || r == TurnRolePlayer || r == TurnRolePersona
}

// Event is the persisted state of one between-session async activity.
type Event struct {
	ID             uuid.UUID
	CampaignID     uuid.UUID
	CharacterID    *uuid.UUID
	UserID         string
	EventTypeKey   string
	Mode           campaignpack.EventMode
	Status         Status
	ThreadID       string
	ChannelID      string
	TurnCount      int
	MaxTurns       int
	State          map[string]any
	IdempotencyKey string
	ExpiresAt      time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	CompletedAt    *time.Time
}

// Turn is one persisted entry in async_event_turns.
type Turn struct {
	ID         uuid.UUID
	EventID    uuid.UUID
	TurnNumber int
	Role       TurnRole
	Content    string
	Metadata   map[string]any
	CreatedAt  time.Time
}

// FormulaResult captures the deterministic mechanical outcome of a
// formula_scene check.
type FormulaResult struct {
	FormulaKey string `json:"formula_key,omitempty"`
	StatKey    string `json:"stat_key,omitempty"`
	Roll       int    `json:"roll"`
	StatBonus  int    `json:"stat_bonus"`
	Total      int    `json:"total"`
	DC         int    `json:"dc"`
	Succeeded  bool   `json:"succeeded"`
}

// Roller returns a uniform integer in [1, sides]. Tests inject a deterministic
// roller; production defaults to crypto/rand.
type Roller func(sides int) (int, error)

// CryptoRoller draws an unbiased integer in [1, sides] using crypto/rand.
func CryptoRoller(sides int) (int, error) {
	if sides < 1 {
		return 0, fmt.Errorf("asyncevents: roller sides must be >= 1 (got %d)", sides)
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(sides)))
	if err != nil {
		return 0, fmt.Errorf("asyncevents: crypto roll: %w", err)
	}
	return int(n.Int64()) + 1, nil
}

// ResolveFormulaScene evaluates an event's named campaignpack DC formula (if
// configured) against a d20 roll plus optional synced VTT stat bonus. If no
// formula is configured, the scene succeeds without a check (DC=0, Roll=0).
func ResolveFormulaScene(
	pack *campaignpack.Pack,
	spec campaignpack.EventTypeSpec,
	vars map[string]int,
	statBonus int,
	rollFn Roller,
) (*FormulaResult, *campaignpack.EventOutcomeSpec, error) {
	if rollFn == nil {
		rollFn = CryptoRoller
	}
	if spec.FormulaKey == "" {
		return &FormulaResult{
			StatKey:   spec.StatKey,
			StatBonus: statBonus,
			Succeeded: true,
		}, spec.SuccessOutcome, nil
	}
	dc, err := pack.EvalFormula(spec.FormulaKey, vars)
	if err != nil {
		return nil, nil, fmt.Errorf("evaluate formula %q: %w", spec.FormulaKey, err)
	}
	roll, err := rollFn(FormulaCheckDieSides)
	if err != nil {
		return nil, nil, err
	}
	total := roll + statBonus
	succeeded := total >= dc
	res := &FormulaResult{
		FormulaKey: spec.FormulaKey,
		StatKey:    spec.StatKey,
		Roll:       roll,
		StatBonus:  statBonus,
		Total:      total,
		DC:         dc,
		Succeeded:  succeeded,
	}
	if succeeded {
		return res, spec.SuccessOutcome, nil
	}
	return res, spec.FailureOutcome, nil
}

// ValidatePlayerTurn checks whether userID may submit another turn on ev at
// time now, enforcing ownership, active status, expiration, and max_turns.
func ValidatePlayerTurn(ev *Event, userID string, now time.Time) error {
	if ev == nil {
		return ErrEventNotFound
	}
	if ev.UserID != userID {
		return ErrUnauthorizedUser
	}
	if ev.Status.IsTerminal() || ev.Status == StatusResolving {
		return ErrInvalidTransition
	}
	if !ev.ExpiresAt.IsZero() && !now.Before(ev.ExpiresAt) {
		return ErrEventExpired
	}
	if ev.TurnCount >= ev.MaxTurns {
		return ErrTurnLimitReached
	}
	return nil
}

// CostStore is the minimal persistence surface needed to charge and refund
// startup clock, character meter, and currency costs. Abstracting it allows
// pure-Go unit tests.
type CostStore interface {
	SpendClock(ctx context.Context, campaignID uuid.UUID, key string, amount int64, actorUserID, source, reason, idempotencyKey string) (*trackers.Clock, *trackers.LedgerEntry, error)
	TickClock(ctx context.Context, campaignID uuid.UUID, key string, delta int64, actorUserID, source, reason, idempotencyKey string) (*trackers.Clock, *trackers.LedgerEntry, error)
	SpendCharacterTracker(ctx context.Context, campaignID, characterID uuid.UUID, key string, amount int64, actorUserID, source, reason, idempotencyKey, correlationID string) (*trackers.CharacterTracker, *trackers.LedgerEntry, error)
	UpsertAndAdjustCharacterTracker(ctx context.Context, p db.TrackerUpsertAdjustParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error)
	EnqueueCurrencySpend(ctx context.Context, m vtt.Mutation) (*vtt.Mutation, error)
	EnqueueMutation(ctx context.Context, m vtt.Mutation) (*vtt.Mutation, error)
}

// ChargeCosts deducts optional clock, character meter, and currency startup
// costs using deterministic idempotency keys derived from eventID. If a later
// cost deduction fails after an earlier one succeeded, all earlier charges are
// refunded idempotently so startup costs remain atomic.
func ChargeCosts(
	ctx context.Context,
	store CostStore,
	campaignID uuid.UUID,
	eventID uuid.UUID,
	characterID *uuid.UUID,
	userID string,
	externalActorID string,
	eventKey string,
	spec campaignpack.EventTypeSpec,
) error {
	clockCharged := false
	meterCharged := false

	rollback := func(baseErr error) error {
		var refundErrs []error
		if meterCharged {
			if rerr := RefundMeterCost(ctx, store, campaignID, eventID, characterID, userID, eventKey, spec); rerr != nil {
				refundErrs = append(refundErrs, fmt.Errorf("refund meter cost: %w", rerr))
			}
		}
		if clockCharged {
			if rerr := RefundClockCost(ctx, store, campaignID, eventID, userID, eventKey, spec); rerr != nil {
				refundErrs = append(refundErrs, fmt.Errorf("refund clock cost: %w", rerr))
			}
		}
		if len(refundErrs) > 0 {
			return errors.Join(append([]error{baseErr}, refundErrs...)...)
		}
		return baseErr
	}

	if spec.ClockCost > 0 && spec.ClockKey != "" {
		reason := fmt.Sprintf("async event %s start", eventKey)
		idem := fmt.Sprintf("event:%s:clock_cost", eventID)
		if _, _, err := store.SpendClock(ctx, campaignID, spec.ClockKey, spec.ClockCost, userID, "async_event", reason, idem); err != nil {
			return fmt.Errorf("spend clock %q (%d): %w", spec.ClockKey, spec.ClockCost, err)
		}
		clockCharged = true
	}

	if spec.MeterCost > 0 && spec.MeterCostKey != "" {
		if characterID == nil {
			baseErr := fmt.Errorf("event %q requires %d %s: %w", eventKey, spec.MeterCost, spec.MeterCostKey, ErrNoCharacter)
			return rollback(baseErr)
		}
		reason := fmt.Sprintf("async event %s start", eventKey)
		idem := fmt.Sprintf("event:%s:meter_cost", eventID)
		corrID := logging.CorrelationIDFromContext(ctx)
		if _, _, err := store.SpendCharacterTracker(ctx, campaignID, *characterID, spec.MeterCostKey, spec.MeterCost, userID, "async_event", reason, idem, corrID); err != nil {
			baseErr := fmt.Errorf("spend meter %q (%d): %w", spec.MeterCostKey, spec.MeterCost, err)
			return rollback(baseErr)
		}
		meterCharged = true
	}

	if spec.CurrencyCost > 0 && spec.CurrencyKey != "" {
		if strings.TrimSpace(externalActorID) == "" {
			baseErr := fmt.Errorf("event %q requires %d %s, but no synced VTT character sheet was found for your Discord account",
				eventKey, spec.CurrencyCost, spec.CurrencyKey)
			return rollback(baseErr)
		}
		_, err := store.EnqueueCurrencySpend(ctx, vtt.Mutation{
			CampaignID:      campaignID,
			ExternalActorID: externalActorID,
			DiscordUserID:   userID,
			Kind:            vtt.MutationAdjustCurrency,
			CurrencyKey:     spec.CurrencyKey,
			CurrencyDelta:   -spec.CurrencyCost,
			Payload: map[string]any{
				"currency": spec.CurrencyKey,
				"delta":    -spec.CurrencyCost,
				"reason":   fmt.Sprintf("async event %s start", eventKey),
			},
			IdempotencyKey: fmt.Sprintf("event:%s:currency_cost", eventID),
		})
		if err != nil {
			baseErr := fmt.Errorf("charge currency %q (%d): %w", spec.CurrencyKey, spec.CurrencyCost, err)
			return rollback(baseErr)
		}
	}
	return nil
}

// RefundClockCost restores a startup clock cost if event setup/enqueue fails
// permanently after SpendClock already committed. Idempotent via key.
func RefundClockCost(
	ctx context.Context,
	store CostStore,
	campaignID uuid.UUID,
	eventID uuid.UUID,
	userID string,
	eventKey string,
	spec campaignpack.EventTypeSpec,
) error {
	if spec.ClockCost <= 0 || spec.ClockKey == "" {
		return nil
	}
	reason := fmt.Sprintf("refund failed async event %s start", eventKey)
	idem := fmt.Sprintf("event:%s:clock_refund", eventID)
	_, _, err := store.TickClock(ctx, campaignID, spec.ClockKey, spec.ClockCost, userID, "async_event", reason, idem)
	return err
}

// RefundMeterCost restores a startup character meter cost if event setup or
// queue enqueue fails after SpendCharacterTracker committed. Idempotent via key.
func RefundMeterCost(
	ctx context.Context,
	store CostStore,
	campaignID uuid.UUID,
	eventID uuid.UUID,
	characterID *uuid.UUID,
	userID string,
	eventKey string,
	spec campaignpack.EventTypeSpec,
) error {
	if spec.MeterCost <= 0 || spec.MeterCostKey == "" || characterID == nil {
		return nil
	}
	_, _, err := store.UpsertAndAdjustCharacterTracker(ctx, db.TrackerUpsertAdjustParams{
		CampaignID:     campaignID,
		CharacterID:    *characterID,
		Key:            spec.MeterCostKey,
		Label:          spec.MeterCostKey,
		Delta:          spec.MeterCost,
		ActorUserID:    userID,
		Source:         "async_event",
		Reason:         fmt.Sprintf("refund failed async event %s start", eventKey),
		IdempotencyKey: fmt.Sprintf("event:%s:meter_refund", eventID),
		CorrelationID:  logging.CorrelationIDFromContext(ctx),
	})
	return err
}

// RefundCurrencyCost enqueues an idempotent positive currency credit to restore
// a startup currency debit if event setup/enqueue fails after ChargeCosts.
func RefundCurrencyCost(
	ctx context.Context,
	store CostStore,
	campaignID uuid.UUID,
	eventID uuid.UUID,
	userID string,
	externalActorID string,
	eventKey string,
	spec campaignpack.EventTypeSpec,
) error {
	if spec.CurrencyCost <= 0 || spec.CurrencyKey == "" || strings.TrimSpace(externalActorID) == "" {
		return nil
	}
	_, err := store.EnqueueMutation(ctx, vtt.Mutation{
		CampaignID:      campaignID,
		ExternalActorID: externalActorID,
		DiscordUserID:   userID,
		Kind:            vtt.MutationAdjustCurrency,
		CurrencyKey:     spec.CurrencyKey,
		CurrencyDelta:   spec.CurrencyCost,
		Payload: map[string]any{
			"currency": spec.CurrencyKey,
			"delta":    spec.CurrencyCost,
			"reason":   fmt.Sprintf("refund failed async event %s start", eventKey),
		},
		IdempotencyKey: fmt.Sprintf("event:%s:currency_refund", eventID),
	})
	return err
}

// RefundCosts restores clock, character meter, and currency startup costs
// idempotently when event setup or queue enqueue fails after ChargeCosts succeeded.
func RefundCosts(
	ctx context.Context,
	store CostStore,
	campaignID uuid.UUID,
	eventID uuid.UUID,
	characterID *uuid.UUID,
	userID string,
	externalActorID string,
	eventKey string,
	spec campaignpack.EventTypeSpec,
) error {
	clockErr := RefundClockCost(ctx, store, campaignID, eventID, userID, eventKey, spec)
	meterErr := RefundMeterCost(ctx, store, campaignID, eventID, characterID, userID, eventKey, spec)
	currErr := RefundCurrencyCost(ctx, store, campaignID, eventID, userID, externalActorID, eventKey, spec)
	return errors.Join(clockErr, meterErr, currErr)
}

// OutcomeStore is the persistence surface needed to emit event outcomes under
// either dm_review or auto approval mode.
type OutcomeStore interface {
	CreateStateProposal(ctx context.Context, p db.StateProposal) (*db.StateProposal, error)
	InsertLedgerEntry(ctx context.Context, entry db.LedgerEntry) (*db.LedgerEntry, error)
	UpsertAndAdjustCharacterTracker(ctx context.Context, p db.TrackerUpsertAdjustParams) (*trackers.CharacterTracker, *trackers.LedgerEntry, error)
	EnqueueMutation(ctx context.Context, m vtt.Mutation) (*vtt.Mutation, error)
}

// OutcomeRequest carries all inputs needed to route a completed event's outcome.
type OutcomeRequest struct {
	Event           Event
	Spec            campaignpack.EventTypeSpec
	Pack            *campaignpack.Pack
	Outcome         *campaignpack.EventOutcomeSpec
	FormulaResult   *FormulaResult
	Summary         string
	Evidence        string
	ExternalActorID string
}

// OutcomeReceipt reports how an event outcome was routed.
type OutcomeReceipt struct {
	ApprovalMode campaignpack.ApprovalMode
	ProposalID   *uuid.UUID
	LedgerID     *uuid.UUID
}

// RouteOutcome applies or proposes a completed event's bounded outcome
// according to pack.ApprovalModeFor(spec.EffectiveApprovalKind(), ApprovalModeDMReview).
//   - dm_review: writes a pending StateProposal for /review-session (zero direct mutations).
//   - auto: writes an append-only campaign_ledger entry plus any bounded meter,
//     currency, or item grant effects with deterministic idempotency keys.
func RouteOutcome(ctx context.Context, store OutcomeStore, req OutcomeRequest) (*OutcomeReceipt, error) {
	mode := req.Pack.ApprovalModeFor(req.Spec.EffectiveApprovalKind(), campaignpack.ApprovalModeDMReview)
	summary := strings.TrimSpace(req.Summary)
	if summary == "" && req.Outcome != nil {
		summary = strings.TrimSpace(req.Outcome.LedgerSummary)
	}
	if summary == "" {
		summary = fmt.Sprintf("Completed async event %s.", req.Spec.Label)
	}

	payloadMap := map[string]any{
		"event_id":       req.Event.ID.String(),
		"event_type_key": req.Event.EventTypeKey,
		"mode":           string(req.Event.Mode),
		"user_id":        req.Event.UserID,
	}
	if req.FormulaResult != nil {
		payloadMap["formula_result"] = req.FormulaResult
	}
	if req.Outcome != nil {
		payloadMap["outcome"] = req.Outcome
	}

	if mode == campaignpack.ApprovalModeDMReview {
		prop, err := store.CreateStateProposal(ctx, db.StateProposal{
			CampaignID:   req.Event.CampaignID,
			ProposalKind: ProposalKindEventOutcome,
			Action:       "create",
			EntityKind:   "async_event",
			EntityName:   req.Spec.Label,
			Patch:        payloadMap,
			Explanation:  summary,
			Evidence:     strings.TrimSpace(req.Evidence),
			Confidence:   1.0,
		})
		if err != nil {
			return nil, fmt.Errorf("create event outcome proposal: %w", err)
		}
		return &OutcomeReceipt{
			ApprovalMode: mode,
			ProposalID:   &prop.ID,
		}, nil
	}

	// Auto mode: write ledger entry and apply bounded mechanical effects.
	ledger, err := store.InsertLedgerEntry(ctx, db.LedgerEntry{
		CampaignID: req.Event.CampaignID,
		Kind:       req.Spec.EffectiveApprovalKind(),
		Title:      req.Spec.Label,
		Summary:    summary,
		Evidence:   strings.TrimSpace(req.Evidence),
		Payload:    payloadMap,
		ApprovedBy: "auto",
	})
	if err != nil {
		return nil, fmt.Errorf("insert event outcome ledger entry: %w", err)
	}

	if req.Outcome != nil {
		if req.Outcome.MeterKey != "" && req.Outcome.MeterDelta != 0 && req.Event.CharacterID != nil {
			_, _, err := store.UpsertAndAdjustCharacterTracker(ctx, db.TrackerUpsertAdjustParams{
				CampaignID:     req.Event.CampaignID,
				CharacterID:    *req.Event.CharacterID,
				Key:            req.Outcome.MeterKey,
				Label:          req.Outcome.MeterKey,
				Delta:          req.Outcome.MeterDelta,
				ActorUserID:    req.Event.UserID,
				Source:         "async_event",
				Reason:         fmt.Sprintf("async event %s outcome", req.Event.EventTypeKey),
				IdempotencyKey: fmt.Sprintf("event:%s:outcome:meter:%s", req.Event.ID, req.Outcome.MeterKey),
			})
			if err != nil {
				return nil, fmt.Errorf("apply outcome meter %q: %w", req.Outcome.MeterKey, err)
			}
		}
		if req.Outcome.CurrencyKey != "" && req.Outcome.CurrencyDelta != 0 && strings.TrimSpace(req.ExternalActorID) != "" {
			if _, err := store.EnqueueMutation(ctx, vtt.Mutation{
				CampaignID:      req.Event.CampaignID,
				ExternalActorID: req.ExternalActorID,
				DiscordUserID:   req.Event.UserID,
				Kind:            vtt.MutationAdjustCurrency,
				CurrencyKey:     req.Outcome.CurrencyKey,
				CurrencyDelta:   req.Outcome.CurrencyDelta,
				Payload: map[string]any{
					"currency": req.Outcome.CurrencyKey,
					"delta":    req.Outcome.CurrencyDelta,
					"reason":   fmt.Sprintf("async event %s outcome", req.Event.EventTypeKey),
				},
				IdempotencyKey: fmt.Sprintf("event:%s:outcome:currency:%s", req.Event.ID, req.Outcome.CurrencyKey),
			}); err != nil {
				return nil, fmt.Errorf("enqueue outcome currency mutation: %w", err)
			}
		}
		if req.Outcome.GrantItemRef != "" && strings.TrimSpace(req.ExternalActorID) != "" {
			if _, err := store.EnqueueMutation(ctx, vtt.Mutation{
				CampaignID:      req.Event.CampaignID,
				ExternalActorID: req.ExternalActorID,
				DiscordUserID:   req.Event.UserID,
				Kind:            vtt.MutationGrantItem,
				Payload: map[string]any{
					"item_ref": req.Outcome.GrantItemRef,
					"quantity": 1,
					"reason":   fmt.Sprintf("async event %s outcome", req.Event.EventTypeKey),
				},
				IdempotencyKey: fmt.Sprintf("event:%s:outcome:item:%s", req.Event.ID, req.Outcome.GrantItemRef),
			}); err != nil {
				return nil, fmt.Errorf("enqueue outcome item mutation: %w", err)
			}
		}
		if status := strings.TrimSpace(req.Outcome.ApplyStatus); status != "" {
			if strings.TrimSpace(req.ExternalActorID) == "" {
				logging.FromContext(ctx, slog.Default()).Warn("skipping apply_status outcome: no synced VTT actor",
					"event_id", req.Event.ID, "event_type", req.Event.EventTypeKey, "status", status)
			} else if _, err := store.EnqueueMutation(ctx, vtt.Mutation{
				CampaignID:      req.Event.CampaignID,
				ExternalActorID: req.ExternalActorID,
				DiscordUserID:   req.Event.UserID,
				Kind:            vtt.MutationApplyStatus,
				Payload: map[string]any{
					"status": status,
					"active": true,
					"reason": fmt.Sprintf("async event %s outcome", req.Event.EventTypeKey),
				},
				IdempotencyKey: fmt.Sprintf("event:%s:apply_status", req.Event.ID),
			}); err != nil {
				return nil, fmt.Errorf("enqueue outcome apply_status mutation: %w", err)
			}
		}
		if status := strings.TrimSpace(req.Outcome.RemoveStatus); status != "" {
			if strings.TrimSpace(req.ExternalActorID) == "" {
				logging.FromContext(ctx, slog.Default()).Warn("skipping remove_status outcome: no synced VTT actor",
					"event_id", req.Event.ID, "event_type", req.Event.EventTypeKey, "status", status)
			} else if _, err := store.EnqueueMutation(ctx, vtt.Mutation{
				CampaignID:      req.Event.CampaignID,
				ExternalActorID: req.ExternalActorID,
				DiscordUserID:   req.Event.UserID,
				Kind:            vtt.MutationApplyStatus,
				Payload: map[string]any{
					"status": status,
					"active": false,
					"reason": fmt.Sprintf("async event %s outcome", req.Event.EventTypeKey),
				},
				IdempotencyKey: fmt.Sprintf("event:%s:remove_status", req.Event.ID),
			}); err != nil {
				return nil, fmt.Errorf("enqueue outcome remove_status mutation: %w", err)
			}
		}
	}

	return &OutcomeReceipt{
		ApprovalMode: mode,
		LedgerID:     &ledger.ID,
	}, nil
}
