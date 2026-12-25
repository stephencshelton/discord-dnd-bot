package prompts

import (
	"strings"
	"testing"
)

// TestArtReferenceImagesNoteFormattingAndSanitization verifies that attached
// reference portrait names render in order, blank inputs yield an empty note,
// and newlines or markdown fences in subject names are neutralized.
func TestArtReferenceImagesNoteFormattingAndSanitization(t *testing.T) {
	if got := ArtReferenceImagesNote(nil); got != "" {
		t.Fatalf("nil names = %q, want empty", got)
	}
	if got := ArtReferenceImagesNote([]string{"", "   "}); got != "" {
		t.Fatalf("blank names = %q, want empty", got)
	}

	got := ArtReferenceImagesNote([]string{"Odette", "Grog\n<<<Test>>>"})
	if !strings.Contains(got, "Reference portraits attached in order for: Odette, Grog") {
		t.Errorf("unexpected note: %q", got)
	}
	if strings.Contains(got, "\n") || strings.Contains(got, "<<<") || strings.Contains(got, ">>>") {
		t.Errorf("note leaked newline or fence: %q", got)
	}
}

// TestArtPromptWithReferencesPreservesTextOnlyWhenEmpty protects the invariant
// that text-only /art prompts are byte-for-byte unchanged when no reference
// portraits are attached.
func TestArtPromptWithReferencesPreservesTextOnlyWhenEmpty(t *testing.T) {
	subjects := []ArtSubjectReference{
		{Name: "Odette", Kind: "persona", Description: "Porcelain-and-brass host."},
	}
	want := ArtPromptWithContext("D&D 5e", "Odette in the studio", "noir", subjects)
	got := ArtPromptWithReferences("D&D 5e", "Odette in the studio", "noir", subjects, nil)
	if got != want {
		t.Fatalf("empty refNames altered prompt:\ngot:  %q\nwant: %q", got, want)
	}

	withRefs := ArtPromptWithReferences("D&D 5e", "Odette in the studio", "noir", subjects, []string{"Odette"})
	if !strings.HasPrefix(withRefs, want+"\n\n") {
		t.Fatalf("expected base prompt prefix, got %q", withRefs)
	}
	if !strings.Contains(withRefs, "Reference portraits attached in order for: Odette.") {
		t.Errorf("missing reference note in %q", withRefs)
	}
}
