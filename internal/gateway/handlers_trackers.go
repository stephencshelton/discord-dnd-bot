package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

const (
	errClockManageRequired = "You need **Manage Server** permission to modify campaign clocks."
	errMeterManageRequired = "You need **Manage Server** permission to adjust character meters."
	trackerSourceDiscord   = "discord"
)

// handleClock routes /clock subcommands (status, set, tick, reset).
// Guild-only; set, tick, and reset require Manage Server or Administrator.
func (g *Gateway) handleClock(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("`/clock` can only be used in a server.", true)
	}
	if _, err := g.store.EnsureGuild(ctx, guildID); err != nil {
		return err
	}

	switch ic.subcommand() {
	case "status":
		return g.clockStatus(ctx, ic, guildID)
	case "set":
		return g.clockSet(ctx, ic, guildID)
	case "tick":
		return g.clockTick(ctx, ic, guildID)
	case "reset":
		return g.clockReset(ctx, ic, guildID)
	}
	return fmt.Errorf("unknown clock subcommand %q", ic.subcommand())
}

func (g *Gateway) clockStatus(ctx context.Context, ic *ictx, guildID string) error {
	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	includeDMOnly := ic.canManageGuild()
	clocks, err := g.store.ListClocks(ctx, c.ID, includeDMOnly)
	if err != nil {
		return err
	}
	// Reply ephemerally whenever DM-only clocks are included so a DM running
	// /clock status in a shared channel cannot accidentally leak hidden clocks.
	ephemeral := includeDMOnly && hasDMOnlyClocks(clocks)
	return ic.replyLong(trackers.FormatClockStatus(clocks, includeDMOnly), ephemeral)
}

func (g *Gateway) clockSet(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errClockManageRequired, true)
	}
	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	dir := trackers.Direction(strings.TrimSpace(ic.optString("direction")))
	if dir == "" {
		dir = trackers.DirectionCountDown
	}
	vis := trackers.Visibility(strings.TrimSpace(ic.optString("visibility")))
	if vis == "" {
		vis = trackers.VisibilityPublic
	}
	maxVal := int64(ic.optInt("max"))
	currentVal := trackers.ResetTargetValue(trackers.Clock{Direction: dir, MaxValue: maxVal})
	if cur, ok := ic.optIntOpt("current"); ok {
		currentVal = int64(cur)
	}
	hardCapped := true
	if hc, ok := ic.optBoolOpt("hard_capped"); ok {
		hardCapped = hc
	}

	saved, err := g.store.UpsertClock(ctx, trackers.Clock{
		CampaignID:   c.ID,
		Key:          ic.optString("key"),
		Label:        ic.optString("label"),
		Unit:         ic.optString("unit"),
		CurrentValue: currentVal,
		MaxValue:     maxVal,
		Direction:    dir,
		HardCapped:   hardCapped,
		Visibility:   vis,
	})
	if err != nil {
		if errors.Is(err, trackers.ErrInvalidInput) || errors.Is(err, trackers.ErrInsufficientClock) {
			return ic.reply(fmt.Sprintf("Invalid clock settings: %v", err), true)
		}
		return err
	}

	ephemeral := saved.Visibility == trackers.VisibilityDMOnly
	return ic.reply(fmt.Sprintf(
		"Saved clock **%s** (`%s`): **%d/%d** %s (%s, %s).",
		saved.Label, saved.Key, saved.CurrentValue, saved.MaxValue, saved.Unit, saved.Direction, saved.Visibility,
	), ephemeral)
}

