package gateway

import (
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"
)

// TestBroadcastCommandHasPreviouslyOnSubcommandAndHelpCoverage verifies that
// /broadcast defines the guild-only previously-on subcommand with its optional
// include_art flag and that /help surfaces it automatically.
func TestBroadcastCommandHasPreviouslyOnSubcommandAndHelpCoverage(t *testing.T) {
	if isDMCommand("broadcast") {
		t.Fatal("/broadcast must remain guild-only (not DM-capable)")
	}

	var broadcastCmd *discord.SlashCommandCreate
	for _, c := range allCommandDefs() {
		if c.Name == "broadcast" {
			cp := c
			broadcastCmd = &cp
			break
		}
	}
	if broadcastCmd == nil {
		t.Fatal("broadcast command missing from allCommandDefs()")
	}

	var foundSub *discord.ApplicationCommandOptionSubCommand
	for _, opt := range broadcastCmd.Options {
		if sub, ok := opt.(discord.ApplicationCommandOptionSubCommand); ok && sub.Name == "previously-on" {
			cp := sub
			foundSub = &cp
			break
		}
	}
	if foundSub == nil {
		t.Fatal("/broadcast missing previously-on subcommand")
	}

	foundIncludeArt := false
	for _, opt := range foundSub.Options {
		if b, ok := opt.(discord.ApplicationCommandOptionBool); ok && b.Name == "include_art" {
			foundIncludeArt = true
			if b.Required {
				t.Error("include_art option should be optional")
			}
		}
	}
	if !foundIncludeArt {
		t.Error("/broadcast previously-on missing boolean include_art option")
	}

	// Verify /help command:broadcast detail surfaces previously-on.
	helpEmbed := commandDetailEmbed("broadcast")
	var joined strings.Builder
	joined.WriteString(helpEmbed.Description)
	for _, f := range helpEmbed.Fields {
		joined.WriteString("\n")
		joined.WriteString(f.Name)
		joined.WriteString("\n")
		joined.WriteString(f.Value)
	}
	if !strings.Contains(joined.String(), "previously-on") {
		t.Errorf("/help command:broadcast missing previously-on; got:\n%s", joined.String())
	}
}

// TestBroadcastPreviouslyOnRequiresManageGuild guards the DM RBAC gate used by
// handleBroadcast before routing to previously-on.
func TestBroadcastPreviouslyOnRequiresManageGuild(t *testing.T) {
	if memberCanManageGuild(nil) {
		t.Error("nil member must not pass Manage Server gate")
	}
	regular := &discord.ResolvedMember{Permissions: discord.PermissionSendMessages}
	if memberCanManageGuild(regular) {
		t.Error("regular member without Manage Server must not pass gate")
	}
	manager := &discord.ResolvedMember{Permissions: discord.PermissionManageGuild}
	if !memberCanManageGuild(manager) {
		t.Error("member with PermissionManageGuild must pass gate")
	}
	admin := &discord.ResolvedMember{Permissions: discord.PermissionAdministrator}
	if !memberCanManageGuild(admin) {
		t.Error("member with PermissionAdministrator must pass gate")
	}
}
