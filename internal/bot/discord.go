package bot

import (
	"context"
	"fmt"
	"time"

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

// DeferEphemeral acknowledges the interaction ephemerally without
// content yet (DeferredChannelMessageWithSource = Discord's
// "thinking…" state, owned by the invoking user because the
// ephemeral flag is set). The real reply arrives later via
// EditEphemeralReply. This must happen within Discord's ~3 second
// first-response window — Handle calls it before Dispatch for
// slow commands.
func (r discordResponder) DeferEphemeral(interaction *discordgo.Interaction) error {
	return r.session.InteractionRespond(interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	})
}

// EditEphemeralReply replaces the deferred first reply with the
// final content. InteractionResponseEdit edits the "@original"
// interaction message, which is exactly the deferred placeholder.
func (r discordResponder) EditEphemeralReply(interaction *discordgo.Interaction, content string) error {
	_, err := r.session.InteractionResponseEdit(interaction, &discordgo.WebhookEdit{
		Content: &content,
	})
	return err
}

// Embed is one transport-agnostic rich embed attached to a
// channel message: the fields the digest presentation uses. The
// production adapter below translates it to a
// discordgo.MessageEmbed; tests record it verbatim.
type Embed struct {
	Title       string
	Description string
	Color       int
	Timestamp   time.Time
	FooterText  string
}

// Message is one channel message to post: plain content (used for
// the short scan-failure notices) and/or rich embeds (used for
// the digest itself). At most one of the two is set by callers.
type Message struct {
	Content string
	Embeds  []Embed
}

// MessageSender posts a message to a Discord channel. This is the
// one deliberate interface in the design (SPEC.md §5.3):
// production code talks to the real Discord API through the
// adapter below, while the digest pipeline and its tests depend
// only on this tiny seam — tests substitute a fake that records
// messages instead of calling Discord.
//
// Note the difference from Responder: a digest message is a normal
// channel message, not an interaction reply, so it persists in the
// channel for everyone to see.
type MessageSender interface {
	SendMessage(channelID string, message Message) error
}

// discordSender is the production MessageSender, backed directly
// by a discordgo session.
type discordSender struct {
	session *discordgo.Session
}

// NewDiscordSender wraps a discordgo session as a MessageSender.
func NewDiscordSender(session *discordgo.Session) MessageSender {
	return &discordSender{session: session}
}

// SendMessage posts message to the given channel through
// ChannelMessageSendComplex, always with Discord's suppress-embeds
// flag set (see buildMessageSend).
func (s *discordSender) SendMessage(channelID string, message Message) error {
	if s.session == nil {
		return fmt.Errorf("bot: Discord session is required to send a message")
	}
	_, err := s.session.ChannelMessageSendComplex(channelID, buildMessageSend(message))
	return err
}

// buildMessageSend translates a Message to the discordgo payload.
//
// The Flags field is always discordgo.MessageFlagsSuppressEmbeds
// (Discord's SUPPRESS_EMBEDS, 1<<2): without it Discord
// auto-renders a large preview card for every Steam store link in
// the message, burying the digest under one card per game. The
// flag suppresses those auto-generated link previews only — the
// embeds attached explicitly in Embeds (the digest's own rich
// embed) still render, and the Markdown game links stay clickable.
func buildMessageSend(message Message) *discordgo.MessageSend {
	send := &discordgo.MessageSend{
		Content: message.Content,
		Flags:   discordgo.MessageFlagsSuppressEmbeds,
	}
	for _, e := range message.Embeds {
		embed := &discordgo.MessageEmbed{
			Title:       e.Title,
			Description: e.Description,
			Color:       e.Color,
		}
		if !e.Timestamp.IsZero() {
			embed.Timestamp = e.Timestamp.Format(time.RFC3339)
		}
		if e.FooterText != "" {
			embed.Footer = &discordgo.MessageEmbedFooter{Text: e.FooterText}
		}
		send.Embeds = append(send.Embeds, embed)
	}
	return send
}

// slowCommands are the commands whose handlers do network scans
// that can far outlast Discord's first-response window. They get a
// deferred ephemeral acknowledgement; fast commands (/help) reply
// directly.
func isSlowCommand(command string) bool {
	switch command {
	case "digest", "rescan", "refresh-catalog":
		return true
	default:
		return false
	}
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

	// Slow commands (scans) must be acknowledged within Discord's
	// ~3 second window, before any work happens: defer ephemerally
	// first, then edit that reply with the outcome below. If the
	// Responder cannot defer (a test fake), fall back to replying
	// after Dispatch exactly as before.
	deferred := false
	var deferredResponder DeferredResponder
	if b.responder != nil && isSlowCommand(data.Name) {
		if dr, ok := b.responder.(DeferredResponder); ok {
			if err := dr.DeferEphemeral(i.Interaction); err != nil {
				b.logger.Error("failed to defer interaction reply",
					"command", data.Name, "error", err)
			} else {
				deferred, deferredResponder = true, dr
			}
		}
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
	if deferred {
		if err := deferredResponder.EditEphemeralReply(i.Interaction, reply); err != nil {
			b.logger.Error("failed to edit deferred interaction reply",
				"command", data.Name, "error", err)
		}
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
