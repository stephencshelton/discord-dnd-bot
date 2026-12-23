package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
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
	embed := buildClockStatusEmbed(c.Name, clocks, includeDMOnly, time.Now().UTC())
	return ic.replyEmbedComponents(embed, nil, ephemeral)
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
		"Saved clock **%s** (`%s`): %s (%s, %s).",
		saved.Label, saved.Key, formatClockValue(saved), saved.Direction, saved.Visibility,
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
	msg := fmt.Sprintf("Updated **%s** (`%s`) by `%+d` -> %s.",
		updated.Label, updated.Key, delta, formatClockValue(updated))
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
	msg := fmt.Sprintf("Reset **%s** (`%s`) to %s.",
		updated.Label, updated.Key, formatClockValue(updated))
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
	return ic.replyEmbed(buildMeterShowEmbed(c.Name, items, charNames, time.Now().UTC()))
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

	idemKey := fmt.Sprintf("discord:meter:adjust:%s", ic.interactionID())
	corrID := logging.CorrelationIDFromContext(ctx)
	updated, _, err := g.store.UpsertAndAdjustCharacterTracker(ctx, db.TrackerUpsertAdjustParams{
		CampaignID:     c.ID,
		CharacterID:    pc.ID,
		Key:            key,
		Label:          labelOpt,
		MinValue:       minPtr,
		MaxValue:       maxPtr,
		VTTMeterKey:    vttKeyOpt,
		Delta:          delta,
		ActorUserID:    ic.userID(),
		Source:         trackerSourceDiscord,
		Reason:         reason,
		IdempotencyKey: idemKey,
		CorrelationID:  corrID,
	})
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

func formatClockValue(c *trackers.Clock) string {
	unit := strings.TrimSpace(c.Unit)
	if unit == "" {
		unit = trackers.DefaultClockUnit
	}
	if c.MaxValue > 0 {
		return fmt.Sprintf("**%d/%d** %s", c.CurrentValue, c.MaxValue, unit)
	}
	return fmt.Sprintf("**%d** %s", c.CurrentValue, unit)
}

func hasDMOnlyClocks(clocks []trackers.Clock) bool {
	for _, c := range clocks {
		if c.Visibility == trackers.VisibilityDMOnly {
			return true
		}
	}
	return false
}

// buildClockStatusEmbed renders campaign clocks as a teal embed with one
// inline field per clock and a Unicode progress bar, filtering out dm_only
// clocks unless includeDMOnly is true and bounding fields via fitEmbedFields.
func buildClockStatusEmbed(campaignName string, clocks []trackers.Clock, includeDMOnly bool, now time.Time) discord.Embed {
	var visible []trackers.Clock
	for _, c := range clocks {
		if c.Visibility == trackers.VisibilityDMOnly && !includeDMOnly {
			continue
		}
		visible = append(visible, c)
	}
	sort.Slice(visible, func(i, j int) bool {
		return visible[i].Key < visible[j].Key
	})

	const title = "⏱️ Campaign Clocks"
	var footer *discord.EmbedFooter
	var footerLen int
	if name := strings.TrimSpace(campaignName); name != "" {
		footer = &discord.EmbedFooter{Text: name}
		footerLen = len([]rune(name))
	}
	var ts *time.Time
	if !now.IsZero() {
		u := now.UTC()
		ts = &u
	}

	if len(visible) == 0 {
		return discord.Embed{
			Title:       title,
			Description: "No clocks are currently tracked for this campaign.",
			Color:       colorTeal,
			Footer:      footer,
			Timestamp:   ts,
		}
	}

	fields := make([]discord.EmbedField, 0, len(visible))
	for _, c := range visible {
		unit := strings.TrimSpace(c.Unit)
		if unit == "" {
			unit = trackers.DefaultClockUnit
		}
		fieldName := strings.TrimSpace(c.Label)
		if fieldName == "" {
			fieldName = strings.TrimSpace(c.Key)
		}
		if fieldName == "" {
			fieldName = "—"
		}
		if c.Visibility == trackers.VisibilityDMOnly {
			fieldName += " 🔒"
		}
		var meta []string
		meta = append(meta, "`"+c.Key+"`")
		if c.Direction == trackers.DirectionCountUp {
			meta = append(meta, "count up")
		} else {
			meta = append(meta, "count down")
		}
		if !c.HardCapped {
			meta = append(meta, "uncapped")
		}
		if c.Visibility == trackers.VisibilityDMOnly {
			meta = append(meta, "DM only")
		}

		var val string
		if c.MaxValue > 0 {
			bar := renderClockBar(c.CurrentValue, c.MaxValue)
			val = fmt.Sprintf("`%s` **%d/%d** %s\n%s", bar, c.CurrentValue, c.MaxValue, unit, strings.Join(meta, " · "))
		} else {
			val = fmt.Sprintf("**%d** %s\n%s", c.CurrentValue, unit, strings.Join(meta, " · "))
		}
		fields = append(fields, discord.EmbedField{
			Name:   discordfmt.Truncate(fieldName, discordfmt.EmbedFieldNameLimit),
			Value:  val,
			Inline: boolPtr(true),
		})
	}

	return discord.Embed{
		Title:     title,
		Color:     colorTeal,
		Fields:    fitEmbedFields(len([]rune(title))+footerLen, fields),
		Footer:    footer,
		Timestamp: ts,
	}
}

