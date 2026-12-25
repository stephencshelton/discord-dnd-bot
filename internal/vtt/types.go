// Package vtt implements the generic, RPG-system-agnostic external VTT bridge:
// data models, offline currency-reservation math, bearer-token hashing, store
// interface, and the versioned HTTP/JSON API (/api/vtt/v1/*).
package vtt

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Sentinel errors returned by Store implementations and translated into HTTP
// status codes by the bridge handler.
var (
	// ErrNotFound indicates a token, snapshot, or mutation does not exist
	// (or does not belong to the caller's campaign).
	ErrNotFound = errors.New("vtt: not found")

	// ErrTokenInvalid indicates a missing, malformed, unknown, or revoked
	// bearer token.
	ErrTokenInvalid = errors.New("vtt: invalid bridge token")

	// ErrInsufficientFunds indicates a currency spend exceeds the actor's
	// snapshot balance minus all pending/dispatched debits.
	ErrInsufficientFunds = errors.New("vtt: insufficient funds")

	// ErrInvalidInput indicates a request or domain object failed validation.
	ErrInvalidInput = errors.New("vtt: invalid input")

	// ErrMutationConflict indicates an attempt to transition a mutation out of
	// an already-reached opposite terminal state (e.g. applied -> failed).
	ErrMutationConflict = errors.New("vtt: mutation already in a conflicting terminal state")
)

// Protocol bounds — fixed by gateway memory/timeout limits rather than
// per-deployment operational tuning.
const (
	// MaxRequestBodyBytes caps inbound JSON request bodies at 1 MiB so a
	// misbehaving or hostile VTT client cannot exhaust the 512Mi gateway pod.
	MaxRequestBodyBytes int64 = 1 << 20

	// MaxSnapshotsPerBatch bounds a single POST /api/vtt/v1/snapshots call so
	// all upserts finish comfortably within the HTTP server's 30s WriteTimeout.
	MaxSnapshotsPerBatch = 100

	// DefaultClaimLimit is the number of pending mutations returned when the
	// caller omits the limit query parameter on GET /api/vtt/v1/outbox/pending.
	DefaultClaimLimit = 50

	// MaxClaimLimit caps the limit query parameter so a single claim
	// transaction cannot lock an unbounded slice of the outbox table.
	MaxClaimLimit = 200

	// TokenByteLength is the CSPRNG entropy (256 bits) for each generated
	// bridge bearer token.
	TokenByteLength = 32

	// MaxErrorMessageLen bounds diagnostic error_message text stored on a
	// failed mutation acknowledgement.
	MaxErrorMessageLen = 512
)

