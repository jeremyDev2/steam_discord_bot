package bot

import (
	"context"

	"github.com/bwmarrin/discordgo"
)

// discordResponder is the production Responder: it answers an
// interaction through the live discordgo session, as an ephemeral
// message (MessageFlagsEphemeral means only the invoking user sees it).
type discordResponder struct {
	session *discordgo.Session
}

// NewDiscordResponder wraps a discordgo session as a Responder.
func NewDiscordResponder(session *discordgo.Session) Responder {
	return discordResponder{session: session}
}

// RespondEphemeral sends content as an ephemeral interaction reply.
func (r discordResponder) RespondEphemeral(interaction *discordgo.Interaction, content string) error {
	return r.session.InteractionRespond(interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

// Handle is the discordgo event handler registered with
// session.AddHandler. Its signature must match discordgo's handler
// convention; the session argument is unused because the Responder
// already holds the session.
func (b *Bot) Handle(_ *discordgo.Session, i *discordgo.InteractionCreate) {
	b.handleInteraction(context.Background(), i)
}

// handleInteraction translates a Discord interaction into a Request,
// runs it through Dispatch (which enforces owner-only use), and sends
// the resulting reply ephemerally.
func (b *Bot) handleInteraction(ctx context.Context, i *discordgo.InteractionCreate) {
	if i == nil || i.Interaction == nil {
		return
	}
	// Only slash commands are handled here. This check must come
	// before touching the interaction data: discordgo's
	// ApplicationCommandData() panics for other interaction types.
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	data, ok := i.Data.(discordgo.ApplicationCommandInteractionData)
	if !ok {
		b.logger.Error("interaction data is not application command data")
		return
	}

	reply, _ := b.Dispatch(ctx, Request{
		UserID:      interactionUserID(i.Interaction),
		Command:     data.Name,
		Full:        boolOption(data, "full"),
		Interaction: i.Interaction,
	})

	if b.responder == nil {
		b.logger.Error("no responder configured; cannot reply to interaction",
			"command", data.Name)
		return
	}
	if err := b.responder.RespondEphemeral(i.Interaction, reply); err != nil {
		b.logger.Error("failed to reply to interaction",
			"command", data.Name, "error", err)
	}
}

// interactionUserID returns the ID of the user who invoked the
// interaction. In a guild the user arrives as i.Member.User (i.User
// is nil); in a DM it is the other way round — check both, in that
// order. This trips up many first discordgo bots.
func interactionUserID(i *discordgo.Interaction) string {
	if i == nil {
		return ""
	}
	if i.Member != nil && i.Member.User != nil {
		return i.Member.User.ID
	}
	if i.User != nil {
		return i.User.ID
	}
	return ""
}

// boolOption reads a boolean slash-command option by name, returning
// false when the option is absent or not a boolean. It uses a safe
// type assertion rather than discordgo's BoolValue(), which panics
// when the option's declared type is not boolean.
func boolOption(data discordgo.ApplicationCommandInteractionData, name string) bool {
	opt := data.GetOption(name)
	if opt == nil || opt.Type != discordgo.ApplicationCommandOptionBoolean {
		return false
	}
	v, _ := opt.Value.(bool)
	return v
}
