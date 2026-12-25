package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// TestListLineBoundsEachEntry is the regression test for the `/world list`
// failure (`50035 ... content BASE_TYPE_MAX_LENGTH: Must be 2000 or fewer`).
// Approving a /review-session proposal APPENDS to an entity's description, so a
// long-lived NPC's line grows without bound; each row must stay an index entry.
func TestListLineBoundsEachEntry(t *testing.T) {
	huge := "• _[npc]_ **Irovalin** — " + strings.Repeat("the demon was extracted and he recovered slowly. ", 200)
	got := listLine(huge)

	if n := len([]rune(got)); n > listLineLimit {
		t.Errorf("listLine = %d runes, want <= %d", n, listLineLimit)
	}
	if !strings.HasPrefix(got, "• _[npc]_ **Irovalin**") {
		t.Errorf("the identifying prefix must survive truncation, got %q", got)
	}
	// A short row is untouched.
	const short = "• _[npc]_ **Varek** — guard captain"
	if listLine(short) != short {
		t.Errorf("short row should be unchanged, got %q", listLine(short))
	}
}

// TestListLineKeepsWholeListingUnderMessageLimit models the reported scenario
// end-to-end: many entities with long, appended descriptions must chunk into
// valid messages rather than one over-length body.
func TestListLineKeepsWholeListingUnderMessageLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("**World of Kyonin** — 40 entries:\n")
	longDesc := strings.Repeat("appended detail from an approved proposal. ", 20)
	for i := 0; i < 40; i++ {
		line := fmt.Sprintf("• _[npc]_ **NPC %d** — %s", i, longDesc)
		b.WriteString(listLine(line) + "\n")
	}
	chunks := discordfmt.ChunkMarkdown(b.String(), discordfmt.ChunkLimit)
	if len(chunks) < 2 {
		t.Fatalf("expected the listing to span multiple messages, got %d", len(chunks))
	}
	for i, c := range chunks {
		if n := len([]rune(c)); n > discordfmt.MessageLimit {
			t.Errorf("chunk %d = %d runes, exceeds Discord's %d limit", i, n, discordfmt.MessageLimit)
		}
	}
}

// TestFitEmbedFieldsRespectsFieldAndTotalLimits covers the /search bug class:
// eight snippets that each fit the 1024 field cap still breach the 6000-char
// embed total, and Discord rejects the whole interaction when they do.
func TestFitEmbedFieldsRespectsFieldAndTotalLimits(t *testing.T) {
	fields := make([]discord.EmbedField, 0, 8)
	for i := 0; i < 8; i++ {
		fields = append(fields, discord.EmbedField{
			Name:  fmt.Sprintf("Session %d", i),
			Value: strings.Repeat("x", 2000), // over the per-field cap on purpose
		})
	}
	got := fitEmbedFields(len("Campaign memory"), fields)

	total := len([]rune("Campaign memory"))
	for _, f := range got {
		if n := len([]rune(f.Value)); n > discordfmt.EmbedFieldValueLimit {
			t.Errorf("field %q value = %d runes, want <= %d", f.Name, n, discordfmt.EmbedFieldValueLimit)
		}
		if n := len([]rune(f.Name)); n > discordfmt.EmbedFieldNameLimit {
			t.Errorf("field name = %d runes, want <= %d", n, discordfmt.EmbedFieldNameLimit)
		}
		total += len([]rune(f.Name)) + len([]rune(f.Value))
	}
	if total > discordfmt.EmbedTotalLimit {
		t.Errorf("embed total = %d runes, want <= %d", total, discordfmt.EmbedTotalLimit)
	}
	if len(got) >= len(fields) {
		t.Error("expected some fields to be dropped to fit the budget")
	}
	// The user must be told the result was cut short.
	last := got[len(got)-1]
	if !strings.Contains(last.Name, "and more") {
		t.Errorf("expected a trailing 'and more' note, got %q", last.Name)
	}
}

