package pipeline_test

// Tests for the configurable scan limit (SCAN_LIMIT, default 100
// games): every run flavour — /refresh-catalog, /digest, /rescan
// and the weekly scheduled digest — processes no more than the
// first N catalog games, selects them in catalog order, and logs
// the selection. All hermetic: stub catalogs/prices plus, for the
// end-to-end case, httptest fakes of both upstream APIs.

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/pipeline"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

// limitLogger returns a logger writing to buf, so a test can assert
// on the selection log line ("selected N of M catalog games").
func limitLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

// limitGames builds n catalog games with app IDs base..base+n-1 in
// the order given (callers may pass a shuffled order via
// limitGamesInOrder instead).
func limitGames(n int) []catalog.Game {
	games := make([]catalog.Game, 0, n)
	for i := 0; i < n; i++ {
		games = append(games, catalog.Game{
			AppID: 400 + i, Name: fmt.Sprintf("Game %d", 400+i), Positive: 20000,
		})
	}
	return games
}

// limitPrices builds a stubPrices with a full-price paid game for
// every app|ua key in games (discounted when discount > 0, plus
// the matching cc=us entry).
func limitPrices(games []catalog.Game, discount int) *stubPrices {
	byKey := map[string]*steam.AppDetails{}
	for _, g := range games {
		byKey[fmt.Sprintf("%d|ua", g.AppID)] = paidGame(discount, "249 ₴")
		byKey[fmt.Sprintf("%d|us", g.AppID)] = paidGame(discount, "$5.99")
	}
	return &stubPrices{byKey: byKey}
}

// uaCalls filters a stubPrices call log down to the cc=ua app IDs,
// in call order.
func uaCalls(calls []string) []string {
	var out []string
	for _, c := range calls {
		if strings.HasSuffix(c, "|ua") {
			out = append(out, c)
		}
	}
	return out
}

func TestRefreshCatalogScanLimitProcessesOnlyFirstNGames(t *testing.T) {
	// Catalog order is deliberately not app-ID order: the limit
	// must select by position in the list, not by app ID.
	games := []catalog.Game{
		{AppID: 50, Name: "Top", Positive: 50000},
		{AppID: 40, Name: "Second", Positive: 40000},
		{AppID: 30, Name: "Third", Positive: 30000},
		{AppID: 20, Name: "Fourth", Positive: 20000},
		{AppID: 10, Name: "Fifth", Positive: 10000},
	}
	store, _ := newStore(t, nil)
	prices := limitPrices(games, 0)
	var logBuf bytes.Buffer
	svc := pipeline.New(&stubCatalog{games: games}, prices, store, limitLogger(&logBuf))
	svc.ScanLimit = 2

	result, err := svc.RefreshCatalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, result.QualifiedCount, "the refresh scans no more than SCAN_LIMIT games")
	assert.Equal(t, []string{"50|ua", "40|ua"}, uaCalls(prices.calls),
		"only the first 2 catalog games are priced, in catalog order")

	assert.Contains(t, logBuf.String(), "selected 2 of 5 catalog games (SCAN_LIMIT=2)",
		"the selection is logged so the owner can see how many games are scanned")

	snap := store.Snapshot()
	require.Len(t, snap.Catalog, 2, "the persisted catalog is the selected subset")
	assert.Equal(t, 50, snap.Catalog[0].AppID, "persisted in catalog order, not re-sorted by app ID")
	assert.Equal(t, 40, snap.Catalog[1].AppID)
}

func TestRefreshCatalogDefaultScanLimitIs100(t *testing.T) {
	games := limitGames(150)
	store, _ := newStore(t, nil)
	prices := limitPrices(games, 0)
	var logBuf bytes.Buffer
	svc := pipeline.New(&stubCatalog{games: games}, prices, store, limitLogger(&logBuf))
	// ScanLimit left at zero: the default (catalog.DefaultLimit) applies.

	result, err := svc.RefreshCatalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, catalog.DefaultLimit, result.QualifiedCount)
	assert.Equal(t, 100, catalog.DefaultLimit)
	assert.Len(t, uaCalls(prices.calls), 100, "exactly the default 100 games are priced")
	assert.Contains(t, logBuf.String(), "selected 100 of 150 catalog games (SCAN_LIMIT=100)")
}

func TestRefreshCatalogScanLimitLargerThanCatalogScansAll(t *testing.T) {
	games := limitGames(3)
	store, _ := newStore(t, nil)
	prices := limitPrices(games, 0)
	var logBuf bytes.Buffer
	svc := pipeline.New(&stubCatalog{games: games}, prices, store, limitLogger(&logBuf))
	svc.ScanLimit = 10

	result, err := svc.RefreshCatalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, result.QualifiedCount)
	assert.Contains(t, logBuf.String(), "selected 3 of 3 catalog games (SCAN_LIMIT=10)")
}

