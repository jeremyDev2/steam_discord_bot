// Live smoke test (SPEC.md §5.4, ticket 06).
//
// This is the ONE test in the repo that talks to the real SteamSpy,
// Steam and (optionally) Discord APIs. It is gated behind the
// LIVE_SMOKE environment flag: without it the test is skipped, so
// `go test ./...` stays hermetic, fast, offline and flake-free.
//
// Run it deliberately before a release:
//
//	LIVE_SMOKE=1 go test ./internal/livesmoke/ -run TestLiveSmoke -v
//
// Optionally, with DISCORD_TOKEN (and CHANNEL_ID) in the environment,
// it also verifies Discord authentication read-only — it fetches the
// bot user (@me) and the channel, and posts nothing.
package livesmoke_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

// smokeAppIDs are a small fixed set of well-known, long-lived paid
// base games used to verify the real appdetails response shape:
// Portal (400) and Portal 2 (620) have had stable `type: game`,
// non-free `appdetails` entries with price_overview in both regions
// for years. Their current discount state is irrelevant — the smoke
// test checks shape, not sale status.
var smokeAppIDs = []int{400, 620}

// liveEnabled reports whether LIVE_SMOKE opts in to real network calls.
func liveEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LIVE_SMOKE"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// TestLiveSmoke hits the real APIs. Skipped by default; see the file
// comment for how to run it.
func TestLiveSmoke(t *testing.T) {
	if !liveEnabled() {
		t.Skip("live smoke test disabled: set LIVE_SMOKE=1 to hit the real Steam/SteamSpy/Discord APIs")
	}

	// One generous deadline for the whole smoke run: a SteamSpy page
	// plus a handful of appdetails calls is normally seconds, but a
	// slow first hop should fail by timeout, not hang forever.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	t.Run("SteamSpy first catalog page", func(t *testing.T) {
		client := catalog.NewClient("")
		games, err := client.FetchPage(ctx, 0)
		require.NoError(t, err, "fetch first SteamSpy page from the real API")
		require.NotEmpty(t, games, "real SteamSpy page 0 must return entries")

		// At least the first entry must carry the fields the bot
		// relies on (appid/name/positive/negative).
		var sample catalog.Game
		for _, g := range games {
			if g.AppID > 0 {
				sample = g
				break
			}
		}
		require.NotZero(t, sample.AppID, "a page-0 entry must have a positive appid")
		require.NotEmpty(t, sample.Name, "a page-0 entry must have a name")
		t.Logf("SteamSpy page 0: %d entries; sample app %d %q (%d reviews)",
			len(games), sample.AppID, sample.Name, sample.TotalReviews)
	})

	t.Run("Steam appdetails UA and US", func(t *testing.T) {
		client := steam.NewClient("")
		for _, appID := range smokeAppIDs {
			for _, cc := range []string{steam.RegionUA, steam.RegionUS} {
				d, err := client.FetchAppDetails(ctx, appID, cc)
				require.NoError(t, err, "app %d cc=%s from the real Steam API should succeed", appID, cc)
				require.NotNil(t, d)
				require.NotEmpty(t, d.Name, "app %d cc=%s should have a name", appID, cc)
				require.NotEmpty(t, d.Type, "app %d cc=%s should have a type", appID, cc)
				require.True(t, d.IsPaidBaseGame(),
					"app %d should still be a paid base game, got type=%q is_free=%v", appID, d.Type, d.IsFree)
				require.NotNil(t, d.Price,
					"app %d cc=%s should carry price_overview", appID, cc)
				require.NotEmpty(t, d.Price.FinalFormatted,
					"app %d cc=%s should carry a formatted final price", appID, cc)
				t.Logf("app %d cc=%s: %q type=%q discount=%d final=%q",
					appID, cc, d.Name, d.Type, d.DiscountPercent(), d.Price.FinalFormatted)
			}
		}
	})

	// Discord is optional: only checked when credentials are in the
	// environment, and strictly read-only (fetches, never posts), so
	// running the smoke test can never spam a real channel.
	t.Run("Discord read-only authentication", func(t *testing.T) {
		token := strings.TrimSpace(os.Getenv("DISCORD_TOKEN"))
		if token == "" {
			t.Log("DISCORD_TOKEN not set — skipping read-only Discord check (Steam/SteamSpy checks above still ran)")
			return
		}

		session, err := discordgo.New("Bot " + token)
		require.NoError(t, err, "create Discord session from DISCORD_TOKEN")

		me, err := session.User("@me")
		require.NoError(t, err, "GET /users/@me must succeed with the configured token")
		require.NotEmpty(t, me.ID, "bot user @me must have an ID")
		t.Logf("Discord auth OK: bot user %q (id %s)", me.Username, me.ID)

		channelID := strings.TrimSpace(os.Getenv("CHANNEL_ID"))
		if channelID == "" {
			t.Log("CHANNEL_ID not set — skipping channel fetch check")
			return
		}
		ch, err := session.Channel(channelID)
		require.NoError(t, err, "GET channel %s must succeed for the bot", channelID)
		require.Equal(t, channelID, ch.ID)
		t.Logf("Discord channel OK: %q (%s) in guild %s", ch.Name, ch.ID, ch.GuildID)
	})
}