// TestFitEmbedFieldsCapsFieldCount guards Discord's 25-field maximum.
func TestFitEmbedFieldsCapsFieldCount(t *testing.T) {
	fields := make([]discord.EmbedField, 0, 40)
	for i := 0; i < 40; i++ {
		fields = append(fields, discord.EmbedField{Name: fmt.Sprintf("f%d", i), Value: "short"})
	}
	got := fitEmbedFields(0, fields)
	if len(got) > discordfmt.MaxEmbedFields {
		t.Errorf("got %d fields, want <= %d", len(got), discordfmt.MaxEmbedFields)
	}
}

// TestFitEmbedFieldsPassesThroughSmallInput ensures the common case is untouched.
func TestFitEmbedFieldsPassesThroughSmallInput(t *testing.T) {
	in := []discord.EmbedField{{Name: "A", Value: "one"}, {Name: "B", Value: "two"}}
	got := fitEmbedFields(20, in)
	if len(got) != 2 || got[0].Value != "one" || got[1].Value != "two" {
		t.Errorf("small field set should pass through unchanged, got %+v", got)
	}
}

// TestTruncateForFieldRejectsEmpty documents that Discord refuses empty field
// values, so a placeholder is substituted.
func TestTruncateForFieldRejectsEmpty(t *testing.T) {
	if got := truncateForField(""); got == "" {
		t.Error("empty field value must be replaced with a placeholder")
	}
	if got := truncateForField(strings.Repeat("y", 5000)); len([]rune(got)) > discordfmt.EmbedFieldValueLimit {
		t.Errorf("got %d runes, want <= %d", len([]rune(got)), discordfmt.EmbedFieldValueLimit)
	}
}

func TestPlural(t *testing.T) {
	if got := plural(1, "y", "ies"); got != "y" {
		t.Errorf("plural(1) = %q, want %q", got, "y")
	}
	if got := plural(2, "y", "ies"); got != "ies" {
		t.Errorf("plural(2) = %q, want %q", got, "ies")
	}
	if got := plural(0, "y", "ies"); got != "ies" {
		t.Errorf("plural(0) = %q, want %q", got, "ies")
	}
}

// TestSearchResultsEmbedTimestampsInValueNotFieldName guards against Discord
// rendering <t:UNIX:...> literally in EmbedField.Name while preserving
// localized timestamps at the top of EmbedField.Value.
func TestSearchResultsEmbedTimestampsInValueNotFieldName(t *testing.T) {
	started := time.Date(2026, 3, 14, 19, 0, 0, 0, time.UTC)
	embed := searchResultsEmbed([]db.SessionSearchResult{
		{StartedAt: started, Snippet: "The party entered the sunken vault."},
	})
	if len(embed.Fields) != 1 {
		t.Fatalf("got %d fields, want 1", len(embed.Fields))
	}
	f := embed.Fields[0]
	if strings.Contains(f.Name, "<t:") {
		t.Errorf("Field.Name must not contain <t: markup, got %q", f.Name)
	}
	if f.Name != "Session · 2026-03-14" {
		t.Errorf("Field.Name = %q, want %q", f.Name, "Session · 2026-03-14")
	}
	wantPrefix := fmt.Sprintf("<t:%d:d> (<t:%d:R>)\n", started.Unix(), started.Unix())
	if !strings.HasPrefix(f.Value, wantPrefix) {
		t.Errorf("Field.Value = %q, want prefix %q", f.Value, wantPrefix)
	}
	if !strings.Contains(f.Value, "sunken vault") {
		t.Errorf("Field.Value missing snippet: %q", f.Value)
	}
}

