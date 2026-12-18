package bot_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
)

// The production sender with no session must fail cleanly (a
// returned error the digest path can log), never panic.
func TestDiscordSenderNilSessionFailsCleanly(t *testing.T) {
	sender := bot.NewDiscordSender(nil)
	assert.NotNil(t, sender)

	err := sender.SendMessage("123", bot.Message{Content: "hello"})
	assert.ErrorContains(t, err, "session")
}
