package pipeline_test

// Integration tests for the full catalog-to-state pipeline. Both
// upstream APIs are httptest fakes, so the suite runs offline:
// fake SteamSpy pages feed catalog filtering, fake appdetails
// answers qualification and ua/us prices, and the result lands in
// a real state.json in a temp directory that is then reloaded.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

// fakeSteamSpy serves canned pages keyed by page number.
type fakeSteamSpy struct {
	mu        sync.Mutex
	pages     map[int]string
	requested []int
}

func (f *fakeSteamSpy) handler(w http.ResponseWriter, r *http.Request) {
	var page int
	_, _ = fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
	f.mu.Lock()
	f.requested = append(f.requested, page)
	body, ok := f.pages[page]
	f.mu.Unlock()
	if !ok {
		body = `{}`
	}
	fmt.Fprint(w, body)
}

func (f *fakeSteamSpy) pagesRequested() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.requested...)
}

// fakeSteam serves canned appdetails keyed by "appid|cc".
type fakeSteam struct {
	mu     sync.Mutex
	bodies map[string]string
	status map[string]int // optional per-key HTTP status override
	calls  []string
}

func (f *fakeSteam) handler(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("appids") + "|" + r.URL.Query().Get("cc")
	f.mu.Lock()
	f.calls = append(f.calls, key)
	body, ok := f.bodies[key]
	status := f.status[key]
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	fmt.Fprint(w, body)
}

func (f *fakeSteam) steamCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func appDetailsBody(appID int, typ string, isFree bool, price *string) string {
	priceJSON := ""
	if price != nil {
		priceJSON = `,"price_overview":` + *price
	}
	return fmt.Sprintf(`{"%d":{"success":true,"data":{"type":%q,"name":"Game %d","steam_appid":%d,"is_free":%v%s}}}`,
		appID, typ, appID, appID, isFree, priceJSON)
}

func priceBody(initial, final int, finalFormatted string, discount int) string {
	return fmt.Sprintf(`{"initial":%d,"final":%d,"initial_formatted":%q,"final_formatted":%q,"discount_percent":%d}`,
		initial, final, fakeInitialFormatted(initial, finalFormatted), finalFormatted, discount)
}

// fakeInitialFormatted renders the fake world's original price
// from the initial cents amount, in the same currency shape as
// the final price (whole hryvnia "996 ₴", or dollars "$19.99"), so
// digest lines can show a realistic struck-through original.
func fakeInitialFormatted(initial int, finalFormatted string) string {
	switch {
	case strings.HasPrefix(finalFormatted, "$"):
		return fmt.Sprintf("$%d.%02d", initial/100, initial%100)
	case strings.Contains(finalFormatted, "₴"):
		if initial%100 == 0 {
			return fmt.Sprintf("%d ₴", initial/100)
		}
		return fmt.Sprintf("%d.%02d ₴", initial/100, initial%100)
	default:
		return "x"
	}
}

// fastHTTP builds a client with test-speed delays.
func fastHTTP(baseURL string) *httpclient.Client {
	h := httpclient.New(baseURL)
	h.MinInterval = 0
	h.InitialBackoff = time.Millisecond
	h.MaxBackoff = 5 * time.Millisecond
	h.RateLimitInitialBackoff = time.Millisecond
	h.RateLimitMaxBackoff = 5 * time.Millisecond
	h.MaxRetries = 1
	h.Logger = discardLogger()
	return h
}