// TestBoundChunksStaysWithinLimitAndIsGeneric verifies that boundChunks caps
// the message count, reserves exact rune budget for the trim notice (even with
// multibyte UTF-8), and uses a generic notice not tied to /world's kind option.
func TestBoundChunksStaysWithinLimitAndIsGeneric(t *testing.T) {
	full := strings.Repeat("é", discordfmt.ChunkLimit)
	in := []string{full, full, full, full, full, full}
	got := boundChunks(in)

	if len(got) != maxFollowupMessages {
		t.Fatalf("len(got) = %d, want %d", len(got), maxFollowupMessages)
	}
	last := got[len(got)-1]
	if n := utf8.RuneCountInString(last); n > discordfmt.ChunkLimit {
		t.Errorf("last chunk = %d runes, exceeds ChunkLimit %d", n, discordfmt.ChunkLimit)
	}
	if !strings.HasSuffix(last, chunkTrimNotice) {
		t.Errorf("last chunk missing trim notice suffix: %q", last[max(0, len(last)-80):])
	}
	if strings.Contains(last, "`kind`") {
		t.Errorf("trim notice must be generic and not hardcode `kind`: %q", last)
	}
}

// assertEmbedWithinDiscordLimits verifies an embed obeys every Discord API
// length/count cap (256 title/field name, 4096 description, 1024 field value,
// 25 fields, 6000 aggregate runes) so no builder can trigger HTTP 400 50035.
func assertEmbedWithinDiscordLimits(t *testing.T, e discord.Embed) {
	t.Helper()
	titleLen := len([]rune(e.Title))
	if titleLen > maxEmbedTitleRunes {
		t.Errorf("embed title = %d runes, want <= %d", titleLen, maxEmbedTitleRunes)
	}
	descLen := len([]rune(e.Description))
	if descLen > discordfmt.EmbedDescriptionLimit {
		t.Errorf("embed description = %d runes, want <= %d", descLen, discordfmt.EmbedDescriptionLimit)
	}
	if len(e.Fields) > discordfmt.MaxEmbedFields {
		t.Errorf("embed fields = %d, want <= %d", len(e.Fields), discordfmt.MaxEmbedFields)
	}
	total := titleLen + descLen
	if e.Footer != nil {
		total += len([]rune(e.Footer.Text))
	}
	for i, f := range e.Fields {
		nl := len([]rune(f.Name))
		vl := len([]rune(f.Value))
		if nl == 0 || nl > discordfmt.EmbedFieldNameLimit {
			t.Errorf("field[%d].Name = %d runes, want 1..%d", i, nl, discordfmt.EmbedFieldNameLimit)
		}
		if vl == 0 || vl > discordfmt.EmbedFieldValueLimit {
			t.Errorf("field[%d].Value = %d runes, want 1..%d", i, vl, discordfmt.EmbedFieldValueLimit)
		}
		total += nl + vl
	}
	if total > discordfmt.EmbedTotalLimit {
		t.Errorf("embed total = %d runes, want <= %d", total, discordfmt.EmbedTotalLimit)
	}
}

