// Package pipeline is the shared catalog+price-scan pipeline
// (SPEC.md §4.3–§4.5): fetch the SteamSpy catalog, keep popular
// games, confirm each is a paid base game on Steam, read its
// UAH/USD prices, and persist the result.
//
// /refresh-catalog drives it today. /digest, /rescan and the
// weekly scheduler drive the same ScanPrices step and the same
// Store, so there is exactly one definition of "qualified" and
// one place where state is allowed to advance.
//
// Failure posture is all-or-nothing for systemic failures: a
// transport/HTTP failure after retries aborts the whole refresh
// and the persisted state is left untouched. Two failures are
// deliberately *not* systemic, because they say something about
// one app or one upstream, not about the scan as a whole:
//
//   - SteamSpy catalog fetch failure with a cached/persisted
//     catalog available falls back to that catalog (the catalog
//     client prefers its 24h cache; the pipeline falls back to
//     the catalog persisted in state.json).
//   - An app Steam returns success:false for in both regions
//     (cc=ua failures are retried with cc=us first) is skipped,
//     logged and counted, its persisted catalog entry and
//     reported-discount record are preserved, and the scan
//     continues with the remaining apps.
//
// A refresh never marks a discount as "reported" — nothing has
// been posted to Discord yet (that is the digest tickets' job,
// after a successful post).
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

// ErrAlreadyRunning is returned when a refresh/scan is requested
// while one is already in flight (SPEC.md §4.8: one scan at a time,
// so double-clicking a command can never trigger duplicate work).
var ErrAlreadyRunning = errors.New("a scan is already in progress")

// CatalogSource is the SteamSpy side of the pipeline. The real
// catalog.Client satisfies it; tests point that client at an
// httptest fake instead of using a mock.
type CatalogSource interface {
	FetchPopularCatalog(ctx context.Context) ([]catalog.Game, error)
}

// PriceSource is the Steam appdetails side of the pipeline. The
// real steam.Client satisfies it.
type PriceSource interface {
	FetchAppDetails(ctx context.Context, appID int, cc string) (*steam.AppDetails, error)
}

// ScannedGame is one qualified game plus its current prices.
// USPrice is set only when the game is discounted: cc=us is fetched
// only for discounted games (SPEC.md §4.4), so a nil USPrice means
// "not discounted in either region", not "fetch failed" — except
// for a cc=ua-unavailable fallback game (see ScanPricesDetailed), where
// USPrice is the only price Steam returned and UAPrice is nil.
// Symmetrically, UAPrice alone means cc=us was unavailable for a
// discounted game. At most one side is ever missing, and only when
// Steam itself returned no data for the other region; a currency
// is never borrowed to fill the gap.
type ScannedGame struct {
	Game            catalog.Game
	DiscountPercent int // from cc=ua, or cc=us when cc=ua was unavailable
	UAPrice         *steam.PriceOverview
	USPrice         *steam.PriceOverview
}

// SkippedApp is one catalog game the scan could not see in either
// region (success:false / missing data for both cc=ua and cc=us).
// It is logged and counted by the scan, excluded from the scanned
// results, and — unlike a game whose sale ended — its persisted
// catalog entry and last-reported record are preserved by callers,
// so one region-restricted app can neither abort a scan nor lose
// its reporting history.
type SkippedApp struct {
	Game   catalog.Game
	Reason string
}

// ScanOutcome is the full result of one price scan: the qualified
// games it could price, plus the apps it had to skip.
type ScanOutcome struct {
	Scanned []ScannedGame
	Skipped []SkippedApp
}

// IsDiscounted reports whether the game is currently on sale.
func (g ScannedGame) IsDiscounted() bool { return g.DiscountPercent > 0 }

// RefreshResult summarises one successful catalog refresh.
type RefreshResult struct {
	// Qualified is every popular paid base game found, in catalog
	// order (the selection order the scan limit applies in).
	Qualified []ScannedGame
	// QualifiedCount is len(Qualified): the number reported to the
	// owner by /refresh-catalog.
	QualifiedCount int
	// DiscountedCount is how many qualified games are on sale now.
	DiscountedCount int
	// Skipped is the apps Steam returned no data for in either
	// region; SkippedCount is len(Skipped). Their catalog entries
	// stay persisted (see RefreshCatalog), so this count is the
	// owner's cue that a few apps were invisible this round.
	Skipped      []SkippedApp
	SkippedCount int
}

