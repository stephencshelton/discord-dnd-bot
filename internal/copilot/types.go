// Package copilot implements the dual-mode (/copilot) RBAC tool registry,
// bounded conversation constants, read-only inspection tools, and two-phase
// plan staging/validation for both DM and Player sessions (#104).
//
// All logic in this package is RPG-system-agnostic and free of setting-specific
// flavor. Mutations are never applied directly by the model: they are validated
// (including full campaignpack dry-runs) and staged into copilot_plans for
// explicit human confirmation.
package copilot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/db"
	"github.com/stephencshelton/discord-dnd-bot/internal/trackers"
	"github.com/stephencshelton/discord-dnd-bot/internal/vtt"
)

// Role identifies the authorization mode of a /copilot session.
type Role string

const (
	// RoleDM grants access to DM-only inspection tools and campaign
	// configuration/world-state staging actions.
	RoleDM Role = "dm"

	// RolePlayer restricts the session to the caller's own character, public
	// clocks, non-dm_only events, catalog, and player-scoped staging actions.
	RolePlayer Role = "player"
)

// ValidRole reports whether r is a recognized copilot role.
func ValidRole(r Role) bool {
	return r == RoleDM || r == RolePlayer
}

// Protocol, prompt-window, and safety bounds for /copilot. These are fixed
// safety/ergonomic limits rather than per-deployment operational knobs.
const (
	// MaxHistoryTurns caps the number of prior turns loaded into prompt context
	// so long-running threads cannot blow out context windows or latency.
	MaxHistoryTurns = 16

	// MaxHistoryRunes caps total serialized runes of prior turns included in a
	// prompt, preventing a handful of verbose turns from crowding out tool data.
	MaxHistoryRunes = 32000

	// MaxUserInputRunes matches Discord's 2000-character message limit for a
	// single user prompt.
	MaxUserInputRunes = 2000

	// MaxStoredReplyRunes bounds the assistant reply text persisted in
	// copilot_turns so history stays compact across subsequent turns.
	MaxStoredReplyRunes = 3000

	// MaxToolResultRunes caps a single tool response JSON string returned to the
	// model so a large campaign state cannot overflow the context window.
	MaxToolResultRunes = 8000

	// MaxToolSteps bounds tool-calling iterations within a single user turn so
	// a confused model cannot loop indefinitely or exhaust LITELLM_REQUEST_TIMEOUT.
	MaxToolSteps = 6

	// MaxPlanActions caps the number of mutations staged in a single
	// propose_plan call so confirmation cards remain reviewable by a human.
	MaxPlanActions = 5

	// PlanTTL bounds how long a staged copilot_plans row remains claimable
	// before expiring, matching Discord's ~15-minute interaction token window.
	PlanTTL = 15 * time.Minute

	// IdleResetTTL is the inactivity threshold after which ReserveCopilotTurn
	// automatically advances context_reset_seq and expires stale pending plans.
	IdleResetTTL = 4 * time.Hour

	// MaxPlanSummaryRunes bounds the human-readable plan summary shown on the
	// confirmation card.
	MaxPlanSummaryRunes = 500

	// defaultReadListLimit bounds list queries inside read tools so a single
	// tool call cannot pull unbounded rows from large campaigns.
	defaultReadListLimit = 50
)

// ExecContext carries the verified caller identity and session scope into every
// tool handler. Tool handlers MUST trust ExecContext (never model arguments)
// for campaign, guild, user, and role authorization.
type ExecContext struct {
	CampaignID  uuid.UUID
	GuildID     string
	ActorUserID string
	Role        Role
	SessionID   uuid.UUID
}

// PlanAction is one validated mutation entry inside a staged copilot_plans row.
type PlanAction struct {
	Kind   string          `json:"kind"`
	Params json.RawMessage `json:"params"`
}

// Store is the narrow persistence interface required by the copilot tool
// registry. *db.Store satisfies it directly; unit tests inject an in-memory
// implementation with zero external dependencies.
type Store interface {
	GetCampaign(ctx context.Context, id uuid.UUID) (*db.Campaign, error)
	ListPCs(ctx context.Context, campaignID uuid.UUID) ([]db.PlayerCharacter, error)
	GetCharacterSnapshotByUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (*vtt.SheetSnapshot, error)
	ListCharacterSnapshots(ctx context.Context, campaignID uuid.UUID) ([]vtt.SheetSnapshot, error)
	ListVTTActorsWithLinks(ctx context.Context, campaignID uuid.UUID) ([]vtt.ActorWithLink, error)
	ListBridgeTokens(ctx context.Context, campaignID uuid.UUID) ([]vtt.BridgeToken, error)
	ListPendingOutboxByActor(ctx context.Context, campaignID uuid.UUID, externalActorID string) ([]vtt.Mutation, error)
	ListClocks(ctx context.Context, campaignID uuid.UUID, includeDMOnly bool) ([]trackers.Clock, error)
	ListCharacterTrackers(ctx context.Context, campaignID uuid.UUID, characterID *uuid.UUID) ([]trackers.CharacterTracker, error)
	ListClaimableDropsForUser(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]db.SealedDrop, error)
	ListPlayerDropOptIns(ctx context.Context, campaignID uuid.UUID, userID string) ([]db.PlayerDropOptIn, error)
	ListOfferedEventInvitesForUser(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]db.EventInvite, error)
	ListPendingEventInvites(ctx context.Context, campaignID uuid.UUID, limit int) ([]db.EventInvite, error)
	ListAsyncEvents(ctx context.Context, campaignID uuid.UUID, userID string, limit int) ([]db.AsyncEvent, error)
	ListAllWorldEntities(ctx context.Context, campaignID uuid.UUID) ([]db.WorldEntity, error)
	ListWorldFronts(ctx context.Context, campaignID uuid.UUID) ([]db.WorldFront, error)
	ListPendingProposalsForCampaign(ctx context.Context, campaignID uuid.UUID) ([]db.StateProposal, error)
	CreateCopilotPlan(ctx context.Context, plan db.CopilotPlan) (*db.CopilotPlan, error)
}

var _ Store = (*db.Store)(nil)

// ConfigHash returns the lowercase hex SHA-256 digest of a campaign's raw JSON
// config, normalizing empty/whitespace config to "{}". Stored on staged plans
// so execution can detect concurrent campaign pack edits before applying.
func ConfigHash(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	sum := sha256.Sum256(trimmed)
	return hex.EncodeToString(sum[:])
}

// truncateRunes bounds s to at most maxRunes Unicode code points, appending a
// short marker when truncation occurs.
func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	const suffix = "...[truncated]"
	suffixLen := utf8.RuneCountInString(suffix)
	if maxRunes <= suffixLen {
		r := []rune(s)
		return string(r[:maxRunes])
	}
	r := []rune(s)
	return string(r[:maxRunes-suffixLen]) + suffix
}
