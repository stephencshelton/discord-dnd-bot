package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/storage"
)

const (
	// maxPortraitBytes bounds reference portrait uploads at 5 MiB so gateway
	// pod memory stays bounded during Discord CDN downloads and multimodal
	// /v1/images/edits multipart requests remain within upstream payload limits.
	maxPortraitBytes = 5 << 20

	// bytesPerKiB and bytesPerMiB format portrait sizes for /portrait list.
	bytesPerKiB = 1024
	bytesPerMiB = 1024 * 1024
)

// portraitStore is the narrow slice of *db.Store used by /portrait handlers so
// RBAC, validation, S3 cleanup, and listing can be unit-tested without Postgres.
type portraitStore interface {
	UpsertReferencePortrait(ctx context.Context, p db.ReferencePortrait) (*db.ReferencePortrait, error)
	GetReferencePortrait(ctx context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) (*db.ReferencePortrait, error)
	ListReferencePortraits(ctx context.Context, campaignID uuid.UUID) ([]db.ReferencePortrait, error)
	DeleteReferencePortrait(ctx context.Context, campaignID uuid.UUID, subjectKind, subjectKey string) error
}

// portraitBlobStore is the narrow slice of *storage.Store used by /portrait
// handlers to persist and clean up portrait objects in S3.
type portraitBlobStore interface {
	Put(ctx context.Context, key, contentType string, r io.Reader) (string, error)
	DeletePrefix(ctx context.Context, prefix string) (int, error)
}

// portraitBlobStoreOrNil converts a concrete *storage.Store into a
// portraitBlobStore without creating a typed-nil interface value when st is nil.
func portraitBlobStoreOrNil(st *storage.Store) portraitBlobStore {
	if st == nil {
		return nil
	}
	return st
}

func portraitKindChoices() []discord.ApplicationCommandOptionChoiceString {
	return []discord.ApplicationCommandOptionChoiceString{
		{Name: "Character", Value: db.PortraitKindCharacter},
		{Name: "Persona", Value: db.PortraitKindPersona},
		{Name: "World Entity", Value: db.PortraitKindWorldEntity},
	}
}