// Service runs the pipeline against a Store. The scan mutex is
// shared by every caller that goes through RefreshCatalog, which
// is what enforces "one scan at a time" across commands and the
// scheduler.
type Service struct {
	catalog CatalogSource
	steam   PriceSource
	store   *state.Store
	logger  *slog.Logger

	// ScanLimit caps how many catalog games one refresh/digest/
	// rescan/weekly run prices: the first ScanLimit games of the
	// catalog list it is about to scan, whatever that list's source
	// (fresh SteamSpy fetch, the client's cache, or the catalog
	// persisted in state.json). Zero (or negative) means
	// catalog.DefaultLimit; main sets it from SCAN_LIMIT. The
	// selection is logged on every run ("selected N of M catalog
	// games") so the number being scanned is never a mystery.
	ScanLimit int

	scanMu sync.Mutex
}

// effectiveScanLimit is the scan limit in force for this service.
func (s *Service) effectiveScanLimit() int {
	if s.ScanLimit > 0 {
		return s.ScanLimit
	}
	return catalog.DefaultLimit
}

// applyScanLimit selects the games one scan run will price — the
// first effectiveScanLimit entries of games, in list order — and
// logs the selection. For a fresh fetch the list is in SteamSpy
// catalog order (owners descending), so this is the top games;
// for a reused persisted catalog it is the order that catalog was
// persisted in, which the refresh path now keeps as catalog order
// (see nextStateAfterDigest), so the same top games are selected
// either way. Applying it here, at the entry points, is what makes
// the limit hold even when the catalog came from disk: an old,
// pre-limit persisted catalog of ~2,000 games is truncated to the
// limit before a single price is fetched.
func (s *Service) applyScanLimit(games []catalog.Game) []catalog.Game {
	limit := s.effectiveScanLimit()
	selected := games
	if len(selected) > limit {
		selected = selected[:limit]
	}
	s.logger.Info(fmt.Sprintf("selected %d of %d catalog games (SCAN_LIMIT=%d)",
		len(selected), len(games), limit))
	return selected
}

// New wires a Service from its three dependencies. logger may be
// nil, in which case slog.Default is used.
func New(catalogSource CatalogSource, priceSource PriceSource, store *state.Store, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{catalog: catalogSource, steam: priceSource, store: store, logger: logger}
}

