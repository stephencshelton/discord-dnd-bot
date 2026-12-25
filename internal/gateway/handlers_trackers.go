package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
)

const (
	errClockManageRequired = "You need **Manage Server** permission to modify campaign clocks."
	errMeterManageRequired = "You need **Manage Server** permission to adjust character meters."
	trackerSourceDiscord   = "discord"

	// clockComponentPrefix namespaces DM quick-tick controls on /clock status
	// ("clock:select", "clock:tick:<key>:<delta>", "clock:reset:<key>").
	clockComponentPrefix = "clock"
	clockSelectCustomID  = clockComponentPrefix + ":select"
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
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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
	comps := buildClockControlComponents(clocks, includeDMOnly, includeDMOnly, "")
	return ic.replyEmbedComponents(embed, comps, ephemeral)
}

func (g *Gateway) clockSet(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errClockManageRequired, true)
	}
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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

// handleMeter routes /meter subcommands (show, adjust, refill).
// Guild-only; adjust and refill require Manage Server or Administrator.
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
	case "refill":
		return g.meterRefill(ctx, ic, guildID)
	}
	return fmt.Errorf("unknown meter subcommand %q", ic.subcommand())
}

func (g *Gateway) meterShow(ctx context.Context, ic *ictx, guildID string) error {
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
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

type meterRefillResult struct {
	CharacterName string
	Value         int64
	Delta         int64
	MaxAmount     int64
}

func (g *Gateway) meterRefill(ctx context.Context, ic *ictx, guildID string) error {
	if !ic.canManageGuild() {
		return ic.reply(errMeterManageRequired, true)
	}
	c, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}
	pack, err := campaignpack.Parse(c.Config)
	if err != nil {
		return fmt.Errorf("parse campaign pack: %w", err)
	}
	if pack.DowntimeBudget == nil || strings.TrimSpace(pack.DowntimeBudget.MeterKey) == "" {
		return ic.reply("No `downtime_budget` is configured in this campaign pack yet. Add a `downtime_budget` block via `/campaign-config` first.", true)
	}
	budget := pack.DowntimeBudget

	amount := budget.RefillAmount
	if override, ok := ic.optIntOpt("amount"); ok {
		if override <= 0 {
			return ic.reply("Refill `amount` must be a positive integer.", true)
		}
		amount = int64(override)
	}

	charFilter := strings.TrimSpace(ic.optString("character"))
	var targets []db.PlayerCharacter
	if charFilter != "" {
		pc, err := g.store.GetPCByName(ctx, c.ID, charFilter)
		if errors.Is(err, db.ErrNotFound) {
			return ic.reply(fmt.Sprintf("No character named %q found in this campaign.", charFilter), true)
		}
		if err != nil {
			return err
		}
		targets = []db.PlayerCharacter{*pc}
	} else {
		pcs, err := g.store.ListPCs(ctx, c.ID)
		if err != nil {
			return err
		}
		if len(pcs) == 0 {
			return ic.reply("No player characters are registered in this campaign yet.", true)
		}
		targets = pcs
	}

	corrID := logging.CorrelationIDFromContext(ctx)
	results := make([]meterRefillResult, 0, len(targets))
	for _, pc := range targets {
		idemKey := fmt.Sprintf("discord:meter:refill:%s:%s", ic.interactionID(), pc.ID)
		updated, entry, err := g.store.RefillCharacterTracker(ctx, db.TrackerRefillParams{
			CampaignID:     c.ID,
			CharacterID:    pc.ID,
			Key:            budget.MeterKey,
			Label:          budget.EffectiveLabel(),
			Amount:         amount,
			MaxAmount:      budget.MaxAmount,
			ActorUserID:    ic.userID(),
			Source:         trackerSourceDiscord,
			Reason:         "DM downtime budget refill",
			IdempotencyKey: idemKey,
			CorrelationID:  corrID,
		})
		if err != nil {
			if errors.Is(err, trackers.ErrInvalidInput) || errors.Is(err, trackers.ErrOutOfBounds) {
				return ic.reply(fmt.Sprintf("Cannot refill `%s` for **%s**: %v", budget.MeterKey, pc.Name, err), true)
			}
			return err
		}
		results = append(results, meterRefillResult{
			CharacterName: pc.Name,
			Value:         updated.Value,
			Delta:         entry.Delta,
			MaxAmount:     budget.MaxAmount,
		})
	}

	return ic.reply(formatMeterRefillSummary(budget, results), false)
}

