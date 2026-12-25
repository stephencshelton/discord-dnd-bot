package gateway

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Domain color palette for Discord embeds so each command family has a
// consistent, recognizable accent color across the bot instead of scattered
// hex literals.
const (
	colorViolet  = 0x8b5cf6 // AI lore, recaps, help, quests
	colorSky     = 0x0ea5e9 // AI ask, prep, campaign memory search
	colorAmber   = 0xf59e0b // shop, crafting, factions, critical d20 rolls
	colorTeal    = 0x14b8a6 // campaign clocks, character meters, trackers
	colorIndigo  = 0x6366f1 // campaign config, async events, sealed drops
	colorGreen   = 0x22c55e // dice rolls, player characters, success
	colorCrimson = 0xef4444 // fumble d20 rolls, order errors/alerts
	colorSlate   = 0x64748b // neutral / declined offers, inactive cards

	// maxEmbedTitleRunes and maxEmbedFooterRunes are Discord's embed title
	// (256) and footer text (2048) limits, fixed by Discord's API rather than
	// deployment knobs.
	maxEmbedTitleRunes  = 256
	maxEmbedFooterRunes = 2048

	// Discord interactive component protocol caps, fixed by Discord's API.
	maxDiscordCustomIDBytes     = 100
	maxDiscordSelectOptions     = 25
	maxDiscordSelectOptionRunes = 100

	// Compact sheet-status caps so Character Status stays scannable at a glance
	// instead of dumping dozens of internal VTT engine fields into one blob.
	maxSecondarySheetStats = 4
	maxFallbackSheetMeters = 4

	// vttSyncStaleThreshold marks a synced VTT sheet stale in Discord embeds
	// once more than 10 minutes have elapsed since the last refresh. This stays
	// well above the bridge's default 30s poll interval to avoid false alarms
	// during brief network jitter while alerting players promptly if
	// foundry-sync or the GM browser stops syncing.
	vttSyncStaleThreshold = 10 * time.Minute
)

// Embed-rendering helpers that keep replies inside Discord's limits.
//
// Discord rejects an ENTIRE interaction with `50035 Invalid Form Body` if any
// part of it is over-length, so the user sees nothing at all rather than a
// slightly-clipped message. Length is therefore not cosmetic — it has to be
// enforced wherever the content is data-driven (listings, search hits, help).

// truncateForField fits text into an embed field value. Note the limit is 1024,
// NOT the 4096 that applies to an embed description — using the description
// limit for a field value is a silent over-length bug.
func truncateForField(s string) string {
	if s == "" {
		// Discord rejects an empty field value outright.
		return "—"
	}
	return discordfmt.Truncate(s, discordfmt.EmbedFieldValueLimit)
}

// fitEmbedFields trims a field list so the finished embed respects BOTH the
// per-field value cap and the 6000-char combined total (plus the 25-field cap).
//
// Individually-valid fields can still breach the aggregate limit — eight
// 1024-char search snippets are over it — and the aggregate breach is exactly the
// kind of failure that only appears once a campaign has enough data. baseLen is
// the characters already spent on the embed's title/description/footer.
//
// Fields that don't fit are dropped and a short note is appended so the reply is
// visibly partial instead of quietly short.
func fitEmbedFields(baseLen int, fields []discord.EmbedField) []discord.EmbedField {
	// Reserve room for the "more results" note we may add.
	const noteAllowance = 120
	budget := discordfmt.EmbedTotalLimit - baseLen - noteAllowance
	if budget < 0 {
		budget = 0
	}

	out := make([]discord.EmbedField, 0, len(fields))
	used := 0
	dropped := 0
	for i, f := range fields {
		f.Name = discordfmt.Truncate(f.Name, discordfmt.EmbedFieldNameLimit)
		f.Value = truncateForField(f.Value)
		cost := len([]rune(f.Name)) + len([]rune(f.Value))

		// Reserve the 25th slot for the "…and more" note whenever any field has
		// already been dropped or more fields remain after this one.
		exceedsFieldCap := len(out) >= discordfmt.MaxEmbedFields ||
			(len(out) == discordfmt.MaxEmbedFields-1 && (dropped > 0 || i < len(fields)-1))
		if exceedsFieldCap || used+cost > budget {
			dropped++
			continue
		}
		out = append(out, f)
		used += cost
	}
	if dropped > 0 {
		out = append(out, discord.EmbedField{
			Name:  "…and more",
			Value: fmt.Sprintf("%d more result%s didn't fit — narrow your search to see them.", dropped, plural(dropped, "", "s")),
		})
	}
	return out
}