// buildMeterShowEmbed renders character meters as a teal embed grouped into
// one inline field per character, bounded via fitEmbedFields.
func buildMeterShowEmbed(campaignName string, items []trackers.CharacterTracker, charNames map[uuid.UUID]string, now time.Time) discord.Embed {
	const title = "📊 Character Meters"
	var footer *discord.EmbedFooter
	var footerLen int
	if name := strings.TrimSpace(campaignName); name != "" {
		footer = &discord.EmbedFooter{Text: name}
		footerLen = len([]rune(name))
	}
	var ts *time.Time
	if !now.IsZero() {
		u := now.UTC()
		ts = &u
	}

	if len(items) == 0 {
		return discord.Embed{
			Title:       title,
			Description: "No character meters are currently tracked.",
			Color:       colorTeal,
			Footer:      footer,
			Timestamp:   ts,
		}
	}

	nameFor := func(id uuid.UUID) string {
		if charNames != nil {
			if n := strings.TrimSpace(charNames[id]); n != "" {
				return n
			}
		}
		return id.String()
	}

	sorted := make([]trackers.CharacterTracker, len(items))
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

	var fields []discord.EmbedField
	var currentChar uuid.UUID
	var lines []string
	flush := func() {
		if len(lines) == 0 {
			return
		}
		fields = append(fields, discord.EmbedField{
			Name:   discordfmt.Truncate(nameFor(currentChar), discordfmt.EmbedFieldNameLimit),
			Value:  strings.Join(lines, "\n"),
			Inline: boolPtr(true),
		})
		lines = nil
	}

	for idx, item := range sorted {
		if idx == 0 {
			currentChar = item.CharacterID
		} else if item.CharacterID != currentChar {
			flush()
			currentChar = item.CharacterID
		}
		line := fmt.Sprintf("• %s (`%s`): **%d**", item.Label, item.Key, item.Value)
		if bounds := formatMeterBounds(item.MinValue, item.MaxValue); bounds != "" {
			line += " " + bounds
		}
		if vttKey := strings.TrimSpace(item.VTTMeterKey); vttKey != "" {
			line += fmt.Sprintf(" (VTT: `%s`)", vttKey)
		}
		lines = append(lines, line)
	}
	flush()

	return discord.Embed{
		Title:     title,
		Color:     colorTeal,
		Fields:    fitEmbedFields(len([]rune(title))+footerLen, fields),
		Footer:    footer,
		Timestamp: ts,
	}
}

func formatMeterBounds(minVal, maxVal *int64) string {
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

func renderClockBar(current, maxVal int64) string {
	if maxVal <= 0 {
		return strings.Repeat("░", trackers.ProgressBarWidth)
	}
	clamped := current
	if clamped < 0 {
		clamped = 0
	}
	if clamped > maxVal {
		clamped = maxVal
	}
	var filled int
	if clamped == maxVal {
		filled = trackers.ProgressBarWidth
	} else {
		ratio := float64(clamped) / float64(maxVal)
		filled = int(math.Round(ratio * float64(trackers.ProgressBarWidth)))
		if filled < 0 {
			filled = 0
		}
		if filled > trackers.ProgressBarWidth {
			filled = trackers.ProgressBarWidth
		}
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", trackers.ProgressBarWidth-filled)
}
