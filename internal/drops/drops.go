// Package drops implements generic, RPG-system-agnostic sealed drops and
// private DM reveals: sealed containers, accept/decline offers, private
// messages, opt-in consent gating, and VTT outbox mutation construction (#49).
package drops

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Sentinel errors returned by drop validation and transactional claim flows.
var (
	// ErrNotFound indicates the requested sealed drop does not exist.
	ErrNotFound = errors.New("drops: not found")

	// ErrInvalidInput indicates a drop payload, tag, or transition failed validation.
	ErrInvalidInput = errors.New("drops: invalid input")

	// ErrNotRecipient indicates a user other than the intended recipient tried
	// to claim or decline the drop.
	ErrNotRecipient = errors.New("drops: only the intended recipient can claim this drop")

	// ErrExpired indicates the drop passed its expires_at deadline before claim.
	ErrExpired = errors.New("drops: drop has expired")

	// ErrAlreadyClaimed indicates the drop already reached a terminal state.
	ErrAlreadyClaimed = errors.New("drops: drop has already been claimed")

	// ErrConsentRequired indicates an opt-in tagged drop cannot be delivered
	// because either the campaign module or the recipient's opt-in is disabled.
	ErrConsentRequired = errors.New("drops: opt-in consent is not enabled for both campaign and recipient")
)

// Protocol and storage safety bounds. Fixed by Discord API limits and database
// ergonomics rather than per-deployment operational tuning.
const (
	// MaxTitleRunes bounds a drop title so it fits comfortably inside Discord's
	// 256-rune embed title limit alongside emoji/status prefixes.
	MaxTitleRunes = 120

	// MaxSummaryRunes bounds the sealed teaser shown before opening/accepting.
	MaxSummaryRunes = 500

	// MaxRevealTextRunes leaves headroom inside Discord's 4096-rune embed
	// description limit for headers and mechanical effect summaries.
	MaxRevealTextRunes = 3500

	// MaxOptInTagLen matches campaignpack.MaxKeyLen so opt-in tags can map
	// cleanly to pack module keys ("opt_in_<tag>").
	MaxOptInTagLen = 64

	// MaxDeliveryErrorLen bounds diagnostic DM failure text stored on a drop.
	MaxDeliveryErrorLen = 512

	// LedgerKindDrop is the campaign_ledger.kind value recorded for drop claims
	// and declines.
	LedgerKindDrop = "sealed_drop"

	// ModuleDropsOptIn is the umbrella campaign pack module toggle enabling
	// opt-in drops across all tags when a tag-specific toggle is not set.
	ModuleDropsOptIn = "drops_opt_in"

	// OptInModulePrefix prefixes tag-specific campaign pack module toggles
	// (e.g., "opt_in_whispers").
	OptInModulePrefix = "opt_in_"
)

// Kind classifies the interactive lifecycle of a sealed drop.
type Kind string

const (
	// KindContainer is a sealed reward or parcel opened with a single Open action.
	KindContainer Kind = "container"

	// KindOffer presents a choice that the recipient may Accept or Decline.
	KindOffer Kind = "offer"

	// KindMessage is a private sealed note revealed with an Open action.
	KindMessage Kind = "message"
)

// ValidKind reports whether k is one of the supported drop kinds.
func ValidKind(k Kind) bool {
	switch k {
	case KindContainer, KindOffer, KindMessage:
		return true
	default:
		return false
	}
}

// Status tracks the delivery and claim lifecycle of a sealed drop.
type Status string

const (
	StatusQueued         Status = "queued"
	StatusDelivered      Status = "delivered"
	StatusDeliveryFailed Status = "delivery_failed"
	StatusOpened         Status = "opened"
	StatusAccepted       Status = "accepted"
	StatusDeclined       Status = "declined"
	StatusExpired        Status = "expired"
)

// ValidStatus reports whether s is a recognized sealed-drop status.
func ValidStatus(s Status) bool {
	switch s {
	case StatusQueued, StatusDelivered, StatusDeliveryFailed,
		StatusOpened, StatusAccepted, StatusDeclined, StatusExpired:
		return true
	default:
		return false
	}
}

// IsClaimableStatus reports whether a drop in status s can still be claimed or
// declined. Terminal statuses (opened, accepted, declined, expired) return false.
func IsClaimableStatus(s Status) bool {
	switch s {
	case StatusQueued, StatusDelivered, StatusDeliveryFailed:
		return true
	default:
		return false
	}
}

// RevealPayload holds the private reveal narrative and optional mechanical
// effects applied atomically when a recipient opens a container/message or
// accepts an offer.
type RevealPayload struct {
	RevealText    string `json:"reveal_text,omitempty"`
	GrantItemName string `json:"grant_item_name,omitempty"`
	GrantItemRef  string `json:"grant_item_ref,omitempty"`
	GrantItemQty  int64  `json:"grant_item_qty,omitempty"`
	CurrencyKey   string `json:"currency_key,omitempty"`
	CurrencyDelta int64  `json:"currency_delta,omitempty"`
	MeterKey      string `json:"meter_key,omitempty"`
	MeterDelta    int64  `json:"meter_delta,omitempty"`
	ApplyStatus   string `json:"apply_status,omitempty"`
	LedgerSummary string `json:"ledger_summary,omitempty"`
}