// formatCompactSheetStatus renders a crisp multi-line RPG-system-agnostic
// summary of a character's synced VTT sheet snapshot (vitals/meters, economy &
// downtime budget, active statuses) capped at Discord's 1024-char field limit.
// Empty lines are omitted. When snap is nil but a downtime budget/meter is
// present, it renders the budget line plus a subtle unsynced-sheet note.
// Returns "" when neither a synced snapshot with displayable state nor a
// downtime budget/meter is present.
func formatCompactSheetStatus(
	snap *vtt.SheetSnapshot,
	downtimeMeter *trackers.CharacterTracker,
	budget *campaignpack.DowntimeBudgetSpec,
) string {
	return formatProjectedSheetStatus(vtt.ProjectSnapshot(snap, nil), downtimeMeter, budget)
}

// formatProjectedSheetStatus renders the compact Character Status summary using
// a projected VTT snapshot so pending outbox mutations (currency spends/credits,
// meters, statuses) appear immediately alongside a subtle pending-sync indicator
// when PendingSyncCount > 0 and a VTT sync freshness/staleness timestamp when
// snap.SyncedAt is set.
func formatProjectedSheetStatus(
	proj *vtt.ProjectedSnapshot,
	downtimeMeter *trackers.CharacterTracker,
	budget *campaignpack.DowntimeBudgetSpec,
) string {
	return formatProjectedSheetStatusAt(proj, downtimeMeter, budget, time.Now())
}

func formatProjectedSheetStatusAt(
	proj *vtt.ProjectedSnapshot,
	downtimeMeter *trackers.CharacterTracker,
	budget *campaignpack.DowntimeBudgetSpec,
	now time.Time,
) string {
	var snap *vtt.SheetSnapshot
	var pendingCount int
	if proj != nil {
		snap = proj.EffectiveSnapshot()
		pendingCount = proj.PendingSyncCount
	}

	var lines []string

	// Line 1 (+ optional secondary stats line): Primary Vitals & high-signal stats
	if snap != nil {
		if vitalLines := formatSnapshotMetersLines(snap.Meters); len(vitalLines) > 0 {
			lines = append(lines, vitalLines...)
		}
	}

	// Line 2: Economy & Downtime
	var line2Parts []string
	if snap != nil {
		if currencies := formatSnapshotCurrencies(snap.Currencies); currencies != "" {
			line2Parts = append(line2Parts, "💰 "+currencies)
		}
	}
	if budgetLine := formatDowntimeBudgetStatus(downtimeMeter, budget); budgetLine != "" {
		line2Parts = append(line2Parts, "⏳ "+budgetLine)
	}
	if len(line2Parts) > 0 {
		lines = append(lines, strings.Join(line2Parts, " · "))
	}

	// Line 3: Active Statuses / Debuffs (or unsynced-sheet fallback when snap == nil)
	if snap != nil {
		if statuses := formatSnapshotStatuses(snap.Statuses); statuses != "" {
			lines = append(lines, "⚠️ Statuses: "+statuses)
		}
	} else if len(lines) > 0 {
		lines = append(lines, "_(No VTT sheet synced yet)_")
	}

	if indicator := vtt.FormatPendingSyncIndicator(pendingCount); indicator != "" {
		lines = append(lines, indicator)
	}

	if snap != nil && !snap.SyncedAt.IsZero() {
		unix := snap.SyncedAt.Unix()
		if now.Sub(snap.SyncedAt) > vttSyncStaleThreshold {
			lines = append(lines, fmt.Sprintf("⚠️ VTT sync stale · last synced <t:%d:R>", unix))
		} else {
			lines = append(lines, fmt.Sprintf("Synced <t:%d:R>", unix))
		}
	}

	if len(lines) == 0 {
		return ""
	}
	return discordfmt.Truncate(strings.Join(lines, "\n"), discordfmt.EmbedFieldValueLimit)
}

