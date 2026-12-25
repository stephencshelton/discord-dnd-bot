package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/discordfmt"
	"github.com/stephencshelton/discord-dnd-bot/internal/logging"
	"github.com/stephencshelton/discord-dnd-bot/internal/metrics"
	"github.com/stephencshelton/discord-dnd-bot/internal/proposals"
)

// The review workflow lets a DM step through AI-proposed campaign-state changes
// one at a time using ephemeral message buttons, approving/rejecting/editing
// each without command spam. Approving atomically applies the change to canon
// (world_entities) and marks the proposal approved; rejecting leaves canon
// untouched. Every action is idempotent (see db.ApproveProposal/RejectProposal),
// so a double-click or retried interaction can't create duplicates.

// Custom-ID scheme for the review buttons/modals. Format: "rs:<verb>:<uuid>"
// when unfiltered, or "rs:<verb>:<uuid>:<kind>" when /review-session was
// invoked with a kind filter so Approve/Reject/Skip/Edit preserve the filter
// across stateless interactions (which must survive a pod restart without
// in-memory session state).
const (
	reviewIDPrefix = "rs"
	reviewApprove  = "approve"
	reviewReject   = "reject"
	reviewEdit     = "edit"
	reviewSkip     = "skip"
	reviewModal    = "editmodal"
)

// reviewCustomID builds a 3-segment button/modal custom ID for an unfiltered
// proposal action.
func reviewCustomID(verb string, proposalID uuid.UUID) string {
	return reviewCustomIDForKind(verb, proposalID, "")
}

// reviewCustomIDForKind builds a button/modal custom ID that optionally carries
// the active /review-session kind filter in a 4th segment.
func reviewCustomIDForKind(verb string, proposalID uuid.UUID, kindFilter string) string {
	kindFilter = strings.TrimSpace(kindFilter)
	if kindFilter == "" {
		return fmt.Sprintf("%s:%s:%s", reviewIDPrefix, verb, proposalID)
	}
	return fmt.Sprintf("%s:%s:%s:%s", reviewIDPrefix, verb, proposalID, kindFilter)
}

// parseReviewCustomID splits a review custom ID back into its verb + proposal
// ID. ok is false if it's not one of ours. Accepts both 3-segment (unfiltered)
// and 4-segment (kind-filtered) IDs.
func parseReviewCustomID(id string) (verb string, proposalID uuid.UUID, ok bool) {
	verb, proposalID, _, ok = parseReviewCustomIDWithKind(id)
	return verb, proposalID, ok
}

// parseReviewCustomIDWithKind splits a review custom ID back into its verb,
// proposal ID, and optional kind filter. ok is false if the ID is malformed or
// not a review custom ID.
func parseReviewCustomIDWithKind(id string) (verb string, proposalID uuid.UUID, kindFilter string, ok bool) {
	parts := strings.SplitN(id, ":", 4)
	if len(parts) < 3 || parts[0] != reviewIDPrefix {
		return "", uuid.Nil, "", false
	}
	pid, err := uuid.Parse(parts[2])
	if err != nil {
		return "", uuid.Nil, "", false
	}
	if len(parts) == 4 {
		kindFilter = strings.TrimSpace(parts[3])
		if kindFilter == "" || strings.Contains(kindFilter, ":") {
			return "", uuid.Nil, "", false
		}
	}
	return parts[1], pid, kindFilter, true
}

