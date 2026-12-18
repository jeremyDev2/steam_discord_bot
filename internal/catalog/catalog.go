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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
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

// steamSpyPageSize is the number of entries in a full SteamSpy
// `request=all` page (verified against the live API: page 0 returns
// 1,000 entries). A page with fewer entries means the catalog is at
// or near its end — see FetchAll for how the following page is
// treated.
const steamSpyPageSize = 1_000

// DefaultLimit is the scan limit applied when a Client has no
// explicit Limit: the first 100 games in SteamSpy catalog order.
// It matches config.DefaultScanLimit, which main passes to the
// client explicitly — this constant is the fallback for clients
// built any other way (tests, the live smoke test), so the default
// behaviour is the same however the client was constructed.
const DefaultLimit = 100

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
	// Limit caps the catalog FetchPopularCatalog returns (and hence
	// how many games a scan processes) to the first Limit games in
	// SteamSpy catalog order. Zero (or negative) means DefaultLimit;
	// main sets it from SCAN_LIMIT. FetchAll is unaffected: it
	// always walks the whole catalog, for callers that really want
	// every entry.
	Limit int
}

// effectiveLimit is the scan limit in force for this client.
func (c *Client) effectiveLimit() int {
	if c.Limit > 0 {
		return c.Limit
	}
	return DefaultLimit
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

// steamSpyPage is one `request=all` page decoded in document order.
//
// The page is a JSON object keyed by app ID, so decoding into a map
// would lose the entry order (Go map iteration is random) — and the
// order is exactly what the scan limit selects on: SteamSpy serves
// `request=all` sorted by owners descending, so the first entries
// on a page are the top games by owners. Preserving document order
// keeps "the first N games" meaning the top N, page after page. A
// custom UnmarshalJSON receives the object's raw bytes, which is
// where the order still exists; a token-stream decode walks the
// entries in the order they appear in it.
type steamSpyPage struct {
	games []Game
}

// UnmarshalJSON implements json.Unmarshaler, collecting entries in
// document order. "null" decodes as an empty page, matching the
// old map decode. Anything that is not a JSON object is an error
// (the HTTP client classifies it as an invalid response and,
// for SteamSpy, retries it — its overloaded answers are not JSON
// at all, so they never reach this function).
func (p *steamSpyPage) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		p.games = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	open, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := open.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("steamspy page is not a JSON object")
	}
	for dec.More() {
		// The key is the app ID as a string; the entry body
		// carries the same appid, which is what we use.
		if _, err := dec.Token(); err != nil {
			return err
		}
		var e steamSpyEntry
		if err := dec.Decode(&e); err != nil {
			return err
		}
		g := Game{
			AppID:    e.AppID,
			Name:     e.Name,
			Positive: e.Positive,
			Negative: e.Negative,
		}
		g.TotalReviews = g.Total()
		p.games = append(p.games, g)
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	return nil
}

// FetchPage returns one page of SteamSpy's `request=all` listing,
// in the order SteamSpy served it (owners descending — see
// steamSpyPage). The API keys entries by app ID as a string, so the
// wire format is a JSON object, not an array; an empty object is
// the "no more pages" signal FetchAll looks for. The result is
// deterministic: same response body, same order, every time.
func (c *Client) FetchPage(ctx context.Context, page int) ([]Game, error) {
	return c.fetchPage(ctx, page, false)
}

// fetchPage is FetchPage with a choice of transport policy: with
// once set the page is requested exactly once (no retries — see
// httpclient.Client.GetJSONOnce), which FetchAll uses for its
// end-of-catalog probe page.
func (c *Client) fetchPage(ctx context.Context, page int, once bool) ([]Game, error) {
	if c.HTTP == nil {
		return nil, fmt.Errorf("catalog: HTTP client is required")
	}
	query := url.Values{
		"request": {"all"},
		"page":    {strconv.Itoa(page)},
	}
	var raw steamSpyPage
	var err error
	if once {
		err = c.HTTP.GetJSONOnce(ctx, "/api.php", query, &raw)
	} else {
		err = c.HTTP.GetJSON(ctx, "/api.php", query, &raw)
	}
	if err != nil {
		return nil, fmt.Errorf("fetch SteamSpy page %d: %w", page, err)
	}
	games := raw.games
	if games == nil {
		games = []Game{}
	}
	return games, nil
}