// handlePortrait dispatches /portrait set|list|clear.
func (g *Gateway) handlePortrait(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("Use `/portrait` inside a server.", true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	switch ic.subcommand() {
	case "set":
		return g.portraitSet(ctx, ic, camp)
	case "list":
		return g.portraitList(ctx, ic, camp)
	case "clear":
		return g.portraitClear(ctx, ic, camp)
	default:
		return fmt.Errorf("unknown portrait subcommand %q", ic.subcommand())
	}
}

func (g *Gateway) portraitSet(ctx context.Context, ic *ictx, camp *db.Campaign) error {
	if g.storage == nil {
		return ic.reply("Object storage is not configured on this bot, so reference portraits cannot be saved.", true)
	}
	kind := strings.TrimSpace(ic.optString("kind"))
	if !db.ValidPortraitKind(kind) {
		return ic.reply("Invalid subject kind. Choose Character, Persona, or World Entity.", true)
	}
	rawSubject := strings.TrimSpace(ic.optString("subject"))
	if rawSubject == "" {
		return ic.reply("Please choose a subject from the autocomplete suggestions.", true)
	}
	att, ok := ic.optAttachment("image")
	if !ok {
		return ic.reply("Please attach a PNG, JPEG, or WebP portrait image.", true)
	}
	if att.Size > maxPortraitBytes {
		return ic.reply(fmt.Sprintf(
			"That image is too large (%s; max 5 MiB).",
			formatPortraitBytes(int64(att.Size)),
		), true)
	}
	if err := validateDiscordAttachmentURL(att.URL); err != nil {
		logging.FromContext(ctx, g.log).Warn("portrait set: rejected attachment URL", "err", err)
		return ic.reply("Attachment URL is not a valid Discord CDN HTTPS link.", true)
	}

	subj, userMsg, err := g.resolveCampaignPortraitSubject(ctx, camp, kind, rawSubject)
	if err != nil {
		return err
	}
	if userMsg != "" {
		return ic.reply(userMsg, true)
	}
	if err := authorizePortraitMutation(kind, ic.userID(), ic.canManageGuild(), subj.ownerUserID); err != nil {
		return ic.reply(err.Error(), true)
	}

	// Downloading up to 5 MiB from Discord's CDN and uploading it to S3 can
	// exceed Discord's 3-second initial response window; defer ephemerally.
	ctx, cancel, err := ic.ackLong(ctx, true, deferredPortraitTimeout)
	if err != nil {
		return err
	}
	defer cancel()

	log := logging.FromContext(ctx, g.log)
	client := newAttachmentHTTPClient(deferredPortraitTimeout)
	saved, userErr, err := savePortraitFromURL(
		ctx,
		client,
		validateDiscordAttachmentURL,
		g.store,
		g.storage,
		camp.ID,
		kind,
		subj,
		att,
		ic.userID(),
		log,
	)
	if userErr != "" {
		return ic.followup(userErr)
	}
	if err != nil {
		return err
	}

	log.Info("reference portrait saved",
		"campaign", camp.ID, "kind", kind, "subject_key", saved.SubjectKey,
		"subject_name", saved.SubjectName, "content_type", saved.ContentType,
		"size_bytes", saved.SizeBytes, "user", ic.userID())
	return ic.followup(fmt.Sprintf(
		"🖼️ Saved reference portrait for **%s** (%s, %s, `%s`). Future `/art` prompts mentioning them will use it.",
		saved.SubjectName, portraitKindDisplay(kind), formatPortraitBytes(saved.SizeBytes), saved.ContentType,
	))
}

func (g *Gateway) portraitList(ctx context.Context, ic *ictx, camp *db.Campaign) error {
	portraits, err := g.store.ListReferencePortraits(ctx, camp.ID)
	if err != nil {
		return err
	}
	return ic.replyEmbedEphemeral(formatPortraitListEmbed(camp.Name, portraits))
}

func (g *Gateway) portraitClear(ctx context.Context, ic *ictx, camp *db.Campaign) error {
	kind := strings.TrimSpace(ic.optString("kind"))
	if !db.ValidPortraitKind(kind) {
		return ic.reply("Invalid subject kind. Choose Character, Persona, or World Entity.", true)
	}
	rawSubject := strings.TrimSpace(ic.optString("subject"))
	if rawSubject == "" {
		return ic.reply("Please choose a subject from the autocomplete suggestions.", true)
	}

	subj, userMsg, err := g.resolveCampaignPortraitSubject(ctx, camp, kind, rawSubject)
	if err != nil {
		return err
	}
	if userMsg != "" {
		return ic.reply(userMsg, true)
	}
	if err := authorizePortraitMutation(kind, ic.userID(), ic.canManageGuild(), subj.ownerUserID); err != nil {
		return ic.reply(err.Error(), true)
	}

	// Clearing a portrait deletes both the DB row and the S3 object (which
	// lists and batch-deletes via DeletePrefix); defer ephemerally so slow
	// object-storage latency can never miss Discord's 3-second response window.
	ctx, cancel, err := ic.ackLong(ctx, true, deferredPortraitTimeout)
	if err != nil {
		return err
	}
	defer cancel()

	log := logging.FromContext(ctx, g.log)
	removed, err := clearPortraitRecord(ctx, g.store, portraitBlobStoreOrNil(g.storage), camp.ID, kind, subj.key, log)
	if err != nil {
		return err
	}
	if !removed {
		return ic.followup(fmt.Sprintf("No reference portrait is stored for **%s** (%s).", subj.name, portraitKindDisplay(kind)))
	}
	log.Info("reference portrait cleared",
		"campaign", camp.ID, "kind", kind, "subject_key", subj.key,
		"subject_name", subj.name, "user", ic.userID())
	return ic.followup(fmt.Sprintf("🗑️ Cleared the reference portrait for **%s** (%s).", subj.name, portraitKindDisplay(kind)))
}

type resolvedPortraitSubject struct {
	key         string
	name        string
	ownerUserID string // populated for kind == character
}

func (g *Gateway) resolveCampaignPortraitSubject(ctx context.Context, camp *db.Campaign, kind, rawSubject string) (resolvedPortraitSubject, string, error) {
	switch kind {
	case db.PortraitKindCharacter:
		pcs, err := g.store.ListPCs(ctx, camp.ID)
		if err != nil {
			return resolvedPortraitSubject{}, "", fmt.Errorf("load characters: %w", err)
		}
		subj, userMsg := resolvePortraitSubject(kind, rawSubject, pcs, nil, nil)
		return subj, userMsg, nil
	case db.PortraitKindPersona:
		pack, err := campaignpack.Parse(camp.Config)
		if err != nil {
			return resolvedPortraitSubject{}, "This campaign has no valid campaign pack configured, so no personas are available.", nil
		}
		subj, userMsg := resolvePortraitSubject(kind, rawSubject, nil, pack, nil)
		return subj, userMsg, nil
	case db.PortraitKindWorldEntity:
		entities, err := g.store.ListAllWorldEntities(ctx, camp.ID)
		if err != nil {
			return resolvedPortraitSubject{}, "", fmt.Errorf("load world entities: %w", err)
		}
		subj, userMsg := resolvePortraitSubject(kind, rawSubject, nil, nil, entities)
		return subj, userMsg, nil
	default:
		return resolvedPortraitSubject{}, "Invalid subject kind.", nil
	}
}

// resolvePortraitSubject maps user input (either an autocomplete canonical key
// or a manually typed subject name) to the canonical subject record, returning
// a user-facing message when no matching subject exists.
func resolvePortraitSubject(
	kind, rawSubject string,
	pcs []db.PlayerCharacter,
	pack *campaignpack.Pack,
	entities []db.WorldEntity,
) (resolvedPortraitSubject, string) {
	want := strings.TrimSpace(rawSubject)
	wantLower := strings.ToLower(want)
	if want == "" {
		return resolvedPortraitSubject{}, "Please choose a subject."
	}

	switch kind {
	case db.PortraitKindCharacter:
		for _, pc := range pcs {
			if pc.ID.String() == want || strings.ToLower(strings.TrimSpace(pc.Name)) == wantLower {
				return resolvedPortraitSubject{
					key:         pc.ID.String(),
					name:        pc.Name,
					ownerUserID: pc.DiscordUserID,
				}, ""
			}
		}
		return resolvedPortraitSubject{}, fmt.Sprintf("No player character matching `%s` was found in this campaign.", want)

	case db.PortraitKindPersona:
		if pack != nil {
			if p, ok := pack.Personas[want]; ok {
				name := strings.TrimSpace(p.Name)
				if name == "" {
					name = want
				}
				return resolvedPortraitSubject{key: want, name: name}, ""
			}
			for _, k := range sortedMapKeys(pack.Personas) {
				p := pack.Personas[k]
				name := strings.TrimSpace(p.Name)
				if name == "" {
					name = k
				}
				if strings.ToLower(k) == wantLower || strings.ToLower(name) == wantLower {
					return resolvedPortraitSubject{key: k, name: name}, ""
				}
			}
		}
		return resolvedPortraitSubject{}, fmt.Sprintf("No campaign persona matching `%s` was found.", want)

	case db.PortraitKindWorldEntity:
		for _, ent := range entities {
			if ent.ID.String() == want || strings.ToLower(strings.TrimSpace(ent.Name)) == wantLower {
				return resolvedPortraitSubject{
					key:  ent.ID.String(),
					name: ent.Name,
				}, ""
			}
		}
		return resolvedPortraitSubject{}, fmt.Sprintf("No world entity matching `%s` was found in this campaign.", want)

	default:
		return resolvedPortraitSubject{}, "Invalid subject kind."
	}
}

// authorizePortraitMutation enforces /portrait RBAC: DMs (Manage Server /
// Administrator) may manage portraits for any subject kind, while non-DM
// players may manage portraits ONLY for their own player character.
func authorizePortraitMutation(kind, callerUserID string, canManageGuild bool, pcOwnerUserID string) error {
	if canManageGuild {
		return nil
	}
	if kind != db.PortraitKindCharacter {
		return errors.New("only a DM (Manage Server) can manage portraits for personas or world entities")
	}
	if pcOwnerUserID == "" || callerUserID == "" || pcOwnerUserID != callerUserID {
		return errors.New("you can only set or clear a portrait for your own player character; ask a DM to update other characters")
	}
	return nil
}

// validatePortraitImage checks that data is non-empty, within maxPortraitBytes,
// and sniffs as PNG, JPEG, or WebP via http.DetectContentType (rejecting SVG,
// HTML, GIF, and arbitrary files regardless of filename extension).
func validatePortraitImage(data []byte) (contentType, ext string, err error) {
	if len(data) == 0 {
		return "", "", errors.New("image file is empty")
	}
	if len(data) > maxPortraitBytes {
		return "", "", fmt.Errorf("image exceeds maximum size of 5 MiB (%d bytes)", len(data))
	}
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png":
		return "image/png", ".png", nil
	case "image/jpeg":
		return "image/jpeg", ".jpg", nil
	case "image/webp":
		return "image/webp", ".webp", nil
	default:
		return "", "", fmt.Errorf("unsupported image type %q (must be PNG, JPEG, or WebP)", detected)
	}
}