// handleReviewSession is the /review-session command: it finds the pending
// proposals for the active campaign (optionally a specific session) and shows
// the first one with Approve/Reject/Edit/Skip buttons. Open to anyone in the
// server — proposals are only suggestions and applying one is reversible via the
// /world commands, so gating isn't warranted.
func (g *Gateway) handleReviewSession(ctx context.Context, ic *ictx) error {
	guildID := ic.guildID()
	if guildID == "" {
		return ic.reply("Use `/review-session` inside a server.", true)
	}
	camp, err := g.activeCampaignForInteraction(ctx, guildID, ic)
	if err != nil {
		return ic.reply(err.Error(), true)
	}

	// Resolve which proposals to review. Optional session_id and kind narrow
	// the queue; leaving both empty shows all pending proposals for the campaign.
	kind := strings.TrimSpace(ic.optString("kind"))
	var pending []db.StateProposal
	if raw := strings.TrimSpace(ic.optString("session_id")); raw != "" {
		sid, perr := uuid.Parse(raw)
		if perr != nil {
			return ic.reply("That doesn't look like a valid session ID. Pick one from the suggestions.", true)
		}
		sess, serr := g.store.GetSession(ctx, sid)
		if errors.Is(serr, db.ErrNotFound) || (serr == nil && sess.CampaignID != camp.ID) {
			return ic.reply("No session with that ID in this campaign.", true)
		}
		if serr != nil {
			return serr
		}
		pending, err = g.store.ListPendingProposalsForSessionByKind(ctx, sid, kind)
	} else {
		pending, err = g.store.ListPendingStateProposalsByKind(ctx, camp.ID, kind)
	}
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		if kind != "" {
			return ic.reply(fmt.Sprintf("✅ No pending `%s` proposals to review.", kind), true)
		}
		return ic.reply("✅ No pending campaign-state proposals to review. I'll suggest some after your next recorded session.", true)
	}

	// Show the first proposal, ephemerally, with action buttons. Remaining count
	// drives the "N more" hint so the DM knows how far they are.
	embed, components := reviewViewWithRegistry(g.proposalRegistry(), pending[0], 0, len(pending), kind)
	return ic.replyEmbedComponents(embed, components, true)
}

// defaultFormatRegistry is a store-less registry used solely to format review
// cards when a caller invokes reviewView without a wired Gateway (e.g. unit
// tests).
var defaultFormatRegistry = mustDefaultFormatRegistry()

func mustDefaultFormatRegistry() *proposals.Registry {
	reg, err := proposals.NewDefaultRegistry(nil, nil)
	if err != nil {
		panic(err)
	}
	return reg
}

func (g *Gateway) proposalRegistry() *proposals.Registry {
	if g != nil && g.proposals != nil {
		return g.proposals
	}
	return defaultFormatRegistry
}

type worldApplyCaptureKey struct{}

type worldApplyCapture struct {
	change *db.AppliedChange
}

// onWorldProposalApplied runs after a world_state proposal is newly applied.
// It logs the canonical change, records it on the per-interaction capture (if
// present), and enqueues an async canon-embedding job.
func (g *Gateway) onWorldProposalApplied(ctx context.Context, _ db.StateProposal, change *db.AppliedChange) {
	if change == nil {
		return
	}
	if capVal, ok := ctx.Value(worldApplyCaptureKey{}).(*worldApplyCapture); ok && capVal != nil {
		capVal.change = change
	}
	logging.FromContext(ctx, g.log).Info("proposal approved",
		"source_kind", change.SourceKind, "source", change.SourceID, "name", change.DisplayName)
	// Make the newly-canon record retrievable by /ask (async, best-effort).
	// A character proposal with no matching PC has a zero SourceID — skip.
	if change.SourceID != uuid.Nil {
		g.enqueueCanonEmbed(ctx, change.CampaignID, change.SourceKind, change.SourceID)
	}
}

// reviewView renders one proposal using the default built-in proposal registry.
func reviewView(p db.StateProposal, idx, total int) (discord.Embed, []discord.LayoutComponent) {
	return reviewViewWithRegistry(defaultFormatRegistry, p, idx, total, "")
}

