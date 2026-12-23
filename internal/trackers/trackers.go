// Package trackers provides RPG-system-agnostic campaign clocks, per-character
// numeric trackers (meters), checked arithmetic, validation, and Discord
// formatting helpers.
package trackers

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Sentinel errors returned by validation, arithmetic, and store operations.
var (
	// ErrInsufficientClock indicates a delta on a hard-capped clock would move
	// current_value outside [0, max_value].
	ErrInsufficientClock = errors.New("trackers: insufficient clock capacity")

	// ErrInsufficientMeter indicates a spend on a character meter exceeds the
	// character's available balance (below 0 or below configured min_value).
	ErrInsufficientMeter = errors.New("trackers: insufficient character meter balance")

	// ErrOutOfBounds indicates a tracker value or delta violates min/max bounds
	// or overflows int64 arithmetic.
	ErrOutOfBounds = errors.New("trackers: value out of bounds")

	// ErrNotFound indicates a requested clock or character tracker does not
	// exist in the campaign.
	ErrNotFound = errors.New("trackers: not found")

	// ErrInvalidInput indicates a clock, tracker, or mutation parameter failed
	// validation.
	ErrInvalidInput = errors.New("trackers: invalid input")
)

// Protocol and display bounds — fixed by Discord message/embed ergonomics and
// index sizing rather than per-deployment operational tuning.
const (
	// MaxKeyLen bounds clock and tracker keys so slash-command arguments and
	// composite unique indexes stay compact and readable.
	MaxKeyLen = 64

	// MaxLabelLen bounds human-readable labels rendered in Discord status lines.
	MaxLabelLen = 128

	// MaxUnitLen bounds unit labels (e.g. "segments", "days", "heat").
	MaxUnitLen = 32

	// MaxReasonLen bounds audit-ledger reason text stored per mutation.
	MaxReasonLen = 256

	// MaxVTTMeterKeyLen bounds the optional external VTT meter key binding.
	MaxVTTMeterKeyLen = 64

	// ProgressBarWidth is the cell count of rendered Unicode progress bars;
	// 10 cells fits cleanly on mobile Discord lines without wrapping.
	ProgressBarWidth = 10

	// DefaultClockUnit is applied when a clock is created without an explicit unit.
	DefaultClockUnit = "segments"
)

// Direction describes whether a clock counts down from max_value or up from 0.
type Direction string

const (
	DirectionCountDown Direction = "count_down"
	DirectionCountUp   Direction = "count_up"
)

// ValidDirection reports whether d is a recognized clock direction.
func ValidDirection(d Direction) bool {
	return d == DirectionCountDown || d == DirectionCountUp
}

// Visibility controls who may view a campaign clock in Discord output.
type Visibility string

const (
	VisibilityPublic Visibility = "public"
	VisibilityDMOnly Visibility = "dm_only"
)

// ValidVisibility reports whether v is a recognized clock visibility level.
func ValidVisibility(v Visibility) bool {
	return v == VisibilityPublic || v == VisibilityDMOnly
}

// TargetKind discriminates ledger rows between campaign clocks and character
// trackers.
type TargetKind string

const (
	TargetKindClock            TargetKind = "clock"
	TargetKindCharacterTracker TargetKind = "character_tracker"
)

// ValidTargetKind reports whether k is a recognized ledger target kind.
func ValidTargetKind(k TargetKind) bool {
	return k == TargetKindClock || k == TargetKindCharacterTracker
}