// RefreshCatalog fetches the popular catalog, scans prices,
// persists the qualified catalog, and reports the counts.
//
// State transition on success (and only on success):
//   - catalog is replaced by the qualified popular paid base games;
//   - last-reported records for games whose sale has ended
//     (discount 0 / no price) or which left the catalog are
//     deleted, so their next sale counts as new;
//   - records for still-discounted games are kept unchanged — a
//     refresh reports nothing to Discord, so it must not mark any
//     discount as seen;
//   - has_completed_first_digest is preserved.
func (s *Service) RefreshCatalog(ctx context.Context) (RefreshResult, error) {
	if s.catalog == nil || s.steam == nil || s.store == nil {
		return RefreshResult{}, fmt.Errorf("pipeline: catalog, steam and store are all required")
	}
	if !s.scanMu.TryLock() {
		return RefreshResult{}, ErrAlreadyRunning
	}
	defer s.scanMu.Unlock()

	start := time.Now()
	s.logger.Info("catalog refresh starting")
	prev := s.store.Snapshot()
	popular, err := s.catalog.FetchPopularCatalog(ctx)
	if err != nil {
		// Fall back to the catalog persisted in state.json when
		// one exists: the client already falls back to its own
		// 24h on-disk cache, and this covers deploys whose cache
		// file predates the upgrade. A SteamSpy outage then
		// refreshes prices over yesterday's popularity list
		// instead of failing outright. Cancellation never falls
		// back; with nothing persisted the error stands.
		if ctx.Err() == nil && len(prev.Catalog) > 0 {
			s.logger.Warn("catalog fetch failed; falling back to persisted catalog",
				"catalog_games", len(prev.Catalog), "error", err)
			popular = prev.Catalog
		} else {
			return RefreshResult{}, fmt.Errorf("refresh catalog: fetch SteamSpy catalog: %w", err)
		}
	}
	popular = s.applyScanLimit(popular)
	outcome, err := s.ScanPricesDetailed(ctx, popular)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("refresh catalog: %w", err)
	}
	scanned, skipped := outcome.Scanned, outcome.Skipped

	next := prev.Clone()
	next.Catalog = make([]catalog.Game, 0, len(scanned)+len(skipped))
	for _, g := range scanned {
		next.Catalog = append(next.Catalog, g.Game)
	}
	// Skipped apps keep their catalog entry: "Steam returned no
	// data this round" is not "this game left the catalog", and
	// dropping it would silently un-popular-list a game that is
	// probably just region-restricted in cc=ua.
	for _, sk := range skipped {
		next.Catalog = append(next.Catalog, sk.Game)
	}
	// Deliberately not re-sorted by app ID: the persisted catalog
	// stays in catalog order (scanned games in scan order, skipped
	// apps after them), so a later scan reusing this catalog
	// applies the scan limit to the same top games a fresh fetch
	// would select (see applyScanLimit).

	next.LastReportedDiscountPercent = map[int]int{}
	for _, g := range scanned {
		if g.IsDiscounted() {
			if pct, reported := prev.LastReportedDiscountPercent[g.Game.AppID]; reported {
				// Kept as-is: this discount has not been posted
				// anywhere yet, so claiming it as reported
				// would suppress the future digest for it.
				next.LastReportedDiscountPercent[g.Game.AppID] = pct
			}
		}
		// Discount == 0 / no price: any old record is dropped
		// (sale ended). No record + discounted: stays absent
		// until a digest actually posts it.
	}
	for _, sk := range skipped {
		// Unknown current discount: preserve any record exactly,
		// neither advancing nor clearing it.
		if pct, reported := prev.LastReportedDiscountPercent[sk.Game.AppID]; reported {
			next.LastReportedDiscountPercent[sk.Game.AppID] = pct
		}
	}
	if err := s.store.Replace(next); err != nil {
		return RefreshResult{}, fmt.Errorf("refresh catalog: persist state: %w", err)
	}

	result := RefreshResult{
		Qualified:      scanned,
		QualifiedCount: len(scanned),
		Skipped:        skipped,
		SkippedCount:   len(skipped),
	}
	for _, g := range scanned {
		if g.IsDiscounted() {
			result.DiscountedCount++
		}
	}
	s.logger.Info("catalog refresh finished",
		"popular", len(popular), "qualified", result.QualifiedCount,
		"discounted", result.DiscountedCount, "skipped", result.SkippedCount,
		"duration", time.Since(start))
	return result, nil
}

// ScanPrices fetches appdetails for every game and returns the
// qualified paid base games with their prices. It is the shared
// scan step: RefreshCatalog and both digest flavours reuse it
// unchanged. It does not lock or touch state;
// callers that need the one-scan-at-a-time guarantee should go
// through a guarded entry point such as RefreshCatalog.
//
// The scan is sequential. Systemic failures (transport errors,
// HTTP 429/5xx after retries, malformed responses) abort the
// whole scan with an error and no partial result — those say
// Steam as a whole is unreachable, so posting anything would lose
// discounts silently. App-specific unavailability is different:
// see ScanPricesDetailed.
func (s *Service) ScanPrices(ctx context.Context, games []catalog.Game) ([]ScannedGame, error) {
	outcome, err := s.ScanPricesDetailed(ctx, games)
	if err != nil {
		return nil, err
	}
	return outcome.Scanned, nil
}

