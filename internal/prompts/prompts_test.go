package prompts

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSessionNotesUser(t *testing.T) {
	got := SessionNotesUser("Rise of the Runelords", "Pathfinder", "goblins attack",
		"Monday, 1 January 2024 19:00 UTC", []string{"Alice", "Bob"},
		[]string{"Kessa — Lv 3 Elf Rogue, played by Alice"}, []string{"[npc] Ameiko — innkeeper"}, "we fought goblins")

	for _, want := range []string{
		"Campaign: Rise of the Runelords",
		"Game system: Pathfinder",
		"Premise: goblins attack",
		"Session date: Monday, 1 January 2024 19:00 UTC",
		"Participants (Discord voice call): Alice, Bob",
		"Player characters (correct spellings):\n- Kessa — Lv 3 Elf Rogue, played by Alice",
		"Known people, places and factions (correct spellings):\n- [npc] Ameiko — innkeeper",
		"## Recap",
		"## Key Events",
		"## Open Threads / Cliffhangers",
		"<<<TRANSCRIPT",
		"we fought goblins",
		"TRANSCRIPT>>>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestSessionNotesUserDefaults(t *testing.T) {
	got := SessionNotesUser("", "  ", "", "", nil, nil, nil, "transcript")
	if !strings.Contains(got, "Campaign: Untitled Campaign") {
		t.Errorf("expected default campaign name, got:\n%s", got)
	}
	if !strings.Contains(got, "Game system: unspecified") {
		t.Errorf("expected default system, got:\n%s", got)
	}
	if strings.Contains(got, "Premise:") {
		t.Errorf("empty premise should be omitted, got:\n%s", got)
	}
	if strings.Contains(got, "Session date:") {
		t.Errorf("empty session date should be omitted, got:\n%s", got)
	}
	if strings.Contains(got, "Participants") {
		t.Errorf("empty participants should be omitted, got:\n%s", got)
	}
	if strings.Contains(got, "correct spellings") {
		t.Errorf("empty rosters should be omitted, got:\n%s", got)
	}
}

// TestSessionNotesKeepMethod pins the two halves of the fix for notes that kept
// what happened but dropped how: the method rule in the system prompt, and the
// Highlight Reel section in the notes format. The heading is matched exactly
// because later features read the reel by it.
func TestSessionNotesKeepMethod(t *testing.T) {
	for _, want := range []string{
		"Keep how things happened, not only that they happened.",
		`"beat a goblin to death with its own arm"`,
		`never "defeated a goblin"`,
	} {
		if !strings.Contains(SessionNotesSystem, want) {
			t.Errorf("SessionNotesSystem missing method rule text %q", want)
		}
	}
	// The faithfulness rule still governs every section, the reel included.
	if !strings.Contains(SessionNotesSystem, "never invent major events") {
		t.Error("SessionNotesSystem lost its no-invention rule")
	}

	got := SessionNotesUser("C", "S", "", "", nil, nil, nil, "Ludo: I rip off its arm")
	reel := strings.Index(got, "\n## Highlight Reel (")
	if reel < 0 {
		t.Fatalf("notes format missing the \"## Highlight Reel\" heading:\n%s", got)
	}
	line := got[reel+1:]
	line = line[:strings.Index(line, "\n")]
	for _, want := range []string{"3-4", "150 chars", "word-for-word quote", "what made the table react", "only moments in the transcript", "omit if none"} {
		if !strings.Contains(line, want) {
			t.Errorf("Highlight Reel line missing %q: %q", want, line)
		}
	}
	// It is one of the listed sections, so it sits before the transcript fence.
	if fence := strings.Index(got, "<<<TRANSCRIPT"); fence < reel {
		t.Errorf("Highlight Reel should be listed before the transcript:\n%s", got)
	}
	if strings.Count(got, "## Highlight Reel") != 1 {
		t.Errorf("Highlight Reel heading should appear once:\n%s", got)
	}
}

// TestSessionNotesPerSpeakerOOCAndCommitments pins the quality rules that keep
// session notes unified and actionable: per-speaker track explanation (so the
// model does not summarize speaker-by-speaker), explicit OOC table-talk filter,
// commitments/deadlines cue under Open Threads, and literal ## Highlight Reel.
func TestSessionNotesPerSpeakerOOCAndCommitments(t *testing.T) {
	lowSys := strings.ToLower(SessionNotesSystem)
	for _, want := range []string{
		"=== speakername ===",
		"separate per-speaker audio tracks",
		"unified chronological timeline",
		"speaker-by-speaker",
		"ooc",
		"rules lookups",
		"dice-mechanics",
		"real-life personal details",
	} {
		if !strings.Contains(lowSys, want) {
			t.Errorf("SessionNotesSystem missing %q", want)
		}
	}

	got := SessionNotesUser("C", "S", "", "", nil, nil, nil, "=== Alice ===\nWe promised the guild.")
	lowUser := strings.ToLower(got)
	for _, want := range []string{"promises", "debts", "grudges", "deadlines"} {
		if !strings.Contains(lowUser, want) {
			t.Errorf("SessionNotesUser missing %q in Open Threads guidance:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "## Highlight Reel") {
		t.Errorf("SessionNotesUser missing literal ## Highlight Reel heading:\n%s", got)
	}
}

// TestCriticSystemKeepsCommitmentsAndDeadlines ensures the critic prompt
// explicitly preserves promises, debts, grudges, faction attitude shifts, and
// in-world deadlines instead of discarding them as trivia.
func TestCriticSystemKeepsCommitmentsAndDeadlines(t *testing.T) {
	low := strings.ToLower(CriticSystem)
	for _, want := range []string{"promises", "debts", "grudges", "faction attitude shifts", "deadlines"} {
		if !strings.Contains(low, want) {
			t.Errorf("CriticSystem missing %q under Keep:", want)
		}
	}
}

// TestSessionNotesSystemCorrectsNames pins the rule that makes the roster
// useful: without it the model treats the list as background and keeps the
// transcript's misheard spellings ("Brock" for Throk).
func TestSessionNotesSystemCorrectsNames(t *testing.T) {
	if !strings.Contains(SessionNotesSystem, "played by") {
		t.Error("SessionNotesSystem must map speaker labels to characters")
	}
}

// TestRecordReadersCorrectNames is the inventory guard: every prompt that reads
// session notes or transcripts must carry the name rule, or that command keeps
// repeating misheard names from old records. A new record-reading prompt
// belongs in this table.
func TestRecordReadersCorrectNames(t *testing.T) {
	for name, sys := range map[string]string{
		"SessionNotesSystem":    SessionNotesSystem,
		"RecapSystem":           RecapSystem,
		"AskSystem":             AskSystem,
		"PrepSystem":            PrepSystem,
		"StateExtractionSystem": StateExtractionSystem,
	} {
		if !strings.Contains(sys, nameRule) {
			t.Errorf("%s is missing the name-correction rule", name)
		}
	}
	// Where the roster is reference rather than content, it must not become a
	// list of names to mention.
	for name, sys := range map[string]string{"RecapSystem": RecapSystem, "AskSystem": AskSystem} {
		if !strings.Contains(sys, rosterSpellingOnly) {
			t.Errorf("%s should limit the roster to spelling", name)
		}
	}
	if !strings.Contains(LoreSystem, "exact spellings") {
		t.Error("LoreSystem should keep worldbuilding consistent with listed names")
	}
}

// TestUserPromptsRenderRoster checks the lists the name rule refers to actually
// reach each record-reading prompt that is handed them.
func TestUserPromptsRenderRoster(t *testing.T) {
	pcs := []string{"Throk Bloodrend — Lv 15 Orc Barbarian"}
	ents := []string{"[npc] Zoldanox — fungus dragon"}
	for name, got := range map[string]string{
		"RecapUser": RecapUser("Spore Wars", []string{"Brock hit the dragon"}, pcs, ents, nil),
		"AskUser":   AskUser("Spore Wars", "What did Throk do?", []string{"[Session record] Brock hit it"}, pcs, ents),
		"LoreUser":  LoreUser("Spore Wars", "PF2e", "", "Describe Zoldanox's lair", pcs, ents),
	} {
		for _, want := range []string{
			"Player characters (correct spellings):\n- Throk Bloodrend — Lv 15 Orc Barbarian",
			"Known people, places and factions (correct spellings):\n- [npc] Zoldanox — fungus dragon",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s missing %q in:\n%s", name, want, got)
			}
		}
	}
}

// TestTranscriptionVocabulary covers the Whisper spelling hint: order kept,
// duplicates dropped case-insensitively, blanks skipped, empty input sends no
// prompt at all.
func TestTranscriptionVocabulary(t *testing.T) {
	got := TranscriptionVocabulary([]string{"Throk Bloodrend", " Chak ", "", "chak", "Zoldanox"})
	if want := "Throk Bloodrend, Chak, Zoldanox."; got != want {
		t.Errorf("TranscriptionVocabulary = %q, want %q", got, want)
	}
	if got := TranscriptionVocabulary(nil); got != "" {
		t.Errorf("empty input = %q, want no prompt", got)
	}
}

// TestTranscriptionVocabularyBound protects the PC names at the front of the
// hint: faster-whisper keeps only the TAIL of an over-long prompt, so the list
// must fit the window itself, dropping whole names from the end.
func TestTranscriptionVocabularyBound(t *testing.T) {
	names := []string{"Throk Bloodrend"}
	for i := 0; i < 200; i++ {
		names = append(names, fmt.Sprintf("Npcname%03d", i))
	}
	got := TranscriptionVocabulary(names)
	if n := utf8.RuneCountInString(got); n > transcriptionVocabMaxRunes {
		t.Errorf("vocabulary is %d runes, bound is %d", n, transcriptionVocabMaxRunes)
	}
	if !strings.HasPrefix(got, "Throk Bloodrend, ") || !strings.HasSuffix(got, ".") {
		t.Errorf("vocabulary = %q", got)
	}
	for _, part := range strings.Split(strings.TrimSuffix(got, "."), ", ") {
		if part != "Throk Bloodrend" && len(part) != len("Npcname000") {
			t.Errorf("name was cut mid-word: %q", part)
		}
	}
}

func TestLoreUser(t *testing.T) {
	got := LoreUser("Waterdeep", "5e", "heist in progress", "Who guards the vault?", nil, nil)
	want := "Campaign: Waterdeep | System: 5e | Premise: heist in progress\n\nRequest: Who guards the vault?"
	if got != want {
		t.Errorf("LoreUser = %q, want %q", got, want)
	}
}

func TestLoreUserDefaultsAndNoPremise(t *testing.T) {
	got := LoreUser("", "", "", "Anything?", nil, nil)
	if strings.Contains(got, "Premise:") {
		t.Errorf("empty premise should be omitted, got %q", got)
	}
	if !strings.Contains(got, "Campaign: Untitled | System: unspecified") {
		t.Errorf("expected defaults, got %q", got)
	}
}

func TestRecapUser(t *testing.T) {
	got := RecapUser("Descent", []string{"first note", "second note"}, nil, nil, []string{"Crafted blade: Grog forged a sword."})
	if !strings.Contains(got, "next session of Descent") {
		t.Errorf("missing campaign name, got:\n%s", got)
	}
	if !strings.Contains(got, "--- Session 1 ---\nfirst note") {
		t.Errorf("missing session 1, got:\n%s", got)
	}
	if !strings.Contains(got, "--- Session 2 ---\nsecond note") {
		t.Errorf("missing session 2, got:\n%s", got)
	}
	if !strings.Contains(got, "Crafted blade: Grog forged a sword.") {
		t.Errorf("missing ledger entry, got:\n%s", got)
	}
}

func TestRecapUserDefaultName(t *testing.T) {
	got := RecapUser("", nil, nil, nil, nil)
	if !strings.Contains(got, "next session of our campaign") {
		t.Errorf("expected default campaign name, got:\n%s", got)
	}
}

// TestRecapSystemForbidsInvention protects the rule that /recap restates the
// record rather than extending it. /recap once ran under LoreSystem, which
// instructs the model to invent NPCs, locations and plot hooks; its output is
// read aloud at the table as the canonical account of last session, so anything
// invented there becomes campaign fact (AGENTS.md §8).
func TestRecapSystemForbidsInvention(t *testing.T) {
	sys := strings.ToLower(RecapSystem)
	for _, want := range []string{
		"only from the session notes",
		"never invent",
		"say less", // thin notes produce less, not filler
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("recap system prompt missing grounding rule mentioning %q", want)
		}
	}
}

// TestRecapSystemDemandsDetailNotProse is the regression test for a recap that
// was grounded but useless: told only not to invent, while still cast as a
// "storyteller" free to "dramatize the telling", the model returned atmosphere
// with almost nothing a player could act on. The prompt must ask for concrete
// recall and must not re-acquire the flourish vocabulary that caused this.
func TestRecapSystemDemandsDetailNotProse(t *testing.T) {
	sys := strings.ToLower(RecapSystem)

	// It must positively ask for the things a player needs to act on.
	for _, want := range []string{
		"recall, not storytelling",
		"unresolved",
		"name names",
		"specifics",
		"bullets",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("recap system prompt should demand concrete detail, missing %q", want)
		}
	}

	// And it must not invite the narration that made the output unusable. These
	// words may appear only as part of an explicit prohibition.
	for _, banned := range []string{"dramatize", "storyteller,", "evocative", "in-genre"} {
		if strings.Contains(sys, banned) {
			t.Errorf("recap system prompt re-acquired flourish instruction %q", banned)
		}
	}
	for _, mustForbid := range []string{"no dramatic narration", "skip scene-setting"} {
		if !strings.Contains(sys, mustForbid) {
			t.Errorf("recap system prompt should explicitly forbid prose, missing %q", mustForbid)
		}
	}
}

