package trackers

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func int64Ptr(v int64) *int64 { return &v }

// TestValidateClock guards clock validation invariants for keys, labels,
// directions, visibility, and hard-capped bounds.
func TestValidateClock(t *testing.T) {
	valid := Clock{
		Key:          "siege_timer",
		Label:        "Siege Countdown",
		Unit:         "days",
		CurrentValue: 4,
		MaxValue:     6,
		Direction:    DirectionCountDown,
		HardCapped:   true,
		Visibility:   VisibilityPublic,
	}
	if err := ValidateClock(valid); err != nil {
		t.Fatalf("expected valid clock to pass, got %v", err)
	}

	// Uncapped clock may hold values outside [0, max_value].
	uncapped := valid
	uncapped.HardCapped = false
	uncapped.CurrentValue = -3
	if err := ValidateClock(uncapped); err != nil {
		t.Fatalf("expected uncapped clock with negative value to pass, got %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(*Clock)
		wantErr error
	}{
		{"empty key", func(c *Clock) { c.Key = "" }, ErrInvalidInput},
		{"key with spaces", func(c *Clock) { c.Key = "bad key" }, ErrInvalidInput},
		{"key too long", func(c *Clock) { c.Key = strings.Repeat("a", MaxKeyLen+1) }, ErrInvalidInput},
		{"empty label", func(c *Clock) { c.Label = "   " }, ErrInvalidInput},
		{"label too long", func(c *Clock) { c.Label = strings.Repeat("x", MaxLabelLen+1) }, ErrInvalidInput},
		{"unit too long", func(c *Clock) { c.Unit = strings.Repeat("u", MaxUnitLen+1) }, ErrInvalidInput},
		{"invalid direction", func(c *Clock) { c.Direction = "sideways" }, ErrInvalidInput},
		{"invalid visibility", func(c *Clock) { c.Visibility = "secret" }, ErrInvalidInput},
		{"negative max", func(c *Clock) { c.MaxValue = -1 }, ErrInvalidInput},
		{"hard-capped below zero", func(c *Clock) { c.CurrentValue = -1 }, ErrInsufficientClock},
		{"hard-capped above max", func(c *Clock) { c.CurrentValue = 7 }, ErrInsufficientClock},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := valid
			tc.mutate(&c)
			err := ValidateClock(c)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateClock() err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestValidateCharacterTracker guards tracker validation invariants including
// optional min/max bounds and VTT meter key limits.
func TestValidateCharacterTracker(t *testing.T) {
	valid := CharacterTracker{
		Key:         "stress",
		Label:       "Stress",
		Value:       3,
		MinValue:    int64Ptr(0),
		MaxValue:    int64Ptr(9),
		VTTMeterKey: "system.stress.value",
	}
	if err := ValidateCharacterTracker(valid); err != nil {
		t.Fatalf("expected valid tracker to pass, got %v", err)
	}

	unbounded := CharacterTracker{
		Key:   "notoriety",
		Label: "Notoriety",
		Value: -50,
	}
	if err := ValidateCharacterTracker(unbounded); err != nil {
		t.Fatalf("expected unbounded tracker to pass, got %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(*CharacterTracker)
		wantErr error
	}{
		{"empty key", func(tr *CharacterTracker) { tr.Key = "" }, ErrInvalidInput},
		{"key invalid char", func(tr *CharacterTracker) { tr.Key = "hp/max" }, ErrInvalidInput},
		{"empty label", func(tr *CharacterTracker) { tr.Label = "" }, ErrInvalidInput},
		{"vtt meter key too long", func(tr *CharacterTracker) { tr.VTTMeterKey = strings.Repeat("m", MaxVTTMeterKeyLen+1) }, ErrInvalidInput},
		{"min greater than max", func(tr *CharacterTracker) { tr.MinValue = int64Ptr(10); tr.MaxValue = int64Ptr(5) }, ErrInvalidInput},
		{"value below min", func(tr *CharacterTracker) { tr.Value = -1 }, ErrOutOfBounds},
		{"value above max", func(tr *CharacterTracker) { tr.Value = 10 }, ErrOutOfBounds},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := valid
			tc.mutate(&tr)
			err := ValidateCharacterTracker(tr)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ValidateCharacterTracker() err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestApplyClockDelta verifies checked int64 arithmetic, hard-capped bounds
// enforcement, uncapped freedom, and exact boundary behavior for both
// count_down and count_up clocks.
func TestApplyClockDelta(t *testing.T) {
	cappedDown := Clock{
		Key:          "oxygen",
		CurrentValue: 5,
		MaxValue:     8,
		Direction:    DirectionCountDown,
		HardCapped:   true,
	}
	got, err := ApplyClockDelta(cappedDown, -5)
	if err != nil || got != 0 {
		t.Fatalf("exact spend to 0: got (%d, %v), want (0, nil)", got, err)
	}
	got, err = ApplyClockDelta(cappedDown, 3)
	if err != nil || got != 8 {
		t.Fatalf("exact refill to max: got (%d, %v), want (8, nil)", got, err)
	}
	if _, err := ApplyClockDelta(cappedDown, -6); !errors.Is(err, ErrInsufficientClock) {
		t.Fatalf("overspend below 0: err = %v, want ErrInsufficientClock", err)
	}
	if _, err := ApplyClockDelta(cappedDown, 4); !errors.Is(err, ErrInsufficientClock) {
		t.Fatalf("overfill above max: err = %v, want ErrInsufficientClock", err)
	}

	cappedUp := Clock{
		Key:          "ritual",
		CurrentValue: 2,
		MaxValue:     6,
		Direction:    DirectionCountUp,
		HardCapped:   true,
	}
	got, err = ApplyClockDelta(cappedUp, 4)
	if err != nil || got != 6 {
		t.Fatalf("count_up tick to max: got (%d, %v), want (6, nil)", got, err)
	}
	if _, err := ApplyClockDelta(cappedUp, 5); !errors.Is(err, ErrInsufficientClock) {
		t.Fatalf("count_up tick past max: err = %v, want ErrInsufficientClock", err)
	}

	uncapped := Clock{
		Key:          "debt",
		CurrentValue: 2,
		MaxValue:     10,
		Direction:    DirectionCountUp,
		HardCapped:   false,
	}
	got, err = ApplyClockDelta(uncapped, -10)
	if err != nil || got != -8 {
		t.Fatalf("uncapped negative: got (%d, %v), want (-8, nil)", got, err)
	}
	got, err = ApplyClockDelta(uncapped, 25)
	if err != nil || got != 27 {
		t.Fatalf("uncapped above max: got (%d, %v), want (27, nil)", got, err)
	}

	overflowPos := Clock{Key: "big", CurrentValue: math.MaxInt64 - 1, HardCapped: false}
	if _, err := ApplyClockDelta(overflowPos, 2); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("positive overflow: err = %v, want ErrOutOfBounds", err)
	}
	overflowNeg := Clock{Key: "small", CurrentValue: math.MinInt64 + 1, HardCapped: false}
	if _, err := ApplyClockDelta(overflowNeg, -2); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("negative overflow: err = %v, want ErrOutOfBounds", err)
	}
}

// TestApplyTrackerDelta verifies optional min/max enforcement, unbounded
// trackers, and int64 overflow protection.
func TestApplyTrackerDelta(t *testing.T) {
	bounded := CharacterTracker{
		Key:      "hp",
		Value:    10,
		MinValue: int64Ptr(0),
		MaxValue: int64Ptr(20),
	}
	got, err := ApplyTrackerDelta(bounded, -10)
	if err != nil || got != 0 {
		t.Fatalf("hit min: got (%d, %v), want (0, nil)", got, err)
	}
	got, err = ApplyTrackerDelta(bounded, 10)
	if err != nil || got != 20 {
		t.Fatalf("hit max: got (%d, %v), want (20, nil)", got, err)
	}
	if _, err := ApplyTrackerDelta(bounded, -11); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("below min: err = %v, want ErrOutOfBounds", err)
	}
	if _, err := ApplyTrackerDelta(bounded, 11); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("above max: err = %v, want ErrOutOfBounds", err)
	}

	unbounded := CharacterTracker{Key: "karma", Value: 0}
	got, err = ApplyTrackerDelta(unbounded, -100)
	if err != nil || got != -100 {
		t.Fatalf("unbounded negative: got (%d, %v), want (-100, nil)", got, err)
	}

	overflowPos := CharacterTracker{Key: "big", Value: math.MaxInt64}
	if _, err := ApplyTrackerDelta(overflowPos, 1); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("positive overflow: err = %v, want ErrOutOfBounds", err)
	}
	overflowNeg := CharacterTracker{Key: "small", Value: math.MinInt64}
	if _, err := ApplyTrackerDelta(overflowNeg, -1); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("negative overflow: err = %v, want ErrOutOfBounds", err)
	}
}