// FetchAll walks every SteamSpy page (0, 1, 2, …) until the end of
// the catalog and returns the combined, unfiltered list in catalog
// order. Use FetchPopularCatalog (or FilterPopular) for the
// >=10,000 filter.
//
// FetchAllLimited is the same walk with an early stop: it returns
// as soon as limit entries have been collected, truncating the
// excess of the last page, so the result is exactly the first
// limit games in catalog order (or fewer if the catalog ends
// first). A limit <= 0 means DefaultLimit. Because a real page
// holds 1000 entries, any limit <= 1000 needs only page 0 — the
// first refresh is then immediate instead of waiting out the
// 60-second request=all pacing per page. Larger limits fetch
// ceil(limit/1000) pages, still paced, and a limit beyond the end
// of the catalog behaves exactly like FetchAll, past-the-end
// probe included.
//
// Page numbering was verified against the live API: page=0 returns
// the first page (1000 entries at most), page=1 the next, and so
// on. Reaching the end is not always an empty page, though: the
// live catalog ended with pages of 1000, 942, then 10 entries, and
// the following (past-the-end) page answered HTTP 500 or the
// overloaded plain text "Connection failed: Too many connections"
// instead of an empty object. So when a page comes back short
// (fewer than steamSpyPageSize entries), the next page is probed
// exactly once, without retries: if that probe is empty or fails
// (500, overload text, anything but cancellation), FetchAll
// finishes successfully with the entries collected so far — the
// short page already said the catalog was ending. A probe that
// returns entries is collected like any page and the walk
// continues (page sizes are not uniform: the real 942-entry page
// was followed by a 10-entry one). Errors on any other page — a
// full page's successor, or page 0 — are real failures: they retry
// through the HTTP client and propagate, so FetchPopularCatalog's
// cache fallback still applies. Context cancellation is never
// treated as end-of-catalog. Entries are deduplicated by app ID
// (first wins) as cheap insurance: even if a page ever repeated
// its neighbour, no game could appear twice in the catalog or the
// price scan.
func (c *Client) FetchAll(ctx context.Context) ([]Game, error) {
	return c.fetchAll(ctx, 0)
}

// FetchAllLimited returns the first limit games in SteamSpy
// catalog order, fetching only enough pages to collect them (see
// FetchAll's doc). limit <= 0 means DefaultLimit.
func (c *Client) FetchAllLimited(ctx context.Context, limit int) ([]Game, error) {
	if limit <= 0 {
		limit = DefaultLimit
	}
	return c.fetchAll(ctx, limit)
}