// TestRecapLengthBoundStatedOnce guards against the conflicting-instruction bug
// this replaced: LoreSystem said "under 250 words" while RecapUser said "max 150
// words", so the model was handed two different limits in one request. The bound
// belongs in the system prompt only, and it is tight on purpose — a small budget
// is what forces the model to spend it on facts rather than framing.
func TestRecapLengthBoundStatedOnce(t *testing.T) {
	if !strings.Contains(RecapSystem, "120 words") {
		t.Error("RecapSystem should carry the length bound")
	}
	if strings.Contains(RecapUser("Descent", []string{"a note"}, nil, nil, nil), "words") {
		t.Error("RecapUser should not restate a word limit; it belongs in RecapSystem")
	}
}

// TestRecapUserStaysNeutral pins the other half of the fix: the user prompt used
// to ask for a "dramatic" recap, which pulled the output back toward prose even
// after the system prompt was tightened. Framing belongs in RecapSystem.
func TestRecapUserStaysNeutral(t *testing.T) {
	got := strings.ToLower(RecapUser("Descent", []string{"a note"}, nil, nil, nil))
	for _, banned := range []string{"dramatic", "previously, on"} {
		if strings.Contains(got, banned) {
			t.Errorf("RecapUser should not carry narrative framing, found %q in:\n%s", banned, got)
		}
	}
}