// ScanPricesDetailed is ScanPrices plus the skipped apps: games
// Steam returned success:false (or no data) for in *both* regions.
//
// Region fallback: cc=ua comes back success:false for some apps
// (region-restricted store entries — app 12140, Max Payne, is the
// observed example) while the same app works with cc=us. So when
// the cc=ua fetch reports steam.ErrUnavailable, the app is retried
// with cc=us and that response becomes the primary one: type and
// discount come from cc=us, and the USD price is the only price
// (UAPrice stays nil — a USD amount is never relabelled as UAH).
// Only when cc=us is unavailable too is the app skipped: logged,
// counted in ScanOutcome.Skipped, and the scan continues with the
// next game instead of aborting.
//
// Symmetrically, a discounted cc=ua game whose cc=us fetch is
// unavailable (or carries no price_overview) is kept with its UAH
// price only, rather than being dropped for want of the second
// region. The digest line then shows whichever single price Steam
// returned (see digest.FormatLine).
//
// A systemic cc=us failure (429/5xx/network/decode) in either path
// still aborts the scan: that is Steam-wide trouble, not one app.
func (s *Service) ScanPricesDetailed(ctx context.Context, games []catalog.Game) (ScanOutcome, error) {
	if s.steam == nil {
		return ScanOutcome{}, fmt.Errorf("pipeline: steam client is required")
	}
	outcome := ScanOutcome{
		Scanned: make([]ScannedGame, 0, len(games)),
	}
	for _, game := range games {
		if err := ctx.Err(); err != nil {
			return ScanOutcome{}, err
		}
		game.TotalReviews = game.Total()

		ua, err := s.steam.FetchAppDetails(ctx, game.AppID, steam.RegionUA)
		if err != nil {
			if !steam.IsUnavailable(err) {
				return ScanOutcome{}, fmt.Errorf("scan prices for app %d: %w", game.AppID, err)
			}
			// cc=ua has no data for this app: retry cc=us as the
			// primary region before giving up on the app.
			s.logger.Warn("appdetails cc=ua unavailable; retrying with cc=us",
				"app_id", game.AppID, "error", err)
			us, usErr := s.steam.FetchAppDetails(ctx, game.AppID, steam.RegionUS)
			if usErr != nil {
				if steam.IsUnavailable(usErr) {
					// Invisible in both regions: skip just this
					// app and keep scanning the rest.
					s.logger.Warn("skipping app unavailable in both regions; continuing scan",
						"app_id", game.AppID, "error", usErr)
					outcome.Skipped = append(outcome.Skipped, SkippedApp{
						Game:   game,
						Reason: fmt.Sprintf("cc=ua: %v; cc=us: %v", err, usErr),
					})
					continue
				}
				return ScanOutcome{}, fmt.Errorf("scan prices for app %d (cc=us fallback): %w", game.AppID, usErr)
			}
			if !us.IsPaidBaseGame() {
				continue
			}
			outcome.Scanned = append(outcome.Scanned, ScannedGame{
				Game:            game,
				DiscountPercent: us.DiscountPercent(),
				USPrice:         clonePrice(us.Price),
				// UAPrice deliberately nil: Steam returned no
				// UAH price for this app, and none is invented.
			})
			continue
		}
		// Only paid base games qualify: DLC, demos, bundles,
		// soundtracks and free-to-play titles are excluded here,
		// on the strength of Steam's own type/is_free fields.
		if !ua.IsPaidBaseGame() {
			continue
		}

		entry := ScannedGame{
			Game:            game,
			DiscountPercent: ua.DiscountPercent(),
			UAPrice:         clonePrice(ua.Price),
		}
		if ua.IsDiscounted() {
			us, err := s.steam.FetchAppDetails(ctx, game.AppID, steam.RegionUS)
			if err != nil {
				if steam.IsUnavailable(err) {
					// Keep the sale with its UAH price only,
					// logged, rather than dropping a known
					// discount for want of the second region.
					s.logger.Warn("appdetails cc=us unavailable for discounted game; keeping cc=ua price only",
						"app_id", game.AppID, "error", err)
					outcome.Scanned = append(outcome.Scanned, entry)
					continue
				}
				return ScanOutcome{}, fmt.Errorf("scan prices for app %d (cc=us): %w", game.AppID, err)
			}
			if us.Price == nil {
				s.logger.Warn("appdetails cc=us has no price_overview for discounted game; keeping cc=ua price only",
					"app_id", game.AppID)
				outcome.Scanned = append(outcome.Scanned, entry)
				continue
			}
			if us.DiscountPercent() != ua.DiscountPercent() {
				// Regions disagree on the percent: keep the UA
				// value for selection/display and log it, per
				// SPEC.md §4.4 — never fail a whole scan on this.
				s.logger.Warn("discount_percent mismatch between regions; using cc=ua value",
					"app_id", game.AppID, "cc_ua", ua.DiscountPercent(), "cc_us", us.DiscountPercent())
			}
			entry.USPrice = clonePrice(us.Price)
		}
		outcome.Scanned = append(outcome.Scanned, entry)
	}
	if len(outcome.Skipped) > 0 {
		ids := make([]int, 0, len(outcome.Skipped))
		for _, sk := range outcome.Skipped {
			ids = append(ids, sk.Game.AppID)
		}
		s.logger.Warn("price scan skipped apps Steam returned no data for in either region",
			"skipped", len(outcome.Skipped), "app_ids", ids)
	}
	return outcome, nil
}

