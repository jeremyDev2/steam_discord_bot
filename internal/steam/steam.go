// Package steam fetches price/discount data from the official
// Steam store appdetails API (SPEC.md §4.4). No scraping anywhere:
// if the official API covers the data, scraping is never used.
//
// One request carries one app in one store region (cc=ua or cc=us).
// The pipeline fetches cc=ua first for every catalog game and only
// asks cc=us for games that are actually discounted, which halves
// the request count for the (usually many) non-discounted games.
// Every request — primary region, discounted-game second region,
// and cc=ua → cc=us fallback alike — goes through the one shared
// HTTP client, so all of them obey the same pacing and the same
// 429 cooldown (see DefaultMinInterval).
package steam

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
)

// ErrUnavailable marks an app-specific "Steam has no data for this
// app in this region" answer: success:false, a missing entry, or a
// missing data object. It is deliberately distinct from transport
// failures (429, 5xx, network, decode), which say something about
// Steam as a whole. Callers wrap it with %w, so errors.Is /
// IsUnavailable still recognise it after wrapping. The pipeline
// uses it to retry the other region (cc=ua success:false is common
// for region-restricted apps that work fine with cc=us) and, when
// both regions are unavailable, to skip just that one app instead
// of aborting a whole scan.
var ErrUnavailable = errors.New("appdetails unavailable (success=false or missing data)")

// IsUnavailable reports whether err is (or wraps) ErrUnavailable.
func IsUnavailable(err error) bool { return errors.Is(err, ErrUnavailable) }

// DefaultBaseURL is the real Steam store API host. Tests point a
// Client at an httptest server instead (see NewClient).
const DefaultBaseURL = "https://store.steampowered.com"

// DefaultMinInterval is the default minimum spacing between the
// start of two appdetails requests. It is deliberately
// conservative: Steam publishes no appdetails rate limit, but
// operators commonly report roughly 200 requests per 5 minutes
// per IP being throttled with HTTP 429 — and repeated owner scans
// at the old 100 ms spacing blew straight past it. At 2 seconds,
// even a back-to-back pair of scans (and every cc=ua → cc=us or
// fallback call, which all share this one HTTP client) sustains
// at most ~150 requests per 5 minutes, under that reported limit
// with headroom. A 100-game scan at the default SCAN_LIMIT takes
// a few minutes; that is the accepted price of not being
// rate-limited mid-scan. main overrides this from
// APPDETAILS_MIN_INTERVAL (config.DefaultAppDetailsMinInterval,
// the same 2s unless the operator tunes it).
const DefaultMinInterval = 2 * time.Second

// Store regions this bot reads. Prices are always Steam's own
// final_formatted strings, used verbatim — never reformatted here.
const (
	RegionUA = "ua"
	RegionUS = "us"
)

// PriceOverview is the price_overview object of an appdetails
// response. Only the fields the bot needs are decoded; the API
// sends many more, which the decoder ignores.
type PriceOverview struct {
	Initial          int    `json:"initial"`
	Final            int    `json:"final"`
	InitialFormatted string `json:"initial_formatted"`
	// FinalFormatted is Steam's own display string for the final
	// price in the requested region (e.g. "249 ₴" / "$5.99"). It is
	// trimmed of surrounding whitespace when fetched.
	FinalFormatted  string `json:"final_formatted"`
	DiscountPercent int    `json:"discount_percent"`
}

// AppDetails is the data object of a successful appdetails entry:
// the fields that decide whether an app is a paid base game and
// what it currently costs.
type AppDetails struct {
	Type   string         `json:"type"`
	Name   string         `json:"name"`
	IsFree bool           `json:"is_free"`
	Price  *PriceOverview `json:"price_overview"`
	AppID  int            `json:"steam_appid"`
}

// IsPaidBaseGame reports whether d is a paid base game: type
// exactly "game" (excluding DLC, demos, bundles, soundtracks, …)
// and not free-to-play. This is qualification rule 1+2 of
// SPEC.md §4.4, applied to every catalog game during a scan.
func (d *AppDetails) IsPaidBaseGame() bool {
	return d != nil && d.Type == "game" && !d.IsFree
}