// TestFormatCompactSheetStatus verifies RPG-system-agnostic rendering of synced
// VTT meters (pairing <key> with <key>_max), currencies, active statuses, and
// optional downtime budget meters within Discord's field-value cap.
func TestFormatCompactSheetStatus(t *testing.T) {
	if got := formatCompactSheetStatus(nil, nil, nil); got != "" {
		t.Fatalf("nil inputs = %q, want empty", got)
	}
	if got := formatCompactSheetStatus(&vtt.SheetSnapshot{Name: "Empty"}, nil, nil); got != "" {
		t.Fatalf("empty snapshot = %q, want empty", got)
	}

	snap := &vtt.SheetSnapshot{
		Name: "Lyra",
		Meters: map[string]int64{
			"hp":      28,
			"hp_max":  32,
			"resolve": 3,
		},
		Currencies: map[string]int64{
			"gp": 120,
			"sp": 5,
			"cp": 0,
		},
		Statuses: []string{"fatigued", "blessed"},
	}
	budget := &campaignpack.DowntimeBudgetSpec{
		MeterKey:     "downtime_actions",
		Label:        "Downtime Actions",
		RefillAmount: 2,
		MaxAmount:    3,
	}
	meter := &trackers.CharacterTracker{
		Key:   "downtime_actions",
		Label: "Downtime Actions",
		Value: 2,
	}

	got := formatCompactSheetStatus(snap, meter, budget)
	lines := strings.Split(got, "\n")
	if len(lines) != 4 {
		t.Fatalf("formatCompactSheetStatus expected 4 lines, got %d:\n%s", len(lines), got)
	}
	for _, want := range []string{
		"❤️ Health **28/32**",
		"Resolve **3**",
		"💰 120 gp, 5 sp",
		"⏳ Downtime Actions: **2/3**",
		"⚠️ Statuses: fatigued, blessed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("formatCompactSheetStatus missing %q:\n%s", want, got)
		}
	}
	if lines[0] != "❤️ Health **28/32**" {
		t.Errorf("line 1 should hold primary vitals, got %q", lines[0])
	}
	if lines[1] != "Resolve **3**" {
		t.Errorf("line 2 should hold concise secondary stats, got %q", lines[1])
	}
	if !strings.Contains(lines[2], "💰 120 gp, 5 sp") || !strings.Contains(lines[2], "⏳ Downtime Actions: **2/3**") {
		t.Errorf("line 3 should hold economy and downtime, got %q", lines[2])
	}
	if lines[3] != "⚠️ Statuses: fatigued, blessed" {
		t.Errorf("line 4 = %q, want %q", lines[3], "⚠️ Statuses: fatigued, blessed")
	}
	if strings.Contains(got, "hp_max") {
		t.Errorf("formatCompactSheetStatus should pair hp_max with hp, not emit separately:\n%s", got)
	}
	if strings.Contains(got, "0 cp") {
		t.Errorf("formatCompactSheetStatus should omit zero cp when non-zero currencies exist:\n%s", got)
	}

	// Empty lines (e.g. no statuses or secondary stats) are omitted rather than producing blank lines.
	noStatuses := formatCompactSheetStatus(&vtt.SheetSnapshot{
		Name:   "Lyra",
		Meters: map[string]int64{"hp": 10, "hp_max": 10},
	}, meter, budget)
	if strings.Count(noStatuses, "\n") != 1 {
		t.Errorf("expected 2 lines when statuses and secondary stats empty, got:\n%s", noStatuses)
	}

	// Downtime budget without a synced VTT snapshot renders the budget line plus
	// a subtle unsynced-sheet fallback note.
	onlyBudget := formatCompactSheetStatus(nil, nil, budget)
	wantOnlyBudget := "⏳ Downtime Actions: **0/3**\n_(No VTT sheet synced yet)_"
	if onlyBudget != wantOnlyBudget {
		t.Errorf("onlyBudget = %q, want %q", onlyBudget, wantOnlyBudget)
	}
}

