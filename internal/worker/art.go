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
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/litellm"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/prompts"
	"github.com/stephencshelton/discord-dnd-bot/internal/queue"
	"github.com/stephencshelton/discord-dnd-bot/internal/storage"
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

	// maxArtReferencePortraits caps how many stored reference portraits are
	// attached to a single multimodal /v1/images/edits call so multipart
	// payload size and model multi-image input limits stay bounded.
	maxArtReferencePortraits = 3

	// artImageSize is the square output resolution requested for /art scenes.
	artImageSize = "1024x1024"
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

// artPortraitStore is the narrow slice of *db.Store needed to load stored
// reference portraits for /art jobs.
type artPortraitStore interface {
	ListReferencePortraits(ctx context.Context, campaignID uuid.UUID) ([]db.ReferencePortrait, error)
}

// artBlobReader is the narrow slice of *storage.Store needed to fetch portrait
// image bytes for multimodal /art generation.
type artBlobReader interface {
	Get(ctx context.Context, key string) ([]byte, error)
}

// artPortraitStoreOrNil avoids wrapping a nil *db.Store in a non-nil
// artPortraitStore interface (typed-nil panic guard).
func artPortraitStoreOrNil(s *db.Store) artPortraitStore {
	if s == nil {
		return nil
	}
	return s
}

// artBlobReaderOrNil avoids wrapping a nil *storage.Store in a non-nil
// artBlobReader interface (typed-nil panic guard).
func artBlobReaderOrNil(st *storage.Store) artBlobReader {
	if st == nil {
		return nil
	}
	return st
}

// artImageGenerator is the narrow slice of *litellm.Client used by /art so
// multimodal generation and automatic text-only fallback can be unit-tested
// without live HTTP endpoints.
type artImageGenerator interface {
	GenerateImage(ctx context.Context, model, prompt, size string) (url, b64 string, err error)
	GenerateImageWithReferences(ctx context.Context, model, prompt, size string, refs []litellm.ReferenceImage) ([]byte, error)
}

// artCampaignStore is the narrow slice of *db.Store needed to resolve the
// campaign context for a /art job, allowing pure-Go unit tests without Postgres.
type artCampaignStore interface {
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	GetActiveCampaign(ctx context.Context, guildID string) (*db.Campaign, error)
}

// resolveArtCampaign loads the campaign snapshotted in GenerateArtPayload.CampaignID
// when present, and only falls back to GetActiveCampaign for legacy queued
// payloads whose CampaignID is empty. If a snapshotted CampaignID cannot be
// parsed or loaded, it returns nil rather than silently leaking another
// campaign's style or portraits.
func resolveArtCampaign(ctx context.Context, st artCampaignStore, guildID, campaignID string, log *slog.Logger) *db.Campaign {
	if st == nil {
		return nil
	}
	if campaignID != "" {
		cid, err := uuid.Parse(campaignID)
		if err != nil {
			if log != nil {
				log.Warn("invalid snapshotted campaign_id in art payload", "guild", guildID, "campaign_id", campaignID, "err", err)
			}
			return nil
		}
		camp, err := st.GetCampaign(ctx, cid)
		if err != nil {
			if log != nil {
				log.Warn("load snapshotted campaign for art context", "guild", guildID, "campaign_id", campaignID, "err", err)
			}
			return nil
		}
		if camp == nil || camp.GuildID != guildID {
			if log != nil {
				log.Warn("snapshotted campaign guild mismatch in art payload",
					"guild", guildID, "campaign_id", campaignID)
			}
			return nil
		}
		return camp
	}
	camp, err := st.GetActiveCampaign(ctx, guildID)
	if err != nil {
		if log != nil {
			log.Warn("load active campaign for art context", "guild", guildID, "err", err)
		}
		return nil
	}
	return camp
}