// InventoryItem is a system-agnostic item entry on a character sheet snapshot.
type InventoryItem struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Quantity int64          `json:"quantity"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// SystemData is the JSONB payload stored in vtt_character_snapshots.system_data.
// All fields are generic maps/slices so the bridge works identically across
// D&D 5e, Pathfinder, Blades in the Dark, Traveller, or any other RPG system.
type SystemData struct {
	Stats      map[string]int   `json:"stats,omitempty"`
	Currencies map[string]int64 `json:"currencies,omitempty"`
	Inventory  []InventoryItem  `json:"inventory,omitempty"`
	Meters     map[string]int64 `json:"meters,omitempty"`
	Statuses   []string         `json:"statuses,omitempty"`
}

// SheetSnapshot represents a synced character sheet from an external VTT.
type SheetSnapshot struct {
	ID              uuid.UUID        `json:"id,omitempty"`
	CampaignID      uuid.UUID        `json:"campaign_id,omitempty"`
	ExternalActorID string           `json:"external_actor_id"`
	DiscordUserID   string           `json:"discord_user_id,omitempty"`
	Name            string           `json:"name"`
	ActorType       string           `json:"actor_type,omitempty"`
	Stats           map[string]int   `json:"stats,omitempty"`
	Currencies      map[string]int64 `json:"currencies,omitempty"`
	Inventory       []InventoryItem  `json:"inventory,omitempty"`
	Meters          map[string]int64 `json:"meters,omitempty"`
	Statuses        []string         `json:"statuses,omitempty"`
	Version         int64            `json:"version,omitempty"`
	SyncedAt        time.Time        `json:"synced_at,omitempty"`
}

// ActorLink maps a synced external VTT actor to a Discord user (and optionally
// a bot PlayerCharacter record). At most one link per (campaign_id,
// discord_user_id) is marked IsPrimary so multi-actor players resolve
// deterministically.
type ActorLink struct {
	CampaignID        uuid.UUID  `json:"campaign_id"`
	ExternalActorID   string     `json:"external_actor_id"`
	DiscordUserID     string     `json:"discord_user_id"`
	PlayerCharacterID *uuid.UUID `json:"player_character_id,omitempty"`
	IsPrimary         bool       `json:"is_primary"`
	UpdatedAt         time.Time  `json:"updated_at,omitempty"`
}

// ActorWithLink pairs a synced character snapshot with its optional explicit
// vtt_actor_links row for campaign roster and linking views.
type ActorWithLink struct {
	Snapshot SheetSnapshot `json:"snapshot"`
	Link     *ActorLink    `json:"link,omitempty"`
}

// ValidateActorLink checks required fields on a VTT actor link before persistence.
func ValidateActorLink(l ActorLink) error {
	if strings.TrimSpace(l.ExternalActorID) == "" {
		return fmt.Errorf("%w: external_actor_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(l.DiscordUserID) == "" {
		return fmt.Errorf("%w: discord_user_id is required", ErrInvalidInput)
	}
	return nil
}

// SystemDataPayload extracts the generic system_data fields from a snapshot.
func (s SheetSnapshot) SystemDataPayload() SystemData {
	return SystemData{
		Stats:      s.Stats,
		Currencies: s.Currencies,
		Inventory:  s.Inventory,
		Meters:     s.Meters,
		Statuses:   s.Statuses,
	}
}

// MutationKind enumerates the generic, system-agnostic sheet mutations the bot
// can enqueue for an external VTT to apply.
type MutationKind string

const (
	MutationAdjustCurrency MutationKind = "adjust_currency"
	MutationGrantItem      MutationKind = "grant_item"
	MutationRemoveItem     MutationKind = "remove_item"
	MutationUseItem        MutationKind = "use_item"
	MutationAdjustMeter    MutationKind = "adjust_meter"
	MutationApplyStatus    MutationKind = "apply_status"
)

// ValidMutationKind reports whether k is one of the supported generic mutation kinds.
func ValidMutationKind(k MutationKind) bool {
	switch k {
	case MutationAdjustCurrency, MutationGrantItem, MutationRemoveItem, MutationUseItem, MutationAdjustMeter, MutationApplyStatus:
		return true
	default:
		return false
	}
}

// MutationStatus tracks the lifecycle of an outbox mutation.
type MutationStatus string

const (
	StatusPending    MutationStatus = "pending"
	StatusDispatched MutationStatus = "dispatched"
	StatusApplied    MutationStatus = "applied"
	StatusFailed     MutationStatus = "failed"
)

// ValidMutationStatus reports whether s is a recognized outbox status.
func ValidMutationStatus(s MutationStatus) bool {
	switch s {
	case StatusPending, StatusDispatched, StatusApplied, StatusFailed:
		return true
	default:
		return false
	}
}

// Mutation is a single bot-originated change waiting for (or processed by) an
// external VTT client.
type Mutation struct {
	ID              uuid.UUID      `json:"id"`
	CampaignID      uuid.UUID      `json:"campaign_id"`
	ExternalActorID string         `json:"external_actor_id"`
	DiscordUserID   string         `json:"discord_user_id,omitempty"`
	Kind            MutationKind   `json:"kind"`
	Payload         map[string]any `json:"payload,omitempty"`
	CurrencyKey     string         `json:"currency_key,omitempty"`
	CurrencyDelta   int64          `json:"currency_delta,omitempty"`
	IdempotencyKey  string         `json:"idempotency_key"`
	CorrelationID   string         `json:"correlation_id,omitempty"`
	Status          MutationStatus `json:"status"`
	ErrorMessage    string         `json:"error_message,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
	DispatchedAt    *time.Time     `json:"dispatched_at,omitempty"`
	AppliedAt       *time.Time     `json:"applied_at,omitempty"`
}