// reviewViewWithRegistry renders one proposal as an embed + action buttons
// using the registered KindSpec's formatter. idx is the proposal's zero-based
// position within the pending queue and total how many are pending, so the
// footer can show "3 of 11" — without it a DM clicking Skip has no way to tell
// they actually moved. kindFilter (empty when unfiltered) is encoded into the
// button custom IDs so Approve/Reject/Skip/Edit preserve the active filter.
func reviewViewWithRegistry(reg *proposals.Registry, p db.StateProposal, idx, total int, kindFilter string) (discord.Embed, []discord.LayoutComponent) {
	kind := proposals.NormalizeKind(p.ProposalKind)
	var card proposals.CardView
	if spec, ok := reg.Get(kind); ok && spec.FormatCard != nil {
		card = spec.FormatCard(p)
	} else {
		card = proposals.CardView{
			KindLabel: kind,
			Title:     p.EntityName,
			Summary:   p.Explanation,
			Evidence:  p.Evidence,
			Color:     proposals.DefaultCardColor,
			Editable:  false,
		}
	}

	title := card.Title
	if title == "" {
		title = card.KindLabel
	}

	// Field names/values here all come from MODEL output, so none of it can be
	// trusted to fit: entity names cap at 256, values at 1024, and the embed as a
	// whole at 6000. fitEmbedFields enforces all three (an over-length embed makes
	// Discord reject the interaction outright, showing the DM nothing).
	var fields []discord.EmbedField
	desc := p.Description()
	if kind == proposals.KindWorldState {
		if desc == "" {
			desc = "_(no description proposed)_"
		}
		fields = append(fields, discord.EmbedField{Name: p.EntityName, Value: desc})
		if card.Summary != "" && card.Summary != desc {
			fields = append(fields, discord.EmbedField{Name: "Change", Value: card.Summary})
		}
	} else {
		if card.Summary != "" {
			fields = append(fields, discord.EmbedField{Name: "Summary", Value: card.Summary})
		} else if desc != "" {
			name := p.EntityName
			if name == "" {
				name = "Proposal"
			}
			fields = append(fields, discord.EmbedField{Name: name, Value: desc})
		}
	}
	if card.Evidence != "" {
		fields = append(fields, discord.EmbedField{Name: "Evidence", Value: card.Evidence})
	}
	// Surface any extra structured patch fields (e.g. quest status, NPC attitude)
	// so the DM sees exactly what will be merged or recorded.
	if extra := patchExtras(p); extra != "" {
		fields = append(fields, discord.EmbedField{Name: "Details", Value: extra})
	}

	footer := fmt.Sprintf("Confidence %.0f%% · proposal %d of %d pending · nothing changes until you approve", p.Confidence*100, idx+1, total)
	description := fmt.Sprintf("**%s** · Proposed change to **%s**", card.KindLabel, discordfmt.Truncate(p.EntityName, 200))
	if p.EntityName == "" {
		description = fmt.Sprintf("**%s**", card.KindLabel)
	}
	embed := discord.Embed{
		Title:       title,
		Description: description,
		Color:       card.Color,
		Fields:      fitEmbedFields(len([]rune(title))+len([]rune(description))+len([]rune(footer)), fields),
		Footer:      &discord.EmbedFooter{Text: footer},
	}

	rowBtns := []discord.InteractiveComponent{
		discord.NewSuccessButton("Approve", reviewCustomIDForKind(reviewApprove, p.ID, kindFilter)),
		discord.NewDangerButton("Reject", reviewCustomIDForKind(reviewReject, p.ID, kindFilter)),
	}
	if card.Editable {
		rowBtns = append(rowBtns, discord.NewSecondaryButton("Edit", reviewCustomIDForKind(reviewEdit, p.ID, kindFilter)))
	}
	rowBtns = append(rowBtns, discord.NewSecondaryButton("Skip", reviewCustomIDForKind(reviewSkip, p.ID, kindFilter)))
	return embed, []discord.LayoutComponent{discord.NewActionRow(rowBtns...)}
}

// maxExactFloatInt bounds float64 whole-number formatting via int64 so JSON
// integers render without decimals or scientific notation while staying well
// inside IEEE-754 float64's 53-bit exact-integer range (2^53 ≈ 9.0e15).
const maxExactFloatInt = 1e15

