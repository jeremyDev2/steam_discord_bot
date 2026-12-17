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
}

// NewClient creates a SteamSpy client for baseURL. An empty baseURL
// selects DefaultBaseURL. Pass an httptest server URL in tests to
// run fully offline.
func NewClient(baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{HTTP: httpclient.New(baseURL)}
}

// NewClientWithHTTP wraps an existing httpclient (for example one
// with a custom logger or delays). baseURL handling is that
// client's job.
func NewClientWithHTTP(h *httpclient.Client) *Client {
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
func (c *Client) FetchAll(ctx context.Context) ([]Game, error) {
	var all []Game
	for page := 0; page < MaxPages; page++ {
		games, err := c.FetchPage(ctx, page)
		if err != nil {
			return nil, err
		}
		if len(games) == 0 {
			return all, nil
		}
		all = append(all, games...)
	}
	return nil, fmt.Errorf("fetch SteamSpy catalog: exceeded %d pages without an empty page", MaxPages)
}

// FetchPopularCatalog fetches all pages and keeps only games with
// at least MinTotalReviews total reviews.
func (c *Client) FetchPopularCatalog(ctx context.Context) ([]Game, error) {
	all, err := c.FetchAll(ctx)
	if err != nil {
		return nil, err
	}
	return FilterPopular(all), nil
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