// sheetVitalEntry orders paired cur/max vitals and secondary stats
// deterministically (health first, mana second, then alphabetically by key).
type sheetVitalEntry struct {
	priority int
	key      string
	text     string
}

const (
	vitalPriorityHealth     = 0
	vitalPriorityMana       = 1
	vitalPriorityHeroPoints = 2
	vitalPriorityOther      = 10
)

// noisyFoundryMeterSuffixes and noisyFoundryMeterPrefixes match internal VTT
// engine calculation fields (e.g. floorEndEpoch, mobSurprise, stepBonus,
// healthConstitutionModifier) that should never clutter the compact Character
// Status summary.
var (
	noisyFoundryMeterSuffixes = []string{
		"base", "bonus", "modifier", "epoch", "done", "display", "slots",
	}
	noisyFoundryMeterPrefixes = []string{
		"mob", "pending", "step", "move",
	}
)

// highSignalSecondaryStat describes a concise RPG-system-agnostic standalone
// scalar worth surfacing beneath primary vitals when non-zero.
type highSignalSecondaryStat struct {
	label    string
	priority int
}

var highSignalSecondaryStats = map[string]highSignalSecondaryStat{
	"level":       {label: "Level", priority: 1},
	"lvl":         {label: "Level", priority: 1},
	"ac":          {label: "AC", priority: 2},
	"armor":       {label: "Armor", priority: 2},
	"armour":      {label: "Armor", priority: 2},
	"armorclass":  {label: "AC", priority: 2},
	"armor_class": {label: "AC", priority: 2},
	"temp_hp":     {label: "Temp HP", priority: 3},
	"temphp":      {label: "Temp HP", priority: 3},
	"evade":       {label: "Evade", priority: 3},
	"evasion":     {label: "Evade", priority: 3},
	"dodge":       {label: "Evade", priority: 3},
	"defense":     {label: "Defense", priority: 4},
	"defence":     {label: "Defense", priority: 4},
	"resolve":     {label: "Resolve", priority: 5},
	"luck":        {label: "Luck", priority: 6},
	"stress":      {label: "Stress", priority: 7},
	"sanity":      {label: "Sanity", priority: 8},
	"focus":       {label: "Focus", priority: 9},
	"fate":        {label: "Fate", priority: 10},
	"heropoints":  {label: "Hero Points", priority: 11},
	"hero_points": {label: "Hero Points", priority: 11},
}

