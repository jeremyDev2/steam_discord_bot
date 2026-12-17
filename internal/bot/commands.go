package bot

import (
	"fmt"

	"github.com/bwmarrin/discordgo"
)

// Commands returns the slash command definitions registered at
// startup. All four commands are registered from ticket 01 on (so
// /help can describe the finished bot); commands whose features land
// in later tickets reply with a stub until then. Descriptions are
// kept short and in English — Discord limits them to 100 characters.
func Commands() []*discordgo.ApplicationCommand {
	return []*discordgo.ApplicationCommand{
		{
			Type:        discordgo.ChatApplicationCommand,
			Name:        "digest",
			Description: "Post a digest of new Steam sales to the configured channel.",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionBoolean,
					Name:        "full",
					Description: "Show every qualifying discount with no cap.",
					Required:    false,
				},
			},
		},
		{
			Type:        discordgo.ChatApplicationCommand,
			Name:        "rescan",
			Description: "Retry the last failed Steam scan and post any pending digest.",
		},
		{
			Type:        discordgo.ChatApplicationCommand,
			Name:        "refresh-catalog",
			Description: "Refresh the catalog of popular Steam games.",
		},
		{
			Type:        discordgo.ChatApplicationCommand,
			Name:        "help",
			Description: "Show help for the Steam sales bot commands.",
		},
	}
}

// CommandAPI is the slice of the discordgo session that command
// registration needs. *discordgo.Session satisfies it directly;
// tests substitute a fake, so registration logic is testable offline.
//
// The variadic ...discordgo.RequestOption parameters must match the
// real session methods exactly, or the session will not satisfy this
// interface.
type CommandAPI interface {
	ApplicationCommands(applicationID, guildID string, options ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error)
	ApplicationCommandCreate(applicationID, guildID string, data *discordgo.ApplicationCommand, options ...discordgo.RequestOption) (*discordgo.ApplicationCommand, error)
	ApplicationCommandEdit(applicationID, guildID, cmdID string, cmd *discordgo.ApplicationCommand, options ...discordgo.RequestOption) (*discordgo.ApplicationCommand, error)
}

// RegisterCommands makes Discord's global commands match Commands():
// existing commands are edited in place, missing ones are created.
//
// Editing rather than blindly creating matters because the bot
// restarts often (restarts, redeploys): creating a command with a
// name that already exists fails or duplicates, while edit-or-create
// is idempotent — running it any number of times converges to the
// same four commands. applicationID is the bot's application ID;
// discordgo examples pass s.State.User.ID (the bot user ID from the
// Ready event) for global registration, and main follows suit.
// Note: Discord can take a while (up to an hour) to propagate new
// global commands to every server — if /help does not appear
// immediately after a first run, that delay is normal.
func RegisterCommands(api CommandAPI, applicationID string) error {
	if applicationID == "" {
		return fmt.Errorf("application ID is required to register commands")
	}

	existing, err := api.ApplicationCommands(applicationID, "")
	if err != nil {
		return fmt.Errorf("list existing commands: %w", err)
	}
	byName := make(map[string]*discordgo.ApplicationCommand, len(existing))
	for _, cmd := range existing {
		byName[cmd.Name] = cmd
	}

	for _, desired := range Commands() {
		if current, ok := byName[desired.Name]; ok {
			if _, err := api.ApplicationCommandEdit(applicationID, "", current.ID, desired); err != nil {
				return fmt.Errorf("edit command %q: %w", desired.Name, err)
			}
			continue
		}
		if _, err := api.ApplicationCommandCreate(applicationID, "", desired); err != nil {
			return fmt.Errorf("create command %q: %w", desired.Name, err)
		}
	}
	return nil
}