// DiscountPercent returns the current discount for a paid base
// game, or 0 otherwise: no price overview (free apps and some
// unpriced entries have none), or an excluded type/free app. The
// qualification is folded in here deliberately, as defence in
// depth — an excluded app (say, discounted DLC) can never be
// mistaken for a discounted game by any caller, even one that
// forgets to check IsPaidBaseGame first. Any percent above 0
// qualifies later; 0 never does.
func (d *AppDetails) DiscountPercent() int {
	if !d.IsPaidBaseGame() || d.Price == nil {
		return 0
	}
	return d.Price.DiscountPercent
}

// IsDiscounted reports whether d currently has discount_percent > 0.
func (d *AppDetails) IsDiscounted() bool { return d.DiscountPercent() > 0 }

// appDetailsEntry is one app's entry in the appdetails response,
// keyed by app ID: {"570": {"success": true, "data": {...}}}.
type appDetailsEntry struct {
	Success bool        `json:"success"`
	Data    *AppDetails `json:"data"`
}

// Client fetches appdetails for one app/region at a time.
type Client struct {
	// HTTP performs the (throttled, retrying) requests. Tests build
	// clients whose HTTP points at a fake server.
	HTTP *httpclient.Client
}

// NewClient creates a Steam client for baseURL. An empty baseURL
// selects DefaultBaseURL. Pass an httptest server URL in tests to
// run fully offline. The HTTP client carries the appdetails
// pacing above (one shared throttle and 429 cooldown, so cc=ua,
// cc=us and fallback calls are all spaced by the same policy)
// plus the httpclient package's long 429 backoff defaults.
func NewClient(baseURL string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	h := httpclient.New(baseURL)
	h.MinInterval = DefaultMinInterval
	return &Client{HTTP: h}
}

// NewClientWithHTTP wraps an existing httpclient (for example one
// with a custom logger or delays). The caller owns the pacing on
// the supplied client — production wiring goes through NewClient
// (and then APPDETAILS_MIN_INTERVAL in main); tests supply fast
// delays here so the suite stays quick.
func NewClientWithHTTP(h *httpclient.Client) *Client {
	return &Client{HTTP: h}
}

// FetchAppDetails returns the appdetails entry for appID in store
// region cc ("ua" or "us"), in English.
//
// A missing entry, success:false, or a missing data object is an
// error wrapping ErrUnavailable (see ErrUnavailable): never a
// silent skip at this layer, because only the caller knows whether
// to retry the other region, skip one app, or fail a scan. Callers
// who only want type/price qualification use IsPaidBaseGame and
// friends on the returned value. final_formatted strings are
// trimmed here so every later consumer sees clean display prices.
func (c *Client) FetchAppDetails(ctx context.Context, appID int, cc string) (*AppDetails, error) {
	if c.HTTP == nil {
		return nil, fmt.Errorf("steam: HTTP client is required")
	}
	if appID <= 0 {
		return nil, fmt.Errorf("steam: app ID must be positive, got %d", appID)
	}
	cc = strings.ToLower(strings.TrimSpace(cc))
	if cc == "" {
		return nil, fmt.Errorf("steam: store region (cc) is required")
	}
	query := url.Values{
		"appids": {strconv.Itoa(appID)},
		"cc":     {cc},
		"l":      {"en"},
	}
	var raw map[string]appDetailsEntry
	if err := c.HTTP.GetJSON(ctx, "/api/appdetails", query, &raw); err != nil {
		return nil, fmt.Errorf("fetch appdetails for app %d (cc=%s): %w", appID, cc, err)
	}
	entry, ok := raw[strconv.Itoa(appID)]
	if !ok {
		return nil, fmt.Errorf("fetch appdetails for app %d (cc=%s): no entry in response: %w", appID, cc, ErrUnavailable)
	}
	if !entry.Success || entry.Data == nil {
		return nil, fmt.Errorf("fetch appdetails for app %d (cc=%s): success=false or missing data: %w", appID, cc, ErrUnavailable)
	}
	d := entry.Data
	if d.Price != nil {
		d.Price.FinalFormatted = strings.TrimSpace(d.Price.FinalFormatted)
		d.Price.InitialFormatted = strings.TrimSpace(d.Price.InitialFormatted)
	}
	return d, nil
}
