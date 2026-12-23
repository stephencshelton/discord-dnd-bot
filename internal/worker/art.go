package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
)

const (
	// minArtSubjectNameRunes is the shortest subject name or key allowed to
	// match an /art prompt. Shorter tokens like "ai" or "an" collide with common
	// English words and would inject unrelated campaign context.
	minArtSubjectNameRunes = 3

	// shortEntityDescRunes is the rune threshold below which compact visual
	// metadata fields are appended to a matched world entity's description so
	// terse records still give the image model concrete visual cues.
	shortEntityDescRunes = 120

	// guestOnEventPrefix is the common invite-event phrasing ("Guest on <Show>")
	// whose trailing venue/show name players naturally type in /art prompts.
	guestOnEventPrefix = "guest on "
)

// visualEntityMetadataKeys lists structured world-entity metadata keys that
// carry visual or scene-setting cues, ordered most-visual first so compact
// supplements stay deterministic.
var visualEntityMetadataKeys = []string{
	"appearance",
	"visual",
	"look",
	"features",
	"outfit",
	"style",
	"species",
	"race",
	"ancestry",
	"role",
	"region",
	"location",
}

// imageFetchClient bounds how long we wait on a provider-hosted image URL so a
// slow host can't tie up a worker slot for the whole job budget.
var imageFetchClient = &http.Client{Timeout: 30 * time.Second}

// handleGenerateArt generates scene art via LiteLLM and posts it back to the
// requesting channel. LiteLLM may return either a hosted URL or inline base64;
// we handle both and always upload the bytes to Discord so the image persists.
func (w *Worker) handleGenerateArt(ctx context.Context, raw json.RawMessage) error {
	p, err := unmarshal[queue.GenerateArtPayload](raw)
	if err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}

	// Enrich the prompt with campaign-appropriate style and matched visual
	// references best-effort: any lookup or pack error logs a warning and falls
	// back rather than failing /art.
	log := logging.FromContext(ctx, w.log)
	system := ""
	artStyle := ""
	var subjects []prompts.ArtSubjectReference
	if camp, cerr := w.store.GetActiveCampaign(ctx, p.GuildID); cerr != nil {
		log.Warn("load active campaign for art context", "guild", p.GuildID, "err", cerr)
	} else if camp != nil {
		system = camp.System
		artStyle, subjects = loadArtCampaignContext(ctx, w.store, camp, p.Prompt, log)
	}
	fullPrompt := prompts.ArtPromptWithContext(system, p.Prompt, artStyle, subjects)

	url, b64, err := w.ai.GenerateImage(ctx, w.cfg.LiteLLM.ImageModel, fullPrompt, "1024x1024")
	if err != nil {
		metrics.AIRequests.WithLabelValues("image", "error").Inc()
		w.notify(p.GuildID, p.ChannelID, "🎨 Art generation failed. Please try again later.")
		return fmt.Errorf("generate image: %w", err)
	}
	metrics.AIRequests.WithLabelValues("image", "ok").Inc()

	imgBytes, err := w.resolveImageBytes(ctx, url, b64)
	if err != nil {
		w.notify(p.GuildID, p.ChannelID, "🎨 The art was generated but I couldn't retrieve it.")
		return fmt.Errorf("resolve image: %w", err)
	}

	// Store a copy in object storage for durability, keyed by time.
	key := fmt.Sprintf("art/%s/%d.png", p.GuildID, time.Now().UnixNano())
	if _, serr := w.storage.Put(ctx, key, "image/png", bytes.NewReader(imgBytes)); serr != nil {
		w.log.Warn("persist art to storage failed", "err", serr)
	}

	caption := fmt.Sprintf("🎨 Art for <@%s>: %s", p.UserID, truncate(p.Prompt, 180))
	if err := w.sendMessage(p.ChannelID, discord.MessageCreate{
		Content: caption,
		Files:   []*discord.File{discord.NewFile("scene.png", "", bytes.NewReader(imgBytes))},
	}); err != nil {
		return fmt.Errorf("post art: %w", err)
	}
	return nil
}