// catalogFixture is the shared fake world for the integration tests:
//
//	page 0: 400 boundary-popular sale game, 401 DLC, 402 free,
//	        404 below threshold, 405 full-price, 406 no price
//	page 1: 407 bundle
//	page 2: {} (terminator)
func catalogFixture() (*fakeSteamSpy, *fakeSteam) {
	spy := &fakeSteamSpy{pages: map[int]string{
		0: `{"400":{"appid":400,"name":"Sale Game","positive":9000,"negative":1000},` +
			`"401":{"appid":401,"name":"DLC Pack","positive":20000,"negative":0},` +
			`"402":{"appid":402,"name":"Free Game","positive":20000,"negative":0},` +
			`"404":{"appid":404,"name":"Small Game","positive":9999,"negative":0},` +
			`"405":{"appid":405,"name":"Full Price","positive":15000,"negative":0},` +
			`"406":{"appid":406,"name":"No Price Game","positive":15000,"negative":0}}`,
		1: `{"407":{"appid":407,"name":"Bundle","positive":20000,"negative":0}}`,
	}}
	uaSale := priceBody(99600, 24900, "249 ₴", 75)
	usSale := priceBody(1999, 599, "$5.99", 75)
	uaFull := priceBody(1000, 1000, "10 ₴", 0)
	uaDLC := priceBody(1000, 500, "5 ₴", 50)
	st := &fakeSteam{bodies: map[string]string{
		"400|ua": appDetailsBody(400, "game", false, &uaSale),
		"400|us": appDetailsBody(400, "game", false, &usSale),
		"401|ua": appDetailsBody(401, "dlc", false, &uaDLC),
		"402|ua": appDetailsBody(402, "game", true, nil),
		"405|ua": appDetailsBody(405, "game", false, &uaFull),
		"406|ua": appDetailsBody(406, "game", false, nil),
		"407|ua": appDetailsBody(407, "bundle", false, &uaDLC),
	}}
	return spy, st
}

func newService(t *testing.T, store *state.Store) (*pipeline.Service, *fakeSteamSpy, *fakeSteam, func()) {
	t.Helper()
	spy, st := catalogFixture()
	spyServer := httptest.NewServer(http.HandlerFunc(spy.handler))
	steamServer := httptest.NewServer(http.HandlerFunc(st.handler))
	svc := pipeline.New(
		catalog.NewClientWithHTTP(fastHTTP(spyServer.URL)),
		steam.NewClientWithHTTP(fastHTTP(steamServer.URL)),
		store,
		discardLogger(),
	)
	return svc, spy, st, func() { spyServer.Close(); steamServer.Close() }
}

func TestIntegrationRefreshCatalogToState(t *testing.T) {
	// Seed: 400 already reported at 50% (still discounted now at
	// 75%, but a refresh posts nothing, so the record must stay
	// 50), 405 previously reported at 60% (sale now ended, record
	// must be cleared), 999 long gone from the catalog (record
	// must be dropped).
	seed := state.State{
		Version:                     1,
		LastReportedDiscountPercent: map[int]int{400: 50, 405: 60, 999: 80},
		HasCompletedFirstDigest:     true,
	}
	store, path := newStore(t, &seed)
	svc, spy, st, cleanup := newService(t, store)
	defer cleanup()

	result, err := svc.RefreshCatalog(context.Background())
	require.NoError(t, err)

	// Catalog filtering + qualification.
	assert.Equal(t, []int{0, 1, 2}, spy.pagesRequested(), "SteamSpy is paginated until the empty page")
	assert.Equal(t, 3, result.QualifiedCount, "400, 405, 406 are popular paid base games")
	assert.Equal(t, 1, result.DiscountedCount)
	require.Len(t, result.Qualified, 3)
	assert.Equal(t, 400, result.Qualified[0].Game.AppID)
	assert.Equal(t, 405, result.Qualified[1].Game.AppID)
	assert.Equal(t, 406, result.Qualified[2].Game.AppID)

	// Prices: both regions, all three fields, for the discounted game.
	sale := result.Qualified[0]
	assert.Equal(t, 75, sale.DiscountPercent)
	require.NotNil(t, sale.UAPrice)
	assert.Equal(t, 24900, sale.UAPrice.Final)
	assert.Equal(t, "249 ₴", sale.UAPrice.FinalFormatted)
	require.NotNil(t, sale.USPrice)
	assert.Equal(t, 599, sale.USPrice.Final)
	assert.Equal(t, "$5.99", sale.USPrice.FinalFormatted)
	assert.Equal(t, 75, sale.USPrice.DiscountPercent)
	assert.Nil(t, result.Qualified[1].USPrice, "cc=us is not fetched for a full-price game")

	// Request shape: the below-threshold game is never priced, and
	// cc=us is asked for only the discounted game.
	calls := st.steamCalls()
	assert.NotContains(t, calls, "404|ua", "popularity filter runs before any price fetch")
	assert.Contains(t, calls, "400|ua")
	assert.Contains(t, calls, "400|us")
	assert.NotContains(t, calls, "405|us")
	assert.NotContains(t, calls, "401|us", "excluded types never reach the US fetch")

	// Persisted state, reloaded from disk like a restart would.
	reloaded, err := state.Load(path)
	require.NoError(t, err)
	require.Len(t, reloaded.Catalog, 3)
	assert.Equal(t, "Sale Game", reloaded.Catalog[0].Name)
	assert.Equal(t, 10000, reloaded.Catalog[0].TotalReviews)
	assert.Equal(t, map[int]int{400: 50}, reloaded.LastReportedDiscountPercent,
		"ended sale (405) and departed game (999) records are dropped; reported records do not advance on a refresh")
	assert.True(t, reloaded.HasCompletedFirstDigest, "first-digest flag is preserved")
	assert.False(t, reloaded.UpdatedAt.IsZero())
}