// ValidateOptInTag checks that an opt-in consent tag is non-empty, bounded, and
// uses only key-safe ASCII characters (a-z, A-Z, 0-9, _, -, .).
func ValidateOptInTag(tag string) error {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return fmt.Errorf("%w: opt_in_tag must not be empty", ErrInvalidInput)
	}
	if len(tag) > MaxOptInTagLen {
		return fmt.Errorf("%w: opt_in_tag exceeds max length (%d > %d)", ErrInvalidInput, len(tag), MaxOptInTagLen)
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '_' || c == '-' || c == '.'
		if !isAlpha && !isDigit && !isPunct {
			return fmt.Errorf("%w: opt_in_tag %q contains invalid character %q", ErrInvalidInput, tag, c)
		}
	}
	return nil
}

// ValidateDrop checks all required fields, length bounds, and mechanical effect
// invariants on a sealed drop before persistence.
func ValidateDrop(recipientUserID string, kind Kind, title, sealedSummary, optInTag string, payload RevealPayload) error {
	if strings.TrimSpace(recipientUserID) == "" {
		return fmt.Errorf("%w: recipient_user_id is required", ErrInvalidInput)
	}
	if !ValidKind(kind) {
		return fmt.Errorf("%w: unsupported drop kind %q", ErrInvalidInput, kind)
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("%w: title is required", ErrInvalidInput)
	}
	if n := utf8.RuneCountInString(title); n > MaxTitleRunes {
		return fmt.Errorf("%w: title exceeds max length (%d > %d)", ErrInvalidInput, n, MaxTitleRunes)
	}
	if n := utf8.RuneCountInString(sealedSummary); n > MaxSummaryRunes {
		return fmt.Errorf("%w: sealed_summary exceeds max length (%d > %d)", ErrInvalidInput, n, MaxSummaryRunes)
	}
	if strings.TrimSpace(optInTag) != "" {
		if err := ValidateOptInTag(optInTag); err != nil {
			return err
		}
	}
	if n := utf8.RuneCountInString(payload.RevealText); n > MaxRevealTextRunes {
		return fmt.Errorf("%w: reveal_text exceeds max length (%d > %d)", ErrInvalidInput, n, MaxRevealTextRunes)
	}
	if payload.GrantItemQty < 0 {
		return fmt.Errorf("%w: grant_item_qty must be >= 0 (got %d)", ErrInvalidInput, payload.GrantItemQty)
	}
	if payload.CurrencyDelta != 0 && strings.TrimSpace(payload.CurrencyKey) == "" {
		return fmt.Errorf("%w: currency_key is required when currency_delta is non-zero", ErrInvalidInput)
	}
	if payload.MeterDelta != 0 && strings.TrimSpace(payload.MeterKey) == "" {
		return fmt.Errorf("%w: meter_key is required when meter_delta is non-zero", ErrInvalidInput)
	}
	return nil
}

// CanClaim validates whether a drop of kind in currentStatus may transition to
// targetStatus at time now.
func CanClaim(kind Kind, currentStatus, targetStatus Status, expiresAt *time.Time, now time.Time) error {
	if !ValidKind(kind) {
		return fmt.Errorf("%w: unsupported drop kind %q", ErrInvalidInput, kind)
	}
	if !IsClaimableStatus(currentStatus) {
		if currentStatus == StatusExpired {
			return ErrExpired
		}
		return ErrAlreadyClaimed
	}
	if expiresAt != nil && !now.Before(*expiresAt) {
		return ErrExpired
	}
	switch kind {
	case KindContainer, KindMessage:
		if targetStatus != StatusOpened {
			return fmt.Errorf("%w: %s drops can only transition to %q (got %q)", ErrInvalidInput, kind, StatusOpened, targetStatus)
		}
	case KindOffer:
		if targetStatus != StatusAccepted && targetStatus != StatusDeclined {
			return fmt.Errorf("%w: offer drops can only transition to %q or %q (got %q)", ErrInvalidInput, StatusAccepted, StatusDeclined, targetStatus)
		}
	}
	return nil
}

// CanDecline reports whether a drop may be declined at time now. Only
// claimable, unexpired offer drops can be declined.
func CanDecline(kind Kind, currentStatus Status, expiresAt *time.Time, now time.Time) bool {
	return CanClaim(kind, currentStatus, StatusDeclined, expiresAt, now) == nil
}

