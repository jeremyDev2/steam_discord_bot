package pipeline_test

// Integration tests for ticket 05: failure handling, the
// rate-limit / scan-failed channel notices, and /rescan.
//
// The fake Steam server (from integration_test.go) is flipped
// between healthy, HTTP 429, and mid-scan 500 states between
// runs; the fake Discord sender records every channel message.
// Together they prove the all-or-nothing contract end to end:
// a failed scan posts exactly one notice (never a partial
// digest), advances no per-game state, and /rescan — the same
// digest path with the normal cap — completes the pending digest
// once the fake recovers. No network, Testify throughout.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
	"github.com/jeremyDev2/steam_discord_bot/internal/pipeline"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

// dispatchRescan runs /rescan through the real bot dispatch —
// owner check, ephemeral reply text — with the given sender.
func dispatchRescan(t *testing.T, svc *pipeline.Service, sender *fakeSender, userID string) string {
	t.Helper()
	b := bot.New(ownerID, nil, discardLogger())
	b.Register("rescan", svc.RescanHandler(sender, testChannelID))
	reply, err := b.Dispatch(context.Background(), bot.Request{UserID: userID, Command: "rescan"})
	require.NoError(t, err)
	return reply
}

// rateLimitWorld is the shared seed for the failure tests: two
// discounted games, 400 already reported at 25% (its deepening to
// 50% is the pending digest entry) and 401 not yet reported.
func rateLimitWorld(t *testing.T) (*pipeline.Service, *fakeSteam, *state.Store, string) {
	t.Helper()
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{400: 25},
		HasCompletedFirstDigest:     true,
	}
	store, path := seedStore(t, seed)
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	t.Cleanup(cleanup)
	return svc, st, store, path
}

// Steam rate-limits the scan (HTTP 429 on every attempt): /digest
// posts the rate-limit notice and nothing else, no state advances,
// a /rescan while still limited says so ephemerally and posts the
// notice again, a non-owner /rescan does no work at all, and once
// the fake recovers /rescan posts the pending digest normally.
func TestIntegrationRateLimitedDigestNoticeAndRescanRecovers(t *testing.T) {
	svc, st, store, path := rateLimitWorld(t)
	before := stateBytes(t, path)
	st.setStatus("400|ua", http.StatusTooManyRequests)
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Scan failed: Steam rate-limited the scan — see the channel notice, try /rescan later.", reply)
	require.Len(t, sender.sent(), 1, "exactly one channel notice, no digest")
	assert.Equal(t, sentMessage{channelID: testChannelID, message: bot.Message{Content: pipeline.RateLimitNotice}}, sender.sent()[0])
	assert.Equal(t, []string{pipeline.RateLimitNotice}, sender.lines(),
		"no partial digest lines after a rate-limited scan")
	assert.Equal(t, before, stateBytes(t, path), "a rate-limited scan must not touch state.json")
	assert.Equal(t, map[int]int{400: 25}, store.Snapshot().LastReportedDiscountPercent)

	// /rescan while Steam is still limiting: same notice, still no
	// state advance, ephemeral reply says it is still limited.
	reply = dispatchRescan(t, svc, sender, ownerID)
	assert.Equal(t, "Rescan failed: Steam is still rate-limiting the scan — see the channel notice, try /rescan later.", reply)
	require.Len(t, sender.sent(), 2)
	assert.Equal(t, pipeline.RateLimitNotice, sender.sent()[1].message.Content)
	assert.Equal(t, before, stateBytes(t, path))

	// Non-owner /rescan: denial only — no scan work, no messages.
	callsBefore := len(st.steamCalls())
	reply = dispatchRescan(t, svc, sender, "123456789012345678")
	assert.Equal(t, bot.DenialMessage, reply)
	assert.Len(t, sender.sent(), 2, "a denied /rescan posts nothing")
	assert.Equal(t, callsBefore, len(st.steamCalls()), "a denied /rescan must not scan")

	// Steam recovers: /rescan completes the pending digest flow
	// normally (normal cap, state advances only after the post).
	st.setStatus("400|ua", 0)
	sender.reset()
	reply = dispatchRescan(t, svc, sender, ownerID)
	assert.Equal(t, "Digest sent: 2 games.", reply)
	assert.Equal(t, []string{
		"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
		"[Game 401](https://store.steampowered.com/app/401/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
	}, sender.lines(), "the pending digest posts in full once Steam recovers")
	assert.Equal(t, map[int]int{400: 50, 401: 50}, store.Snapshot().LastReportedDiscountPercent,
		"reported state advances only after the recovered digest posts")
}