func TestArtPromptStyleSwitch(t *testing.T) {
	cases := []struct {
		name       string
		system     string
		scene      string
		wantStyle  string
		otherStyle string
	}{
		{"fantasy default", "D&D 5e", "a dragon", "digital fantasy illustration", "cyberpunk"},
		{"cyberpunk", "Cyberpunk RED", "a street", "neon cyberpunk concept art", "digital fantasy illustration"},
		{"shadowrun", "Shadowrun 6e", "a bar", "neon cyberpunk concept art", "digital fantasy illustration"},
		{"case insensitive", "CYBERPUNK", "x", "neon cyberpunk concept art", "digital fantasy illustration"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ArtPrompt(c.system, c.scene)
			if !strings.Contains(got, c.scene) {
				t.Errorf("prompt missing scene %q: %s", c.scene, got)
			}
			if !strings.Contains(got, c.wantStyle) {
				t.Errorf("prompt missing style %q: %s", c.wantStyle, got)
			}
			if strings.Contains(got, c.otherStyle) {
				t.Errorf("prompt should not contain style %q: %s", c.otherStyle, got)
			}
			if !strings.Contains(got, "No text or watermarks") {
				t.Errorf("prompt missing watermark guard: %s", got)
			}
		})
	}
}

func TestNonEmpty(t *testing.T) {
	if got := nonEmpty("value", "fallback"); got != "value" {
		t.Errorf("nonEmpty(value) = %q, want value", got)
	}
	if got := nonEmpty("   ", "fallback"); got != "fallback" {
		t.Errorf("nonEmpty(blank) = %q, want fallback", got)
	}
	if got := nonEmpty("", "fallback"); got != "fallback" {
		t.Errorf("nonEmpty(empty) = %q, want fallback", got)
	}
}

