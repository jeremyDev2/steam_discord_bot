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

const (
	ownerID = "987654321098765432"
	otherID = "123456789012345678"
)

// fakeResponder records ephemeral replies instead of talking to Discord.
type fakeResponder struct {
	replies []fakeReply
	err     error // when set, RespondEphemeral fails with it
}

type fakeReply struct {
	interaction *discordgo.Interaction
	content     string
}

func (f *fakeResponder) RespondEphemeral(interaction *discordgo.Interaction, content string) error {
	f.replies = append(f.replies, fakeReply{interaction: interaction, content: content})
	return f.err
}

// newTestBot builds a Bot with a recording responder and a discarded
// logger; returns both so tests can inspect the replies.
func newTestBot() (*bot.Bot, *fakeResponder) {
	responder := &fakeResponder{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return bot.New(ownerID, responder, logger), responder
}

func TestHelpMessageListsCommandsAndWeeklyDigest(t *testing.T) {
	for _, want := range []string{
		"/digest",
		"full",
		"/rescan",
		"/refresh-catalog",
		"/help",
		"Monday",
		"09:00",
		"Europe/Kyiv",
		"SCAN_LIMIT",
	} {
		assert.Contains(t, bot.HelpMessage, want)
	}
}

func TestDispatchOwnerHelp(t *testing.T) {
	b, _ := newTestBot()

	reply, err := b.Dispatch(context.Background(), bot.Request{UserID: ownerID, Command: "help"})
	require.NoError(t, err)
	assert.Equal(t, bot.HelpMessage, reply)
}

// TestDispatchNonOwnerDeniedAndHandlerNotRun proves the two halves of
// "owner-only": the reply is the denial text, and the command's
// handler is never invoked (so no action is taken).
func TestDispatchNonOwnerDeniedAndHandlerNotRun(t *testing.T) {
	b, _ := newTestBot()

	ran := map[string]bool{}
	counting := func(name string) bot.Handler {
		return func(_ context.Context, _ bot.Request) (string, error) {
			ran[name] = true
			return "should not happen", nil
		}
	}
	for _, cmd := range []string{"help", "digest", "rescan", "refresh-catalog"} {
		b.Register(cmd, counting(cmd))
	}

	for _, cmd := range []string{"help", "digest", "rescan", "refresh-catalog"} {
		reply, err := b.Dispatch(context.Background(), bot.Request{UserID: otherID, Command: cmd})
		require.NoErrorf(t, err, "command %s", cmd)
		assert.Equalf(t, bot.DenialMessage, reply, "command %s", cmd)
	}
	assert.Empty(t, ran, "no handler may run for a non-owner")
}

// TestDispatchStubCommands proves the not-yet-built commands are safe
// stubs for the owner: registered, explained, and doing nothing.
func TestDispatchStubCommands(t *testing.T) {
	b, _ := newTestBot()

	for _, cmd := range []string{"digest", "rescan", "refresh-catalog"} {
		reply, err := b.Dispatch(context.Background(), bot.Request{UserID: ownerID, Command: cmd})
		require.NoError(t, err)
		assert.Containsf(t, reply, cmd, "stub reply for /%s names the command", cmd)
		assert.Containsf(t, reply, "not available yet", "stub reply for /%s", cmd)
	}
}

func TestDispatchUnknownCommandForOwner(t *testing.T) {
	b, _ := newTestBot()

	reply, err := b.Dispatch(context.Background(), bot.Request{UserID: ownerID, Command: "nope"})
	require.NoError(t, err)
	assert.Contains(t, reply, "Unknown command")
}

func TestDispatchHandlerErrorBecomesGenericReply(t *testing.T) {
	b, _ := newTestBot()
	b.Register("help", func(_ context.Context, _ bot.Request) (string, error) {
		return "", errors.New("internal detail that must not reach Discord")
	})

	reply, err := b.Dispatch(context.Background(), bot.Request{UserID: ownerID, Command: "help"})
	require.NoError(t, err)
	assert.Contains(t, reply, "failed")
	assert.NotContains(t, reply, "internal detail")
}

func TestIsOwnerID(t *testing.T) {
	tests := []struct {
		name    string
		ownerID string
		userID  string
		want    bool
	}{
		{name: "same ID", ownerID: ownerID, userID: ownerID, want: true},
		{name: "different ID", ownerID: ownerID, userID: otherID, want: false},
		{name: "empty owner authorises nobody", ownerID: "", userID: ownerID, want: false},
		{name: "empty user is not the owner", ownerID: ownerID, userID: "", want: false},
		{name: "both empty still fails closed", ownerID: "", userID: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, bot.IsOwnerID(tt.ownerID, tt.userID))
		})
	}
}
