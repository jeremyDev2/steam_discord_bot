// Package catalog fetches the list of popular Steam games from the
// SteamSpy API and filters it by review count (SPEC.md §4.3).
//
// SteamSpy is a bulk data source: one paginated endpoint returns
// every app with its positive/negative review counts, so we never
// need one request per game just to learn how popular it is. Prices
// and game types are a separate question, answered by the official
// Steam appdetails API in internal/steam.
package catalog

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"time"

	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
)

// DefaultBaseURL is the real SteamSpy API host. Tests point a Client
// at an httptest server instead (see NewClient).
const DefaultBaseURL = "https://steamspy.com"

// MinTotalReviews is the popularity threshold: a game is "popular"
// when positive+negative reviews reach at least this many.
const MinTotalReviews = 10_000

// MaxPages is a safety stop on pagination. SteamSpy's real catalog
// needs far fewer pages than this; the limit only exists so a
// misbehaving server that never returns an empty page cannot loop
// the bot forever.
const MaxPages = 1_000

// Game is one popular-catalog entry. Field tags match both the
// SteamSpy response and the persisted state file (SPEC.md §4.7), so
// the same struct serves both.
type Game struct {
	AppID        int    `json:"appid"`
	Name         string `json:"name"`
	Positive     int    `json:"positive"`
	Negative     int    `json:"negative"`
	TotalReviews int    `json:"total_reviews"`
}

// Total computes total reviews from positive+negative. SteamSpy
// reports the two counts separately, and "popular" is defined on
// their sum, not on either alone.
func (g Game) Total() int { return g.Positive + g.Negative }

// Client fetches catalog pages from SteamSpy.
type Client struct {
	// HTTP performs the (throttled, retrying) requests. Tests build
	// clients whose HTTP points at a fake server.
	HTTP *httpclient.Client

	// CachePath, when set, enables the on-disk popular-catalog
	// cache (see cache.go): FetchPopularCatalog serves a cache
	// younger than CacheTTL without any HTTP, refetches at most
	// once per TTL, and falls back to a stale cache when a refetch
	// fails. main sets it to <DATA_DIR>/steamspy-catalog-cache.json.
	CachePath string
	// CacheTTL is the cache freshness window; zero means
	// DefaultCacheTTL (24h, SteamSpy's own refresh cadence).
	CacheTTL time.Duration
	// Now supplies the current time for cache freshness checks.
	// Nil means time.Now. Tests pin it to control the 24h rule.
	Now func() time.Time
}

// NewClient creates a SteamSpy client for baseURL. An empty baseURL
// selects DefaultBaseURL. Pass an httptest server URL in tests to
// run fully offline. The production client follows SteamSpy's
// documented `request=all` poll rate (one request per 60 seconds,
// RequestAllMinInterval) and retries non-JSON 200 responses (its
// overloaded plain-text answers) within that rate.
func NewClient(baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	h := httpclient.New(baseURL)
	h.MinInterval = RequestAllMinInterval
	h.RetryDecodeErrors = true
	return &Client{HTTP: h}
}

// NewClientWithHTTP wraps an existing httpclient (for example one
// with a custom logger or delays). baseURL handling is that
// client's job. Non-JSON retry is enabled on it, because that is
// a property of SteamSpy's responses, not of the transport; the
// caller's MinInterval/backoff still governs how fast retries go.
func NewClientWithHTTP(h *httpclient.Client) *Client {
	if h != nil {
		h.RetryDecodeErrors = true
	}
	return &Client{HTTP: h}
}

// steamSpyEntry is the subset of a SteamSpy `request=all` entry this
// bot needs. SteamSpy returns these as JSON numbers (verified
// against the live API while building this ticket); unknown extra
// fields in the response are simply ignored by the decoder.
type steamSpyEntry struct {
	AppID    int    `json:"appid"`
	Name     string `json:"name"`
	Positive int    `json:"positive"`
	Negative int    `json:"negative"`
}

// FetchPage returns one page of SteamSpy's `request=all` listing.
// The API keys entries by app ID as a string, so the wire format is
// a JSON object, not an array; an empty object is the "no more
// pages" signal FetchAll looks for.
func (c *Client) FetchPage(ctx context.Context, page int) ([]Game, error) {
	if c.HTTP == nil {
		return nil, fmt.Errorf("catalog: HTTP client is required")
	}
	query := url.Values{
		"request": {"all"},
		"page":    {strconv.Itoa(page)},
	}
	var raw map[string]steamSpyEntry
	if err := c.HTTP.GetJSON(ctx, "/api.php", query, &raw); err != nil {
		return nil, fmt.Errorf("fetch SteamSpy page %d: %w", page, err)
	}
	games := make([]Game, 0, len(raw))
	for _, e := range raw {
		g := Game{
			AppID:    e.AppID,
			Name:     e.Name,
			Positive: e.Positive,
			Negative: e.Negative,
		}
		g.TotalReviews = g.Total()
		games = append(games, g)
	}
	// Map iteration order is random in Go; sorting by app ID makes
	// the result deterministic, which persisted state and tests
	// both rely on.
	sort.Slice(games, func(i, j int) bool { return games[i].AppID < games[j].AppID })
	return games, nil
}