func formatMeterRefillSummary(budget *campaignpack.DowntimeBudgetSpec, results []meterRefillResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Refilled **%s** (`%s`):\n", budget.EffectiveLabel(), budget.MeterKey)
	for _, r := range results {
		valText := fmt.Sprintf("**%d**", r.Value)
		if r.MaxAmount > 0 {
			valText = fmt.Sprintf("**%d/%d**", r.Value, r.MaxAmount)
		}
		if r.Delta > 0 {
			fmt.Fprintf(&b, "• **%s**: %s (`+%d`)\n", r.CharacterName, valText, r.Delta)
		} else {
			fmt.Fprintf(&b, "• **%s**: %s *(already at max)*\n", r.CharacterName, valText)
		}
	}
	return discordfmt.Truncate(strings.TrimRight(b.String(), "\n"), discordfmt.MessageLimit)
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

func formatClockTickCustomID(key string, delta int64) string {
	return fmt.Sprintf("%s:tick:%s:%d", clockComponentPrefix, key, delta)
}

func formatClockResetCustomID(key string) string {
	return fmt.Sprintf("%s:reset:%s", clockComponentPrefix, key)
}

// parseClockButtonCustomID strictly parses "clock:tick:<key>:<delta>" or
// "clock:reset:<key>" button custom IDs.
func parseClockButtonCustomID(id string) (action, key string, delta int64, ok bool) {
	if len(id) > maxDiscordCustomIDBytes {
		return "", "", 0, false
	}
	parts := strings.Split(id, ":")
	if len(parts) < 3 || parts[0] != clockComponentPrefix {
		return "", "", 0, false
	}
	switch parts[1] {
	case "tick":
		if len(parts) != 4 || strings.TrimSpace(parts[2]) == "" {
			return "", "", 0, false
		}
		d, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil || d == 0 {
			return "", "", 0, false
		}
		return "tick", parts[2], d, true
	case "reset":
		if len(parts) != 3 || strings.TrimSpace(parts[2]) == "" {
			return "", "", 0, false
		}
		return "reset", parts[2], 0, true
	default:
		return "", "", 0, false
	}
}

// clockComponentIncludesDMOnly reports whether an in-place /clock status
// component update is allowed to include dm_only clocks. Only ephemeral
// messages may render dm_only clocks; public messages must stay strictly public
// so a later interaction on an earlier public /clock status can never leak
// newly created secret clocks into a shared channel.
func clockComponentIncludesDMOnly(flags discord.MessageFlags) bool {
	return flags.Has(discord.MessageFlagEphemeral)
}

// buildClockControlComponents returns the DM-only quick-tick select menu and
// action buttons for /clock status. Non-DMs always receive nil so their view
// stays strictly read-only. When includeDMOnly is false, dm_only clocks are
// excluded from the dropdown and quick-tick buttons so public messages can
// never leak secret clocks.
func buildClockControlComponents(clocks []trackers.Clock, canManage, includeDMOnly bool, selectedKey string) []discord.LayoutComponent {
	if !canManage || len(clocks) == 0 {
		return nil
	}
	visible := make([]trackers.Clock, 0, len(clocks))
	for _, c := range clocks {
		if c.Visibility == trackers.VisibilityDMOnly && !includeDMOnly {
			continue
		}
		visible = append(visible, c)
	}
	if len(visible) == 0 {
		return nil
	}
	sort.Slice(visible, func(i, j int) bool {
		return visible[i].Key < visible[j].Key
	})

	limit := len(visible)
	if limit > maxDiscordSelectOptions {
		limit = maxDiscordSelectOptions
	}
	listed := visible[:limit]

	selected := listed[0]
	if selectedKey != "" {
		for _, c := range listed {
			if c.Key == selectedKey {
				selected = c
				break
			}
		}
	}

	opts := make([]discord.StringSelectMenuOption, 0, len(listed))
	for _, c := range listed {
		label := strings.TrimSpace(c.Label)
		if label == "" {
			label = c.Key
		}
		if c.Visibility == trackers.VisibilityDMOnly {
			label += " 🔒"
		}
		unit := strings.TrimSpace(c.Unit)
		if unit == "" {
			unit = trackers.DefaultClockUnit
		}
		var desc string
		if c.MaxValue > 0 {
			desc = fmt.Sprintf("%d/%d %s (%s)", c.CurrentValue, c.MaxValue, unit, c.Key)
		} else {
			desc = fmt.Sprintf("%d %s (%s)", c.CurrentValue, unit, c.Key)
		}
		opt := discord.NewStringSelectMenuOption(
			discordfmt.Truncate(label, maxDiscordSelectOptionRunes),
			c.Key,
		).WithDescription(discordfmt.Truncate(desc, maxDiscordSelectOptionRunes)).
			WithDefault(c.Key == selected.Key)
		opts = append(opts, opt)
	}

	comps := []discord.LayoutComponent{
		discord.NewActionRow(
			discord.NewStringSelectMenu(clockSelectCustomID, "Select a clock to adjust...", opts...),
		),
	}

	decID := formatClockTickCustomID(selected.Key, -1)
	incID := formatClockTickCustomID(selected.Key, 1)
	resetID := formatClockResetCustomID(selected.Key)
	if len(decID) <= maxDiscordCustomIDBytes && len(incID) <= maxDiscordCustomIDBytes && len(resetID) <= maxDiscordCustomIDBytes {
		comps = append(comps, discord.NewActionRow(
			discord.NewSecondaryButton("-1", decID),
			discord.NewPrimaryButton("+1", incID),
			discord.NewDangerButton("Reset", resetID),
		))
	}
	return comps
}

// handleClockSelectMenu switches the selected clock on a DM's /clock status
// message and updates the quick-tick buttons in-place. Always re-verifies
// Manage Server / Administrator permission on every interaction.
func (g *Gateway) handleClockSelectMenu(ctx context.Context, e *events.ComponentInteractionCreate, data discord.SelectMenuInteractionData) {
	if data.CustomID() != clockSelectCustomID {
		return
	}
	if e.GuildID() == nil || !memberCanManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: errClockManageRequired,
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	strData, ok := data.(discord.StringSelectMenuInteractionData)
	if !ok || len(strData.Values) == 0 {
		return
	}
	selectedKey := strings.TrimSpace(strData.Values[0])

	chID, parentID := interactionChannelPair(true, e.Channel())
	camp, err := g.activeCampaignForChannel(ctx, e.GuildID().String(), chID, parentID)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{Content: err.Error(), Flags: discord.MessageFlagEphemeral})
		return
	}
	includeDMOnly := clockComponentIncludesDMOnly(e.Message.Flags)
	clocks, err := g.store.ListClocks(ctx, camp.ID, includeDMOnly)
	if err != nil {
		logging.FromContext(ctx, g.logger()).Error("list clocks for select menu", "err", err)
		_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load clocks. Please try again.", Flags: discord.MessageFlagEphemeral})
		return
	}
	embed := buildClockStatusEmbed(camp.Name, clocks, includeDMOnly, time.Now().UTC())
	comps := buildClockControlComponents(clocks, true, includeDMOnly, selectedKey)
	_ = e.UpdateMessage(discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &comps,
	})
}

