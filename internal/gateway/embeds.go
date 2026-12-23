package gateway

import (
	"fmt"
	"slices"
	"strings"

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
	var lines []string

	// Line 1: Vitals / Meters
	if snap != nil {
		if meters := formatSnapshotMeters(snap.Meters); meters != "" {
			lines = append(lines, meters)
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

	if len(lines) == 0 {
		return ""
	}
	return discordfmt.Truncate(strings.Join(lines, "\n"), discordfmt.EmbedFieldValueLimit)
}

// formatSnapshotMeters pairs "<key>" with "<key>_max" when both exist (e.g.
// ❤️ hp **28/32**) and renders standalone meters as "<key> **<val>**", sorted
// by key.
func formatSnapshotMeters(meters map[string]int64) string {
	if len(meters) == 0 {
		return ""
	}
	keys := make([]string, 0, len(meters))
	for k := range meters {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	consumed := make(map[string]bool, len(meters))
	var parts []string
	for _, k := range keys {
		if consumed[k] {
			continue
		}
		// Skip "<base>_max" if "<base>" is also present; it will be paired.
		if strings.HasSuffix(k, "_max") {
			base := strings.TrimSuffix(k, "_max")
			if base != "" {
				if _, hasBase := meters[base]; hasBase {
					continue
				}
			}
		}
		val := meters[k]
		prefix := ""
		if strings.EqualFold(k, "hp") {
			prefix = "❤️ "
		}
		maxKey := k + "_max"
		if maxVal, hasMax := meters[maxKey]; hasMax {
			consumed[maxKey] = true
			parts = append(parts, fmt.Sprintf("%s%s **%d/%d**", prefix, k, val, maxVal))
		} else {
			parts = append(parts, fmt.Sprintf("%s%s **%d**", prefix, k, val))
		}
	}
	return strings.Join(parts, " · ")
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