// A scan that fails partway (first game fetched fine, second
// game 500s) is all-or-nothing too: the already-fetched game
// must not leak into a partial digest, the generic notice posts,
// state is untouched, and /rescan finishes the job on recovery.
func TestIntegrationMidScanFailurePostsGenericNoticeAndRescanRecovers(t *testing.T) {
	svc, st, store, path := rateLimitWorld(t)
	before := stateBytes(t, path)
	st.setStatus("401|ua", http.StatusInternalServerError) // dies mid-scan, after 400
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Scan failed — see the channel notice, try /rescan later.", reply)
	require.Len(t, sender.sent(), 1, "exactly one channel notice, no partial digest")
	assert.Equal(t, sentMessage{channelID: testChannelID, message: bot.Message{Content: pipeline.ScanFailedNotice}}, sender.sent()[0])
	assert.Equal(t, []string{pipeline.ScanFailedNotice}, sender.lines(),
		"game 400 scanned fine but must not appear in a partial digest")
	assert.Equal(t, before, stateBytes(t, path), "a mid-scan failure must not touch state.json")
	assert.Equal(t, map[int]int{400: 25}, store.Snapshot().LastReportedDiscountPercent)
	assert.Contains(t, st.steamCalls(), "400|us", "the scan really did get partway through")
	assert.NotContains(t, st.steamCalls(), "401|us", "the scan aborted at the failing game")

	st.setStatus("401|ua", 0) // Steam recovers
	sender.reset()
	reply = dispatchRescan(t, svc, sender, ownerID)
	assert.Equal(t, "Digest sent: 2 games.", reply)
	require.Len(t, sender.lines(), 2)
	assert.Equal(t, map[int]int{400: 50, 401: 50}, store.Snapshot().LastReportedDiscountPercent)
}

// At the pipeline seam the failure is classifiable: RunDigest
// returns an error wrapping httpclient.ErrRateLimited with
// ScanFailed/RateLimited set, and a notice that itself fails to
// post is log-only — the scan error, not the notice error, is
// what comes back, and still nothing advances.
func TestRunDigestRateLimitClassificationAndNoticeFailureIsLogOnly(t *testing.T) {
	svc, st, _, path := rateLimitWorld(t)
	before := stateBytes(t, path)
	st.setStatus("400|ua", http.StatusTooManyRequests)
	sender := &fakeSender{failOnCall: 1} // the notice post itself fails

	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.Error(t, err)
	assert.ErrorIs(t, err, httpclient.ErrRateLimited, "429s stay classifiable through every wrap layer")
	assert.True(t, httpclient.IsRateLimited(err))
	assert.True(t, result.ScanFailed)
	assert.True(t, result.RateLimited)
	assert.False(t, result.Posted)
	assert.Equal(t, 0, result.Shown)
	assert.Equal(t, 1, sender.callCount(), "only the notice was attempted; no digest chunk")
	assert.Empty(t, sender.sent())
	assert.Equal(t, before, stateBytes(t, path))

	st.setStatus("400|ua", 0)
	sender.reset()
	result, err = svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err)
	assert.Equal(t, 2, result.Shown)
}

// A transient 429 that clears within the retry budget must not
// fail the scan at all: the retry (with backoff, at httpclient
// level) recovers, no notice is posted, and the digest goes out.
func TestIntegrationTransientRateLimitRetriesWithinScan(t *testing.T) {
	spec := discountedSpec(400, 30_000, 50)
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog([]digestGameSpec{spec}),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)

	st := &fakeSteam{bodies: map[string]string{}}
	st.setDiscount(spec)
	var uaAttempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("appids") == "400" && r.URL.Query().Get("cc") == "ua" && uaAttempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		st.handler(w, r)
	}))
	defer srv.Close()

	svc := pipeline.New(nil, steam.NewClientWithHTTP(fastHTTP(srv.URL)), store, discardLogger())
	sender := &fakeSender{}
	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err)
	assert.Equal(t, 2, int(uaAttempts.Load()), "the first 429 was retried and then succeeded")
	assert.Equal(t, 1, result.Shown)
	assert.False(t, result.ScanFailed)
	assert.Equal(t, []string{
		"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
	}, sender.lines(), "a recovered scan posts the digest and no failure notice")
	assert.Equal(t, map[int]int{400: 50}, store.Snapshot().LastReportedDiscountPercent)
}