// TestApplyTuningIdentityAndSubordinateFraming protects two invariants:
// (1) empty or whitespace-only tuning leaves the base system prompt byte-for-byte
// unchanged so existing campaigns see zero drift, and (2) populated tuning is
// appended strictly under the subordinate framing clause.
func TestApplyTuningIdentityAndSubordinateFraming(t *testing.T) {
	if got := ApplyTuning(SessionNotesSystem, "", ""); got != SessionNotesSystem {
		t.Errorf("empty tuning mutated baseSystem")
	}
	if got := ApplyTuning(SessionNotesSystem, "   \t\n ", "  "); got != SessionNotesSystem {
		t.Errorf("whitespace-only tuning mutated baseSystem")
	}

	voiceOnly := ApplyTuning(LoreSystem, "Dry noir voice.", "")
	if !strings.HasPrefix(voiceOnly, LoreSystem+"\n\n") {
		t.Errorf("voiceOnly should preserve LoreSystem prefix")
	}
	if !strings.Contains(voiceOnly, promptTuningHeader) || !strings.Contains(voiceOnly, "- Voice/style: Dry noir voice.") {
		t.Errorf("voiceOnly missing header or voice line:\n%s", voiceOnly)
	}
	if strings.Contains(voiceOnly, "- Surface focus:") {
		t.Errorf("voiceOnly should not include Surface focus line:\n%s", voiceOnly)
	}

	focusOnly := ApplyTuning(PrepSystem, "", "Highlight faction deadlines.")
	if !strings.Contains(focusOnly, promptTuningHeader) || !strings.Contains(focusOnly, "- Surface focus: Highlight faction deadlines.") {
		t.Errorf("focusOnly missing header or focus line:\n%s", focusOnly)
	}
	if strings.Contains(focusOnly, "- Voice/style:") {
		t.Errorf("focusOnly should not include Voice/style line:\n%s", focusOnly)
	}

	both := ApplyTuning(SessionNotesSystem, "Crisp chronicle.", "Track ship repairs.")
	if !strings.Contains(both, "- Voice/style: Crisp chronicle.") || !strings.Contains(both, "- Surface focus: Track ship repairs.") {
		t.Errorf("both missing expected lines:\n%s", both)
	}
}