// TestFormatCompactSheetStatusDCCFoundry27FieldRegression guards against
// dumping dozens of internal Foundry VTT engine fields (floorEndEpoch,
// mobSurprise, stepBonus, healthConstitutionModifier, etc.) into Character
// Status while prioritizing paired cur/max vitals and concise secondary stats,
// and verifying the 4-meter fallback when no paired vitals exist (#102).
func TestFormatCompactSheetStatusDCCFoundry27FieldRegression(t *testing.T) {
	snap := &vtt.SheetSnapshot{
		Name: "Carl",
		Meters: map[string]int64{
			"healthPoints":               10,
			"healthPoints_max":           10,
			"mana":                       0,
			"mana_max":                   1,
			"shieldBar":                  0,
			"shieldBar_max":              2,
			"unusedBar":                  0,
			"unusedBar_max":              0,
			"level":                      3,
			"armor":                      2,
			"evade":                      1,
			"floorEndEpoch":              1770000000,
			"mobSurprise":                1,
			"mobAlert":                   0,
			"stepBonus":                  4,
			"moveBase":                   30,
			"healthConstitutionModifier": 2,
			"manaIntelligenceModifier":   1,
			"attackBase":                 5,
			"damageBonus":                3,
			"carrySlots":                 12,
			"inventoryDone":              1,
			"sheetDisplay":               1,
			"pendingLevelUp":             1,
			"statPoints":                 5,
			"xpBonus":                    10,
			"critModifier":               2,
		},
		Currencies: map[string]int64{"gold": 95},
	}
	budget := &campaignpack.DowntimeBudgetSpec{
		MeterKey:     "downtime_actions",
		Label:        "Downtime Actions",
		RefillAmount: 2,
		MaxAmount:    3,
	}

	got := formatCompactSheetStatus(snap, nil, budget)
	lines := strings.Split(got, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 clean lines (vitals, secondary stats, economy/downtime), got %d:\n%s", len(lines), got)
	}
	wantVitals := "❤️ Health **10/10** · ⚡ Mana **0/1** · Shield Bar **0/2**"
	if lines[0] != wantVitals {
		t.Errorf("line 1 = %q, want %q", lines[0], wantVitals)
	}
	wantSecondary := "Level **3** · Armor **2** · Evade **1**"
	if lines[1] != wantSecondary {
		t.Errorf("line 2 = %q, want %q", lines[1], wantSecondary)
	}
	wantEcon := "💰 95 gold · ⏳ Downtime Actions: **0/3**"
	if lines[2] != wantEcon {
		t.Errorf("line 3 = %q, want %q", lines[2], wantEcon)
	}
	for _, forbidden := range []string{
		"floorEndEpoch", "mobSurprise", "stepBonus", "moveBase",
		"healthConstitutionModifier", "statPoints", "carrySlots",
		"inventoryDone", "sheetDisplay", "pendingLevelUp", "unusedBar",
	} {
		if strings.Contains(got, forbidden) {
			t.Errorf("Character Status leaked noisy Foundry field %q:\n%s", forbidden, got)
		}
	}

	// Fallback when no paired cur/max vitals exist: show up to 4 non-zero,
	// non-noisy meters cleanly.
	noPairs := &vtt.SheetSnapshot{
		Name: "Minimal",
		Meters: map[string]int64{
			"level":         4,
			"ac":            16,
			"momentum":      2,
			"heat":          3,
			"rep":           5,
			"zeroStat":      0,
			"floorEndEpoch": 123456,
			"stepBonus":     9,
			"statPoints":    2,
		},
	}
	fb := formatCompactSheetStatus(noPairs, nil, nil)
	if strings.Contains(fb, "floorEndEpoch") || strings.Contains(fb, "stepBonus") || strings.Contains(fb, "statPoints") || strings.Contains(fb, "zeroStat") {
		t.Errorf("fallback leaked noisy or zero meter: %q", fb)
	}
	parts := strings.Split(fb, " · ")
	if len(parts) != maxFallbackSheetMeters {
		t.Errorf("fallback meter count = %d (%q), want %d", len(parts), fb, maxFallbackSheetMeters)
	}
	if !strings.Contains(fb, "Level **4**") || !strings.Contains(fb, "AC **16**") {
		t.Errorf("fallback missing expected high-signal meters: %q", fb)
	}
}