// Clock is a campaign-scoped progress or countdown clock.
type Clock struct {
	ID           uuid.UUID
	CampaignID   uuid.UUID
	Key          string
	Label        string
	Unit         string
	CurrentValue int64
	MaxValue     int64
	Direction    Direction
	HardCapped   bool
	Visibility   Visibility
	Metadata     map[string]any
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// CharacterTracker is a per-character numeric meter (e.g. stress, luck, ammo).
type CharacterTracker struct {
	ID          uuid.UUID
	CampaignID  uuid.UUID
	CharacterID uuid.UUID
	Key         string
	Label       string
	Value       int64
	MinValue    *int64
	MaxValue    *int64
	VTTMeterKey string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// LedgerEntry records one atomic, idempotent mutation to a clock or character
// tracker.
type LedgerEntry struct {
	ID             uuid.UUID
	CampaignID     uuid.UUID
	TargetKind     TargetKind
	TargetKey      string
	CharacterID    *uuid.UUID
	ActorUserID    string
	Source         string
	Delta          int64
	ResultingValue int64
	Reason         string
	IdempotencyKey string
	CreatedAt      time.Time
}

// ValidateClock checks that a Clock's identifiers, enum fields, and value
// invariants are well-formed before persistence.
func ValidateClock(c Clock) error {
	if err := validateIdentifier("clock key", c.Key, MaxKeyLen); err != nil {
		return err
	}
	label := strings.TrimSpace(c.Label)
	if label == "" {
		return fmt.Errorf("%w: clock label is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(label) > MaxLabelLen {
		return fmt.Errorf("%w: clock label exceeds %d characters", ErrInvalidInput, MaxLabelLen)
	}
	if utf8.RuneCountInString(strings.TrimSpace(c.Unit)) > MaxUnitLen {
		return fmt.Errorf("%w: clock unit exceeds %d characters", ErrInvalidInput, MaxUnitLen)
	}
	if !ValidDirection(c.Direction) {
		return fmt.Errorf("%w: invalid clock direction %q", ErrInvalidInput, c.Direction)
	}
	if !ValidVisibility(c.Visibility) {
		return fmt.Errorf("%w: invalid clock visibility %q", ErrInvalidInput, c.Visibility)
	}
	if c.MaxValue < 0 {
		return fmt.Errorf("%w: clock max_value must be non-negative (got %d)", ErrInvalidInput, c.MaxValue)
	}
	if c.HardCapped && (c.CurrentValue < 0 || c.CurrentValue > c.MaxValue) {
		return fmt.Errorf("%w: hard-capped clock %q current_value %d outside [0, %d]",
			ErrInsufficientClock, c.Key, c.CurrentValue, c.MaxValue)
	}
	return nil
}

// ValidateCharacterTracker checks that a CharacterTracker's identifiers, bounds,
// and initial value are well-formed before persistence.
func ValidateCharacterTracker(t CharacterTracker) error {
	if err := validateIdentifier("tracker key", t.Key, MaxKeyLen); err != nil {
		return err
	}
	label := strings.TrimSpace(t.Label)
	if label == "" {
		return fmt.Errorf("%w: tracker label is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(label) > MaxLabelLen {
		return fmt.Errorf("%w: tracker label exceeds %d characters", ErrInvalidInput, MaxLabelLen)
	}
	vttKey := strings.TrimSpace(t.VTTMeterKey)
	if len(vttKey) > MaxVTTMeterKeyLen {
		return fmt.Errorf("%w: vtt_meter_key exceeds %d bytes", ErrInvalidInput, MaxVTTMeterKeyLen)
	}
	if t.MinValue != nil && t.MaxValue != nil && *t.MinValue > *t.MaxValue {
		return fmt.Errorf("%w: tracker min_value (%d) exceeds max_value (%d)",
			ErrInvalidInput, *t.MinValue, *t.MaxValue)
	}
	if t.MinValue != nil && t.Value < *t.MinValue {
		return fmt.Errorf("%w: tracker %q value %d below min_value %d",
			ErrOutOfBounds, t.Key, t.Value, *t.MinValue)
	}
	if t.MaxValue != nil && t.Value > *t.MaxValue {
		return fmt.Errorf("%w: tracker %q value %d above max_value %d",
			ErrOutOfBounds, t.Key, t.Value, *t.MaxValue)
	}
	return nil
}

// ApplyClockDelta computes the next value for a clock after applying delta.
// It guards against int64 overflow and enforces [0, max_value] when HardCapped
// is true, returning ErrInsufficientClock if the delta would exceed bounds.
func ApplyClockDelta(c Clock, delta int64) (int64, error) {
	next, ok := checkedAddInt64(c.CurrentValue, delta)
	if !ok {
		return 0, fmt.Errorf("%w: clock %q delta %d overflows int64", ErrOutOfBounds, c.Key, delta)
	}
	if c.HardCapped && (next < 0 || next > c.MaxValue) {
		return 0, fmt.Errorf("%w: clock %q value %d + delta %d = %d outside [0, %d]",
			ErrInsufficientClock, c.Key, c.CurrentValue, delta, next, c.MaxValue)
	}
	return next, nil
}

// ApplyTrackerDelta computes the next value for a character tracker after
// applying delta. It guards against int64 overflow and enforces optional
// MinValue and MaxValue bounds, returning ErrOutOfBounds when exceeded.
func ApplyTrackerDelta(t CharacterTracker, delta int64) (int64, error) {
	next, ok := checkedAddInt64(t.Value, delta)
	if !ok {
		return 0, fmt.Errorf("%w: tracker %q delta %d overflows int64", ErrOutOfBounds, t.Key, delta)
	}
	if t.MinValue != nil && next < *t.MinValue {
		return 0, fmt.Errorf("%w: tracker %q value %d below min %d", ErrOutOfBounds, t.Key, next, *t.MinValue)
	}
	if t.MaxValue != nil && next > *t.MaxValue {
		return 0, fmt.Errorf("%w: tracker %q value %d above max %d", ErrOutOfBounds, t.Key, next, *t.MaxValue)
	}
	return next, nil
}

// ApplyMeterSpend computes the next value for a character tracker after
// deducting a positive spend amount. Unlike ApplyTrackerDelta (which allows
// arbitrary negative values when MinValue is nil), a meter spend enforces a
// floor of max(0, MinValue) and returns ErrInsufficientMeter if the character
// lacks sufficient balance.
func ApplyMeterSpend(t CharacterTracker, amount int64) (int64, error) {
	if amount <= 0 {
		return 0, fmt.Errorf("%w: spend amount must be positive (got %d)", ErrInvalidInput, amount)
	}
	next, err := CheckedSubInt64(t.Value, amount)
	if err != nil {
		return 0, err
	}
	floor := int64(0)
	if t.MinValue != nil && *t.MinValue > floor {
		floor = *t.MinValue
	}
	if next < floor {
		return 0, fmt.Errorf("%w: meter %q has %d, requires %d (min %d)",
			ErrInsufficientMeter, t.Key, t.Value, amount, floor)
	}
	return next, nil
}

// ComputeMeterRefill calculates the applied delta and resulting value when
// adding refillAmount to a character meter with an optional positive maxAmount
// cap. When maxAmount > 0 and current is already at or above maxAmount, it
// returns (0, current) so a refill never reduces an existing balance.
func ComputeMeterRefill(current, refillAmount, maxAmount int64) (delta, next int64, err error) {
	if refillAmount <= 0 {
		return 0, current, fmt.Errorf("%w: refill amount must be positive (got %d)", ErrInvalidInput, refillAmount)
	}
	if maxAmount < 0 {
		return 0, current, fmt.Errorf("%w: max amount must be non-negative (got %d)", ErrInvalidInput, maxAmount)
	}
	if maxAmount > 0 && current >= maxAmount {
		return 0, current, nil
	}
	target, ok := checkedAddInt64(current, refillAmount)
	if !ok {
		return 0, current, fmt.Errorf("%w: meter refill %d + %d overflows int64", ErrOutOfBounds, current, refillAmount)
	}
	if maxAmount > 0 && target > maxAmount {
		target = maxAmount
	}
	applied, err := CheckedSubInt64(target, current)
	if err != nil {
		return 0, current, err
	}
	return applied, target, nil
}

// ResetTargetValue returns the value a clock resets to: MaxValue for count_down
// clocks and 0 for count_up clocks.
func ResetTargetValue(c Clock) int64 {
	if c.Direction == DirectionCountUp {
		return 0
	}
	return c.MaxValue
}

// CheckedSubInt64 computes a - b and returns ErrOutOfBounds if the result
// overflows int64 (for example, 0 - math.MinInt64).
func CheckedSubInt64(a, b int64) (int64, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, fmt.Errorf("%w: subtraction %d - %d overflows int64", ErrOutOfBounds, a, b)
	}
	return a - b, nil
}

// PrepareTrackerAdjustment computes the next persisted CharacterTracker state
// for an atomic create-or-update adjustment. When existing is nil, a new
// tracker is initialized from base starting at value 0 (with Label defaulting
// to Key) and delta is applied before validating bounds — so first-time
// creation with min > 0 and a valid delta succeeds without ever persisting an
// out-of-bounds value=0 row. When existing is non-nil, only non-empty/non-nil
// metadata/bound fields from base are merged onto existing before applying
// delta to existing.Value.
func PrepareTrackerAdjustment(existing *CharacterTracker, base CharacterTracker, delta int64) (CharacterTracker, error) {
	var candidate CharacterTracker
	if existing == nil {
		candidate = base
		candidate.Key = strings.TrimSpace(base.Key)
		candidate.Label = strings.TrimSpace(base.Label)
		if candidate.Label == "" {
			candidate.Label = candidate.Key
		}
		candidate.VTTMeterKey = strings.TrimSpace(base.VTTMeterKey)
		candidate.Value = 0
	} else {
		candidate = *existing
		if lbl := strings.TrimSpace(base.Label); lbl != "" {
			candidate.Label = lbl
		}
		if base.MinValue != nil {
			candidate.MinValue = base.MinValue
		}
		if base.MaxValue != nil {
			candidate.MaxValue = base.MaxValue
		}
		if vttKey := strings.TrimSpace(base.VTTMeterKey); vttKey != "" {
			candidate.VTTMeterKey = vttKey
		}
	}

	// Validate min <= max before applying delta so an inverted bound reports
	// ErrInvalidInput rather than a misleading bounds error.
	if candidate.MinValue != nil && candidate.MaxValue != nil && *candidate.MinValue > *candidate.MaxValue {
		return CharacterTracker{}, fmt.Errorf("%w: tracker min_value (%d) exceeds max_value (%d)",
			ErrInvalidInput, *candidate.MinValue, *candidate.MaxValue)
	}

	nextVal, err := ApplyTrackerDelta(candidate, delta)
	if err != nil {
		return CharacterTracker{}, err
	}
	candidate.Value = nextVal

	if err := ValidateCharacterTracker(candidate); err != nil {
		return CharacterTracker{}, err
	}
	return candidate, nil
}

// FormatClockStatus renders a Discord-friendly status listing of clocks.
// Clocks with VisibilityDMOnly are omitted unless includeDMOnly is true.
func FormatClockStatus(clocks []Clock, includeDMOnly bool) string {
	var visible []Clock
	for _, c := range clocks {
		if c.Visibility == VisibilityDMOnly && !includeDMOnly {
			continue
		}
		visible = append(visible, c)
	}
	if len(visible) == 0 {
		return "No clocks are currently tracked for this campaign."
	}

	sort.Slice(visible, func(i, j int) bool {
		return visible[i].Key < visible[j].Key
	})

	var b strings.Builder
	b.WriteString("**Campaign Clocks**\n")
	for _, c := range visible {
		unit := strings.TrimSpace(c.Unit)
		if unit == "" {
			unit = DefaultClockUnit
		}
		fmt.Fprintf(&b, "- **%s** (`%s`): ", c.Label, c.Key)
		if c.MaxValue > 0 {
			fmt.Fprintf(&b, "`%s` **%d/%d** %s", renderProgressBar(c.CurrentValue, c.MaxValue), c.CurrentValue, c.MaxValue, unit)
		} else {
			fmt.Fprintf(&b, "**%d** %s", c.CurrentValue, unit)
		}
		if c.Direction == DirectionCountUp {
			b.WriteString(" (count up)")
		} else {
			b.WriteString(" (count down)")
		}
		if !c.HardCapped {
			b.WriteString(" [uncapped]")
		}
		if c.Visibility == VisibilityDMOnly {
			b.WriteString(" [DM only]")
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatMeterSummary renders a Discord-friendly summary of character trackers
// grouped by character name (looked up in charNames, falling back to the
// character UUID if absent).
func FormatMeterSummary(items []CharacterTracker, charNames map[uuid.UUID]string) string {
	if len(items) == 0 {
		return "No character meters are currently tracked."
	}

	nameFor := func(id uuid.UUID) string {
		if charNames != nil {
			if n := strings.TrimSpace(charNames[id]); n != "" {
				return n
			}
		}
		return id.String()
	}

	sorted := make([]CharacterTracker, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool {
		ni := strings.ToLower(nameFor(sorted[i].CharacterID))
		nj := strings.ToLower(nameFor(sorted[j].CharacterID))
		if ni != nj {
			return ni < nj
		}
		if sorted[i].CharacterID != sorted[j].CharacterID {
			return sorted[i].CharacterID.String() < sorted[j].CharacterID.String()
		}
		return sorted[i].Key < sorted[j].Key
	})

	var b strings.Builder
	b.WriteString("**Character Meters**\n")
	var currentChar uuid.UUID
	for idx, item := range sorted {
		if idx == 0 || item.CharacterID != currentChar {
			currentChar = item.CharacterID
			fmt.Fprintf(&b, "\n**%s**\n", nameFor(item.CharacterID))
		}
		fmt.Fprintf(&b, "- %s (`%s`): **%d**", item.Label, item.Key, item.Value)
		if bounds := formatBounds(item.MinValue, item.MaxValue); bounds != "" {
			fmt.Fprintf(&b, " %s", bounds)
		}
		if vttKey := strings.TrimSpace(item.VTTMeterKey); vttKey != "" {
			fmt.Fprintf(&b, " (VTT: `%s`)", vttKey)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatBounds(minVal, maxVal *int64) string {
	switch {
	case minVal != nil && maxVal != nil:
		return fmt.Sprintf("[%d..%d]", *minVal, *maxVal)
	case minVal != nil:
		return fmt.Sprintf("[min %d]", *minVal)
	case maxVal != nil:
		return fmt.Sprintf("[max %d]", *maxVal)
	default:
		return ""
	}
}

func renderProgressBar(current, maxVal int64) string {
	if maxVal <= 0 {
		return strings.Repeat("░", ProgressBarWidth)
	}
	clamped := current
	if clamped < 0 {
		clamped = 0
	}
	if clamped > maxVal {
		clamped = maxVal
	}
	// Divide before multiplying when clamped is large to avoid int64 overflow
	// on huge maxVal values.
	var filled int
	if clamped == maxVal {
		filled = ProgressBarWidth
	} else {
		ratio := float64(clamped) / float64(maxVal)
		filled = int(math.Round(ratio * float64(ProgressBarWidth)))
		if filled < 0 {
			filled = 0
		}
		if filled > ProgressBarWidth {
			filled = ProgressBarWidth
		}
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", ProgressBarWidth-filled)
}

func checkedAddInt64(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, false
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, false
	}
	return a + b, true
}

func validateIdentifier(field, raw string, maxLen int) error {
	key := strings.TrimSpace(raw)
	if key == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidInput, field)
	}
	if len(key) > maxLen {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidInput, field, maxLen)
	}
	for i := 0; i < len(key); i++ {
		ch := key[i]
		valid := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-' || ch == '.'
		if !valid {
			return fmt.Errorf("%w: %s %q may only contain letters, digits, '_', '-', and '.'", ErrInvalidInput, field, key)
		}
	}
	return nil
}