// FetchAll walks every SteamSpy page (0, 1, 2, …) until an empty
// page and returns the combined, unfiltered list. Use
// FetchPopularCatalog (or FilterPopular) for the >=10,000 filter.
//
// Page numbering was verified against the live API: page=0 returns
// the first page (1000 entries at most; later pages may be short —
// the real page=1 returned 942), page=1 the next, and so on until
// an empty page. Entries are deduplicated by app ID (first wins)
// as cheap insurance: even if a page ever repeated its neighbour,
// no game could appear twice in the catalog or the price scan.
func (c *Client) FetchAll(ctx context.Context) ([]Game, error) {
	var all []Game
	seen := map[int]bool{}
	for page := 0; page < MaxPages; page++ {
		games, err := c.FetchPage(ctx, page)
		if err != nil {
			return nil, err
		}
		if len(games) == 0 {
			return all, nil
		}
		for _, g := range games {
			if seen[g.AppID] {
				continue
			}
			seen[g.AppID] = true
			all = append(all, g)
		}
	}
	return nil, fmt.Errorf("fetch SteamSpy catalog: exceeded %d pages without an empty page", MaxPages)
}

// FetchPopularCatalog returns the popular (>= MinTotalReviews)
// catalog, honouring SteamSpy's API rules (see cache.go):
//
//   - With a cache file wired (CachePath set) and a cache younger
//     than the TTL (24h by default), the cached catalog is returned
//     with no HTTP at all — SteamSpy refreshes its data once a day
//     and asks callers not to request the same data more than once
//     per 24 hours.
//   - Otherwise all pages are fetched (paced at one request per
//     60s by the production client, retrying HTTP 500s and
//     non-JSON 200 responses within that rate) and the fresh result
//     is cached before returning. A cache-write failure is logged
//     and the fresh data still returns — the next call simply
//     refetches.
//   - If the fetch fails and any cache exists (even stale), the
//     cached catalog is returned instead of an error: a SteamSpy
//     outage degrades to yesterday's popularity list rather than
//     failing the whole scan. Cancellation is the exception — a
//     cancelled context returns the fetch error, never the cache,
//     so shutdown is never masked by a fallback.
//   - With no cache available and no successful fetch, the fetch
//     error is returned wrapped with the page context.
//
// Without a CachePath the cache is disabled and every call fetches
// live (the behaviour tests and the live smoke test rely on).
func (c *Client) FetchPopularCatalog(ctx context.Context) ([]Game, error) {
	fetchLive := func() ([]Game, error) {
		all, err := c.FetchAll(ctx)
		if err != nil {
			return nil, err
		}
		return FilterPopular(all), nil
	}

	if !c.cacheEnabled() {
		return fetchLive()
	}

	cached, fetchedAt, haveCache := c.loadCache()
	if haveCache && c.cacheFresh(fetchedAt) {
		c.logCache("steamspy catalog served from cache (within TTL)", fetchedAt, len(cached))
		return cached, nil
	}

	popular, err := fetchLive()
	if err != nil {
		if ctx.Err() == nil && haveCache {
			if c.HTTP != nil && c.HTTP.Logger != nil {
				c.HTTP.Logger.Warn("steamspy catalog fetch failed; using cached catalog", "error", err, "cached_games", len(cached), "cached_at", fetchedAt.Format(time.RFC3339))
			}
			return cached, nil
		}
		return nil, fmt.Errorf("fetch SteamSpy catalog: %w", err)
	}
	if saveErr := c.saveCache(popular, c.now()); saveErr != nil {
		// Fresh data in hand beats a broken cache file: log it and
		// return the data. The next call will refetch.
		c.logWarn("steamspy catalog fetched but cache save failed; returning fresh data", "error", saveErr)
	}
	return popular, nil
}

func (c *Client) logCache(msg string, fetchedAt time.Time, games int) {
	if c.HTTP != nil && c.HTTP.Logger != nil {
		c.HTTP.Logger.Info(msg, "cached_games", games, "cached_at", fetchedAt.Format(time.RFC3339))
	}
}

// FilterPopular keeps games whose total reviews (positive+negative)
// are >= MinTotalReviews, recomputing TotalReviews so a stale or
// zero stored value can never slip a game past the threshold.
// Entries below the threshold never reach the catalog. The result
// is sorted by app ID for determinism.
func FilterPopular(games []Game) []Game {
	popular := make([]Game, 0, len(games))
	for _, g := range games {
		g.TotalReviews = g.Total()
		if g.AppID <= 0 {
			continue
		}
		if g.TotalReviews >= MinTotalReviews {
			popular = append(popular, g)
		}
	}
	sort.Slice(popular, func(i, j int) bool { return popular[i].AppID < popular[j].AppID })
	return popular
}
