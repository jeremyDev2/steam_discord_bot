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

func TestNewClientDefaultsAndInjectableBaseURL(t *testing.T) {
	assert.Equal(t, catalog.DefaultBaseURL, catalog.NewClient("").HTTP.BaseURL,
		"empty base URL selects the real SteamSpy host used by main")
	assert.Equal(t, "http://example.test", catalog.NewClient("http://example.test").HTTP.BaseURL,
		"an explicit base URL is honoured (the httptest injection seam)")
}