// portraitStorageKey builds a path-safe S3 object key under
// portraits/<campaign_id>/<subject_kind>/<sanitized_key><ext>.
func portraitStorageKey(campaignID uuid.UUID, kind, subjectKey, ext string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(subjectKey) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	safeKey := strings.Trim(b.String(), "_")
	if safeKey == "" {
		safeKey = "subject"
	}
	return fmt.Sprintf("portraits/%s/%s/%s%s", campaignID.String(), kind, safeKey, ext)
}

// savePortraitFromURL downloads, validates, uploads, and persists a reference
// portrait. Returns (saved, userMessage, internalErr) so callers surface clean
// user-facing errors while logging technical details.
func savePortraitFromURL(
	ctx context.Context,
	client *http.Client,
	urlValidator func(string) error,
	store portraitStore,
	blobs portraitBlobStore,
	campaignID uuid.UUID,
	kind string,
	subj resolvedPortraitSubject,
	att attachmentInfo,
	uploadedBy string,
	log *slog.Logger,
) (*db.ReferencePortrait, string, error) {
	if urlValidator != nil {
		if err := urlValidator(att.URL); err != nil {
			if log != nil {
				log.Warn("portrait set: rejected attachment URL", "err", err)
			}
			return nil, "Attachment URL is not a valid Discord CDN HTTPS link.", nil
		}
	}
	if att.Size > maxPortraitBytes {
		return nil, fmt.Sprintf("That image is too large (%s; max 5 MiB).", formatPortraitBytes(int64(att.Size))), nil
	}

	raw, err := fetchAttachment(ctx, client, att.URL, maxPortraitBytes)
	if err != nil {
		if log != nil {
			log.Warn("portrait set: download failed",
				"campaign", campaignID, "filename", att.Filename, "err", sanitizeURLError(err))
		}
		if errors.Is(err, errAttachmentTooLarge) {
			return nil, fmt.Sprintf("File `%s` exceeds the maximum portrait size (5 MiB).", att.Filename), nil
		}
		return nil, attachmentFetchUserMessage(att.Filename, err), nil
	}

	contentType, ext, err := validatePortraitImage(raw)
	if err != nil {
		return nil, fmt.Sprintf("Unsupported file (`%s`): %v. Please upload a PNG, JPEG, or WebP image.", att.Filename, err), nil
	}

	var oldKey string
	if existing, gerr := store.GetReferencePortrait(ctx, campaignID, kind, subj.key); gerr == nil && existing != nil {
		oldKey = existing.StorageKey
	} else if gerr != nil && !errors.Is(gerr, db.ErrNotFound) {
		return nil, "", fmt.Errorf("check existing portrait: %w", gerr)
	}

	newKey := portraitStorageKey(campaignID, kind, subj.key, ext)
	if _, err := blobs.Put(ctx, newKey, contentType, bytes.NewReader(raw)); err != nil {
		return nil, "", fmt.Errorf("upload portrait to storage: %w", err)
	}

	sum := sha256.Sum256(raw)
	saved, err := store.UpsertReferencePortrait(ctx, db.ReferencePortrait{
		CampaignID:    campaignID,
		SubjectKind:   kind,
		SubjectKey:    subj.key,
		SubjectName:   subj.name,
		StorageKey:    newKey,
		ContentType:   contentType,
		SizeBytes:     int64(len(raw)),
		UploadedBy:    uploadedBy,
		Source:        db.PortraitSourceManual,
		ContentSHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return nil, "", fmt.Errorf("save portrait metadata: %w", err)
	}

	// If the image format changed (e.g. .png -> .jpg), remove the superseded
	// object best-effort so stale blobs do not accumulate in S3.
	if oldKey != "" && oldKey != newKey {
		if _, derr := blobs.DeletePrefix(ctx, oldKey); derr != nil && log != nil {
			log.Warn("delete superseded portrait object failed",
				"campaign", campaignID, "old_key", oldKey, "err", derr)
		}
	}
	return saved, "", nil
}

// clearPortraitRecord deletes a portrait row and best-effort deletes its S3
// object. Returns removed=false when no portrait existed for the subject.
func clearPortraitRecord(
	ctx context.Context,
	store portraitStore,
	blobs portraitBlobStore,
	campaignID uuid.UUID,
	kind, subjectKey string,
	log *slog.Logger,
) (bool, error) {
	existing, err := store.GetReferencePortrait(ctx, campaignID, kind, subjectKey)
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load portrait for clear: %w", err)
	}
	if err := store.DeleteReferencePortrait(ctx, campaignID, kind, subjectKey); err != nil {
		return false, fmt.Errorf("delete portrait metadata: %w", err)
	}
	if blobs != nil && existing.StorageKey != "" {
		if _, derr := blobs.DeletePrefix(ctx, existing.StorageKey); derr != nil && log != nil {
			log.Warn("delete cleared portrait object failed",
				"campaign", campaignID, "key", existing.StorageKey, "err", derr)
		}
	}
	return true, nil
}