// Error/rate-limit logging is clear and never leaks secrets: a
// 429 body carrying a sentinel secret appears in no log line, no
// returned error, no channel notice, and no ephemeral reply —
// while the logs do record the rate-limit classification.
func TestScanFailureLoggingNeverLeaksResponseBodySecret(t *testing.T) {
	const secret = "TOPSECRET-SENTINEL-429-BODY"
	spec := discountedSpec(400, 30_000, 50)
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog([]digestGameSpec{spec}),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)

	st := &fakeSteam{bodies: map[string]string{}}
	st.setDiscount(spec)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("appids") == "400" && r.URL.Query().Get("cc") == "ua" {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, secret) // must be discarded, never logged or shown
			return
		}
		st.handler(w, r)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	httpClient := fastHTTP(srv.URL)
	httpClient.Logger = logger
	svc := pipeline.New(nil, steam.NewClientWithHTTP(httpClient), store, logger)
	sender := &fakeSender{}

	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.Error(t, err)
	assert.True(t, result.RateLimited)
	assert.NotContains(t, err.Error(), secret)
	require.Len(t, sender.sent(), 1)
	assert.Equal(t, pipeline.RateLimitNotice, sender.sent()[0].message.Content)
	assert.NotContains(t, sender.sent()[0].message.Content, secret)

	logs := buf.String()
	assert.Contains(t, logs, "rate_limited=true", "logs must show the rate-limit classification clearly")
	assert.Contains(t, logs, "429")
	assert.NotContains(t, logs, secret, "a 429 response body must never reach the logs")

	reply, err := svc.RescanHandler(sender, testChannelID)(context.Background(), bot.Request{UserID: ownerID, Command: "rescan"})
	require.NoError(t, err)
	assert.Contains(t, reply, "rate-limiting")
	assert.NotContains(t, reply, secret)
}

// A catalog fetch failure aborts the digest the same way a scan
// failure does: rate-limit wording for a 429 from SteamSpy,
// generic wording otherwise, no state advance either way.
func TestRunDigestCatalogFailurePostsNotice(t *testing.T) {
	tests := []struct {
		name        string
		catalogErr  error
		wantNotice  string
		wantLimited bool
	}{
		{
			name:        "steamspy 429",
			catalogErr:  fmt.Errorf("fetch SteamSpy page 0: %w", httpclient.ErrRateLimited),
			wantNotice:  pipeline.RateLimitNotice,
			wantLimited: true,
		},
		{
			name:        "steamspy down",
			catalogErr:  errors.New("steamspy unavailable"),
			wantNotice:  pipeline.ScanFailedNotice,
			wantLimited: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _ := newStore(t, nil)
			svc := pipeline.New(&stubCatalog{err: tt.catalogErr}, &stubPrices{byKey: map[string]*steam.AppDetails{}}, store, discardLogger())
			sender := &fakeSender{}

			result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
			require.Error(t, err)
			if tt.wantLimited {
				assert.ErrorIs(t, err, httpclient.ErrRateLimited)
			}
			assert.True(t, result.ScanFailed)
			assert.Equal(t, tt.wantLimited, result.RateLimited)
			require.Len(t, sender.sent(), 1)
			assert.Equal(t, tt.wantNotice, sender.sent()[0].message.Content)
			assert.Empty(t, store.Snapshot().LastReportedDiscountPercent)
			assert.Empty(t, store.Snapshot().Catalog, "no catalog is persisted from a failed fetch")
		})
	}
}

// /rescan while a scan is already in flight gets the ephemeral
// "already in progress" outcome and posts nothing — no second
// scan, no notice (nothing has failed; a scan is running).
func TestRescanAlreadyRunningReply(t *testing.T) {
	cat := &stubCatalog{entered: make(chan struct{}), release: make(chan struct{})}
	store, _ := newStore(t, nil)
	svc := pipeline.New(cat, &stubPrices{byKey: map[string]*steam.AppDetails{}}, store, discardLogger())
	sender := &fakeSender{}

	done := make(chan error, 1)
	go func() {
		// Empty catalog: this blocks inside the catalog fetch,
		// holding the scan lock.
		_, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
		done <- err
	}()
	<-cat.entered

	reply, err := svc.RescanHandler(sender, testChannelID)(context.Background(), bot.Request{UserID: ownerID, Command: "rescan"})
	require.NoError(t, err)
	assert.Contains(t, reply, "already in progress")
	assert.Empty(t, sender.sent(), "an in-flight scan is not a failure: no notice, no digest")

	close(cat.release)
	require.NoError(t, <-done)
}

