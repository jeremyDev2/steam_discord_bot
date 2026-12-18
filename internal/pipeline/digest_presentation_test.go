package pipeline_test

// Presentation tests for the rich-embed digest (item 12): the
// channel message is one compact embed (title, Steam colour,
// scan timestamp, footer) whose description carries the rich
// lines — clickable game names, bold current prices and
// struck-through originals plumbed from Steam's
// initial_formatted — and never plain message content. Selection,
// capping, "+N more" and state advancement are unchanged (covered
// in digest_integration_test.go); these tests pin the new shape.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/digest"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
)

func TestIntegrationDigestPostsSingleRichEmbed(t *testing.T) {
	// rateLimitWorld: game 400 deepened 25% -> 50%, game 401 new —
	// the pending digest is exactly those two games.
	svc, _, _, _ := rateLimitWorld(t)
	sender := &fakeSender{}

	before := time.Now()
	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	after := time.Now()
	require.NoError(t, err)
	assert.Equal(t, 2, result.Shown)
	assert.True(t, result.Posted)

	msgs := sender.sent()
	require.Len(t, msgs, 1, "a normal digest is a single channel message")
	assertMessagesWithinEmbedLimits(t, msgs)
	assert.Empty(t, msgs[0].message.Content,
		"the digest carries no plain content — only the rich embed (no link previews)")

	embeds := sender.embeds()
	require.Len(t, embeds, 1)
	e := embeds[0]
	assert.Equal(t, "Steam Sales Digest", e.Title)
	assert.Equal(t, digest.SteamEmbedColor, e.Color)
	assert.False(t, e.Timestamp.Before(before), "embed timestamp is the scan/post time")
	assert.False(t, after.Before(e.Timestamp), "embed timestamp is the scan/post time")
	assert.Equal(t, "2 games", e.FooterText)
	assert.Equal(t, []string{
		"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
		"[Game 401](https://store.steampowered.com/app/401/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
	}, sender.lines(), "bold current prices, struck-through originals from initial_formatted")
}

func TestIntegrationDigestEmbedFooterAndMoreLineWhenCapped(t *testing.T) {
	specs := make([]digestGameSpec, 0, 17)
	for i := 0; i < 17; i++ {
		specs = append(specs, discountedSpec(400+i, 20_000+i*1000, 25))
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err)
	assert.Equal(t, 15, result.Shown)
	assert.Equal(t, 2, result.LeftOut)

	embeds := sender.embeds()
	require.Len(t, embeds, 1)
	assert.Equal(t, "Showing 15 of 17 games • +2 more", embeds[0].FooterText,
		"footer summarises the deal count and the truncation")
	lines := sender.lines()
	require.Len(t, lines, 16)
	assert.Equal(t, "+2 more", lines[15], "the +N more line still closes the digest")
}

func TestIntegrationDigestNoDealsPostsNoEmbed(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	// Both sales already reported at this exact discount: steady.
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{400: 50, 401: 50},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err)
	assert.Equal(t, 0, result.Shown)
	assert.Empty(t, sender.sent(), "no deals: no message and no embed (silence means nothing new)")
	assert.Empty(t, sender.embeds())
}