// portraitSubjectAutocompleteCandidates returns autocomplete suggestions for
// /portrait set|clear subject scoped to the selected kind and caller role.
func portraitSubjectAutocompleteCandidates(
	kind string,
	pcs []db.PlayerCharacter,
	pack *campaignpack.Pack,
	entities []db.WorldEntity,
	callerUserID string,
	canManageGuild bool,
) []autocompleteCandidate {
	switch kind {
	case db.PortraitKindCharacter:
		sorted := slices.Clone(pcs)
		slices.SortFunc(sorted, func(a, b db.PlayerCharacter) int {
			return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
		out := make([]autocompleteCandidate, 0, len(sorted))
		for _, pc := range sorted {
			if !canManageGuild && pc.DiscordUserID != callerUserID {
				continue
			}
			out = append(out, autocompleteCandidate{
				Name:  pc.Name,
				Value: pc.ID.String(),
			})
		}
		return out

	case db.PortraitKindPersona:
		if !canManageGuild || pack == nil || len(pack.Personas) == 0 {
			return nil
		}
		return personaAutocompleteCandidates(pack)

	case db.PortraitKindWorldEntity:
		if !canManageGuild || len(entities) == 0 {
			return nil
		}
		sorted := slices.Clone(entities)
		slices.SortFunc(sorted, func(a, b db.WorldEntity) int {
			if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
				return c
			}
			return strings.Compare(string(a.Kind), string(b.Kind))
		})
		out := make([]autocompleteCandidate, 0, len(sorted))
		for _, ent := range sorted {
			label := fmt.Sprintf("%s — %s", ent.Name, entityKindLabel(ent.Kind))
			out = append(out, autocompleteCandidate{
				Name:  label,
				Value: ent.ID.String(),
			})
		}
		return out

	default:
		return nil
	}
}

func formatPortraitListEmbed(campaignName string, portraits []db.ReferencePortrait) discord.Embed {
	e := discord.Embed{
		Title: fmt.Sprintf("🖼️ Reference Portraits — %s", campaignName),
		Color: colorViolet,
	}
	if len(portraits) == 0 {
		e.Description = "No reference portraits stored yet.\nUse `/portrait set` to upload a PNG, JPEG, or WebP portrait for a character, persona, or world entity."
		return e
	}

	var chars, personas, entities []string
	for _, p := range portraits {
		line := fmt.Sprintf("• **%s** (%s, `%s`)", p.SubjectName, formatPortraitBytes(p.SizeBytes), p.ContentType)
		switch p.SubjectKind {
		case db.PortraitKindCharacter:
			chars = append(chars, line)
		case db.PortraitKindPersona:
			personas = append(personas, line)
		case db.PortraitKindWorldEntity:
			entities = append(entities, line)
		}
	}

	addSection := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		e.Fields = append(e.Fields, discord.EmbedField{
			Name:   title,
			Value:  truncateForField(strings.Join(lines, "\n")),
			Inline: boolPtr(false),
		})
	}
	addSection("Characters", chars)
	addSection("Personas", personas)
	addSection("World Entities", entities)
	e.Footer = &discord.EmbedFooter{
		Text: fmt.Sprintf("%d reference portrait(s) — up to 3 matched portraits are attached per /art prompt", len(portraits)),
	}
	return e
}

func portraitKindDisplay(kind string) string {
	switch kind {
	case db.PortraitKindCharacter:
		return "Character"
	case db.PortraitKindPersona:
		return "Persona"
	case db.PortraitKindWorldEntity:
		return "World Entity"
	default:
		return kind
	}
}

func formatPortraitBytes(n int64) string {
	switch {
	case n >= bytesPerMiB:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(bytesPerMiB))
	case n >= bytesPerKiB:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(bytesPerKiB))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
