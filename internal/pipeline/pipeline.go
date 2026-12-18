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
// Failure posture is all-or-nothing: any fetch that fails after
// retries aborts the whole refresh and the persisted state is left
// byte-for-byte untouched. A refresh never marks a discount as
// "reported" — nothing has been posted to Discord yet (that is the
// digest tickets' job, after a successful post).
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
// "not discounted in either region", not "fetch failed".
type ScannedGame struct {
	Game            catalog.Game
	DiscountPercent int // from the cc=ua response
	UAPrice         *steam.PriceOverview
	USPrice         *steam.PriceOverview
}

// IsDiscounted reports whether the game is currently on sale.
func (g ScannedGame) IsDiscounted() bool { return g.DiscountPercent > 0 }

// RefreshResult summarises one successful catalog refresh.
type RefreshResult struct {
	// Qualified is every popular paid base game found, in catalog
	// (app ID) order.
	Qualified []ScannedGame
	// QualifiedCount is len(Qualified): the number reported to the
	// owner by /refresh-catalog.
	QualifiedCount int
	// DiscountedCount is how many qualified games are on sale now.
	DiscountedCount int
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

	scanMu sync.Mutex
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
	popular, err := s.catalog.FetchPopularCatalog(ctx)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("refresh catalog: fetch SteamSpy catalog: %w", err)
	}
	scanned, err := s.scanPrices(ctx, popular)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("refresh catalog: %w", err)
	}

	prev := s.store.Snapshot()
	next := prev.Clone()
	next.Catalog = make([]catalog.Game, 0, len(scanned))
	next.LastReportedDiscountPercent = map[int]int{}
	for _, g := range scanned {
		next.Catalog = append(next.Catalog, g.Game)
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
	if err := s.store.Replace(next); err != nil {
		return RefreshResult{}, fmt.Errorf("refresh catalog: persist state: %w", err)
	}

	result := RefreshResult{Qualified: scanned, QualifiedCount: len(scanned)}
	for _, g := range scanned {
		if g.IsDiscounted() {
			result.DiscountedCount++
		}
	}
	s.logger.Info("catalog refresh finished",
		"popular", len(popular), "qualified", result.QualifiedCount,
		"discounted", result.DiscountedCount, "duration", time.Since(start))
	return result, nil
}

// ScanPrices fetches appdetails for every game and returns the
// qualified paid base games with their prices. It is the shared
// scan step: RefreshCatalog and both digest flavours reuse it
// unchanged. It does not lock or touch state;
// callers that need the one-scan-at-a-time guarantee should go
// through a guarded entry point such as RefreshCatalog.
//
// The scan is sequential and all-or-nothing: the HTTP clients
// throttle each request, and the first fetch that ultimately fails
// aborts the whole scan with an error (never a partial result).
func (s *Service) ScanPrices(ctx context.Context, games []catalog.Game) ([]ScannedGame, error) {
	return s.scanPrices(ctx, games)
}

func (s *Service) scanPrices(ctx context.Context, games []catalog.Game) ([]ScannedGame, error) {
	if s.steam == nil {
		return nil, fmt.Errorf("pipeline: steam client is required")
	}
	scanned := make([]ScannedGame, 0, len(games))
	for _, game := range games {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		game.TotalReviews = game.Total()

		ua, err := s.steam.FetchAppDetails(ctx, game.AppID, steam.RegionUA)
		if err != nil {
			return nil, fmt.Errorf("scan prices for app %d: %w", game.AppID, err)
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
				return nil, fmt.Errorf("scan prices for app %d (cc=us): %w", game.AppID, err)
			}
			if us.Price == nil {
				return nil, fmt.Errorf("scan prices for app %d (cc=us): missing price_overview for discounted game", game.AppID)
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
		scanned = append(scanned, entry)
	}
	return scanned, nil
}

func clonePrice(p *steam.PriceOverview) *steam.PriceOverview {
	if p == nil {
		return nil
	}
	copied := *p
	return &copied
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
		return fmt.Sprintf("Catalog refreshed: %d popular paid games qualified (%d currently discounted).",
			result.QualifiedCount, result.DiscountedCount), nil
	}
}