// fetchAll is the shared page walk. A limit of 0 (FetchAll) walks
// to the end of the catalog; a positive limit stops — logging why
// — as soon as that many deduplicated entries are in hand, without
// probing for a next page it does not need.
func (c *Client) fetchAll(ctx context.Context, limit int) ([]Game, error) {
	var all []Game
	seen := map[int]bool{}
	afterShortPage := false
	for page := 0; page < MaxPages; page++ {
		games, err := c.fetchPage(ctx, page, afterShortPage)
		if err != nil {
			if afterShortPage && len(all) > 0 && ctx.Err() == nil {
				c.logWarn("steamspy catalog probe past a short page failed; treating collected entries as the complete catalog",
					"page", page, "entries", len(all), "error", err)
				if limit > 0 && len(all) > limit {
					return all[:limit], nil
				}
				return all, nil
			}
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
		if limit > 0 && len(all) >= limit {
			c.logInfo("steamspy catalog limit reached; stopping fetch early",
				"scan_limit", limit, "collected", len(all), "page", page)
			return all[:limit], nil
		}
		afterShortPage = len(games) < steamSpyPageSize
	}
	return nil, fmt.Errorf("fetch SteamSpy catalog: exceeded %d pages without an empty page", MaxPages)
}

// FetchPopularCatalog returns the popular (>= MinTotalReviews)
// catalog, capped at the client's scan limit (Limit, or
// DefaultLimit when unset): the popular games among the first
// limit entries in SteamSpy catalog order, in that order — so the
// result has at most limit games, and usually exactly that, since
// the top of the catalog is almost entirely >=10,000-review games.
// It honours SteamSpy's API rules (see cache.go):
//
//   - With a cache file wired (CachePath set) and a cache younger
//     than the TTL (24h by default), the cached catalog is returned
//     with no HTTP at all — SteamSpy refreshes its data once a day
//     and asks callers not to request the same data more than once
//     per 24 hours. The limit is re-applied on the way out, so a
//     cache written under a larger limit can never widen a scan.
//   - Otherwise only enough pages are fetched to cover the limit
//     (see FetchAllLimited; for the default limit that is page 0
//     alone, with no 60-second pacing waits), paced at one request
//     per 60s by the production client when more pages are needed,
//     retrying HTTP 500s and non-JSON 200 responses within that
//     rate; the single probe page past a short page is not retried
//     — see FetchAll. The fresh result is cached before returning.
//     A cache-write failure is logged and the fresh data still
//     returns — the next call simply refetches.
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
	limit := c.effectiveLimit()
	fetchLive := func() ([]Game, error) {
		all, err := c.FetchAllLimited(ctx, limit)
		if err != nil {
			return nil, err
		}
		return FilterPopularLimited(all, limit), nil
	}

	if !c.cacheEnabled() {
		return fetchLive()
	}

	cached, fetchedAt, haveCache := c.loadCache()
	if haveCache && c.cacheFresh(fetchedAt) {
		limited := FilterPopularLimited(cached, limit)
		c.logCache("steamspy catalog served from cache (within TTL)", fetchedAt, len(limited))
		return limited, nil
	}

	popular, err := fetchLive()
	if err != nil {
		if ctx.Err() == nil && haveCache {
			if c.HTTP != nil && c.HTTP.Logger != nil {
				c.HTTP.Logger.Warn("steamspy catalog fetch failed; using cached catalog", "error", err, "cached_games", len(cached), "cached_at", fetchedAt.Format(time.RFC3339))
			}
			return FilterPopularLimited(cached, limit), nil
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
	popular := filterPopular(games, 0)
	sort.Slice(popular, func(i, j int) bool { return popular[i].AppID < popular[j].AppID })
	return popular
}

// FilterPopularLimited is FilterPopular with the scan limit applied
// in input order: it keeps the first limit popular games of games
// (limit <= 0 means DefaultLimit) and — unlike FilterPopular —
// does not re-sort, because the input order is the selection: for
// a fresh SteamSpy fetch it is catalog order (owners descending),
// so the result is the top popular games, in catalog order. The
// pipeline persists its catalog in this order too, which is what
// keeps a later limited scan over the persisted catalog selecting
// the same top games.
func FilterPopularLimited(games []Game, limit int) []Game {
	if limit <= 0 {
		limit = DefaultLimit
	}
	return filterPopular(games, limit)
}

// filterPopular keeps the >= MinTotalReviews games of games in
// input order, recomputing TotalReviews (see FilterPopular), and
// stops after limit entries when limit > 0 (0 means no cap).
func filterPopular(games []Game, limit int) []Game {
	popular := make([]Game, 0, len(games))
	for _, g := range games {
		g.TotalReviews = g.Total()
		if g.AppID <= 0 {
			continue
		}
		if g.TotalReviews >= MinTotalReviews {
			popular = append(popular, g)
			if limit > 0 && len(popular) >= limit {
				break
			}
		}
	}
	return popular
}