// formatSnapshotMetersLines formats a synced VTT sheet's numeric meters into
// 1-2 scannable lines:
//   - Line 1 (Primary Vitals): paired "<k>" / "<k>_max" vitals with friendly
//     labels (❤️ Health, ⚡ Mana, or prettified camelCase/snake_case title).
//   - Optional Line 2 (Secondary Stats): concise high-signal scalars (level,
//     armor/AC, evade, resolve, etc.), omitting internal VTT engine noise.
//
// When a sheet has no paired cur/max vitals, it falls back to up to
// maxFallbackSheetMeters non-zero, non-noisy meters.
func formatSnapshotMetersLines(meters map[string]int64) []string {
	if len(meters) == 0 {
		return nil
	}
	keys := make([]string, 0, len(meters))
	for k := range meters {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	consumed := make(map[string]bool, len(meters))
	var tempHPKey string
	var tempHPVal int64
	for _, k := range keys {
		lk := strings.ToLower(k)
		if (lk == "temp_hp" || lk == "temphp") && meters[k] > 0 {
			tempHPKey = k
			tempHPVal = meters[k]
			break
		}
	}
	var paired []sheetVitalEntry
	for _, k := range keys {
		if consumed[k] || strings.HasSuffix(k, "_max") {
			continue
		}
		maxKey := k + "_max"
		maxVal, hasMax := meters[maxKey]
		if !hasMax {
			continue
		}
		consumed[k] = true
		consumed[maxKey] = true
		val := meters[k]
		if val == 0 && (maxVal == 0 || isZeroHiddenAfflictionMeter(k)) {
			continue
		}
		label, prio := formatPairedVitalLabel(k)
		text := fmt.Sprintf("%s **%d/%d**", label, val, maxVal)
		if prio == vitalPriorityHealth && tempHPKey != "" && !consumed[tempHPKey] {
			text = fmt.Sprintf("%s (+%d temp)", text, tempHPVal)
			consumed[tempHPKey] = true
		}
		paired = append(paired, sheetVitalEntry{
			priority: prio,
			key:      k,
			text:     text,
		})
	}

	slices.SortStableFunc(paired, func(a, b sheetVitalEntry) int {
		if a.priority != b.priority {
			return a.priority - b.priority
		}
		return strings.Compare(a.key, b.key)
	})

	if len(paired) > 0 {
		primaryParts := make([]string, 0, len(paired))
		for _, p := range paired {
			primaryParts = append(primaryParts, p.text)
		}
		out := []string{strings.Join(primaryParts, " · ")}

		var secondary []sheetVitalEntry
		for _, k := range keys {
			if consumed[k] || strings.HasSuffix(k, "_max") || isNoisyFoundryMeter(k) {
				continue
			}
			val := meters[k]
			if val == 0 {
				continue
			}
			stat, ok := highSignalSecondaryStats[strings.ToLower(k)]
			if !ok {
				continue
			}
			secondary = append(secondary, sheetVitalEntry{
				priority: stat.priority,
				key:      k,
				text:     fmt.Sprintf("%s **%d**", stat.label, val),
			})
		}
		slices.SortStableFunc(secondary, func(a, b sheetVitalEntry) int {
			if a.priority != b.priority {
				return a.priority - b.priority
			}
			return strings.Compare(a.key, b.key)
		})
		if len(secondary) > maxSecondarySheetStats {
			secondary = secondary[:maxSecondarySheetStats]
		}
		if len(secondary) > 0 {
			secParts := make([]string, 0, len(secondary))
			for _, s := range secondary {
				secParts = append(secParts, s.text)
			}
			out = append(out, strings.Join(secParts, " · "))
		}
		return out
	}

	// Fallback for sheets with no paired cur/max vitals: show up to
	// maxFallbackSheetMeters non-zero, non-noisy meters cleanly.
	var fallback []sheetVitalEntry
	for _, k := range keys {
		if strings.HasSuffix(k, "_max") || isNoisyFoundryMeter(k) {
			continue
		}
		val := meters[k]
		if val == 0 {
			continue
		}
		prio := vitalPriorityOther
		label := prettifyMeterLabel(k)
		if stat, ok := highSignalSecondaryStats[strings.ToLower(k)]; ok {
			prio = stat.priority
			label = stat.label
		}
		fallback = append(fallback, sheetVitalEntry{
			priority: prio,
			key:      k,
			text:     fmt.Sprintf("%s **%d**", label, val),
		})
	}
	slices.SortStableFunc(fallback, func(a, b sheetVitalEntry) int {
		if a.priority != b.priority {
			return a.priority - b.priority
		}
		return strings.Compare(a.key, b.key)
	})
	if len(fallback) > maxFallbackSheetMeters {
		fallback = fallback[:maxFallbackSheetMeters]
	}
	if len(fallback) == 0 {
		return nil
	}
	parts := make([]string, 0, len(fallback))
	for _, f := range fallback {
		parts = append(parts, f.text)
	}
	return []string{strings.Join(parts, " · ")}
}

func formatPairedVitalLabel(key string) (string, int) {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "hp", "health", "healthpoints", "health_points", "hitpoints", "hit_points":
		return "❤️ Health", vitalPriorityHealth
	case "mp", "mana", "manapoints", "mana_points", "spellpoints", "spell_points":
		return "⚡ Mana", vitalPriorityMana
	case "heropoints", "hero_points":
		return "🎯 Hero Points", vitalPriorityHeroPoints
	default:
		return prettifyMeterLabel(key), vitalPriorityOther
	}
}