// BridgeToken represents a persisted campaign-scoped VTT bridge credential.
// Only TokenHash (SHA-256 hex) is ever stored.
type BridgeToken struct {
	ID         uuid.UUID  `json:"id"`
	CampaignID uuid.UUID  `json:"campaign_id"`
	Label      string     `json:"label"`
	TokenHash  string     `json:"-"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// AvailableCurrency computes the spendable currency balance for an actor while
// the external VTT may be offline. Only negative pendingDeltaSum values (pending
// or dispatched debits) reduce the available balance; positive pending credits
// are intentionally excluded until the VTT applies them and syncs an updated
// snapshot back, preventing both double-spending and spending unconfirmed gains.
func AvailableCurrency(snapshotBalance int64, pendingDeltaSum int64) int64 {
	if pendingDeltaSum < 0 {
		return snapshotBalance + pendingDeltaSum
	}
	return snapshotBalance
}

// ValidateSnapshot checks required fields on an inbound character sheet snapshot.
func ValidateSnapshot(s SheetSnapshot) error {
	if strings.TrimSpace(s.ExternalActorID) == "" {
		return fmt.Errorf("%w: external_actor_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidInput)
	}
	for i, item := range s.Inventory {
		if strings.TrimSpace(item.Name) == "" {
			return fmt.Errorf("%w: inventory[%d].name is required", ErrInvalidInput, i)
		}
	}
	return nil
}

// ValidateMutation checks required fields and kind-specific invariants on an
// outbox mutation before persistence.
func ValidateMutation(m Mutation) error {
	if strings.TrimSpace(m.ExternalActorID) == "" {
		return fmt.Errorf("%w: external_actor_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(m.IdempotencyKey) == "" {
		return fmt.Errorf("%w: idempotency_key is required", ErrInvalidInput)
	}
	if !ValidMutationKind(m.Kind) {
		return fmt.Errorf("%w: unsupported mutation kind %q", ErrInvalidInput, m.Kind)
	}
	switch m.Kind {
	case MutationAdjustCurrency:
		if strings.TrimSpace(m.CurrencyKey) == "" {
			return fmt.Errorf("%w: currency_key is required for adjust_currency", ErrInvalidInput)
		}
		if m.CurrencyDelta == 0 {
			return fmt.Errorf("%w: currency_delta must be non-zero for adjust_currency", ErrInvalidInput)
		}
	case MutationGrantItem, MutationRemoveItem:
		if !hasNonEmptyString(m.Payload, "name") {
			return fmt.Errorf("%w: payload.name is required for %s", ErrInvalidInput, m.Kind)
		}
	case MutationUseItem:
		if !hasNonEmptyString(m.Payload, "name") && !hasNonEmptyString(m.Payload, "item_ref") {
			return fmt.Errorf("%w: payload.name or payload.item_ref is required for use_item", ErrInvalidInput)
		}
		if m.Payload != nil {
			if _, hasQty := m.Payload["quantity"]; hasQty {
				q, ok := payloadInt64(m.Payload, "quantity")
				if !ok || q < 1 {
					return fmt.Errorf("%w: payload.quantity must be >= 1 for use_item", ErrInvalidInput)
				}
			}
		}
	case MutationAdjustMeter:
		if !hasNonEmptyString(m.Payload, "meter") {
			return fmt.Errorf("%w: payload.meter is required for adjust_meter", ErrInvalidInput)
		}
	case MutationApplyStatus:
		if !hasNonEmptyString(m.Payload, "status") {
			return fmt.Errorf("%w: payload.status is required for apply_status", ErrInvalidInput)
		}
	}
	return nil
}

func hasNonEmptyString(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	if !ok {
		return false
	}
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != ""
}
