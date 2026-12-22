// Package proposals implements the pluggable proposal registry for
// /review-session.
//
// Each proposal kind defines how it is labeled, formatted into a Discord review
// card, whether it supports inline editing before approval, its default
// campaignpack approval mode, and its idempotent applier. The AI proposes; the
// DM decides — nothing touches canon or the campaign ledger until approved
// (unless explicitly overridden in the campaign's approval_policies).
package proposals

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

// Built-in proposal kinds.
const (
	// KindWorldState proposes creating or updating a world entity (NPC,
	// location, faction, quest, hook) or appending to a player character's
	// notes, and also records an idempotent campaign_ledger entry.
	KindWorldState = db.DefaultProposalKind

	// KindLedger is the default append-only proposal kind: approving it writes
	// an idempotent campaign_ledger entry without mutating world_entities.
	KindLedger = "ledger"
)

// Embed colors for built-in proposal kinds. Fixed visual conventions matching
// the existing /review-session cards, not deployment tuning knobs.
const (
	colorCreate = 0x22c55e // green for new world entity
	colorUpdate = 0x3b82f6 // blue for updated world entity
	// DefaultCardColor is the violet embed accent used for ledger-only and
	// fallback proposal cards so they stand out from world_state creates/updates.
	DefaultCardColor = 0x8b5cf6
)

// ErrAlreadyDecided is returned by an Applier when a proposal was already
// approved or rejected (for example, on a double-click or retried Discord
// button interaction). Callers treat it as an idempotent no-op.
var ErrAlreadyDecided = errors.New("proposal already decided")

// CardView is the disgo-agnostic presentation of a proposal for /review-session.
type CardView struct {
	KindLabel string
	Title     string
	Summary   string
	Evidence  string
	Color     int
	Editable  bool
}

// Applier performs the idempotent persistence side effect when a proposal is
// approved. Implementations must return ErrAlreadyDecided when the proposal is
// no longer pending.
type Applier func(ctx context.Context, prop db.StateProposal, reviewerID string) error

// KindSpec describes a registered proposal kind.
type KindSpec struct {
	Kind            string
	Label           string
	DefaultApproval campaignpack.ApprovalMode
	Editable        bool
	FormatCard      func(db.StateProposal) CardView
	Apply           Applier
}

// Store is the minimal persistence surface needed by the built-in proposal
// appliers. Abstracting it lets appliers be unit-tested without PostgreSQL.
type Store interface {
	ApproveProposal(ctx context.Context, id uuid.UUID, reviewerID string) (*db.AppliedChange, bool, error)
	ApproveLedgerOnlyProposal(ctx context.Context, proposalID uuid.UUID, reviewerID string, entry db.LedgerEntry) (bool, error)
}

// WorldApplyHook is an optional callback invoked after a world_state proposal
// is newly applied (not on idempotent no-ops), letting the gateway log and
// enqueue canon-embedding work without coupling this package to Redis/Discord.
type WorldApplyHook func(ctx context.Context, prop db.StateProposal, change *db.AppliedChange)

// NormalizeKind maps an empty or whitespace-only proposal kind to
// KindWorldState for backward compatibility with pre-0005 proposals.
func NormalizeKind(kind string) string {
	k := strings.TrimSpace(kind)
	if k == "" {
		return KindWorldState
	}
	return k
}

// Registry is a thread-safe registry of proposal kinds.
type Registry struct {
	mu    sync.RWMutex
	specs map[string]KindSpec
	order []string
}

// NewRegistry returns an empty proposal kind registry.
func NewRegistry() *Registry {
	return &Registry{
		specs: make(map[string]KindSpec),
	}
}