// handleClockButton executes DM quick-tick (-1, +1) and reset actions from
// /clock status and refreshes the progress bars in-place. Always re-verifies
// Manage Server / Administrator permission before mutating any clock.
func (g *Gateway) handleClockButton(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	if e.GuildID() == nil || !memberCanManageGuild(e.Member()) {
		_ = e.CreateMessage(discord.MessageCreate{
			Content: errClockManageRequired,
			Flags:   discord.MessageFlagEphemeral,
		})
		return
	}
	action, key, delta, ok := parseClockButtonCustomID(data.CustomID())
	if !ok {
		return
	}
	chID, parentID := interactionChannelPair(true, e.Channel())
	camp, err := g.activeCampaignForChannel(ctx, e.GuildID().String(), chID, parentID)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{Content: err.Error(), Flags: discord.MessageFlagEphemeral})
		return
	}

	userID := e.User().ID.String()
	log := logging.FromContext(ctx, g.logger())
	includeDMOnly := clockComponentIncludesDMOnly(e.Message.Flags)

	// Guard against mutating or revealing a dm_only clock from a public
	// /clock status message (e.g. via a crafted custom ID).
	if !includeDMOnly {
		existing, gerr := g.store.GetClock(ctx, camp.ID, key)
		if errors.Is(gerr, trackers.ErrNotFound) {
			_ = e.CreateMessage(discord.MessageCreate{
				Content: fmt.Sprintf("No clock with key `%s` exists in this campaign.", key),
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
		if gerr != nil {
			log.Error("lookup clock visibility for quick-tick", "key", key, "err", gerr)
			_ = e.CreateMessage(discord.MessageCreate{Content: "Could not load clock. Please try again.", Flags: discord.MessageFlagEphemeral})
			return
		}
		if existing.Visibility == trackers.VisibilityDMOnly {
			_ = e.CreateMessage(discord.MessageCreate{
				Content: "Cannot adjust a DM-only clock from a public status message. Run `/clock status` to open a private view.",
				Flags:   discord.MessageFlagEphemeral,
			})
			return
		}
	}

	switch action {
	case "tick":
		idemKey := fmt.Sprintf("discord:clock:btn:tick:%s", e.ID().String())
		if _, _, err := g.store.TickClock(ctx, camp.ID, key, delta, userID, trackerSourceDiscord, "quick-tick", idemKey); err != nil {
			switch {
			case errors.Is(err, trackers.ErrNotFound):
				_ = e.CreateMessage(discord.MessageCreate{Content: fmt.Sprintf("No clock with key `%s` exists in this campaign.", key), Flags: discord.MessageFlagEphemeral})
			case errors.Is(err, trackers.ErrInsufficientClock):
				_ = e.CreateMessage(discord.MessageCreate{Content: fmt.Sprintf("Cannot apply delta %+d to `%s`: it would exceed the clock's hard cap.", delta, key), Flags: discord.MessageFlagEphemeral})
			case errors.Is(err, trackers.ErrOutOfBounds), errors.Is(err, trackers.ErrInvalidInput):
				_ = e.CreateMessage(discord.MessageCreate{Content: fmt.Sprintf("Invalid clock tick: %v", err), Flags: discord.MessageFlagEphemeral})
			default:
				log.Error("clock quick-tick failed", "key", key, "delta", delta, "err", err)
				_ = e.CreateMessage(discord.MessageCreate{Content: "Could not update clock. Please try again.", Flags: discord.MessageFlagEphemeral})
			}
			return
		}
	case "reset":
		idemKey := fmt.Sprintf("discord:clock:btn:reset:%s", e.ID().String())
		if _, _, err := g.store.ResetClock(ctx, camp.ID, key, userID, trackerSourceDiscord, "quick-reset", idemKey); err != nil {
			switch {
			case errors.Is(err, trackers.ErrNotFound):
				_ = e.CreateMessage(discord.MessageCreate{Content: fmt.Sprintf("No clock with key `%s` exists in this campaign.", key), Flags: discord.MessageFlagEphemeral})
			case errors.Is(err, trackers.ErrInvalidInput):
				_ = e.CreateMessage(discord.MessageCreate{Content: fmt.Sprintf("Invalid clock reset: %v", err), Flags: discord.MessageFlagEphemeral})
			default:
				log.Error("clock quick-reset failed", "key", key, "err", err)
				_ = e.CreateMessage(discord.MessageCreate{Content: "Could not reset clock. Please try again.", Flags: discord.MessageFlagEphemeral})
			}
			return
		}
	}

	clocks, err := g.store.ListClocks(ctx, camp.ID, includeDMOnly)
	if err != nil {
		log.Error("list clocks after quick-tick", "err", err)
		_ = e.CreateMessage(discord.MessageCreate{Content: "Clock updated, but could not refresh the status view.", Flags: discord.MessageFlagEphemeral})
		return
	}
	embed := buildClockStatusEmbed(camp.Name, clocks, includeDMOnly, time.Now().UTC())
	comps := buildClockControlComponents(clocks, true, includeDMOnly, key)
	_ = e.UpdateMessage(discord.MessageUpdate{
		Embeds:     &[]discord.Embed{embed},
		Components: &comps,
	})
}