// TestResetTargetValue guards that count_down clocks reset to MaxValue and
// count_up clocks reset to 0.
func TestResetTargetValue(t *testing.T) {
	if got := ResetTargetValue(Clock{Direction: DirectionCountDown, MaxValue: 8}); got != 8 {
		t.Fatalf("count_down reset = %d, want 8", got)
	}
	if got := ResetTargetValue(Clock{Direction: DirectionCountUp, MaxValue: 8}); got != 0 {
		t.Fatalf("count_up reset = %d, want 0", got)
	}
}

// TestCheckedSubInt64 guards ResetClock's delta calculation against int64
// subtraction overflow (specifically 0 - math.MinInt64).
func TestCheckedSubInt64(t *testing.T) {
	got, err := CheckedSubInt64(8, 3)
	if err != nil || got != 5 {
		t.Fatalf("8 - 3 = (%d, %v), want (5, nil)", got, err)
	}
	got, err = CheckedSubInt64(-1, math.MinInt64)
	if err != nil || got != math.MaxInt64 {
		t.Fatalf("-1 - MinInt64 = (%d, %v), want (MaxInt64, nil)", got, err)
	}
	if _, err := CheckedSubInt64(0, math.MinInt64); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("0 - MinInt64 err = %v, want ErrOutOfBounds", err)
	}
	if _, err := CheckedSubInt64(math.MinInt64, 1); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("MinInt64 - 1 err = %v, want ErrOutOfBounds", err)
	}
	if _, err := CheckedSubInt64(math.MaxInt64, -1); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("MaxInt64 - (-1) err = %v, want ErrOutOfBounds", err)
	}
}