// CanDeliverWithConsent enforces strict double opt-in consent gating for
// opt-in tagged drops. Untagged drops (optInTag == "") are always permitted.
// Tagged drops default to OFF and require BOTH:
//  1. the campaign pack enables "opt_in_<tag>" (explicitly overriding any
//     umbrella setting when present), or falls back to "drops_opt_in"; AND
//  2. the recipient player has explicitly enabled that opt-in tag.
func CanDeliverWithConsent(pack *campaignpack.Pack, optInTag string, playerOptedIn bool) bool {
	tag := strings.TrimSpace(optInTag)
	if tag == "" {
		return true
	}
	if !playerOptedIn || pack == nil {
		return false
	}
	if pack.Modules != nil {
		if v, ok := pack.Modules[OptInModulePrefix+tag]; ok {
			return v
		}
	}
	return pack.ModuleEnabled(ModuleDropsOptIn)
}

// BuildClaimMutations builds and validates all VTT outbox mutations derived
// from a claimed drop's RevealPayload. Every returned mutation has a
// deterministic idempotency key ("drop:<id>:item|currency|meter|status") and
// passes vtt.ValidateMutation.
func BuildClaimMutations(
	dropID, campaignID uuid.UUID,
	externalActorID, userID string,
	payload RevealPayload,
	correlationID string,
) ([]vtt.Mutation, error) {
	actor := strings.TrimSpace(externalActorID)
	if actor == "" {
		return nil, fmt.Errorf("%w: external_actor_id is required to build VTT mutations", ErrInvalidInput)
	}
	if dropID == uuid.Nil {
		return nil, fmt.Errorf("%w: drop_id is required", ErrInvalidInput)
	}

	var out []vtt.Mutation

	itemName := strings.TrimSpace(payload.GrantItemName)
	itemRef := strings.TrimSpace(payload.GrantItemRef)
	if itemName != "" || itemRef != "" {
		if itemName == "" {
			itemName = itemRef
		}
		qty := payload.GrantItemQty
		if qty <= 0 {
			qty = 1
		}
		itemPayload := map[string]any{
			"name":     itemName,
			"quantity": qty,
			"drop_id":  dropID.String(),
		}
		if itemRef != "" {
			itemPayload["item_ref"] = itemRef
		}
		m := vtt.Mutation{
			CampaignID:      campaignID,
			ExternalActorID: actor,
			DiscordUserID:   userID,
			Kind:            vtt.MutationGrantItem,
			Payload:         itemPayload,
			IdempotencyKey:  fmt.Sprintf("drop:%s:item", dropID),
			CorrelationID:   correlationID,
			Status:          vtt.StatusPending,
		}
		if err := vtt.ValidateMutation(m); err != nil {
			return nil, fmt.Errorf("validate drop item mutation: %w", err)
		}
		out = append(out, m)
	}

	if currKey := strings.TrimSpace(payload.CurrencyKey); currKey != "" && payload.CurrencyDelta != 0 {
		m := vtt.Mutation{
			CampaignID:      campaignID,
			ExternalActorID: actor,
			DiscordUserID:   userID,
			Kind:            vtt.MutationAdjustCurrency,
			CurrencyKey:     currKey,
			CurrencyDelta:   payload.CurrencyDelta,
			Payload: map[string]any{
				"drop_id": dropID.String(),
			},
			IdempotencyKey: fmt.Sprintf("drop:%s:currency", dropID),
			CorrelationID:  correlationID,
			Status:         vtt.StatusPending,
		}
		if err := vtt.ValidateMutation(m); err != nil {
			return nil, fmt.Errorf("validate drop currency mutation: %w", err)
		}
		out = append(out, m)
	}

	if meterKey := strings.TrimSpace(payload.MeterKey); meterKey != "" && payload.MeterDelta != 0 {
		m := vtt.Mutation{
			CampaignID:      campaignID,
			ExternalActorID: actor,
			DiscordUserID:   userID,
			Kind:            vtt.MutationAdjustMeter,
			Payload: map[string]any{
				"meter":   meterKey,
				"delta":   payload.MeterDelta,
				"drop_id": dropID.String(),
			},
			IdempotencyKey: fmt.Sprintf("drop:%s:meter", dropID),
			CorrelationID:  correlationID,
			Status:         vtt.StatusPending,
		}
		if err := vtt.ValidateMutation(m); err != nil {
			return nil, fmt.Errorf("validate drop meter mutation: %w", err)
		}
		out = append(out, m)
	}

	if status := strings.TrimSpace(payload.ApplyStatus); status != "" {
		m := vtt.Mutation{
			CampaignID:      campaignID,
			ExternalActorID: actor,
			DiscordUserID:   userID,
			Kind:            vtt.MutationApplyStatus,
			Payload: map[string]any{
				"status":  status,
				"drop_id": dropID.String(),
			},
			IdempotencyKey: fmt.Sprintf("drop:%s:status", dropID),
			CorrelationID:  correlationID,
			Status:         vtt.StatusPending,
		}
		if err := vtt.ValidateMutation(m); err != nil {
			return nil, fmt.Errorf("validate drop status mutation: %w", err)
		}
		out = append(out, m)
	}

	return out, nil
}
