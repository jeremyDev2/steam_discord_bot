package bot_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
)

// guildInteraction builds a slash-command interaction as Discord
// sends it inside a guild: the invoking user is in Member.User and
// Interaction.User is nil (see interactionUserID in discord.go).
func guildInteraction(userID, command string, options ...*discordgo.ApplicationCommandInteractionDataOption) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:    "interaction-1",
		Token: "interaction-token",
		Type:  discordgo.InteractionApplicationCommand,
		Data: discordgo.ApplicationCommandInteractionData{
			Name:    command,
			Options: options,
		},
		Member: &discordgo.Member{User: &discordgo.User{ID: userID}},
	}}
}

func TestHandleOwnerHelpViaGuildMember(t *testing.T) {
	b, responder := newTestBot()

	b.Handle(nil, guildInteraction(ownerID, "help"))

	require.Len(t, responder.replies, 1)
	assert.Equal(t, bot.HelpMessage, responder.replies[0].content)
}

func TestHandleNonOwnerGetsEphemeralDenial(t *testing.T) {
	b, responder := newTestBot()

	b.Handle(nil, guildInteraction(otherID, "digest"))

	require.Len(t, responder.replies, 1)
	assert.Equal(t, bot.DenialMessage, responder.replies[0].content)
}

// TestHandleOwnerViaUserField covers the DM shape, where the user
// arrives in Interaction.User instead of Member.User.
func TestHandleOwnerViaUserField(t *testing.T) {
	b, responder := newTestBot()
	interaction := guildInteraction(ownerID, "help")
	interaction.Member = nil
	interaction.User = &discordgo.User{ID: ownerID}

	b.Handle(nil, interaction)

	require.Len(t, responder.replies, 1)
	assert.Equal(t, bot.HelpMessage, responder.replies[0].content)
}

// TestHandleDigestFullOption proves the adapter parses the optional
// `full` boolean option and hands it to the handler in the Request.
func TestHandleDigestFullOption(t *testing.T) {
	b, responder := newTestBot()
	var gotFull bool
	var gotInteraction *discordgo.Interaction
	b.Register("digest", func(_ context.Context, req bot.Request) (string, error) {
		gotFull = req.Full
		gotInteraction = req.Interaction
		return "digest reply", nil
	})

	interaction := guildInteraction(ownerID, "digest",
		&discordgo.ApplicationCommandInteractionDataOption{
			Name:  "full",
			Type:  discordgo.ApplicationCommandOptionBoolean,
			Value: true,
		})
	b.Handle(nil, interaction)

	assert.True(t, gotFull)
	require.NotNil(t, gotInteraction)
	assert.Equal(t, interaction.Interaction.ID, gotInteraction.ID)
	require.Len(t, responder.replies, 1)
	assert.Equal(t, "digest reply", responder.replies[0].content)
}

// TestHandleIgnoresNonCommandInteractions guards the type check that
// must run before discordgo's panicking ApplicationCommandData():
// a ping interaction carries no command data and must be a no-op.
func TestHandleIgnoresNonCommandInteractions(t *testing.T) {
	b, responder := newTestBot()

	b.Handle(nil, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID:   "interaction-1",
		Type: discordgo.InteractionPing,
	}})

	assert.Empty(t, responder.replies)
}

// TestHandleResponderErrorIsLoggedNotFatal: a failed Discord reply
// (network blip, expired token) must not crash the bot's event loop.
func TestHandleResponderErrorIsLoggedNotFatal(t *testing.T) {
	b, responder := newTestBot()
	responder.err = errors.New("discord unavailable")

	assert.NotPanics(t, func() {
		b.Handle(nil, guildInteraction(ownerID, "help"))
	})
	require.Len(t, responder.replies, 1)
}

// TestHandleWithoutResponderDoesNotPanic covers a miswired Bot: with
// no Responder the handler logs and drops the reply instead of crashing.
func TestHandleWithoutResponderDoesNotPanic(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := bot.New(ownerID, nil, logger)

	assert.NotPanics(t, func() {
		b.Handle(nil, guildInteraction(ownerID, "help"))
	})
}

func TestHandleNilInteractionIsNoop(t *testing.T) {
	b, responder := newTestBot()

	b.Handle(nil, nil)
	b.Handle(nil, &discordgo.InteractionCreate{})

	assert.Empty(t, responder.replies)
}