// handleGenerateArt generates scene art via LiteLLM and posts it back to the
// requesting channel. LiteLLM may return either a hosted URL or inline base64;
// we handle both and always upload the bytes to Discord so the image persists.
func (w *Worker) handleGenerateArt(ctx context.Context, raw json.RawMessage) error {
	p, err := unmarshal[queue.GenerateArtPayload](raw)
	if err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}

	// Enrich the prompt with campaign-appropriate style, matched visual
	// references, and any stored reference portraits best-effort: any lookup or
	// pack error logs a warning and falls back rather than failing /art.
	log := logging.FromContext(ctx, w.log)
	system := ""
	artStyle := ""
	var subjects []prompts.ArtSubjectReference
	var refs []litellm.ReferenceImage
	var refNames []string
	var cs artCampaignStore
	if w.store != nil {
		cs = w.store
	}
	if camp := resolveArtCampaign(ctx, cs, p.GuildID, p.CampaignID, log); camp != nil {
		system = camp.System
		var rs rosterStore
		if w.store != nil {
			rs = w.store
		}
		artStyle, subjects = loadArtCampaignContext(ctx, rs, camp, p.Prompt, log)
		refs, refNames = loadArtReferenceImages(ctx, artPortraitStoreOrNil(w.store), artBlobReaderOrNil(w.storage), camp.ID, p.Prompt, subjects, log)
	}

	imgBytes, err := w.generateArtImage(ctx, w.ai, w.cfg.LiteLLM.ImageModel, system, p.Prompt, artStyle, subjects, refs, refNames, log)
	if err != nil {
		metrics.AIRequests.WithLabelValues("image", "error").Inc()
		w.notify(p.GuildID, p.ChannelID, "🎨 Art generation failed. Please try again later.")
		return fmt.Errorf("generate image: %w", err)
	}
	metrics.AIRequests.WithLabelValues("image", "ok").Inc()

	// Store a copy in object storage for durability, keyed by time.
	key := fmt.Sprintf("art/%s/%d.png", p.GuildID, time.Now().UnixNano())
	if _, serr := w.storage.Put(ctx, key, "image/png", bytes.NewReader(imgBytes)); serr != nil {
		w.log.Warn("persist art to storage failed", "err", serr)
	}

	var caption string
	if strings.TrimSpace(p.UserID) != "" {
		caption = fmt.Sprintf("🎨 Art for <@%s>: %s", p.UserID, truncate(p.Prompt, 180))
	} else {
		caption = fmt.Sprintf("🎨 Episode Title Card: %s", truncate(p.Prompt, 180))
	}
	if err := w.sendMessage(p.ChannelID, discord.MessageCreate{
		Content: caption,
		Files:   []*discord.File{discord.NewFile("scene.png", "", bytes.NewReader(imgBytes))},
	}); err != nil {
		return fmt.Errorf("post art: %w", err)
	}
	return nil
}

// generateArtImage runs multimodal /v1/images/edits when reference portraits
// were loaded, automatically falling back to text-only GenerateImage if the
// configured image route does not support multimodal edits or fails.
func (w *Worker) generateArtImage(
	ctx context.Context,
	ai artImageGenerator,
	model, system, userPrompt, artStyle string,
	subjects []prompts.ArtSubjectReference,
	refs []litellm.ReferenceImage,
	refNames []string,
	log *slog.Logger,
) ([]byte, error) {
	if len(refs) > 0 {
		refPrompt := prompts.ArtPromptWithReferences(system, userPrompt, artStyle, subjects, refNames)
		imgBytes, err := ai.GenerateImageWithReferences(ctx, model, refPrompt, artImageSize, refs)
		if err == nil && len(imgBytes) > 0 {
			return imgBytes, nil
		}
		if log != nil {
			log.Warn("multimodal art generation failed; falling back to text-only",
				"refs", len(refs), "err", err)
		}
	}

	textPrompt := prompts.ArtPromptWithContext(system, userPrompt, artStyle, subjects)
	imgURL, b64, err := ai.GenerateImage(ctx, model, textPrompt, artImageSize)
	if err != nil {
		return nil, err
	}
	return w.resolveImageBytes(ctx, imgURL, b64)
}

// loadArtReferenceImages loads stored reference portraits for campaign subjects
// matched by the /art prompt, fetches up to maxArtReferencePortraits blobs from
// object storage, and returns the image payloads together with their ordered
// subject names. All failures are best-effort warnings so /art never fails
// because a portrait could not be retrieved.
func loadArtReferenceImages(
	ctx context.Context,
	store artPortraitStore,
	blobs artBlobReader,
	campaignID uuid.UUID,
	prompt string,
	subjects []prompts.ArtSubjectReference,
	log *slog.Logger,
) ([]litellm.ReferenceImage, []string) {
	if store == nil || blobs == nil {
		return nil, nil
	}
	portraits, err := store.ListReferencePortraits(ctx, campaignID)
	if err != nil {
		if log != nil {
			log.Warn("load reference portraits for art context", "campaign", campaignID, "err", err)
		}
		return nil, nil
	}
	if len(portraits) == 0 {
		return nil, nil
	}

	matched := matchArtReferencePortraits(prompt, subjects, portraits)
	if len(matched) == 0 {
		return nil, nil
	}

	refs := make([]litellm.ReferenceImage, 0, len(matched))
	names := make([]string, 0, len(matched))
	for _, p := range matched {
		if len(refs) >= maxArtReferencePortraits {
			break
		}
		data, gerr := blobs.Get(ctx, p.StorageKey)
		if gerr != nil || len(data) == 0 {
			if log != nil {
				log.Warn("fetch reference portrait from storage failed; skipping",
					"campaign", campaignID, "subject", p.SubjectName, "key", p.StorageKey, "err", gerr)
			}
			continue
		}
		refs = append(refs, litellm.ReferenceImage{
			Name:        portraitFilename(p),
			ContentType: p.ContentType,
			Data:        data,
		})
		names = append(names, p.SubjectName)
	}
	return refs, names
}