func clonePrice(p *steam.PriceOverview) *steam.PriceOverview {
	if p == nil {
		return nil
	}
	copied := *p
	return &copied
}

// priceString renders a possibly-missing regional price for a
// digest entry: "" when Steam returned no price for that region
// (single-region fallback games), so the line shows only the
// price that exists.
func priceString(p *steam.PriceOverview) string {
	if p == nil {
		return ""
	}
	return p.FinalFormatted
}

// initialString renders a possibly-missing regional original
// (pre-discount) price for a digest entry: "" when Steam returned
// no price overview for that region, so the digest line shows
// just the bold final price there.
func initialString(p *steam.PriceOverview) string {
	if p == nil {
		return ""
	}
	return p.InitialFormatted
}

// RefreshCatalogHandler adapts RefreshCatalog to bot.Handler, so
// main can slot it in with b.Register("refresh-catalog", ...)
// exactly where the ticket-01 stub sits. Owner enforcement happens
// in bot.Dispatch before this handler ever runs; the reply text is
// ephemeral by construction (bot.Handle sends it ephemerally, and
// slow commands are acknowledged with a deferred reply there).
//
// It deliberately returns user-facing failure text with a nil error
// instead of leaking internals to Discord: Dispatch would replace
// a returned error with a generic message, and the owner deserves
// to know a scan is already running versus a refresh failed.
func (s *Service) RefreshCatalogHandler() bot.Handler {
	return func(ctx context.Context, _ bot.Request) (string, error) {
		result, err := s.RefreshCatalog(ctx)
		if errors.Is(err, ErrAlreadyRunning) {
			s.logger.Info("refresh-catalog requested while a scan is already running")
			return "A scan is already in progress. Try again in a moment.", nil
		}
		if err != nil {
			// A standalone refresh posts no digest, so it gets no
			// channel notice — the owner invoked it and sees this
			// ephemeral reply immediately. The rate-limit case is
			// still called out (the retry-later recovery differs
			// from a generic failure) without leaking internals.
			rateLimited := httpclient.IsRateLimited(err)
			s.logger.Error("catalog refresh failed", "rate_limited", rateLimited, "error", err)
			if rateLimited {
				return "Catalog refresh failed: rate-limited — please try again later.", nil
			}
			return "Catalog refresh failed. Please try again later.", nil
		}
		reply := fmt.Sprintf("Catalog refreshed: %d popular paid games qualified (%d currently discounted).",
			result.QualifiedCount, result.DiscountedCount)
		if result.SkippedCount > 0 {
			noun := "app"
			if result.SkippedCount != 1 {
				noun = "apps"
			}
			reply += fmt.Sprintf(" Skipped %d %s Steam returned no data for in either region.",
				result.SkippedCount, noun)
		}
		return reply, nil
	}
}