// isZeroHiddenAfflictionMeter identifies paired penalty/affliction tracks
// (such as PF2e's dying 0/4, wounded 0/3, doomed 0/3) that should stay hidden
// while a character is healthy (value == 0) so Character Status does not lead
// with zeroed-out danger meters.
func isZeroHiddenAfflictionMeter(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "dying", "wounded", "doomed":
		return true
	default:
		return false
	}
}

func isNoisyFoundryMeter(key string) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	if lk == "" || lk == "statpoints" || lk == "stat_points" {
		return true
	}
	for _, suf := range noisyFoundryMeterSuffixes {
		if strings.HasSuffix(lk, suf) && len(lk) > len(suf) {
			return true
		}
	}
	for _, pre := range noisyFoundryMeterPrefixes {
		if strings.HasPrefix(lk, pre) && len(lk) > len(pre) {
			return true
		}
	}
	return false
}

// prettifyMeterLabel converts camelCase, snake_case, or kebab-case meter keys
// (e.g. "shieldBar", "temp_hp", "resolve") into clean Title Case labels.
func prettifyMeterLabel(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	var words []string
	var cur strings.Builder
	runes := []rune(key)
	for i, r := range runes {
		if r == '_' || r == '-' || r == ' ' {
			if cur.Len() > 0 {
				words = append(words, cur.String())
				cur.Reset()
			}
			continue
		}
		if i > 0 && cur.Len() > 0 && r >= 'A' && r <= 'Z' {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || nextLower {
				words = append(words, cur.String())
				cur.Reset()
			}
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		words = append(words, cur.String())
	}
	for i, w := range words {
		lw := strings.ToLower(w)
		switch lw {
		case "hp", "mp", "sp", "ac", "xp":
			words[i] = strings.ToUpper(lw)
		default:
			wr := []rune(lw)
			if len(wr) > 0 && wr[0] >= 'a' && wr[0] <= 'z' {
				wr[0] -= 'a' - 'A'
			}
			words[i] = string(wr)
		}
	}
	return strings.Join(words, " ")
}

// formatSnapshotCurrencies renders sorted currency balances, hiding zero
// denominations when at least one non-zero denomination is present so common
// multi-coin sheets stay compact.
func formatSnapshotCurrencies(currencies map[string]int64) string {
	if len(currencies) == 0 {
		return ""
	}
	keys := make([]string, 0, len(currencies))
	hasNonZero := false
	for k, v := range currencies {
		keys = append(keys, k)
		if v != 0 {
			hasNonZero = true
		}
	}
	slices.Sort(keys)

	var parts []string
	for _, k := range keys {
		v := currencies[k]
		if hasNonZero && v == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%d %s", v, k))
	}
	return strings.Join(parts, ", ")
}

func formatSnapshotStatuses(statuses []string) string {
	if len(statuses) == 0 {
		return ""
	}
	var cleaned []string
	for _, s := range statuses {
		if t := strings.TrimSpace(s); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return strings.Join(cleaned, ", ")
}

func formatDowntimeBudgetStatus(meter *trackers.CharacterTracker, budget *campaignpack.DowntimeBudgetSpec) string {
	if meter == nil && budget == nil {
		return ""
	}
	var label string
	var val int64
	var maxVal int64
	var hasMax bool

	if budget != nil {
		label = budget.EffectiveLabel()
		if budget.MaxAmount > 0 {
			maxVal = budget.MaxAmount
			hasMax = true
		}
	}
	if meter != nil {
		val = meter.Value
		if label == "" {
			label = strings.TrimSpace(meter.Label)
			if label == "" {
				label = strings.TrimSpace(meter.Key)
			}
		}
		if !hasMax && meter.MaxValue != nil && *meter.MaxValue > 0 {
			maxVal = *meter.MaxValue
			hasMax = true
		}
	}
	if label == "" {
		return ""
	}
	if hasMax {
		return fmt.Sprintf("%s: **%d/%d**", label, val, maxVal)
	}
	return fmt.Sprintf("%s: **%d**", label, val)
}
