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

// fakeDeferredResponder records the defer-then-edit flow used for
// slow commands, alongside the direct reply path.
type fakeDeferredResponder struct {
	defers   int
	edits    []string
	replies  []string
	deferErr error
}

func (f *fakeDeferredResponder) RespondEphemeral(_ *discordgo.Interaction, content string) error {
	f.replies = append(f.replies, content)
	return nil
}

func (f *fakeDeferredResponder) DeferEphemeral(_ *discordgo.Interaction) error {
	f.defers++
	return f.deferErr
}

func (f *fakeDeferredResponder) EditEphemeralReply(_ *discordgo.Interaction, content string) error {
	f.edits = append(f.edits, content)
	return nil
}

func newDeferredBot() (*bot.Bot, *fakeDeferredResponder) {
	responder := &fakeDeferredResponder{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return bot.New(ownerID, responder, logger), responder
}

func TestHandleSlowCommandDefersThenEdits(t *testing.T) {
	b, responder := newDeferredBot()
	b.Register("refresh-catalog", func(_ context.Context, _ bot.Request) (string, error) {
		return "Catalog refreshed: 3 popular paid games qualified (1 currently discounted).", nil
	})

	b.Handle(nil, guildInteraction(ownerID, "refresh-catalog"))

	assert.Equal(t, 1, responder.defers, "slow commands are acknowledged before the work")
	require.Equal(t, []string{"Catalog refreshed: 3 popular paid games qualified (1 currently discounted)."}, responder.edits)
	assert.Empty(t, responder.replies, "a deferred reply is edited, not responded to twice")
}

func TestHandleFastCommandRepliesDirectlyWithoutDefer(t *testing.T) {
	b, responder := newDeferredBot()

	b.Handle(nil, guildInteraction(ownerID, "help"))

	assert.Equal(t, 0, responder.defers)
	assert.Equal(t, []string{bot.HelpMessage}, responder.replies)
	assert.Empty(t, responder.edits)
}

func TestHandleDeferFailureFallsBackToDirectReply(t *testing.T) {
	b, responder := newDeferredBot()
	responder.deferErr = errors.New("interaction expired")
	b.Register("refresh-catalog", func(_ context.Context, _ bot.Request) (string, error) {
		return "refresh reply", nil
	})

	assert.NotPanics(t, func() {
		b.Handle(nil, guildInteraction(ownerID, "refresh-catalog"))
	})
	require.Equal(t, []string{"refresh reply"}, responder.replies)
	assert.Empty(t, responder.edits)
}