// matchArtReferencePortraits selects stored reference portraits relevant to an
// /art prompt in deterministic order: first portraits matching subjects already
// selected by matchArtSubjects (preserving persona -> PC -> world entity
// priority), then any remaining stored portraits explicitly mentioned in the
// prompt (so a PC or entity without text notes still gets its portrait).
func matchArtReferencePortraits(
	prompt string,
	subjects []prompts.ArtSubjectReference,
	portraits []db.ReferencePortrait,
) []db.ReferencePortrait {
	if len(portraits) == 0 {
		return nil
	}

	seenKey := make(map[string]bool, len(portraits))
	var out []db.ReferencePortrait

	add := func(p db.ReferencePortrait) {
		k := p.SubjectKind + "\x00" + p.SubjectKey
		if seenKey[k] || strings.TrimSpace(p.StorageKey) == "" {
			return
		}
		seenKey[k] = true
		out = append(out, p)
	}

	// 1. Follow matched subjects' priority order.
	for _, subj := range subjects {
		normSubj := normalizeArtSubjectKey(subj.Name)
		if normSubj == "" {
			continue
		}
		for _, p := range portraits {
			if !portraitMatchesSubjectKind(p.SubjectKind, subj.Kind) {
				continue
			}
			if normalizeArtSubjectKey(p.SubjectName) == normSubj {
				add(p)
				break
			}
		}
	}

	// 2. Also match any stored portrait whose subject name (or persona key) is
	// mentioned in the prompt, even if the subject had no text visual notes.
	promptLower := strings.ToLower(strings.TrimSpace(prompt))
	if promptLower != "" {
		sorted := make([]db.ReferencePortrait, len(portraits))
		copy(sorted, portraits)
		sort.SliceStable(sorted, func(i, j int) bool {
			if sorted[i].SubjectKind != sorted[j].SubjectKind {
				return portraitKindPriority(sorted[i].SubjectKind) < portraitKindPriority(sorted[j].SubjectKind)
			}
			ni, nj := normalizeArtSubjectKey(sorted[i].SubjectName), normalizeArtSubjectKey(sorted[j].SubjectName)
			if ni != nj {
				return ni < nj
			}
			return sorted[i].SubjectKey < sorted[j].SubjectKey
		})
		for _, p := range sorted {
			if promptMentions(promptLower, p.SubjectName) {
				add(p)
				continue
			}
			if p.SubjectKind == db.PortraitKindPersona && promptMentions(promptLower, p.SubjectKey) {
				add(p)
			}
		}
	}

	return out
}

func portraitMatchesSubjectKind(portraitKind, subjectKind string) bool {
	switch portraitKind {
	case db.PortraitKindPersona:
		return subjectKind == "persona"
	case db.PortraitKindCharacter:
		return subjectKind == "player character"
	case db.PortraitKindWorldEntity:
		return subjectKind != "persona" && subjectKind != "player character" && subjectKind != "event"
	default:
		return false
	}
}

func portraitKindPriority(kind string) int {
	switch kind {
	case db.PortraitKindPersona:
		return 0
	case db.PortraitKindCharacter:
		return 1
	case db.PortraitKindWorldEntity:
		return 2
	default:
		return 3
	}
}

func portraitFilename(p db.ReferencePortrait) string {
	ext := ".png"
	switch strings.ToLower(strings.TrimSpace(p.ContentType)) {
	case "image/jpeg":
		ext = ".jpg"
	case "image/webp":
		ext = ".webp"
	}
	base := strings.TrimSpace(p.SubjectKey)
	if base == "" {
		base = "portrait"
	}
	return base + ext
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