// resolveImageBytes returns the raw image bytes from either a base64 payload or
// by fetching the hosted URL.
func (w *Worker) resolveImageBytes(ctx context.Context, url, b64 string) ([]byte, error) {
	if b64 != "" {
		return base64.StdEncoding.DecodeString(b64)
	}
	if url == "" {
		return nil, fmt.Errorf("no image url or data returned")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := imageFetchClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("fetch image: status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 25<<20)) // cap at 25 MiB
}

// truncate shortens s to at most n runes, adding an ellipsis if trimmed.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// loadArtCampaignContext loads the campaign pack, player characters, and world
// entities best-effort for /art prompt enrichment. Any parse or database error
// logs a warning and degrades gracefully so /art never fails because of a
// context lookup.
func loadArtCampaignContext(ctx context.Context, store rosterStore, camp *db.Campaign, prompt string, log *slog.Logger) (string, []prompts.ArtSubjectReference) {
	if camp == nil {
		return "", nil
	}
	var pack *campaignpack.Pack
	artStyle := ""
	if parsed, err := campaignpack.Parse(camp.Config); err != nil {
		if log != nil {
			log.Warn("parse campaign pack for art context; using defaults", "campaign", camp.ID, "err", err)
		}
	} else {
		pack = parsed
		if pack.Prompts != nil {
			artStyle = pack.Prompts.ArtStyle
		}
	}

	var pcs []db.PlayerCharacter
	var entities []db.WorldEntity
	if store != nil {
		var err error
		pcs, err = store.ListPCs(ctx, camp.ID)
		if err != nil && log != nil {
			log.Warn("load player characters for art context", "campaign", camp.ID, "err", err)
		}
		entities, err = store.ListAllWorldEntities(ctx, camp.ID)
		if err != nil && log != nil {
			log.Warn("load world entities for art context", "campaign", camp.ID, "err", err)
		}
	}

	return artStyle, matchArtSubjects(prompt, pack, pcs, entities)
}

// matchArtSubjects deterministically matches named campaign subjects mentioned
// in prompt against the campaign pack's personas, player characters, world
// entities, and event venues — in that priority order, deduplicated by
// normalized name, with zero LLM calls.
func matchArtSubjects(prompt string, pack *campaignpack.Pack, pcs []db.PlayerCharacter, entities []db.WorldEntity) []prompts.ArtSubjectReference {
	promptLower := strings.ToLower(strings.TrimSpace(prompt))
	if promptLower == "" {
		return nil
	}

	seen := make(map[string]bool)
	var out []prompts.ArtSubjectReference

	// 1. Campaign pack personas (sorted by key for deterministic ordering).
	if pack != nil && len(pack.Personas) > 0 {
		keys := make([]string, 0, len(pack.Personas))
		for k := range pack.Personas {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, key := range keys {
			persona := pack.Personas[key]
			desc := strings.TrimSpace(persona.Appearance)
			if desc == "" {
				desc = strings.TrimSpace(persona.Style)
			}
			if desc == "" {
				continue
			}

			name := strings.TrimSpace(persona.Name)
			if name == "" {
				name = strings.TrimSpace(key)
			}
			norm := normalizeArtSubjectKey(name)
			if norm == "" || seen[norm] {
				continue
			}

			matched := promptMentions(promptLower, name)
			if !matched && normalizeArtSubjectKey(key) != norm {
				matched = promptMentions(promptLower, key)
			}
			if !matched {
				continue
			}

			seen[norm] = true
			out = append(out, prompts.ArtSubjectReference{
				Name:        name,
				Kind:        "persona",
				Description: desc,
			})
		}
	}

	// 2. Player characters (sorted by normalized name so output order does not
	// depend on database scan order).
	if len(pcs) > 0 {
		sortedPCs := make([]db.PlayerCharacter, len(pcs))
		copy(sortedPCs, pcs)
		sort.SliceStable(sortedPCs, func(i, j int) bool {
			return normalizeArtSubjectKey(sortedPCs[i].Name) < normalizeArtSubjectKey(sortedPCs[j].Name)
		})

		for _, pc := range sortedPCs {
			name := strings.TrimSpace(pc.Name)
			norm := normalizeArtSubjectKey(name)
			if norm == "" || seen[norm] || !promptMentions(promptLower, name) {
				continue
			}
			desc := formatPCVisualDesc(pc)
			if desc == "" {
				continue
			}
			seen[norm] = true
			out = append(out, prompts.ArtSubjectReference{
				Name:        name,
				Kind:        "player character",
				Description: desc,
			})
		}
	}

	// 3. World entities (sorted by normalized name, then kind for determinism).
	if len(entities) > 0 {
		sortedEnts := make([]db.WorldEntity, len(entities))
		copy(sortedEnts, entities)
		sort.SliceStable(sortedEnts, func(i, j int) bool {
			ni, nj := normalizeArtSubjectKey(sortedEnts[i].Name), normalizeArtSubjectKey(sortedEnts[j].Name)
			if ni != nj {
				return ni < nj
			}
			return sortedEnts[i].Kind < sortedEnts[j].Kind
		})

		for _, ent := range sortedEnts {
			name := strings.TrimSpace(ent.Name)
			norm := normalizeArtSubjectKey(name)
			if norm == "" || seen[norm] || !promptMentions(promptLower, name) {
				continue
			}
			desc := formatEntityVisualDesc(ent)
			if desc == "" {
				continue
			}
			kind := strings.TrimSpace(string(ent.Kind))
			if kind == "" {
				kind = "world entity"
			}
			seen[norm] = true
			out = append(out, prompts.ArtSubjectReference{
				Name:        name,
				Kind:        kind,
				Description: desc,
			})
		}
	}

	// 4. Campaign pack events/venues (sorted by key for deterministic ordering).
	if pack != nil && len(pack.Events) > 0 {
		keys := make([]string, 0, len(pack.Events))
		for k := range pack.Events {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, key := range keys {
			ev := pack.Events[key]
			desc := strings.TrimSpace(ev.Description)
			if desc == "" {
				continue
			}
			label := strings.TrimSpace(ev.Label)
			norm := normalizeArtSubjectKey(label)
			if norm == "" || seen[norm] {
				continue
			}
			matched := false
			for _, candidate := range eventMatchCandidates(label) {
				if promptMentions(promptLower, candidate) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			seen[norm] = true
			out = append(out, prompts.ArtSubjectReference{
				Name:        label,
				Kind:        "event",
				Description: desc,
			})
		}
	}

	return out
}

func normalizeArtSubjectKey(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// promptMentions reports whether promptLower (already lowercased) contains
// candidate as a whole token/phrase bounded by non-word runes (letters/digits),
// skipping candidates shorter than minArtSubjectNameRunes so short tokens like
// "ai" or "an" do not false-match common words.
func promptMentions(promptLower, candidate string) bool {
	needle := strings.ToLower(strings.TrimSpace(candidate))
	if utf8.RuneCountInString(needle) < minArtSubjectNameRunes {
		return false
	}
	offset := 0
	for offset <= len(promptLower)-len(needle) {
		idx := strings.Index(promptLower[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)

		leftOK := true
		if start > 0 {
			r, _ := utf8.DecodeLastRuneInString(promptLower[:start])
			leftOK = !isArtWordRune(r)
		}
		rightOK := true
		if end < len(promptLower) {
			r, _ := utf8.DecodeRuneInString(promptLower[end:])
			rightOK = !isArtWordRune(r)
		}
		if leftOK && rightOK {
			return true
		}

		// Advance past the first rune of this non-boundary occurrence so a later
		// valid boundary match (e.g. "cathedral and a cat") is still found.
		_, sz := utf8.DecodeRuneInString(promptLower[start:])
		offset = start + sz
	}
	return false
}

func isArtWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// formatPCVisualDesc formats a player character as "<Race> <Class> — <Notes>",
// omitting empty fields cleanly.
func formatPCVisualDesc(pc db.PlayerCharacter) string {
	var lineageParts []string
	if r := strings.TrimSpace(pc.Race); r != "" {
		lineageParts = append(lineageParts, r)
	}
	if c := strings.TrimSpace(pc.Class); c != "" {
		lineageParts = append(lineageParts, c)
	}
	lineage := strings.Join(lineageParts, " ")
	notes := strings.TrimSpace(pc.Notes)
	switch {
	case lineage != "" && notes != "":
		return lineage + " — " + notes
	case lineage != "":
		return lineage
	default:
		return notes
	}
}

// formatEntityVisualDesc returns a world entity's description, supplementing
// short descriptions with compact visual metadata fields when present.
func formatEntityVisualDesc(ent db.WorldEntity) string {
	desc := strings.TrimSpace(ent.Description)
	if utf8.RuneCountInString(desc) >= shortEntityDescRunes || len(ent.Metadata) == 0 {
		return desc
	}

	descLower := strings.ToLower(desc)
	var metaParts []string
	for _, key := range visualEntityMetadataKeys {
		raw, ok := ent.Metadata[key]
		if !ok || raw == nil {
			continue
		}
		val := strings.TrimSpace(fmt.Sprint(raw))
		if val == "" || strings.Contains(descLower, strings.ToLower(val)) {
			continue
		}
		metaParts = append(metaParts, fmt.Sprintf("%s: %s", key, val))
	}
	if len(metaParts) == 0 {
		return desc
	}
	meta := strings.Join(metaParts, "; ")
	if desc == "" {
		return meta
	}
	return desc + " (" + meta + ")"
}

// eventMatchCandidates returns the event label and, when phrased as
// "Guest on <Venue>", the distinctive trailing venue name so prompts mentioning
// either form match the event description.
func eventMatchCandidates(label string) []string {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil
	}
	candidates := []string{label}
	if strings.HasPrefix(strings.ToLower(label), guestOnEventPrefix) {
		if rest := strings.TrimSpace(label[len(guestOnEventPrefix):]); rest != "" {
			candidates = append(candidates, rest)
		}
	}
	return candidates
}
