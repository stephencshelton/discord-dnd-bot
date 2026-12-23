package config

import (
	"reflect"
	"testing"
	"time"

	"github.com/kelseyhightower/envconfig"
)

func TestDiscordConfigAllowedGuildIDs(t *testing.T) {
	tests := []struct {
		name string
		cfg  DiscordConfig
		want []string
	}{
		{
			name: "empty disables guild integrations",
			want: []string{},
		},
		{
			name: "legacy single guild",
			cfg:  DiscordConfig{GuildID: "guild-1"},
			want: []string{"guild-1"},
		},
		{
			name: "multiple guilds are trimmed and deduplicated",
			cfg:  DiscordConfig{GuildIDs: []string{" guild-1 ", "guild-2", "guild-1", ""}},
			want: []string{"guild-1", "guild-2"},
		},
		{
			name: "list takes precedence over legacy setting",
			cfg:  DiscordConfig{GuildID: "legacy", GuildIDs: []string{"guild-1"}},
			want: []string{"guild-1"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.cfg.AllowedGuildIDs(); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("AllowedGuildIDs() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestDatabaseDSN(t *testing.T) {
	t.Run("URL takes precedence when set", func(t *testing.T) {
		c := DatabaseConfig{URL: "postgres://u:p@example:5432/db?sslmode=require", Host: "ignored"}
		if got := c.DSN(); got != "postgres://u:p@example:5432/db?sslmode=require" {
			t.Fatalf("DSN() = %q, want the explicit URL", got)
		}
	})

	t.Run("assembles from parts when URL empty", func(t *testing.T) {
		c := DatabaseConfig{Host: "db-host", Port: 5432, User: "bot", Password: "s3cret", Name: "botdb", SSLMode: "disable"}
		want := "postgres://bot:s3cret@db-host:5432/botdb?sslmode=disable"
		if got := c.DSN(); got != want {
			t.Fatalf("DSN() = %q, want %q", got, want)
		}
	})

	t.Run("escapes special characters in the password", func(t *testing.T) {
		c := DatabaseConfig{Host: "h", Port: 5432, User: "u", Password: "p@ss:w/rd", Name: "d", SSLMode: "disable"}
		got := c.DSN()
		if got != "postgres://u:p%40ss%3Aw%2Frd@h:5432/d?sslmode=disable" {
			t.Fatalf("DSN() = %q, want percent-escaped password", got)
		}
	})
}

func TestLiteLLMModelResolvers(t *testing.T) {
	t.Run("falls back to ChatModel when task models are empty", func(t *testing.T) {
		c := LiteLLMConfig{ChatModel: "dnd-chat"}
		for name, got := range map[string]string{
			"Notes":   c.Notes(),
			"Recap":   c.Recap(),
			"Lore":    c.Lore(),
			"Ask":     c.Ask(),
			"State":   c.State(),
			"Copilot": c.CopilotModelRoute(),
		} {
			if got != "dnd-chat" {
				t.Errorf("%s() = %q, want fallback %q", name, got, "dnd-chat")
			}
		}
	})

	t.Run("task-specific models override the default", func(t *testing.T) {
		c := LiteLLMConfig{
			ChatModel:    "dnd-chat",
			NotesModel:   "dnd-notes",
			RecapModel:   "dnd-recap",
			LoreModel:    "dnd-lore",
			AskModel:     "dnd-ask",
			StateModel:   "dnd-state",
			CopilotModel: "dnd-copilot",
		}
		cases := map[string]struct{ got, want string }{
			"Notes":   {c.Notes(), "dnd-notes"},
			"Recap":   {c.Recap(), "dnd-recap"},
			"Lore":    {c.Lore(), "dnd-lore"},
			"Ask":     {c.Ask(), "dnd-ask"},
			"State":   {c.State(), "dnd-state"},
			"Copilot": {c.CopilotModelRoute(), "dnd-copilot"},
		}
		for name, tc := range cases {
			if tc.got != tc.want {
				t.Errorf("%s() = %q, want %q", name, tc.got, tc.want)
			}
		}
	})

	t.Run("whitespace-only task models fall back", func(t *testing.T) {
		c := LiteLLMConfig{ChatModel: "dnd-chat", NotesModel: "   ", CopilotModel: "  \t "}
		if got := c.Notes(); got != "dnd-chat" {
			t.Errorf("Notes() = %q, want fallback %q", got, "dnd-chat")
		}
		if got := c.CopilotModelRoute(); got != "dnd-chat" {
			t.Errorf("CopilotModelRoute() = %q, want fallback %q", got, "dnd-chat")
		}
	})
}

// TestLiteLLMTokenBudgets guards the completeness knobs: a 0/negative max_tokens
// would be sent verbatim and let the provider pick a tiny default, which is how
// session notes ended up cut off mid-sentence and extraction JSON unparseable.
func TestLiteLLMTokenBudgets(t *testing.T) {
	// Every resolver must fall back to a positive default when unset or negative.
	var zero LiteLLMConfig
	neg := LiteLLMConfig{
		NotesMaxTokens:   -1,
		StateMaxTokens:   -1,
		CriticMaxTokens:  -1,
		LoreMaxTokens:    -1,
		AskMaxTokens:     -1,
		RecapMaxTokens:   -1,
		PrepMaxTokens:    -1,
		ChatMaxTokens:    -1,
		CopilotMaxTokens: -1,
	}
	defaults := map[string]struct {
		got, want int
	}{
		"Notes":   {zero.NotesTokens(), defaultNotesMaxTokens},
		"State":   {zero.StateTokens(), defaultStateMaxTokens},
		"Critic":  {zero.CriticTokens(), defaultCriticMaxTokens},
		"Lore":    {zero.LoreTokens(), defaultLoreMaxTokens},
		"Ask":     {zero.AskTokens(), defaultAskMaxTokens},
		"Recap":   {zero.RecapTokens(), defaultRecapMaxTokens},
		"Prep":    {zero.PrepTokens(), defaultPrepMaxTokens},
		"Chat":    {zero.ChatTokens(), defaultChatMaxTokens},
		"Copilot": {zero.CopilotTokens(), defaultCopilotMaxTokens},
	}
	for name, tc := range defaults {
		if tc.got != tc.want {
			t.Errorf("%sTokens() unset = %d, want default %d", name, tc.got, tc.want)
		}
		if tc.got <= 0 {
			t.Errorf("%sTokens() default must be positive, got %d", name, tc.got)
		}
	}
	negatives := map[string]struct {
		got, want int
	}{
		"Notes":   {neg.NotesTokens(), defaultNotesMaxTokens},
		"State":   {neg.StateTokens(), defaultStateMaxTokens},
		"Critic":  {neg.CriticTokens(), defaultCriticMaxTokens},
		"Lore":    {neg.LoreTokens(), defaultLoreMaxTokens},
		"Ask":     {neg.AskTokens(), defaultAskMaxTokens},
		"Recap":   {neg.RecapTokens(), defaultRecapMaxTokens},
		"Prep":    {neg.PrepTokens(), defaultPrepMaxTokens},
		"Chat":    {neg.ChatTokens(), defaultChatMaxTokens},
		"Copilot": {neg.CopilotTokens(), defaultCopilotMaxTokens},
	}
	for name, tc := range negatives {
		if tc.got != tc.want {
			t.Errorf("%sTokens() negative = %d, want default %d", name, tc.got, tc.want)
		}
	}

	// A configured positive value must be honoured verbatim.
	set := LiteLLMConfig{
		NotesMaxTokens:   1,
		StateMaxTokens:   2,
		CriticMaxTokens:  3,
		LoreMaxTokens:    4,
		AskMaxTokens:     5,
		RecapMaxTokens:   6,
		PrepMaxTokens:    7,
		ChatMaxTokens:    8,
		CopilotMaxTokens: 9,
	}
	overrides := map[string]struct {
		got, want int
	}{
		"Notes":   {set.NotesTokens(), 1},
		"State":   {set.StateTokens(), 2},
		"Critic":  {set.CriticTokens(), 3},
		"Lore":    {set.LoreTokens(), 4},
		"Ask":     {set.AskTokens(), 5},
		"Recap":   {set.RecapTokens(), 6},
		"Prep":    {set.PrepTokens(), 7},
		"Chat":    {set.ChatTokens(), 8},
		"Copilot": {set.CopilotTokens(), 9},
	}
	for name, tc := range overrides {
		if tc.got != tc.want {
			t.Errorf("%sTokens() = %d, want configured %d", name, tc.got, tc.want)
		}
	}

	// The extraction budget must exceed the notes budget: extraction re-states
	// every proposal as JSON with evidence quotes, so it is the larger output.
	if defaultStateMaxTokens <= defaultNotesMaxTokens {
		t.Errorf("state budget (%d) should exceed notes budget (%d)", defaultStateMaxTokens, defaultNotesMaxTokens)
	}
	// /prep renders five sections into an embed, so it needs more room than the
	// single-answer interactive commands.
	if defaultPrepMaxTokens <= defaultChatMaxTokens {
		t.Errorf("prep budget (%d) should exceed the plain chat budget (%d)", defaultPrepMaxTokens, defaultChatMaxTokens)
	}
}

// TestInteractiveBudgetsLeaveRoomToThink pins the fix for /prep cutting off
// halfway: current models think on every request and that thinking is billed
// against max_tokens, so a budget sized only for the visible reply runs out
// before the reply is written. Every interactive budget must cover its visible
// size plus the thinking headroom.
func TestInteractiveBudgetsLeaveRoomToThink(t *testing.T) {
	for name, tc := range map[string]struct{ budget, visible int }{
		"Prep":    {defaultPrepMaxTokens, 2 * embedReplyTokens},
		"Recap":   {defaultRecapMaxTokens, embedReplyTokens},
		"Lore":    {defaultLoreMaxTokens, messageReplyTokens},
		"Ask":     {defaultAskMaxTokens, messageReplyTokens},
		"Chat":    {defaultChatMaxTokens, chatReplyTokens},
		"Critic":  {defaultCriticMaxTokens, criticReplyTokens},
		"Copilot": {defaultCopilotMaxTokens, copilotReplyTokens},
	} {
		if tc.budget < tc.visible+thinkingHeadroomTokens {
			t.Errorf("%s budget %d leaves less than %d tokens to think beyond its %d visible",
				name, tc.budget, thinkingHeadroomTokens, tc.visible)
		}
	}
}

// TestTokenBudgetTagsMatchDefaults guards the two places a default lives: the
// envconfig tag is what a deployment with the variable unset actually gets,
// and the constant is the resolver's fallback. If they drift, raising one
// silently leaves the other at the old, too-small value.
func TestTokenBudgetTagsMatchDefaults(t *testing.T) {
	var c LiteLLMConfig
	if err := envconfig.Process("", &c); err != nil {
		t.Fatalf("process defaults: %v", err)
	}
	for name, tc := range map[string]struct{ tag, def int }{
		"Notes":   {c.NotesMaxTokens, defaultNotesMaxTokens},
		"State":   {c.StateMaxTokens, defaultStateMaxTokens},
		"Critic":  {c.CriticMaxTokens, defaultCriticMaxTokens},
		"Lore":    {c.LoreMaxTokens, defaultLoreMaxTokens},
		"Ask":     {c.AskMaxTokens, defaultAskMaxTokens},
		"Recap":   {c.RecapMaxTokens, defaultRecapMaxTokens},
		"Prep":    {c.PrepMaxTokens, defaultPrepMaxTokens},
		"Chat":    {c.ChatMaxTokens, defaultChatMaxTokens},
		"Copilot": {c.CopilotMaxTokens, defaultCopilotMaxTokens},
	} {
		if tc.tag != tc.def {
			t.Errorf("%s: envconfig default %d != resolver default %d", name, tc.tag, tc.def)
		}
	}
}

// TestBroadcastWebhookTimeoutResolver guards that BROADCAST_WEBHOOK_TIMEOUT
// falls back to defaultBroadcastWebhookTimeout when unset or non-positive and
// honours positive overrides.
func TestBroadcastWebhookTimeoutResolver(t *testing.T) {
	var zero BroadcastConfig
	if got := zero.WebhookTimeout(); got != defaultBroadcastWebhookTimeout {
		t.Errorf("unset WebhookTimeout() = %v, want %v", got, defaultBroadcastWebhookTimeout)
	}
	neg := BroadcastConfig{WebhookTimeoutDuration: -5 * time.Second}
	if got := neg.WebhookTimeout(); got != defaultBroadcastWebhookTimeout {
		t.Errorf("negative WebhookTimeout() = %v, want %v", got, defaultBroadcastWebhookTimeout)
	}
	custom := BroadcastConfig{WebhookTimeoutDuration: 25 * time.Second}
	if got := custom.WebhookTimeout(); got != 25*time.Second {
		t.Errorf("custom WebhookTimeout() = %v, want 25s", got)
	}
	var fromEnv BroadcastConfig
	if err := envconfig.Process("", &fromEnv); err != nil {
		t.Fatalf("envconfig.Process: %v", err)
	}
	if fromEnv.WebhookTimeoutDuration != defaultBroadcastWebhookTimeout {
		t.Errorf("envconfig default = %v, want %v", fromEnv.WebhookTimeoutDuration, defaultBroadcastWebhookTimeout)
	}
}

// TestVTTConfigParsedAllowedOrigins guards that VTT_BRIDGE_ALLOWED_ORIGINS
// defaults to empty (CORS disabled) and parses comma-separated origins by
// trimming whitespace, dropping empty entries, and deduplicating in order.
func TestVTTConfigParsedAllowedOrigins(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "empty disables CORS",
			raw:  "",
			want: []string{},
		},
		{
			name: "whitespace and commas only disables CORS",
			raw:  " ,  , ",
			want: []string{},
		},
		{
			name: "single origin trimmed",
			raw:  " http://127.0.0.1:30000 ",
			want: []string{"http://127.0.0.1:30000"},
		},
		{
			name: "multiple origins trimmed and deduplicated preserving order",
			raw:  "http://127.0.0.1:30000, http://localhost:30000 , ,http://127.0.0.1:30000,https://vtt.example.com",
			want: []string{"http://127.0.0.1:30000", "http://localhost:30000", "https://vtt.example.com"},
		},
		{
			name: "wildcard star is stripped",
			raw:  "*, http://127.0.0.1:30000, *",
			want: []string{"http://127.0.0.1:30000"},
		},
		{
			name: "only wildcard star disables CORS",
			raw:  " * ",
			want: []string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := VTTConfig{AllowedOrigins: tc.raw}
			if got := cfg.ParsedAllowedOrigins(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParsedAllowedOrigins() = %v, want %v", got, tc.want)
			}
		})
	}

	var fromEnv VTTConfig
	if err := envconfig.Process("", &fromEnv); err != nil {
		t.Fatalf("envconfig.Process: %v", err)
	}
	if fromEnv.AllowedOrigins != "" {
		t.Errorf("envconfig default AllowedOrigins = %q, want empty", fromEnv.AllowedOrigins)
	}
}