// Pacing spans every appdetails call a scan makes, not just the
// first region: the cc=ua → cc=us fallback for an unavailable app
// and the cc=us follow-up for a discounted app are all spaced by
// the shared client's MinInterval, and both fallback behaviours
// (US-only prices for the fallback app, both prices for the
// discounted app) stay intact.
func TestScanPricesPacesEveryAppdetailsCallIncludingFallbacks(t *testing.T) {
	uaSale := priceBody(1000, 500, "249 ₴", 50)
	usSale := priceBody(1999, 599, "$5.99", 50)
	st := &fakeSteam{bodies: map[string]string{
		"401|ua": `{"401":{"success":false}}`,
		"401|us": appDetailsBody(401, "game", false, &usSale),
		"400|ua": appDetailsBody(400, "game", false, &uaSale),
		"400|us": appDetailsBody(400, "game", false, &usSale),
	}}

	type hit struct {
		key string
		at  time.Time
	}
	var mu sync.Mutex
	var hits []hit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, hit{
			key: r.URL.Query().Get("appids") + "|" + r.URL.Query().Get("cc"),
			at:  time.Now(),
		})
		mu.Unlock()
		st.handler(w, r)
	}))
	defer srv.Close()

	store, _ := newStore(t, nil)
	h := fastHTTP(srv.URL)
	h.MinInterval = 70 * time.Millisecond
	h.RateLimitInitialBackoff = time.Millisecond
	h.RateLimitMaxBackoff = 5 * time.Millisecond
	svc := pipeline.New(nil, steam.NewClientWithHTTP(h), store, discardLogger())

	games := []catalog.Game{
		{AppID: 401, Name: "Fallback Game", Positive: 20000},
		{AppID: 400, Name: "Sale Game", Positive: 30000},
	}
	outcome, err := svc.ScanPricesDetailed(context.Background(), games)
	require.NoError(t, err)
	require.Len(t, outcome.Scanned, 2)
	assert.Empty(t, outcome.Skipped)

	// Fallback behaviour intact: 401 carries only its USD price,
	// 400 carries both.
	assert.Nil(t, outcome.Scanned[0].UAPrice)
	assert.NotNil(t, outcome.Scanned[0].USPrice)
	assert.NotNil(t, outcome.Scanned[1].UAPrice)
	assert.NotNil(t, outcome.Scanned[1].USPrice)

	mu.Lock()
	defer mu.Unlock()
	keys := make([]string, len(hits))
	for i, hh := range hits {
		keys[i] = hh.key
	}
	assert.Equal(t, []string{"401|ua", "401|us", "400|ua", "400|us"}, keys,
		"fallback and discounted follow-up calls happen in scan order")
	for i := 1; i < len(hits); i++ {
		assert.GreaterOrEqual(t, hits[i].at.Sub(hits[i-1].at), 55*time.Millisecond,
			"call %s must be paced after %s", hits[i].key, hits[i-1].key)
	}
}

// A terminally rate-limited digest leaves a cooldown on the
// shared Steam client: an immediate retry waits that cooldown
// out before its first request (instead of hammering Steam
// again), posts the rate-limit notice again, and — once Steam
// recovers and the next cooldown expires — /rescan completes the
// pending digest normally.
func TestScanRateLimitCooldownDelaysNextScanAttempt(t *testing.T) {
	spec := discountedSpec(400, 30_000, 50)
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog([]digestGameSpec{spec}),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, path := seedStore(t, seed)
	before := stateBytes(t, path)

	st := &fakeSteam{bodies: map[string]string{}}
	st.setDiscount(spec)
	st.setStatus("400|ua", http.StatusTooManyRequests)
	srv := httptest.NewServer(http.HandlerFunc(st.handler))
	defer srv.Close()

	h := fastHTTP(srv.URL)
	h.MinInterval = 0
	h.MaxRetries = 0 // one attempt: the 429 is immediately terminal
	h.RateLimitInitialBackoff = 350 * time.Millisecond
	h.RateLimitMaxBackoff = 350 * time.Millisecond
	svc := pipeline.New(nil, steam.NewClientWithHTTP(h), store, discardLogger())
	sender := &fakeSender{}

	start := time.Now()
	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.ErrorIs(t, err, httpclient.ErrRateLimited)
	assert.True(t, result.RateLimited)
	assert.Less(t, time.Since(start), 300*time.Millisecond,
		"a terminal 429 aborts promptly; the wait becomes the cooldown")
	require.Len(t, sender.sent(), 1)
	assert.Equal(t, pipeline.RateLimitNotice, sender.sent()[0].message.Content)

	// Immediate retry while still limited: it must wait out the
	// cooldown before asking Steam again.
	callsBefore := len(st.steamCalls())
	start = time.Now()
	result, err = svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.ErrorIs(t, err, httpclient.ErrRateLimited)
	assert.True(t, result.RateLimited)
	assert.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond,
		"the retry must wait out the terminal cooldown, not hammer")
	assert.Len(t, st.steamCalls(), callsBefore+1, "exactly one paced retry reached Steam")
	assert.Equal(t, before, stateBytes(t, path), "state still untouched")

	// Steam recovers: the next retry waits the new cooldown out,
	// then posts the pending digest.
	st.setStatus("400|ua", 0)
	sender.reset()
	start = time.Now()
	result, err = svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err)
	assert.Equal(t, 1, result.Shown)
	assert.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond,
		"even the recovering retry honours the outstanding cooldown")
	assert.Equal(t, map[int]int{400: 50}, store.Snapshot().LastReportedDiscountPercent)
}