// TestFormatProjectedSheetStatusShowsProjectedBalanceAndPendingIndicator
// verifies that /character show and /event list render projected balances and
// the pending VTT sync badge only when unacknowledged mutations exist.
func TestFormatProjectedSheetStatusShowsProjectedBalanceAndPendingIndicator(t *testing.T) {
	snap := &vtt.SheetSnapshot{
		Name:       "Valeros",
		Currencies: map[string]int64{"gp": 100},
		Meters:     map[string]int64{"hp": 20, "hp_max": 25},
	}

	// Synced (0 pending): no pending sync badge.
	synced := formatProjectedSheetStatus(vtt.ProjectSnapshot(snap, nil), nil, nil)
	if !strings.Contains(synced, "100 gp") {
		t.Errorf("synced status missing 100 gp: %q", synced)
	}
	if strings.Contains(synced, "pending VTT sync") {
		t.Errorf("synced status must not show pending indicator: %q", synced)
	}

	// With 2 pending mutations: projected balance (70 gp) + indicator badge.
	proj := vtt.ProjectSnapshot(snap, []vtt.Mutation{
		{Kind: vtt.MutationAdjustCurrency, CurrencyKey: "gp", CurrencyDelta: -30, Status: vtt.StatusPending},
		{Kind: vtt.MutationGrantItem, Payload: map[string]any{"name": "Potion", "quantity": 1}, Status: vtt.StatusDispatched},
	})
	pendingOut := formatProjectedSheetStatus(proj, nil, nil)
	if !strings.Contains(pendingOut, "70 gp") {
		t.Errorf("projected status missing 70 gp: %q", pendingOut)
	}
	if !strings.Contains(pendingOut, "⏳ 2 pending VTT sync") {
		t.Errorf("projected status missing pending sync badge: %q", pendingOut)
	}
}

// TestFormatCompactSheetStatusPF2eVitals verifies that PF2e snapshots render
// scannable vitals (HP with optional temp HP, Hero Points, Level, AC), hide
// zeroed affliction counters (dying/wounded/doomed) while healthy, and surface
// non-zero affliction counters when active.
func TestFormatCompactSheetStatusPF2eVitals(t *testing.T) {
	healthy := &vtt.SheetSnapshot{
		Name:      "Valeros",
		ActorType: "character",
		Meters: map[string]int64{
			"hp":             180,
			"hp_max":         180,
			"temp_hp":        15,
			"ac":             35,
			"level":          15,
			"heroPoints":     2,
			"heroPoints_max": 3,
			"dying":          0,
			"dying_max":      4,
			"wounded":        0,
			"wounded_max":    3,
			"doomed":         0,
			"doomed_max":     3,
			"speed":          25,
		},
		Currencies: map[string]int64{
			"gp": 250,
			"sp": 12,
			"cp": 0,
		},
		Statuses: []string{"frightened", "off-guard"},
	}

	got := formatCompactSheetStatus(healthy, nil, nil)
	lines := strings.Split(got, "\n")
	if len(lines) != 4 {
		t.Fatalf("PF2e status expected 4 lines, got %d:\n%s", len(lines), got)
	}
	wantLine1 := "❤️ Health **180/180** (+15 temp) · 🎯 Hero Points **2/3**"
	if lines[0] != wantLine1 {
		t.Errorf("line 1 = %q, want %q", lines[0], wantLine1)
	}
	wantLine2 := "Level **15** · AC **35**"
	if lines[1] != wantLine2 {
		t.Errorf("line 2 = %q, want %q", lines[1], wantLine2)
	}
	wantLine3 := "💰 250 gp, 12 sp"
	if lines[2] != wantLine3 {
		t.Errorf("line 3 = %q, want %q", lines[2], wantLine3)
	}
	wantLine4 := "⚠️ Statuses: frightened, off-guard"
	if lines[3] != wantLine4 {
		t.Errorf("line 4 = %q, want %q", lines[3], wantLine4)
	}
	for _, hidden := range []string{"Dying", "Wounded", "Doomed", "Temp HP", "0 cp"} {
		if strings.Contains(got, hidden) {
			t.Errorf("healthy PF2e status should not contain %q:\n%s", hidden, got)
		}
	}

	// Active dying/wounded counters must surface when non-zero, and snake_case
	// hero_points renders identically.
	injured := &vtt.SheetSnapshot{
		Name: "Valeros",
		Meters: map[string]int64{
			"hp":              0,
			"hp_max":          180,
			"hero_points":     1,
			"hero_points_max": 3,
			"dying":           2,
			"dying_max":       4,
			"ac":              35,
			"level":           15,
		},
	}
	gotInjured := formatCompactSheetStatus(injured, nil, nil)
	if !strings.Contains(gotInjured, "❤️ Health **0/180**") {
		t.Errorf("injured PF2e status missing 0/180 health:\n%s", gotInjured)
	}
	if !strings.Contains(gotInjured, "🎯 Hero Points **1/3**") {
		t.Errorf("injured PF2e status missing snake_case Hero Points:\n%s", gotInjured)
	}
	if !strings.Contains(gotInjured, "Dying **2/4**") {
		t.Errorf("injured PF2e status must surface non-zero Dying counter:\n%s", gotInjured)
	}
}