// patchExtras renders non-description patch fields as a deterministic sorted
// "key: value" list, formatting nested maps and slices cleanly instead of raw
// Go map[...] literals.
func patchExtras(p db.StateProposal) string {
	if len(p.Patch) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p.Patch))
	for k := range p.Patch {
		if k == "description" {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var b strings.Builder
	for _, k := range keys {
		formatted := formatPatchValue(p.Patch[k])
		if formatted == "" {
			continue
		}
		fmt.Fprintf(&b, "• %s: %s\n", k, formatted)
	}
	return strings.TrimSpace(b.String())
}

func formatPatchValue(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case bool:
		return strconv.FormatBool(val)
	case float64:
		if !math.IsNaN(val) && !math.IsInf(val, 0) && math.Trunc(val) == val && math.Abs(val) < maxExactFloatInt {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case int32:
		return strconv.FormatInt(int64(val), 10)
	case uint:
		return strconv.FormatUint(uint64(val), 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case map[string]any:
		return formatPatchMap(val)
	case []string:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			if s := strings.TrimSpace(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			if s := formatPatchValue(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	default:
		// Structs or typed maps/slices (e.g. *campaignpack.EventOutcomeSpec or
		// *asyncevents.FormulaResult passed in-memory before JSONB round-trip)
		// normalize through JSON so field names and omitempty match stored rows.
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return ""
			}
			rv = rv.Elem()
		}
		if rv.Kind() == reflect.Struct || rv.Kind() == reflect.Map || rv.Kind() == reflect.Slice {
			if raw, err := json.Marshal(v); err == nil {
				var normalized any
				if err := json.Unmarshal(raw, &normalized); err == nil {
					return formatPatchValue(normalized)
				}
			}
		}
		return fmt.Sprintf("%v", v)
	}
}

func formatPatchMap(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		formatted := formatPatchValue(m[k])
		if formatted == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", k, formatted))
	}
	return strings.Join(parts, "; ")
}

func entityKindLabel(k db.WorldEntityKind) string {
	switch k {
	case db.KindNPC:
		return "NPC"
	case db.KindLocation:
		return "Location"
	case db.KindFaction:
		return "Faction"
	case db.KindQuest:
		return "Quest"
	case db.KindHook:
		return "Story hook"
	case db.KindCharacter:
		return "Player character"
	default:
		return string(k)
	}
}

// handleReviewButtonInteraction is the router-registered entrypoint for
// review-session button clicks. It parses the custom ID, enriches the request
// logger with review metadata, and updates the ephemeral message on error so
// the user isn't left with a failed interaction.
func (g *Gateway) handleReviewButtonInteraction(ctx context.Context, e *events.ComponentInteractionCreate, data discord.ButtonInteractionData) {
	verb, proposalID, kindFilter, ok := parseReviewCustomIDWithKind(data.CustomID())
	if !ok {
		return
	}
	log := logging.FromContext(ctx, g.log).With("component", "review-session", "verb", verb, "proposal", proposalID.String())
	ctx = logging.WithLogger(ctx, log)

	if err := g.handleReviewButton(ctx, e, verb, proposalID, kindFilter); err != nil {
		log.Error("review button failed", "err", err)
		_ = e.UpdateMessage(discord.MessageUpdate{
			Content:    ptr("Something went wrong handling that. Please run `/review-session` again."),
			Embeds:     &[]discord.Embed{},
			Components: &[]discord.LayoutComponent{},
		})
	}
}

// handleReviewButton applies one review action and advances to the next pending
// proposal in the SAME ephemeral message (edit-in-place), so the DM moves
// through the queue without re-running the command.
func (g *Gateway) handleReviewButton(ctx context.Context, e *events.ComponentInteractionCreate, verb string, proposalID uuid.UUID, kindFilter string) error {
	reviewerID := e.User().ID.String()

	prop, err := g.store.GetStateProposal(ctx, proposalID)
	if errors.Is(err, db.ErrNotFound) {
		return g.advanceReview(ctx, e, uuid.Nil, "That proposal is no longer available.")
	}
	if err != nil {
		return err
	}

	switch verb {
	case reviewEdit:
		spec, ok := g.proposalRegistry().Get(proposals.NormalizeKind(prop.ProposalKind))
		if !ok || !spec.Editable {
			return g.advanceReviewForCampaign(ctx, e, prop.CampaignID, kindFilter, "This proposal kind cannot be edited directly.")
		}
		// Open a modal pre-filled with the current name/description. The modal's
		// submit (onModalSubmit) saves the edit; the queue isn't advanced here.
		return e.Modal(editModal(*prop, kindFilter))

	case reviewApprove:
		reg := g.proposalRegistry()
		kind := proposals.NormalizeKind(prop.ProposalKind)
		spec, ok := reg.Get(kind)
		if !ok {
			// Fall back to the default ledger applier for unregistered kinds so
			// a DM is never stuck unable to clear a pending proposal.
			spec, ok = reg.Get(proposals.KindLedger)
			if !ok {
				return fmt.Errorf("no applier registered for proposal kind %q", kind)
			}
		}

		capVal := &worldApplyCapture{}
		applyCtx := context.WithValue(ctx, worldApplyCaptureKey{}, capVal)
		aerr := spec.Apply(applyCtx, *prop, reviewerID)
		var msg string
		switch {
		case errors.Is(aerr, proposals.ErrAlreadyDecided):
			// Idempotent no-op (already decided / double-click).
			msg = "That proposal was already decided."
		case aerr != nil:
			return aerr
		default:
			metrics.StateProposalsReviewed.WithLabelValues("approved").Inc()
			if capVal.change != nil && capVal.change.SourceKind == db.CanonSourceCharacter && capVal.change.SourceID == uuid.Nil {
				msg = fmt.Sprintf("✅ Approved — but I couldn't find a player character named **%s** to attach it to.", prop.EntityName)
			} else {
				msg = fmt.Sprintf("✅ Approved — **%s** is now part of your campaign records.", prop.EntityName)
			}
		}
		return g.advanceReviewForCampaign(ctx, e, prop.CampaignID, kindFilter, msg)

	case reviewReject:
		changed, rerr := g.store.RejectProposal(ctx, proposalID, reviewerID)
		if rerr != nil {
			return rerr
		}
		msg := "That proposal was already decided."
		if changed {
			metrics.StateProposalsReviewed.WithLabelValues("rejected").Inc()
			msg = fmt.Sprintf("🚫 Rejected — **%s** was not added. Your canon is unchanged.", prop.EntityName)
		}
		return g.advanceReviewForCampaign(ctx, e, prop.CampaignID, kindFilter, msg)

	case reviewSkip:
		// Skip leaves the proposal PENDING, so we must explicitly move to the one
		// AFTER it — re-rendering "the first pending proposal" would just show the
		// same card again and look like the button did nothing.
		return g.advanceReviewAfter(ctx, e, prop.CampaignID, proposalID, kindFilter,
			fmt.Sprintf("⏭️ Skipped **%s** (still pending).", prop.EntityName))

	default:
		return fmt.Errorf("unknown review verb %q", verb)
	}
}

// advanceReviewForCampaign re-queries the campaign's remaining pending proposals
// (respecting any active kindFilter) and edits the ephemeral message to show
// the next one (or a done note), prefixing the given status line. Used after a
// proposal has been DECIDED (approved/rejected), so it has dropped out of the
// pending list and the head of that list is genuinely the next thing to review.
func (g *Gateway) advanceReviewForCampaign(ctx context.Context, e *events.ComponentInteractionCreate, campaignID uuid.UUID, kindFilter, status string) error {
	pending, err := g.store.ListPendingStateProposalsByKind(ctx, campaignID, kindFilter)
	if err != nil {
		return err
	}
	return g.renderAdvance(e, pending, 0, kindFilter, status)
}

// advanceReviewAfter shows the pending proposal that FOLLOWS afterID in the
// stable review order (respecting any active kindFilter), wrapping around to
// the first when afterID is last. This is the Skip path: the skipped proposal
// stays pending, so position — not the pending set — is what changes.
func (g *Gateway) advanceReviewAfter(ctx context.Context, e *events.ComponentInteractionCreate, campaignID, afterID uuid.UUID, kindFilter, status string) error {
	pending, err := g.store.ListPendingStateProposalsByKind(ctx, campaignID, kindFilter)
	if err != nil {
		return err
	}
	next, wrapped := nextPendingIndex(pending, afterID)
	switch {
	case len(pending) == 1 && next == 0:
		status += " It's the only proposal still pending, so here it is again — approve or reject it to clear the queue."
	case wrapped:
		status += " That was the last one — back to the top of the queue."
	}
	return g.renderAdvance(e, pending, next, kindFilter, status)
}

// nextPendingIndex returns the index of the proposal after afterID in ps,
// wrapping to 0 past the end. wrapped reports whether it wrapped. If afterID
// isn't in ps (it was decided elsewhere, or vanished), the head is returned —
// the list has already advanced on its own in that case.
func nextPendingIndex(ps []db.StateProposal, afterID uuid.UUID) (idx int, wrapped bool) {
	for i, p := range ps {
		if p.ID != afterID {
			continue
		}
		if i+1 < len(ps) {
			return i + 1, false
		}
		return 0, len(ps) > 1
	}
	return 0, false
}

// advanceReview is used when we couldn't resolve the campaign (proposal gone);
// it just clears the message with a status note.
func (g *Gateway) advanceReview(_ context.Context, e *events.ComponentInteractionCreate, _ uuid.UUID, status string) error {
	return g.renderAdvance(e, nil, 0, "", status)
}

func (g *Gateway) renderAdvance(e *events.ComponentInteractionCreate, pending []db.StateProposal, idx int, kindFilter, status string) error {
	if len(pending) == 0 {
		content := status + "\n\n🎉 All caught up — no more pending proposals."
		return e.UpdateMessage(discord.MessageUpdate{
			Content:    &content,
			Embeds:     &[]discord.Embed{},
			Components: &[]discord.LayoutComponent{},
		})
	}
	if idx < 0 || idx >= len(pending) {
		idx = 0
	}
	embed, components := reviewViewWithRegistry(g.proposalRegistry(), pending[idx], idx, len(pending), kindFilter)
	return e.UpdateMessage(discord.MessageUpdate{
		Content:    &status,
		Embeds:     &[]discord.Embed{embed},
		Components: &components,
	})
}

// editModal builds the modal for editing a proposal's name/description before
// approval. Field custom IDs are fixed; the modal's own custom ID carries the
// proposal ID (and optional kind filter) so the submit handler knows which
// proposal to update and which filtered queue to re-render.
func editModal(p db.StateProposal, kindFilter string) discord.ModalCreate {
	name := discord.NewShortTextInput("name").
		WithValue(p.EntityName).
		WithRequired(true).
		WithPlaceholder("Entity name")
	desc := discord.NewParagraphTextInput("description").
		WithValue(p.Description()).
		WithRequired(false).
		WithPlaceholder("What should the campaign remember about this?")
	return discord.NewModalCreate(reviewCustomIDForKind(reviewModal, p.ID, kindFilter), "Edit proposal").
		AddLabel("Name", name).
		AddLabel("Description", desc)
}

// handleReviewModalSubmit handles the edit-proposal modal submission.
func (g *Gateway) handleReviewModalSubmit(ctx context.Context, e *events.ModalSubmitInteractionCreate) {
	verb, proposalID, kindFilter, ok := parseReviewCustomIDWithKind(e.Data.CustomID)
	if !ok || verb != reviewModal {
		return
	}

	name := strings.TrimSpace(e.Data.Text("name"))
	desc := strings.TrimSpace(e.Data.Text("description"))
	if name == "" {
		_ = e.CreateMessage(discord.MessageCreate{Content: "A name is required.", Flags: discord.MessageFlagEphemeral})
		return
	}

	if err := g.store.UpdateProposalPatch(ctx, proposalID, name, desc); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			_ = e.CreateMessage(discord.MessageCreate{Content: "That proposal is no longer pending.", Flags: discord.MessageFlagEphemeral})
			return
		}
		g.log.Error("update proposal patch", "err", err, "proposal", proposalID)
		_ = e.CreateMessage(discord.MessageCreate{Content: "Couldn't save that edit. Please try again.", Flags: discord.MessageFlagEphemeral})
		return
	}

	// Re-show the (now edited) proposal so the DM can approve it, keeping its
	// position in the pending queue (and active kind filter) so the footer
	// stays accurate.
	prop, err := g.store.GetStateProposal(ctx, proposalID)
	if err != nil {
		_ = e.CreateMessage(discord.MessageCreate{Content: "Saved your edit. Run `/review-session` to continue.", Flags: discord.MessageFlagEphemeral})
		return
	}
	idx, total := 0, 1
	if pending, lerr := g.store.ListPendingStateProposalsByKind(ctx, prop.CampaignID, kindFilter); lerr == nil && len(pending) > 0 {
		total = len(pending)
		for i, p := range pending {
			if p.ID == proposalID {
				idx = i
				break
			}
		}
	}
	embed, components := reviewViewWithRegistry(g.proposalRegistry(), *prop, idx, total, kindFilter)
	_ = e.CreateMessage(discord.MessageCreate{
		Content:    "✏️ Saved your edit — review it below.",
		Embeds:     []discord.Embed{embed},
		Components: components,
		Flags:      discord.MessageFlagEphemeral,
	})
}

// ptr returns a pointer to v (helper for MessageUpdate pointer fields).
func ptr[T any](v T) *T { return &v }

// reviewSessionAutocomplete suggests recent sessions that still have pending
// proposals, for the /review-session session_id option.
func (g *Gateway) reviewSessionAutocomplete(ctx context.Context, guildID, channelID, parentChannelID, userID string, add func(name, value string) bool) {
	gid, ok := g.resolveGuild(ctx, guildID, userID)
	if !ok {
		return
	}
	camp, err := g.resolveCampaignForChannel(ctx, gid, channelID, parentChannelID)
	if err != nil {
		return
	}
	sessionIDs, err := g.store.SessionIDsWithPendingProposals(ctx, camp.ID)
	if err != nil {
		return
	}
	for _, sid := range sessionIDs {
		label := sid.String()
		if sess, serr := g.store.GetSession(ctx, sid); serr == nil {
			label = fmt.Sprintf("%s — %s", sess.StartedAt.UTC().Format("2006-01-02 15:04"), shortID(sid))
		}
		if !add(label, sid.String()) {
			break
		}
	}
}

func shortID(id uuid.UUID) string {
	s := id.String()
	if len(s) >= 8 {
		return s[:8]
	}
	return s
}
