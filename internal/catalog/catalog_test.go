package catalog_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
)

func TestFilterPopularBoundary(t *testing.T) {
	tests := []struct {
		name string
		game catalog.Game
		want bool
	}{
		{name: "9999 total excluded", game: catalog.Game{AppID: 1, Positive: 9999, Negative: 0}, want: false},
		{name: "10000 total included", game: catalog.Game{AppID: 2, Positive: 10000, Negative: 0}, want: true},
		{name: "10001 total included", game: catalog.Game{AppID: 3, Positive: 10001, Negative: 0}, want: true},
		{name: "positive+negative summed over threshold", game: catalog.Game{AppID: 4, Positive: 6000, Negative: 4000}, want: true},
		{name: "positive+negative summed under threshold", game: catalog.Game{AppID: 5, Positive: 6000, Negative: 3999}, want: false},
		{name: "zero reviews excluded", game: catalog.Game{AppID: 6}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := catalog.FilterPopular([]catalog.Game{tt.game})
			assert.Equal(t, tt.want, len(got) == 1)
			if tt.want {
				assert.Equal(t, tt.game.Positive+tt.game.Negative, got[0].TotalReviews,
					"TotalReviews is recomputed from positive+negative")
			}
		})
	}
}

func TestFilterPopularSortsAndDropsInvalidAppID(t *testing.T) {
	got := catalog.FilterPopular([]catalog.Game{
		{AppID: 30, Positive: 20000},
		{AppID: 0, Positive: 999999},
		{AppID: 10, Positive: 20000},
	})
	require.Len(t, got, 2)
	assert.Equal(t, 10, got[0].AppID)
	assert.Equal(t, 30, got[1].AppID)
}

// paginatedServer serves SteamSpy pages: page 0 and 1 have entries,
// page 2 is the terminating empty object. It records which pages
// were requested so the test can prove pagination stops there.
func paginatedServer(t *testing.T, requested *[]int, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "all", r.URL.Query().Get("request"))
		var page int
		_, err := fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
		require.NoError(t, err)
		*requested = append(*requested, page)
		switch page {
		case 0:
			fmt.Fprint(w, `{"10":{"appid":10,"name":"Small","positive":100,"negative":0},"20":{"appid":20,"name":"Big","positive":9000,"negative":1000}}`)
		case 1:
			fmt.Fprint(w, `{"30":{"appid":30,"name":"Also Big","positive":5000,"negative":5000}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
}

func testCatalogClient(baseURL string) *catalog.Client {
	h := httpclient.New(baseURL)
	h.MinInterval = 0
	h.InitialBackoff = time.Millisecond
	h.MaxBackoff = 5 * time.Millisecond
	return catalog.NewClientWithHTTP(h)
}

func TestFetchAllPaginatesUntilEmptyPage(t *testing.T) {
	var requested []int
	var calls atomic.Int32
	server := paginatedServer(t, &requested, &calls)
	defer server.Close()

	games, err := testCatalogClient(server.URL).FetchAll(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 2}, requested, "pages are fetched in order until the first empty page")
	require.Len(t, games, 3)
	assert.Equal(t, 10000, games[1].TotalReviews) // app 20, sorted by appid
}

func TestFetchPopularCatalogFiltersBelowThreshold(t *testing.T) {
	var requested []int
	var calls atomic.Int32
	server := paginatedServer(t, &requested, &calls)
	defer server.Close()

	games, err := testCatalogClient(server.URL).FetchPopularCatalog(context.Background())
	require.NoError(t, err)
	require.Len(t, games, 2, "the 100-review game must never reach the catalog")
	assert.Equal(t, 20, games[0].AppID)
	assert.Equal(t, 30, games[1].AppID)
}

func TestFetchPageHTTPFailurePropagates(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	c := testCatalogClient(server.URL)
	c.HTTP.MaxRetries = 1
	_, err := c.FetchAll(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SteamSpy page 0")
}

// steamSpyPageJSON builds one SteamSpy `request=all` page body
// with n entries whose app IDs start at base, so tests can serve
// realistically sized pages (1000/942/10) with no overlap.
func steamSpyPageJSON(base, n int) string {
	body := "{"
	for i := 0; i < n; i++ {
		if i > 0 {
			body += ","
		}
		appID := base + i
		body += fmt.Sprintf(`"%d":{"appid":%d,"name":"Game %d","positive":20000,"negative":0}`, appID, appID, appID)
	}
	return body + "}"
}

// TestFetchAllPastTheEndErrorAfterShortPagesSucceeds reproduces
// the live SteamSpy catalog shape (pages of 1000, 942, then 10
// entries) where the past-the-end page answers HTTP 500, the
// overloaded plain-text page, or an empty object instead of
// entries. Fetching must succeed with all 1952 collected entries,
// and the past-the-end page must be probed exactly once — never
// retried at the 60 s request=all pace.
func TestFetchAllPastTheEndErrorAfterShortPagesSucceeds(t *testing.T) {
	pastEnd := map[string]func(http.ResponseWriter){
		"http 500": func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) },
		"overload html": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "Connection failed: Too many connections")
		},
		"empty page": func(w http.ResponseWriter) { fmt.Fprint(w, `{}`) },
	}
	for name, answerPastEnd := range pastEnd {
		t.Run(name, func(t *testing.T) {
			var requested []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var page int
				_, err := fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
				require.NoError(t, err)
				requested = append(requested, page)
				switch page {
				case 0:
					fmt.Fprint(w, steamSpyPageJSON(1, 1000))
				case 1:
					fmt.Fprint(w, steamSpyPageJSON(1001, 942))
				case 2:
					fmt.Fprint(w, steamSpyPageJSON(1943, 10))
				default:
					answerPastEnd(w)
				}
			}))
			defer server.Close()

			games, err := testCatalogClient(server.URL).FetchAll(context.Background())
			require.NoError(t, err)
			assert.Len(t, games, 1952, "1000 + 942 + 10 entries collected before the past-the-end page")
			assert.Equal(t, []int{0, 1, 2, 3}, requested,
				"the past-the-end page is probed once, never retried")
		})
	}
}

func TestFetchAllErrorAfterFullPageStillFails(t *testing.T) {
	// A full page means more data is expected, so an error on the
	// next page is a real catalog failure (retried, then the
	// FetchPopularCatalog cache fallback applies), not the end of
	// the catalog.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "0":
			fmt.Fprint(w, steamSpyPageJSON(1, 1000))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	c := testCatalogClient(server.URL)
	c.HTTP.MaxRetries = 1
	_, err := c.FetchAll(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SteamSpy page 1")
}

func TestFetchAllCancelledProbeStillFails(t *testing.T) {
	// Cancellation during the past-the-end probe must propagate,
	// never masquerade as end-of-catalog: shutdown stays visible
	// (and FetchPopularCatalog never serves cache on cancel).
	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "0":
			fmt.Fprint(w, steamSpyPageJSON(1, 10)) // short page: next is the probe
		default:
			cancel()
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	_, err := testCatalogClient(server.URL).FetchAll(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SteamSpy page 1",
		"the probe error propagates instead of being treated as end-of-catalog")
}

func TestNewClientDefaultsAndInjectableBaseURL(t *testing.T) {
	assert.Equal(t, catalog.DefaultBaseURL, catalog.NewClient("").HTTP.BaseURL,
		"empty base URL selects the real SteamSpy host used by main")
	assert.Equal(t, "http://example.test", catalog.NewClient("http://example.test").HTTP.BaseURL,
		"an explicit base URL is honoured (the httptest injection seam)")
}