// TestFormatProjectedSheetStatusSyncFreshnessAndStaleness guards the Discord
// VTT sync timestamp badge: fresh snapshots (<= 10m) show "Synced <t:unix:R>",
// stale snapshots (> 10m) show the warning badge, and zero SyncedAt omits it.
func TestFormatProjectedSheetStatusSyncFreshnessAndStaleness(t *testing.T) {
	now := time.Date(2026, 4, 20, 20, 0, 0, 0, time.UTC)

	// Zero SyncedAt omits both the fresh and stale sync timestamp lines.
	zeroSnap := &vtt.SheetSnapshot{
		Name:   "Valeros",
		Meters: map[string]int64{"hp": 40, "hp_max": 40},
	}
	gotZero := formatProjectedSheetStatusAt(vtt.ProjectSnapshot(zeroSnap, nil), nil, nil, now)
	if strings.Contains(gotZero, "Synced <t:") || strings.Contains(gotZero, "VTT sync stale") {
		t.Errorf("zero SyncedAt must omit sync timestamp badge:\n%s", gotZero)
	}

	freshTime := now.Add(-3 * time.Minute)
	freshSnap := &vtt.SheetSnapshot{
		Name:     "Valeros",
		Meters:   map[string]int64{"hp": 40, "hp_max": 40},
		SyncedAt: freshTime,
	}
	gotFresh := formatProjectedSheetStatusAt(vtt.ProjectSnapshot(freshSnap, nil), nil, nil, now)
	wantFresh := fmt.Sprintf("Synced <t:%d:R>", freshTime.Unix())
	if !strings.Contains(gotFresh, wantFresh) {
		t.Errorf("fresh snapshot missing %q:\n%s", wantFresh, gotFresh)
	}
	if strings.Contains(gotFresh, "VTT sync stale") {
		t.Errorf("fresh snapshot must not show stale warning:\n%s", gotFresh)
	}

	// Exact threshold boundary (10m) is still fresh (<= 10m).
	boundaryTime := now.Add(-vttSyncStaleThreshold)
	boundarySnap := &vtt.SheetSnapshot{
		Name:     "Valeros",
		Meters:   map[string]int64{"hp": 40, "hp_max": 40},
		SyncedAt: boundaryTime,
	}
	gotBoundary := formatProjectedSheetStatusAt(vtt.ProjectSnapshot(boundarySnap, nil), nil, nil, now)
	if strings.Contains(gotBoundary, "VTT sync stale") {
		t.Errorf("exact 10m boundary must still be fresh:\n%s", gotBoundary)
	}

	// Strictly older than 10m renders the stale warning badge.
	staleTime := now.Add(-vttSyncStaleThreshold - time.Second)
	staleSnap := &vtt.SheetSnapshot{
		Name:     "Valeros",
		Meters:   map[string]int64{"hp": 40, "hp_max": 40},
		SyncedAt: staleTime,
	}
	gotStale := formatProjectedSheetStatusAt(vtt.ProjectSnapshot(staleSnap, nil), nil, nil, now)
	wantStale := fmt.Sprintf("⚠️ VTT sync stale · last synced <t:%d:R>", staleTime.Unix())
	if !strings.Contains(gotStale, wantStale) {
		t.Errorf("stale snapshot missing %q:\n%s", wantStale, gotStale)
	}
}
