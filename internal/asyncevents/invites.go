package asyncevents

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/stephencshelton/discord-dnd-bot/internal/campaignpack"
	"github.com/stephencshelton/discord-dnd-bot/internal/db"
)

const (
	// MaxInviteHookNoteRunes caps the concise session highlight excerpt stored
	// on a rolled invite so DM review cards and opening notes stay readable and
	// well within Discord embed field limits.
	MaxInviteHookNoteRunes = 240

	// inviteChancePercentBase is the denominator (100) for InviteRollSpec.ChancePercent.
	inviteChancePercentBase = 100
)

// InviteSuggestion is one rolled post-session dm_only event invite candidate
// awaiting DM review (Dispatch or Reject) (#89).
type InviteSuggestion struct {
	EventTypeKey  string
	EventLabel    string
	TargetUserID  string
	CharacterID   uuid.UUID
	CharacterName string
	HookNote      string
}

type weightedInviteEvent struct {
	key    string
	label  string
	weight int
}

// cryptoRandInt returns a uniform random integer in [0, n) using crypto/rand.
func cryptoRandInt(n int) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("asyncevents: rand upper bound must be > 0 (got %d)", n)
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, fmt.Errorf("asyncevents: crypto/rand draw: %w", err)
	}
	return int(v.Int64()), nil
}

// RollInviteSuggestions evaluates the campaign pack's invite_roll configuration
// against the active PCs and returns zero or more weighted dm_only event invite
// suggestions.
//
// Invariants:
//   - Only events with spec.IsDMOnly() && spec.InviteWeight > 0 enter the pool.
//   - Event keys are sorted deterministically before weighted draws.
//   - PCs with an empty DiscordUserID are skipped.
//   - Uses crypto/rand when randInt is nil; injectable randInt supports
//     deterministic unit tests.
//   - When InviteRoll.MaxPerSession > 0 and more PCs trigger than the cap,
//     triggered suggestions are Fisher-Yates shuffled with randInt before
//     truncating so no PC is favored by roster order.
func RollInviteSuggestions(
	pack *campaignpack.Pack,
	pcs []db.PlayerCharacter,
	hookNote string,
	randInt func(n int) (int, error),
) ([]InviteSuggestion, error) {
	if pack == nil || pack.InviteRoll == nil || pack.InviteRoll.ChancePercent <= 0 {
		return nil, nil
	}
	if randInt == nil {
		randInt = cryptoRandInt
	}

	keys := make([]string, 0, len(pack.Events))
	for k := range pack.Events {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	pool := make([]weightedInviteEvent, 0, len(keys))
	totalWeight := 0
	for _, k := range keys {
		spec := pack.Events[k]
		if !spec.IsDMOnly() || spec.InviteWeight <= 0 {
			continue
		}
		pool = append(pool, weightedInviteEvent{
			key:    k,
			label:  spec.Label,
			weight: spec.InviteWeight,
		})
		totalWeight += spec.InviteWeight
	}
	if totalWeight <= 0 || len(pool) == 0 {
		return nil, nil
	}

	trimmedHook := normalizeInviteHookNote(hookNote)
	chance := pack.InviteRoll.ChancePercent
	if chance > inviteChancePercentBase {
		chance = inviteChancePercentBase
	}

	var suggestions []InviteSuggestion
	for _, pc := range pcs {
		uid := strings.TrimSpace(pc.DiscordUserID)
		if uid == "" {
			continue
		}
		roll, err := randInt(inviteChancePercentBase)
		if err != nil {
			return nil, fmt.Errorf("roll invite chance for %s: %w", pc.Name, err)
		}
		if roll >= chance {
			continue
		}
		pick, err := randInt(totalWeight)
		if err != nil {
			return nil, fmt.Errorf("roll weighted event for %s: %w", pc.Name, err)
		}
		chosen := selectWeightedEvent(pool, pick)
		suggestions = append(suggestions, InviteSuggestion{
			EventTypeKey:  chosen.key,
			EventLabel:    chosen.label,
			TargetUserID:  uid,
			CharacterID:   pc.ID,
			CharacterName: strings.TrimSpace(pc.Name),
			HookNote:      trimmedHook,
		})
	}

	maxPer := pack.InviteRoll.MaxPerSession
	if maxPer > 0 && len(suggestions) > maxPer {
		// Fisher-Yates shuffle so capping never favors earlier PCs in DB order.
		for i := len(suggestions) - 1; i > 0; i-- {
			j, err := randInt(i + 1)
			if err != nil {
				return nil, fmt.Errorf("shuffle invite suggestions: %w", err)
			}
			suggestions[i], suggestions[j] = suggestions[j], suggestions[i]
		}
		suggestions = suggestions[:maxPer]
	}

	return suggestions, nil
}

func selectWeightedEvent(pool []weightedInviteEvent, pick int) weightedInviteEvent {
	acc := 0
	for _, item := range pool {
		acc += item.weight
		if pick < acc {
			return item
		}
	}
	return pool[len(pool)-1]
}

// ExtractInviteHookNote extracts a concise single-line excerpt from a session's
// ## Highlight Reel body (stripping leading bullet markers) and bounds it to
// MaxInviteHookNoteRunes. Returns "" when highlightReel has no usable lines.
func ExtractInviteHookNote(highlightReel string) string {
	for _, line := range strings.Split(highlightReel, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		s = strings.TrimLeft(s, "-*• ")
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		return normalizeInviteHookNote(s)
	}
	return ""
}

func normalizeInviteHookNote(note string) string {
	s := strings.TrimSpace(note)
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= MaxInviteHookNoteRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:MaxInviteHookNoteRunes-1])) + "…"
}
