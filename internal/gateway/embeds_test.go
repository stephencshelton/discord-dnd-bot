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
	if len(lines) != 3 {
		t.Fatalf("formatCompactSheetStatus expected 3 lines, got %d:\n%s", len(lines), got)
	}
	for _, want := range []string{
		"❤️ hp **28/32**",
		"resolve **3**",
		"💰 120 gp, 5 sp",
		"⏳ Downtime Actions: **2/3**",
		"⚠️ Statuses: fatigued, blessed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("formatCompactSheetStatus missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(lines[0], "❤️ hp **28/32**") {
		t.Errorf("line 1 should hold vitals/meters, got %q", lines[0])
	}
	if !strings.Contains(lines[1], "💰 120 gp, 5 sp") || !strings.Contains(lines[1], "⏳ Downtime Actions: **2/3**") {
		t.Errorf("line 2 should hold economy and downtime, got %q", lines[1])
	}
	if lines[2] != "⚠️ Statuses: fatigued, blessed" {
		t.Errorf("line 3 = %q, want %q", lines[2], "⚠️ Statuses: fatigued, blessed")
	}
	if strings.Contains(got, "hp_max") {
		t.Errorf("formatCompactSheetStatus should pair hp_max with hp, not emit separately:\n%s", got)
	}
	if strings.Contains(got, "0 cp") {
		t.Errorf("formatCompactSheetStatus should omit zero cp when non-zero currencies exist:\n%s", got)
	}

	// Empty lines (e.g. no statuses) are omitted rather than producing blank lines.
	noStatuses := formatCompactSheetStatus(&vtt.SheetSnapshot{
		Name:   "Lyra",
		Meters: map[string]int64{"hp": 10, "hp_max": 10},
	}, meter, budget)
	if strings.Count(noStatuses, "\n") != 1 {
		t.Errorf("expected 2 lines when statuses empty, got:\n%s", noStatuses)
	}

	// Downtime budget without a synced VTT snapshot renders the budget line plus
	// a subtle unsynced-sheet fallback note.
	onlyBudget := formatCompactSheetStatus(nil, nil, budget)
	wantOnlyBudget := "⏳ Downtime Actions: **0/3**\n_(No VTT sheet synced yet)_"
	if onlyBudget != wantOnlyBudget {
		t.Errorf("onlyBudget = %q, want %q", onlyBudget, wantOnlyBudget)
	}
}