func (g *Gateway) clockTick(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errClockManageRequired, true)
	}
	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	key := strings.TrimSpace(ic.optString("key"))
	delta := int64(ic.optInt("delta"))
	reason := strings.TrimSpace(ic.optString("reason"))
	idemKey := fmt.Sprintf("discord:clock:tick:%s", ic.interactionID())

	updated, _, err := g.store.TickClock(ctx, c.ID, key, delta, ic.userID(), trackerSourceDiscord, reason, idemKey)
	if err != nil {
		switch {
		case errors.Is(err, trackers.ErrNotFound):
			return ic.reply(fmt.Sprintf("No clock with key `%s` exists in this campaign.", key), true)
		case errors.Is(err, trackers.ErrInsufficientClock):
			return ic.reply(fmt.Sprintf("Cannot apply delta %+d to `%s`: it would exceed the clock's hard cap.", delta, key), true)
		case errors.Is(err, trackers.ErrOutOfBounds), errors.Is(err, trackers.ErrInvalidInput):
			return ic.reply(fmt.Sprintf("Invalid clock tick: %v", err), true)
		default:
			return err
		}
	}

	ephemeral := updated.Visibility == trackers.VisibilityDMOnly
	msg := fmt.Sprintf("Updated **%s** (`%s`) by `%+d` -> **%d/%d** %s.",
		updated.Label, updated.Key, delta, updated.CurrentValue, updated.MaxValue, updated.Unit)
	if reason != "" {
		msg += fmt.Sprintf(" (%s)", reason)
	}
	return ic.reply(msg, ephemeral)
}

func (g *Gateway) clockReset(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errClockManageRequired, true)
	}
	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	key := strings.TrimSpace(ic.optString("key"))
	reason := strings.TrimSpace(ic.optString("reason"))
	idemKey := fmt.Sprintf("discord:clock:reset:%s", ic.interactionID())

	updated, _, err := g.store.ResetClock(ctx, c.ID, key, ic.userID(), trackerSourceDiscord, reason, idemKey)
	if err != nil {
		if errors.Is(err, trackers.ErrNotFound) {
			return ic.reply(fmt.Sprintf("No clock with key `%s` exists in this campaign.", key), true)
		}
		if errors.Is(err, trackers.ErrInvalidInput) {
			return ic.reply(fmt.Sprintf("Invalid clock reset: %v", err), true)
		}
		return err
	}

	ephemeral := updated.Visibility == trackers.VisibilityDMOnly
	msg := fmt.Sprintf("Reset **%s** (`%s`) to **%d/%d** %s.",
		updated.Label, updated.Key, updated.CurrentValue, updated.MaxValue, updated.Unit)
	if reason != "" {
		msg += fmt.Sprintf(" (%s)", reason)
	}
	return ic.reply(msg, ephemeral)
}

// handleMeter routes /meter subcommands (show, adjust).
// Guild-only; adjust requires Manage Server or Administrator.
func (g *Gateway) handleMeter(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("`/meter` can only be used in a server.", true)
	}
	if _, err := g.store.EnsureGuild(ctx, guildID); err != nil {
		return err
	}

	switch ic.subcommand() {
	case "show":
		return g.meterShow(ctx, ic, guildID)
	case "adjust":
		return g.meterAdjust(ctx, ic, guildID)
	}
	return fmt.Errorf("unknown meter subcommand %q", ic.subcommand())
}

func (g *Gateway) meterShow(ctx context.Context, ic *ictx, guildID string) error {
	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	charFilter := strings.TrimSpace(ic.optString("character"))
	var (
		charID    *uuid.UUID
		charNames = make(map[uuid.UUID]string)
	)
	if charFilter != "" {
		pc, err := g.store.GetPCByName(ctx, c.ID, charFilter)
		if errors.Is(err, db.ErrNotFound) {
			return ic.reply(fmt.Sprintf("No character named %q found in this campaign.", charFilter), true)
		}
		if err != nil {
			return err
		}
		charID = &pc.ID
		charNames[pc.ID] = pc.Name
	} else {
		pcs, err := g.store.ListPCs(ctx, c.ID)
		if err != nil {
			return err
		}
		for _, pc := range pcs {
			charNames[pc.ID] = pc.Name
		}
	}

	items, err := g.store.ListCharacterTrackers(ctx, c.ID, charID)
	if err != nil {
		return err
	}
	return ic.replyLong(trackers.FormatMeterSummary(items, charNames), false)
}

