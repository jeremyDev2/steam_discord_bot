package catalog_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
)

// cachedClient builds a catalog client pointed at baseURL with the
// on-disk cache in a temp dir and a pinned clock the test can move.
func cachedClient(t *testing.T, baseURL string, now *time.Time) *catalog.Client {
	t.Helper()
	h := httpclient.New(baseURL)
	h.MinInterval = 0
	h.InitialBackoff = time.Millisecond
	h.MaxBackoff = 5 * time.Millisecond
	h.RateLimitInitialBackoff = time.Millisecond
	h.RateLimitMaxBackoff = 5 * time.Millisecond
	c := catalog.NewClientWithHTTP(h)
	c.CachePath = filepath.Join(t.TempDir(), catalog.CacheFileName)
	c.Now = func() time.Time { return *now }
	return c
}

// spyHandler serves one popular game on page 0 and the terminating
// empty page after, counting every HTTP call.
func spyHandler(calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("page") == "0" {
			fmt.Fprint(w, `{"20":{"appid":20,"name":"Big","positive":9000,"negative":1000},"10":{"appid":10,"name":"Small","positive":100,"negative":0}}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}
}

func TestFetchPopularCatalogCachesFor24Hours(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(spyHandler(&calls))
	defer server.Close()

	now := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	c := cachedClient(t, server.URL, &now)

	first, err := c.FetchPopularCatalog(context.Background())
	require.NoError(t, err)
	require.Len(t, first, 1, "only the >=10000-review game is cached")
	assert.Equal(t, 20, first[0].AppID)
	afterFirst := calls.Load()
	require.Equal(t, int32(2), afterFirst, "page 0 plus the empty terminator")

	// Same instant and 23h later: still fresh, no HTTP at all.
	second, err := c.FetchPopularCatalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, first, second)
	now = now.Add(23 * time.Hour)
	third, err := c.FetchPopularCatalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, first, third)
	assert.Equal(t, afterFirst, calls.Load(), "a cache younger than 24h must not hit SteamSpy")

	// At 24h the cache is stale (refresh at most once per 24h means
	// a refetch is due exactly then) and exactly one refetch runs.
	now = now.Add(time.Hour)
	_, err = c.FetchPopularCatalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, afterFirst+2, calls.Load(), "stale cache triggers one refetch")
}

func TestFetchPopularCatalogFallsBackToStaleCacheOnFailure(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "HTTP 500 every page",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
		},
		{
			name: "HTTP 200 plain-text overload (SteamSpy 'Too many connections')",
			handler: func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `Connection failed: Too many connections`)
			},
		},
		{
			name: "HTTP 200 HTML overload page",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, `<html><body>Connection failed: Too many connections</body></html>`)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			healthy := spyHandler(&calls)
			var mode atomic.Int32 // 0 healthy, 1 failing
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode.Load() == 1 {
					tt.handler(w, r)
					return
				}
				healthy(w, r)
			}))
			defer server.Close()

			now := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
			c := cachedClient(t, server.URL, &now)
			c.HTTP.MaxRetries = 1

			fetched, err := c.FetchPopularCatalog(context.Background())
			require.NoError(t, err)
			require.Len(t, fetched, 1)

			// Cache goes stale, SteamSpy breaks: the stale cache is
			// served instead of failing the scan.
			now = now.Add(25 * time.Hour)
			mode.Store(1)
			got, err := c.FetchPopularCatalog(context.Background())
			require.NoError(t, err, "a failed refresh with a cache available must fall back, not error")
			assert.Equal(t, fetched, got)
		})
	}
}

func TestFetchPopularCatalogNoCacheFailureIsClearError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `Connection failed: Too many connections`)
	}))
	defer server.Close()

	now := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	c := cachedClient(t, server.URL, &now)
	c.HTTP.MaxRetries = 1

	_, err := c.FetchPopularCatalog(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetch SteamSpy catalog")
	assert.Contains(t, err.Error(), "SteamSpy page 0")
	assert.ErrorIs(t, err, httpclient.ErrInvalidResponse,
		"non-JSON SteamSpy answers are classifiable through the wrap")
}

func TestFetchPopularCatalogRetriesNonJSONThenSucceeds(t *testing.T) {
	// First two attempts on page 0 are non-JSON, then page 0
	// succeeds and page 1 terminates.
	var calls atomic.Int32
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "0" {
			if calls.Add(1) < 3 {
				fmt.Fprint(w, `Connection failed: Too many connections`)
				return
			}
			fmt.Fprint(w, `{"20":{"appid":20,"name":"Big","positive":20000,"negative":0}}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer server2.Close()

	now := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	c := cachedClient(t, server2.URL, &now)
	c.HTTP.MaxRetries = 3

	got, err := c.FetchPopularCatalog(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, int32(3), calls.Load(), "page 0 retried twice on non-JSON, then succeeded")
}

func TestFetchAllDeduplicatesAcrossPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "0":
			fmt.Fprint(w, `{"20":{"appid":20,"name":"Big","positive":20000,"negative":0}}`)
		case "1":
			// Overlapping neighbour page (defensive; see FetchAll doc).
			fmt.Fprint(w, `{"20":{"appid":20,"name":"Big","positive":20000,"negative":0},"30":{"appid":30,"name":"Also Big","positive":20000,"negative":0}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer server.Close()

	games, err := testCatalogClient(server.URL).FetchAll(context.Background())
	require.NoError(t, err)
	require.Len(t, games, 2, "app 20 must not appear twice")
	assert.Equal(t, 20, games[0].AppID)
	assert.Equal(t, 30, games[1].AppID)
}

func TestNewClientUsesSteamSpyRequestAllRateLimit(t *testing.T) {
	c := catalog.NewClient("")
	assert.Equal(t, catalog.RequestAllMinInterval, c.HTTP.MinInterval,
		"production client paces request=all at one request per 60s")
	assert.Equal(t, time.Minute, catalog.RequestAllMinInterval)
	assert.True(t, c.HTTP.RetryDecodeErrors, "non-JSON 200 overload answers are retried")
	assert.Equal(t, 24*time.Hour, catalog.DefaultCacheTTL)
}