// TestPrepareTrackerAdjustment guards atomic create-or-update tracker math:
// first-time creation with min > 0 validates against the post-delta value,
// out-of-bounds deltas fail before persistence, and updates merge optional
// fields without clobbering the locked value.
func TestPrepareTrackerAdjustment(t *testing.T) {
	// First-time creation with min=1, delta=5 -> valid post-delta value 5.
	created, err := PrepareTrackerAdjustment(nil, CharacterTracker{
		Key:      "tier",
		MinValue: int64Ptr(1),
		MaxValue: int64Ptr(10),
	}, 5)
	if err != nil {
		t.Fatalf("first-time creation with min=1, delta=5 failed: %v", err)
	}
	if created.Value != 5 || created.Label != "tier" {
		t.Fatalf("created = %+v, want Value=5 Label=tier", created)
	}

	// First-time creation with min=10, delta=5 -> ErrOutOfBounds (no row created).
	if _, err := PrepareTrackerAdjustment(nil, CharacterTracker{
		Key:      "tier",
		MinValue: int64Ptr(10),
	}, 5); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("first-time creation below min err = %v, want ErrOutOfBounds", err)
	}

	// Existing tracker: merge optional label/bounds while applying delta to existing.Value.
	existing := &CharacterTracker{
		Key:      "stress",
		Label:    "Stress",
		Value:    4,
		MinValue: int64Ptr(0),
		MaxValue: int64Ptr(9),
	}
	updated, err := PrepareTrackerAdjustment(existing, CharacterTracker{
		Key:         "stress",
		VTTMeterKey: "system.stress",
	}, 2)
	if err != nil {
		t.Fatalf("existing tracker update failed: %v", err)
	}
	if updated.Value != 6 || updated.Label != "Stress" || updated.VTTMeterKey != "system.stress" {
		t.Fatalf("updated = %+v, want Value=6 Label=Stress VTTMeterKey=system.stress", updated)
	}

	// Inverted bounds return ErrInvalidInput.
	if _, err := PrepareTrackerAdjustment(existing, CharacterTracker{
		Key:      "stress",
		MinValue: int64Ptr(10),
		MaxValue: int64Ptr(5),
	}, 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("inverted bounds err = %v, want ErrInvalidInput", err)
	}
}

// TestFormatClockStatus verifies DM-only visibility filtering and progress bar
// rendering.
func TestFormatClockStatus(t *testing.T) {
	clocks := []Clock{
		{
			Key:          "public_alarm",
			Label:        "City Alarm",
			Unit:         "segments",
			CurrentValue: 3,
			MaxValue:     6,
			Direction:    DirectionCountUp,
			HardCapped:   true,
			Visibility:   VisibilityPublic,
		},
		{
			Key:          "secret_plot",
			Label:        "Cult Ritual",
			Unit:         "nights",
			CurrentValue: 2,
			MaxValue:     4,
			Direction:    DirectionCountDown,
			HardCapped:   true,
			Visibility:   VisibilityDMOnly,
		},
	}

	playerView := FormatClockStatus(clocks, false)
	if !strings.Contains(playerView, "City Alarm") || !strings.Contains(playerView, "3/6") {
		t.Errorf("player view missing public clock:\n%s", playerView)
	}
	if strings.Contains(playerView, "Cult Ritual") || strings.Contains(playerView, "secret_plot") {
		t.Errorf("player view leaked dm_only clock:\n%s", playerView)
	}

	dmView := FormatClockStatus(clocks, true)
	if !strings.Contains(dmView, "City Alarm") || !strings.Contains(dmView, "Cult Ritual") || !strings.Contains(dmView, "[DM only]") {
		t.Errorf("dm view missing expected clocks or badge:\n%s", dmView)
	}

	onlySecret := []Clock{clocks[1]}
	if got := FormatClockStatus(onlySecret, false); !strings.Contains(got, "No clocks") {
		t.Errorf("expected empty message when only dm_only clocks exist for player, got:\n%s", got)
	}
}