func TestIntegrationRefreshFailureLeavesStateUntouched(t *testing.T) {
	seed := state.State{
		Version:                     1,
		Catalog:                     []catalog.Game{{AppID: 400, Name: "Sale Game", Positive: 9000, Negative: 1000, TotalReviews: 10000}},
		LastReportedDiscountPercent: map[int]int{400: 50},
	}
	store, path := newStore(t, &seed)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	spy, st := catalogFixture()
	st.status = map[string]int{"400|ua": http.StatusInternalServerError} // Steam dies mid-scan
	spyServer := httptest.NewServer(http.HandlerFunc(spy.handler))
	defer spyServer.Close()
	steamServer := httptest.NewServer(http.HandlerFunc(st.handler))
	defer steamServer.Close()
	svc := pipeline.New(
		catalog.NewClientWithHTTP(fastHTTP(spyServer.URL)),
		steam.NewClientWithHTTP(fastHTTP(steamServer.URL)),
		store, discardLogger(),
	)

	_, err = svc.RefreshCatalog(context.Background())
	require.Error(t, err)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "a failed scan must not touch the persisted state file")
	assert.Equal(t, seed.Catalog, store.Snapshot().Catalog)
	assert.Equal(t, map[int]int{400: 50}, store.Snapshot().LastReportedDiscountPercent)
}

func TestIntegrationRefreshCatalogCommandReply(t *testing.T) {
	store, _ := newStore(t, nil)
	svc, _, st, cleanup := newService(t, store)
	defer cleanup()

	b := bot.New(ownerID, nil, discardLogger())
	b.Register("refresh-catalog", svc.RefreshCatalogHandler())

	reply, err := b.Dispatch(context.Background(), bot.Request{UserID: ownerID, Command: "refresh-catalog"})
	require.NoError(t, err)
	assert.Equal(t, "Catalog refreshed: 3 popular paid games qualified (1 currently discounted).", reply)

	// Reloaded-on-startup check: a fresh store over the same file
	// sees the catalog the command just persisted.
	fresh, err := state.NewStore(store.Path)
	require.NoError(t, err)
	assert.Len(t, fresh.Snapshot().Catalog, 3)

	// Non-owner: denial, and the pipeline does not run again.
	callsBefore := len(st.steamCalls())
	reply, err = b.Dispatch(context.Background(), bot.Request{UserID: "123456789012345678", Command: "refresh-catalog"})
	require.NoError(t, err)
	assert.Equal(t, bot.DenialMessage, reply)
	assert.Equal(t, callsBefore, len(st.steamCalls()), "a denied command must do no work")
}