// /digest over an oversized persisted catalog (e.g. one written
// before the limit existed): the limit truncates before any price
// fetch, so the old ~2,000-game catalog can no longer slow a run.
func TestRunDigestScanLimitAppliesToPersistedCatalog(t *testing.T) {
	games := limitGames(5)
	seed := &state.State{
		Version:                     1,
		Catalog:                     games,
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := newStore(t, seed)
	prices := limitPrices(games, 50)
	var logBuf bytes.Buffer
	svc := pipeline.New(nil, prices, store, limitLogger(&logBuf))
	svc.ScanLimit = 2
	sender := &fakeSender{}

	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err)
	assert.Equal(t, 2, result.Shown)
	assert.Equal(t, []string{"400|ua", "401|ua"}, uaCalls(prices.calls),
		"only the first 2 persisted games are priced")
	assert.Equal(t, []string{
		"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** / **$5.99**",
		"[Game 401](https://store.steampowered.com/app/401/) — **-50%** — **249 ₴** / **$5.99**",
	}, sender.lines())
	assert.Contains(t, logBuf.String(), "selected 2 of 5 catalog games (SCAN_LIMIT=2)")
	assert.Len(t, store.Snapshot().Catalog, 2,
		"the oversized persisted catalog is replaced by the selected subset")
}

// /rescan shares the digest core: it must apply the same limit.
func TestRescanScanLimitApplies(t *testing.T) {
	games := limitGames(5)
	seed := &state.State{
		Version:                     1,
		Catalog:                     games,
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := newStore(t, seed)
	prices := limitPrices(games, 50)
	svc := pipeline.New(nil, prices, store, discardLogger())
	svc.ScanLimit = 2
	sender := &fakeSender{}

	reply, err := svc.RescanHandler(sender, testChannelID)(context.Background(), bot.Request{})
	require.NoError(t, err)
	assert.Equal(t, "Digest sent: 2 games.", reply)
	assert.Equal(t, []string{"400|ua", "401|ua"}, uaCalls(prices.calls))
	assert.Len(t, sender.lines(), 2)
}

// The weekly scheduled digest refreshes the catalog first, then
// scans: both steps respect the limit (the fetch side is covered
// by the catalog package tests; here the refreshed list is
// truncated before pricing).
func TestScheduledDigestScanLimitApplies(t *testing.T) {
	games := limitGames(5)
	seed := &state.State{
		Version:                     1,
		Catalog:                     games,
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := newStore(t, seed)
	prices := limitPrices(games, 50)
	svc := pipeline.New(&stubCatalog{games: games}, prices, store, discardLogger())
	svc.ScanLimit = 2
	sender := &fakeSender{}

	result, err := svc.RunScheduledDigest(context.Background(), mondaySlot(t, 5), sender, testChannelID)
	require.NoError(t, err)
	assert.Equal(t, 2, result.Shown)
	assert.Equal(t, []string{"400|ua", "401|ua"}, uaCalls(prices.calls))
	assert.NotNil(t, store.Snapshot().LastScheduledDigestAt, "the slot still stamps on the limited run")
}

// End to end at the default limit, wired the way main wires it
// (catalog client Limit + service ScanLimit, both from
// SCAN_LIMIT=100): a full 1,000-entry SteamSpy page 0 yields
// exactly 100 priced games, and page 1 is never requested — the
// first refresh is immediate instead of waiting 60 s per page.
func TestIntegrationScanLimitFetchesOnlyPage0AndScans100(t *testing.T) {
	var mu sync.Mutex
	var requestedPages []int
	spyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var page int
		_, _ = fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
		mu.Lock()
		requestedPages = append(requestedPages, page)
		mu.Unlock()
		if page == 0 {
			// A realistic full page: 1,000 popular games in
			// catalog order (app IDs ascending here).
			var b strings.Builder
			b.WriteString("{")
			for i := 1; i <= 1000; i++ {
				if i > 1 {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, `"%d":{"appid":%d,"name":"Game %d","positive":20000,"negative":0}`, i, i, i)
			}
			b.WriteString("}")
			fmt.Fprint(w, b.String())
			return
		}
		fmt.Fprint(w, `{"1001":{"appid":1001,"name":"Never Fetched","positive":20000,"negative":0}}`)
	}))
	defer spyServer.Close()

	var steamMu sync.Mutex
	var priced []string
	steamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appID := r.URL.Query().Get("appids")
		steamMu.Lock()
		priced = append(priced, appID+"|"+r.URL.Query().Get("cc"))
		steamMu.Unlock()
		// Every game is a full-price paid base game: the scan
		// qualifies it and moves on (no cc=us call).
		fmt.Fprintf(w, `{"%s":{"success":true,"data":{"type":"game","name":"Game %s","steam_appid":%s,"is_free":false,`+
			`"price_overview":{"initial":1000,"final":1000,"initial_formatted":"","final_formatted":"10 ₴","discount_percent":0}}}}`,
			appID, appID, appID)
	}))
	defer steamServer.Close()

	store, _ := newStore(t, nil)
	spyClient := catalog.NewClientWithHTTP(fastHTTP(spyServer.URL))
	spyClient.Limit = 100 // main: cfg.ScanLimit (the default)
	svc := pipeline.New(spyClient, steam.NewClientWithHTTP(fastHTTP(steamServer.URL)), store, discardLogger())
	svc.ScanLimit = 100

	result, err := svc.RefreshCatalog(context.Background())
	require.NoError(t, err)

	mu.Lock()
	pages := append([]int(nil), requestedPages...)
	mu.Unlock()
	assert.Equal(t, []int{0}, pages, "limit 100 fetches page 0 only — no 60 s waits")

	steamMu.Lock()
	calls := append([]string(nil), priced...)
	steamMu.Unlock()
	require.Len(t, calls, 100, "exactly 100 games are priced end to end")
	assert.Equal(t, "1|ua", calls[0])
	assert.Equal(t, "100|ua", calls[99])
	assert.Equal(t, 100, result.QualifiedCount)
	assert.Len(t, store.Snapshot().Catalog, 100)
}