// TestFormatMeterSummary verifies deterministic character grouping, bounds
// formatting, VTT meter tags, and empty-state output.
func TestFormatMeterSummary(t *testing.T) {
	if got := FormatMeterSummary(nil, nil); !strings.Contains(got, "No character meters") {
		t.Fatalf("empty summary = %q", got)
	}

	ariaID := uuid.New()
	borinID := uuid.New()
	items := []CharacterTracker{
		{
			CharacterID: borinID,
			Key:         "ammo",
			Label:       "Bolts",
			Value:       12,
			MinValue:    int64Ptr(0),
		},
		{
			CharacterID: ariaID,
			Key:         "stress",
			Label:       "Stress",
			Value:       4,
			MinValue:    int64Ptr(0),
			MaxValue:    int64Ptr(9),
			VTTMeterKey: "stress",
		},
	}
	names := map[uuid.UUID]string{
		ariaID:  "Aria",
		borinID: "Borin",
	}

	got := FormatMeterSummary(items, names)
	ariaPos := strings.Index(got, "**Aria**")
	borinPos := strings.Index(got, "**Borin**")
	if ariaPos == -1 || borinPos == -1 || ariaPos >= borinPos {
		t.Fatalf("expected Aria before Borin in summary:\n%s", got)
	}
	for _, want := range []string{"Stress (`stress`): **4** [0..9] (VTT: `stress`)", "Bolts (`ammo`): **12** [min 0]"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
}

// TestApplyMeterSpend guards non-negative and min_value floor enforcement on
// character meter spends, returning ErrInsufficientMeter on shortage.
func TestApplyMeterSpend(t *testing.T) {
	tr := CharacterTracker{Key: "downtime_actions", Value: 2}

	next, err := ApplyMeterSpend(tr, 1)
	if err != nil || next != 1 {
		t.Fatalf("ApplyMeterSpend(2, 1) = (%d, %v), want (1, nil)", next, err)
	}
	next, err = ApplyMeterSpend(tr, 2)
	if err != nil || next != 0 {
		t.Fatalf("ApplyMeterSpend(2, 2) = (%d, %v), want (0, nil)", next, err)
	}
	if _, err := ApplyMeterSpend(tr, 3); !errors.Is(err, ErrInsufficientMeter) {
		t.Fatalf("ApplyMeterSpend(2, 3) err = %v, want ErrInsufficientMeter", err)
	}
	if _, err := ApplyMeterSpend(tr, 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ApplyMeterSpend(2, 0) err = %v, want ErrInvalidInput", err)
	}

	// Higher MinValue floor is also enforced.
	floored := CharacterTracker{Key: "reserve", Value: 3, MinValue: int64Ptr(2)}
	if _, err := ApplyMeterSpend(floored, 2); !errors.Is(err, ErrInsufficientMeter) {
		t.Fatalf("ApplyMeterSpend(val=3, min=2, spend=2) err = %v, want ErrInsufficientMeter", err)
	}
}

// TestComputeMeterRefill verifies capped, uncapped, already-at-max, and
// above-max refill math so refills never exceed max_amount or shrink an
// existing higher balance.
func TestComputeMeterRefill(t *testing.T) {
	// Uncapped (maxAmount == 0).
	d, next, err := ComputeMeterRefill(2, 2, 0)
	if err != nil || d != 2 || next != 4 {
		t.Fatalf("uncapped refill = (%d, %d, %v), want (2, 4, nil)", d, next, err)
	}
	// Capped refill clamping at max.
	d, next, err = ComputeMeterRefill(2, 2, 3)
	if err != nil || d != 1 || next != 3 {
		t.Fatalf("capped refill = (%d, %d, %v), want (1, 3, nil)", d, next, err)
	}
	// Already at max -> zero delta.
	d, next, err = ComputeMeterRefill(3, 2, 3)
	if err != nil || d != 0 || next != 3 {
		t.Fatalf("at-max refill = (%d, %d, %v), want (0, 3, nil)", d, next, err)
	}
	// Above max (DM over-adjusted earlier) -> zero delta, never reduces balance.
	d, next, err = ComputeMeterRefill(5, 2, 3)
	if err != nil || d != 0 || next != 5 {
		t.Fatalf("above-max refill = (%d, %d, %v), want (0, 5, nil)", d, next, err)
	}
	if _, _, err := ComputeMeterRefill(0, 0, 3); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("zero refill err = %v, want ErrInvalidInput", err)
	}
	if _, _, err := ComputeMeterRefill(0, 2, -1); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("negative max err = %v, want ErrInvalidInput", err)
	}
}
