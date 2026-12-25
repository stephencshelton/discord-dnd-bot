package prompts

import "strings"

// ArtReferenceImagesNote builds the concise instruction appended to an /art
// prompt when stored reference portraits are attached to a multimodal image
// edit request. Names are sanitized via cleanArtInlineText so newlines or
// markdown fences in subject names cannot disrupt prompt structure. Returns ""
// when names contains no usable entries so text-only prompts stay unchanged.
func ArtReferenceImagesNote(names []string) string {
	if len(names) == 0 {
		return ""
	}
	cleaned := make([]string, 0, len(names))
	for _, raw := range names {
		if n := cleanArtInlineText(raw); n != "" {
			cleaned = append(cleaned, n)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	return "Reference portraits attached in order for: " + strings.Join(cleaned, ", ") + ". Preserve their facial features, species, and visual design."
}

// ArtPromptWithReferences builds the /art prompt with matched campaign context
// and appends the ordered reference-portrait instruction when refNames is
// non-empty. When refNames has no usable entries, the output is byte-for-byte
// identical to ArtPromptWithContext.
func ArtPromptWithReferences(system, userPrompt, artStyle string, subjects []ArtSubjectReference, refNames []string) string {
	base := ArtPromptWithContext(system, userPrompt, artStyle, subjects)
	note := ArtReferenceImagesNote(refNames)
	if note == "" {
		return base
	}
	return base + "\n\n" + note
}