// Register adds spec to the registry. Empty kinds, duplicate kinds, invalid
// approval modes, and nil appliers are rejected so startup miswiring fails
// loudly rather than silently overwriting a built-in kind.
func (r *Registry) Register(spec KindSpec) error {
	spec.Kind = strings.TrimSpace(spec.Kind)
	if spec.Kind == "" {
		return errors.New("register proposal kind: kind must not be empty")
	}
	if spec.DefaultApproval == "" {
		spec.DefaultApproval = campaignpack.ApprovalModeDMReview
	}
	if !campaignpack.ValidApprovalMode(spec.DefaultApproval) {
		return fmt.Errorf("register proposal kind %q: invalid default approval mode %q", spec.Kind, spec.DefaultApproval)
	}
	if spec.Apply == nil {
		return fmt.Errorf("register proposal kind %q: applier must not be nil", spec.Kind)
	}
	if strings.TrimSpace(spec.Label) == "" {
		spec.Label = spec.Kind
	}
	if spec.FormatCard == nil {
		label := spec.Label
		editable := spec.Editable
		spec.FormatCard = func(p db.StateProposal) CardView {
			return formatGenericCard(label, editable, p)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.specs == nil {
		r.specs = make(map[string]KindSpec)
	}
	if _, exists := r.specs[spec.Kind]; exists {
		return fmt.Errorf("register proposal kind %q: already registered", spec.Kind)
	}
	r.specs[spec.Kind] = spec
	r.order = append(r.order, spec.Kind)
	return nil
}

// Get looks up a registered kind by exact name.
func (r *Registry) Get(kind string) (KindSpec, bool) {
	if r == nil {
		return KindSpec{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec, ok := r.specs[strings.TrimSpace(kind)]
	return spec, ok
}

// List returns all registered specs in deterministic registration order.
func (r *Registry) List() []KindSpec {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]KindSpec, 0, len(r.order))
	for _, k := range r.order {
		out = append(out, r.specs[k])
	}
	return out
}

// ResolveApprovalMode determines the effective approval mode for kind under
// pack. Campaign pack overrides take precedence, then the registered kind's
// DefaultApproval, falling back safely to campaignpack.ApprovalModeDMReview.
func (r *Registry) ResolveApprovalMode(pack *campaignpack.Pack, kind string) campaignpack.ApprovalMode {
	k := NormalizeKind(kind)
	defaultMode := campaignpack.ApprovalModeDMReview
	if spec, ok := r.Get(k); ok && campaignpack.ValidApprovalMode(spec.DefaultApproval) {
		defaultMode = spec.DefaultApproval
	}
	return pack.ApprovalModeFor(k, defaultMode)
}

// BuildLedgerEntry maps an approved proposal into a campaign_ledger record,
// preserving its evidence quote and structured patch payload.
func BuildLedgerEntry(prop db.StateProposal, reviewerID string) db.LedgerEntry {
	summary := strings.TrimSpace(prop.Explanation)
	if summary == "" {
		summary = strings.TrimSpace(prop.Description())
	}
	var payload map[string]any
	if len(prop.Patch) > 0 {
		payload = make(map[string]any, len(prop.Patch))
		maps.Copy(payload, prop.Patch)
	}
	var propID *uuid.UUID
	if prop.ID != uuid.Nil {
		id := prop.ID
		propID = &id
	}
	return db.LedgerEntry{
		CampaignID: prop.CampaignID,
		SessionID:  prop.SessionID,
		ProposalID: propID,
		Kind:       NormalizeKind(prop.ProposalKind),
		Title:      strings.TrimSpace(prop.EntityName),
		Summary:    summary,
		Evidence:   prop.Evidence,
		Payload:    payload,
		ApprovedBy: reviewerID,
	}
}

// NewDefaultRegistry constructs a Registry pre-populated with the built-in
// world_state and ledger proposal kinds backed by store.
func NewDefaultRegistry(store Store, onWorldApplied WorldApplyHook) (*Registry, error) {
	reg := NewRegistry()

	if err := reg.Register(KindSpec{
		Kind:            KindWorldState,
		Label:           "World state",
		DefaultApproval: campaignpack.ApprovalModeDMReview,
		Editable:        true,
		FormatCard:      FormatWorldStateCard,
		Apply: func(ctx context.Context, prop db.StateProposal, reviewerID string) error {
			if store == nil {
				return errors.New("apply world_state proposal: store is nil")
			}
			change, applied, err := store.ApproveProposal(ctx, prop.ID, reviewerID)
			if err != nil {
				return err
			}
			if !applied {
				return ErrAlreadyDecided
			}
			if onWorldApplied != nil {
				onWorldApplied(ctx, prop, change)
			}
			return nil
		},
	}); err != nil {
		return nil, err
	}

	if err := reg.Register(KindSpec{
		Kind:            KindLedger,
		Label:           "Ledger",
		DefaultApproval: campaignpack.ApprovalModeDMReview,
		Editable:        false,
		FormatCard:      FormatLedgerCard,
		Apply: func(ctx context.Context, prop db.StateProposal, reviewerID string) error {
			if store == nil {
				return errors.New("apply ledger proposal: store is nil")
			}
			entry := BuildLedgerEntry(prop, reviewerID)
			applied, err := store.ApproveLedgerOnlyProposal(ctx, prop.ID, reviewerID, entry)
			if err != nil {
				return err
			}
			if !applied {
				return ErrAlreadyDecided
			}
			return nil
		},
	}); err != nil {
		return nil, err
	}

	return reg, nil
}

// FormatWorldStateCard builds the review card for a world_state proposal,
// preserving the existing /review-session create/update visual language.
func FormatWorldStateCard(p db.StateProposal) CardView {
	title := "🆕 New " + worldEntityLabel(p.EntityKind)
	color := colorCreate
	if p.Action == db.ActionUpdateEntity {
		title = "✏️ Update " + worldEntityLabel(p.EntityKind)
		color = colorUpdate
	}
	summary := strings.TrimSpace(p.Explanation)
	if summary == "" {
		summary = strings.TrimSpace(p.Description())
	}
	return CardView{
		KindLabel: "World state",
		Title:     title,
		Summary:   summary,
		Evidence:  p.Evidence,
		Color:     color,
		Editable:  true,
	}
}

// FormatLedgerCard builds the review card for a ledger-only proposal.
func FormatLedgerCard(p db.StateProposal) CardView {
	return formatGenericCard("Ledger", false, p)
}

func formatGenericCard(kindLabel string, editable bool, p db.StateProposal) CardView {
	title := "📒 " + strings.TrimSpace(p.EntityName)
	if strings.TrimSpace(p.EntityName) == "" {
		title = "📒 " + kindLabel
	}
	summary := strings.TrimSpace(p.Explanation)
	if summary == "" {
		summary = strings.TrimSpace(p.Description())
	}
	return CardView{
		KindLabel: kindLabel,
		Title:     title,
		Summary:   summary,
		Evidence:  p.Evidence,
		Color:     DefaultCardColor,
		Editable:  editable,
	}
}

func worldEntityLabel(k db.WorldEntityKind) string {
	switch k {
	case db.KindNPC:
		return "NPC"
	case db.KindLocation:
		return "Location"
	case db.KindFaction:
		return "Faction"
	case db.KindQuest:
		return "Quest"
	case db.KindHook:
		return "Story hook"
	case db.KindCharacter:
		return "Player character"
	default:
		if k == "" {
			return "Entry"
		}
		return string(k)
	}
}