// TestArtPromptWithStyle verifies custom art_style overrides the built-in
// system-based style branch, while empty or whitespace art_style falls back
// byte-for-byte to ArtPrompt.
func TestArtPromptWithStyle(t *testing.T) {
	if got, want := ArtPromptWithStyle("D&D 5e", "a tavern", ""), ArtPrompt("D&D 5e", "a tavern"); got != want {
		t.Errorf("empty artStyle fallback = %q, want %q", got, want)
	}
	if got, want := ArtPromptWithStyle("Cyberpunk RED", "an alley", "   "), ArtPrompt("Cyberpunk RED", "an alley"); got != want {
		t.Errorf("blank artStyle fallback = %q, want %q", got, want)
	}

	custom := ArtPromptWithStyle("Cyberpunk RED", "an alley", "watercolor storybook, warm pastels")
	if !strings.Contains(custom, "an alley. Style: watercolor storybook, warm pastels. No text or watermarks.") {
		t.Errorf("custom artStyle prompt = %q", custom)
	}
	if strings.Contains(custom, "neon cyberpunk") {
		t.Errorf("custom artStyle should override default cyberpunk hint: %q", custom)
	}
}

// TestArtPromptWithContext verifies that empty/unusable subjects leave
// ArtPromptWithStyle output byte-for-byte unchanged, while populated subjects
// render a clean visual reference section bounded by MaxArtContextSubjects,
// MaxArtSubjectDescRunes, and MaxArtContextTotalRunes.
func TestArtPromptWithContext(t *testing.T) {
	base := ArtPromptWithStyle("D&D 5e", "a quiet tavern", "oil painting")
	if got := ArtPromptWithContext("D&D 5e", "a quiet tavern", "oil painting", nil); got != base {
		t.Errorf("nil subjects altered base prompt:\ngot:  %q\nwant: %q", got, base)
	}
	if got := ArtPromptWithContext("D&D 5e", "a quiet tavern", "oil painting", []ArtSubjectReference{
		{Name: "   ", Kind: "npc", Description: "ignored"},
		{Name: "Nameless", Kind: "npc", Description: "   "},
	}); got != base {
		t.Errorf("unusable subjects altered base prompt:\ngot:  %q\nwant: %q", got, base)
	}

	got := ArtPromptWithContext("D&D 5e", "Odette interviews Kessa", "", []ArtSubjectReference{
		{Name: "Odette", Kind: "persona", Description: "Tall brass automaton\nwith amber lenses."},
		{Name: "Kessa", Kind: "player character", Description: "Elf Rogue — silver-streaked hair and dark cloak."},
	})
	if !strings.HasPrefix(got, ArtPromptWithStyle("D&D 5e", "Odette interviews Kessa", "")+"\n\nVisual reference for named subjects:\n") {
		t.Fatalf("unexpected header/prefix:\n%s", got)
	}
	for _, want := range []string{
		"- Odette (persona): Tall brass automaton with amber lenses.",
		"- Kessa (player character): Elf Rogue — silver-streaked hair and dark cloak.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing line %q in:\n%s", want, got)
		}
	}

	// Enforce MaxArtContextSubjects and MaxArtSubjectDescRunes.
	var many []ArtSubjectReference
	longDesc := strings.Repeat("a", MaxArtSubjectDescRunes+80)
	for i := 0; i < MaxArtContextSubjects+3; i++ {
		many = append(many, ArtSubjectReference{
			Name:        fmt.Sprintf("Subject%02d", i),
			Kind:        "npc",
			Description: longDesc,
		})
	}
	bounded := ArtPromptWithContext("D&D 5e", "ensemble scene", "", many)
	idx := strings.Index(bounded, "Visual reference for named subjects:")
	if idx < 0 {
		t.Fatalf("missing visual reference block:\n%s", bounded)
	}
	block := bounded[idx:]
	if n := utf8.RuneCountInString(block); n > MaxArtContextTotalRunes {
		t.Errorf("visual reference block is %d runes, want <= %d", n, MaxArtContextTotalRunes)
	}
	lines := strings.Split(block, "\n")
	if count := len(lines) - 1; count > MaxArtContextSubjects {
		t.Errorf("included %d subjects, want <= %d", count, MaxArtContextSubjects)
	}
	for _, line := range lines[1:] {
		colon := strings.Index(line, ": ")
		if colon < 0 {
			t.Fatalf("malformed subject line: %q", line)
		}
		desc := line[colon+2:]
		if n := utf8.RuneCountInString(desc); n > MaxArtSubjectDescRunes {
			t.Errorf("subject desc is %d runes, want <= %d: %q", n, MaxArtSubjectDescRunes, desc)
		}
		if !strings.HasSuffix(desc, "…") {
			t.Errorf("expected truncated desc to end with ellipsis: %q", desc)
		}
	}

	// Enforce MaxArtContextTotalRunes stops cleanly before overflow even when
	// subject count is still under MaxArtContextSubjects.
	wideSubjects := make([]ArtSubjectReference, MaxArtContextSubjects)
	for i := range wideSubjects {
		wideSubjects[i] = ArtSubjectReference{
			Name:        fmt.Sprintf("VeryLongCanonicalSubjectName%02d", i),
			Kind:        "world entity",
			Description: strings.Repeat("w", MaxArtSubjectDescRunes),
		}
	}
	wideOut := ArtPromptWithContext("D&D 5e", "wide scene", "", wideSubjects)
	wideBlock := wideOut[strings.Index(wideOut, "Visual reference for named subjects:"):]
	if n := utf8.RuneCountInString(wideBlock); n > MaxArtContextTotalRunes {
		t.Errorf("wide visual reference block is %d runes, want <= %d", n, MaxArtContextTotalRunes)
	}
	// With 6 * (~390) > 2000, the 6th subject must have been dropped cleanly.
	if strings.Contains(wideBlock, "VeryLongCanonicalSubjectName05") {
		t.Errorf("expected last subject to be dropped by total rune cap:\n%s", wideBlock)
	}
}
