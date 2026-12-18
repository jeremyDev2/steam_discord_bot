package bot

import (
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The production payload must always carry Discord's
// SUPPRESS_EMBEDS flag (discordgo.MessageFlagsSuppressEmbeds,
// 1<<2), so the Markdown Steam links inside a message never make
// Discord render one large auto-generated preview card per game.
// The digest's own explicitly attached embeds still render.
func TestBuildMessageSendSuppressesLinkPreviewEmbeds(t *testing.T) {
	stamp := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	send := buildMessageSend(Message{Embeds: []Embed{{
		Title:       "Steam Sales Digest",
		Description: "[Game](https://store.steampowered.com/app/400/) — **-50%**",
		Color:       0x66C0F4,
		Timestamp:   stamp,
		FooterText:  "1 game",
	}}})

	assert.Equal(t, discordgo.MessageFlagsSuppressEmbeds, send.Flags)
	assert.Equal(t, discordgo.MessageFlags(1<<2), send.Flags,
		"SUPPRESS_EMBEDS is flag bit 1<<2")
	assert.NotZero(t, send.Flags&discordgo.MessageFlagsSuppressEmbeds)

	require.Len(t, send.Embeds, 1, "the digest's own embed is still attached")
	e := send.Embeds[0]
	assert.Equal(t, "Steam Sales Digest", e.Title)
	assert.Contains(t, e.Description, "https://store.steampowered.com/app/400/",
		"the clickable game link is kept; only its preview card is suppressed")
	assert.Equal(t, 0x66C0F4, e.Color)
	assert.Equal(t, stamp.Format(time.RFC3339), e.Timestamp)
	require.NotNil(t, e.Footer)
	assert.Equal(t, "1 game", e.Footer.Text)
}

// Plain messages (the scan-failure notices) also go through the
// suppress-embeds payload, and an unset timestamp/footer stay
// unset rather than sending empty strings Discord would reject.
func TestBuildMessageSendPlainContentAlsoSuppressesEmbeds(t *testing.T) {
	send := buildMessageSend(Message{Content: "Steam scan failed. Try /rescan later."})
	assert.Equal(t, discordgo.MessageFlagsSuppressEmbeds, send.Flags)
	assert.Equal(t, "Steam scan failed. Try /rescan later.", send.Content)
	assert.Empty(t, send.Embeds)

	withEmbed := buildMessageSend(Message{Embeds: []Embed{{Title: "T"}}})
	require.Len(t, withEmbed.Embeds, 1)
	assert.Empty(t, withEmbed.Embeds[0].Timestamp, "zero timestamp is omitted")
	assert.Nil(t, withEmbed.Embeds[0].Footer, "empty footer is omitted")
}