func (g *Gateway) meterAdjust(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errMeterManageRequired, true)
	}
	c, err := g.activeCampaign(ctx, guildID)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	charName := strings.TrimSpace(ic.optString("character"))
	pc, err := g.store.GetPCByName(ctx, c.ID, charName)
	if errors.Is(err, db.ErrNotFound) {
		return ic.reply(fmt.Sprintf("No character named %q found in this campaign.", charName), true)
	}
	if err != nil {
		return err
	}

	key := strings.TrimSpace(ic.optString("key"))
	delta := int64(ic.optInt("delta"))
	labelOpt := strings.TrimSpace(ic.optString("label"))
	vttKeyOpt := strings.TrimSpace(ic.optString("vtt_meter_key"))
	reason := strings.TrimSpace(ic.optString("reason"))

	var minPtr, maxPtr *int64
	if v, ok := ic.optIntOpt("min"); ok {
		iv := int64(v)
		minPtr = &iv
	}
	if v, ok := ic.optIntOpt("max"); ok {
		iv := int64(v)
		maxPtr = &iv
	}

	existing, err := g.store.GetCharacterTracker(ctx, c.ID, pc.ID, key)
	if errors.Is(err, trackers.ErrNotFound) {
		label := labelOpt
		if label == "" {
			label = key
		}
		_, err = g.store.UpsertCharacterTracker(ctx, trackers.CharacterTracker{
			CampaignID:  c.ID,
			CharacterID: pc.ID,
			Key:         key,
			Label:       label,
			Value:       0,
			MinValue:    minPtr,
			MaxValue:    maxPtr,
			VTTMeterKey: vttKeyOpt,
		})
		if err != nil {
			if errors.Is(err, trackers.ErrInvalidInput) || errors.Is(err, trackers.ErrOutOfBounds) {
				return ic.reply(fmt.Sprintf("Invalid meter settings: %v", err), true)
			}
			return err
		}
	} else if err != nil {
		return err
	} else if labelOpt != "" || minPtr != nil || maxPtr != nil || vttKeyOpt != "" {
		// Apply any updated metadata/bounds while preserving the current value
		// before the atomic delta transaction runs.
		upd := *existing
		if labelOpt != "" {
			upd.Label = labelOpt
		}
		if minPtr != nil {
			upd.MinValue = minPtr
		}
		if maxPtr != nil {
			upd.MaxValue = maxPtr
		}
		if vttKeyOpt != "" {
			upd.VTTMeterKey = vttKeyOpt
		}
		if _, err := g.store.UpsertCharacterTracker(ctx, upd); err != nil {
			if errors.Is(err, trackers.ErrInvalidInput) || errors.Is(err, trackers.ErrOutOfBounds) {
				return ic.reply(fmt.Sprintf("Invalid meter settings: %v", err), true)
			}
			return err
		}
	}

	idemKey := fmt.Sprintf("discord:meter:adjust:%s", ic.interactionID())
	corrID := logging.CorrelationIDFromContext(ctx)
	updated, _, err := g.store.AdjustCharacterTracker(
		ctx, c.ID, pc.ID, key, delta,
		ic.userID(), trackerSourceDiscord, reason, idemKey, corrID,
	)
	if err != nil {
		if errors.Is(err, trackers.ErrOutOfBounds) || errors.Is(err, trackers.ErrInvalidInput) {
			return ic.reply(fmt.Sprintf("Cannot adjust `%s` for **%s** by %+d: %v", key, pc.Name, delta, err), true)
		}
		return err
	}

	msg := fmt.Sprintf("Adjusted **%s**'s %s (`%s`) by `%+d` -> **%d**.",
		pc.Name, updated.Label, updated.Key, delta, updated.Value)
	if reason != "" {
		msg += fmt.Sprintf(" (%s)", reason)
	}
	return ic.reply(msg, false)
}

func hasDMOnlyClocks(clocks []trackers.Clock) bool {
	for _, c := range clocks {
		if c.Visibility == trackers.VisibilityDMOnly {
			return true
		}
	}
	return false
}
