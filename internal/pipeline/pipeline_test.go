package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
	"github.com/jeremyDev2/steam_discord_bot/internal/pipeline"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

const ownerID = "987654321098765432"

// discardLogger keeps test output clean.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// stubCatalog is a CatalogSource fake for unit tests that do not
// need HTTP. entered/release let a test hold a refresh open.
type stubCatalog struct {
	games   []catalog.Game
	err     error
	entered chan struct{}
	release chan struct{}
}

func (s *stubCatalog) FetchPopularCatalog(ctx context.Context) ([]catalog.Game, error) {
	if s.entered != nil {
		close(s.entered)
		<-s.release
	}
	if s.err != nil {
		return nil, s.err
	}
	return s.games, nil
}

// stubPrices is a PriceSource fake keyed by "appid|cc".
type stubPrices struct {
	byKey map[string]*steam.AppDetails
	// errs, when set for a key, is returned for that app/region
	// (per-app failures); err fails every key (systemic failure).
	errs  map[string]error
	err   error
	calls []string
}

func (s *stubPrices) FetchAppDetails(_ context.Context, appID int, cc string) (*steam.AppDetails, error) {
	key := fmt.Sprintf("%d|%s", appID, cc)
	s.calls = append(s.calls, key)
	if err, ok := s.errs[key]; ok && err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	d, ok := s.byKey[key]
	if !ok {
		return nil, fmt.Errorf("no fake details for %s", key)
	}
	return d, nil
}

func paidGame(discount int, formatted string) *steam.AppDetails {
	return &steam.AppDetails{
		Type: "game", IsFree: false,
		Price: &steam.PriceOverview{Final: 100, FinalFormatted: formatted, DiscountPercent: discount},
	}
}

func newStore(t *testing.T, seed *state.State) (*state.Store, string) {
	t.Helper()
	path := t.TempDir() + "/state.json"
	if seed != nil {
		require.NoError(t, state.Save(path, *seed))
	}
	store, err := state.NewStore(path)
	require.NoError(t, err)
	return store, path
}

func TestScanPricesQualificationAndRegions(t *testing.T) {
	tests := []struct {
		name       string
		ua         *steam.AppDetails
		wantKept   bool
		wantUSCall bool
	}{
		{name: "paid game discounted fetches us", ua: paidGame(75, "249 ₴"), wantKept: true, wantUSCall: true},
		{name: "paid game full price kept, no us fetch", ua: paidGame(0, "996 ₴"), wantKept: true},
		{name: "paid game without price kept, no us fetch", ua: &steam.AppDetails{Type: "game"}, wantKept: true},
		{name: "dlc excluded", ua: &steam.AppDetails{Type: "dlc", Price: &steam.PriceOverview{DiscountPercent: 50}}},
		{name: "demo excluded", ua: &steam.AppDetails{Type: "demo", Price: &steam.PriceOverview{DiscountPercent: 50}}},
		{name: "bundle excluded", ua: &steam.AppDetails{Type: "bundle", Price: &steam.PriceOverview{DiscountPercent: 50}}},
		{name: "soundtrack excluded", ua: &steam.AppDetails{Type: "soundtrack", Price: &steam.PriceOverview{DiscountPercent: 50}}},
		{name: "free-to-play excluded", ua: &steam.AppDetails{Type: "game", IsFree: true, Price: &steam.PriceOverview{DiscountPercent: 10}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prices := &stubPrices{byKey: map[string]*steam.AppDetails{
				"400|ua": tt.ua,
				"400|us": paidGame(tt.ua.DiscountPercent(), "$5.99"),
			}}
			svc := pipeline.New(nil, prices, nil, discardLogger())
			got, err := svc.ScanPrices(context.Background(), []catalog.Game{{AppID: 400, Name: "G"}})
			require.NoError(t, err)
			assert.Equal(t, tt.wantKept, len(got) == 1)
			assert.Contains(t, prices.calls, "400|ua")
			assert.Equal(t, tt.wantUSCall, contains(prices.calls, "400|us"), "cc=us is fetched only for discounted games")
			if tt.wantKept && tt.wantUSCall {
				assert.Equal(t, "$5.99", got[0].USPrice.FinalFormatted)
				assert.Equal(t, "249 ₴", got[0].UAPrice.FinalFormatted)
			}
		})
	}
}

func contains(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}

func TestScanPricesUSDiscountMismatchUsesUAAndDoesNotFail(t *testing.T) {
	prices := &stubPrices{byKey: map[string]*steam.AppDetails{
		"400|ua": paidGame(75, "249 ₴"),
		"400|us": paidGame(50, "$9.99"), // regions disagree
	}}
	svc := pipeline.New(nil, prices, nil, discardLogger())
	got, err := svc.ScanPrices(context.Background(), []catalog.Game{{AppID: 400}})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 75, got[0].DiscountPercent, "the UA percent wins for selection/display")
	assert.Equal(t, "$9.99", got[0].USPrice.FinalFormatted)
}

func TestScanPricesFailureAbortsWholeScan(t *testing.T) {
	prices := &stubPrices{err: errors.New("steam unavailable")}
	svc := pipeline.New(nil, prices, nil, discardLogger())
	got, err := svc.ScanPrices(context.Background(), []catalog.Game{{AppID: 400}, {AppID: 401}})
	require.Error(t, err)
	assert.Empty(t, got, "no partial scan result may leak to callers")
}

// unavailableFake is the error the real steam.Client returns for
// success:false / missing data, wrapped exactly as it wraps it.
func unavailableFake(appID int, cc string) error {
	return fmt.Errorf("fetch appdetails for app %d (cc=%s): success=false or missing data: %w",
		appID, cc, steam.ErrUnavailable)
}

// cc=ua success:false (region-restricted apps like 12140) must be
// retried with cc=us and scanned from the cc=us response — with no
// invented UAH price. A discounted fallback game therefore carries
// only its USD price.
func TestScanPricesUAFallbackToUS(t *testing.T) {
	t.Run("ua unavailable, us discounted keeps sale with us price only", func(t *testing.T) {
		prices := &stubPrices{
			byKey: map[string]*steam.AppDetails{
				"12140|us": paidGame(65, "$3.49"),
			},
			errs: map[string]error{"12140|ua": unavailableFake(12140, "ua")},
		}
		svc := pipeline.New(nil, prices, nil, discardLogger())
		outcome, err := svc.ScanPricesDetailed(context.Background(), []catalog.Game{{AppID: 12140, Name: "Max Payne"}})
		require.NoError(t, err)
		assert.Empty(t, outcome.Skipped)
		require.Len(t, outcome.Scanned, 1)
		got := outcome.Scanned[0]
		assert.Equal(t, 65, got.DiscountPercent, "discount comes from the cc=us response")
		assert.Nil(t, got.UAPrice, "Steam returned no UAH price; none is relabelled from USD")
		require.NotNil(t, got.USPrice)
		assert.Equal(t, "$3.49", got.USPrice.FinalFormatted)
		assert.Equal(t, []string{"12140|ua", "12140|us"}, prices.calls)
	})

	t.Run("ua unavailable, us full price is kept undiscounted", func(t *testing.T) {
		prices := &stubPrices{
			byKey: map[string]*steam.AppDetails{"400|us": paidGame(0, "$9.99")},
			errs:  map[string]error{"400|ua": unavailableFake(400, "ua")},
		}
		svc := pipeline.New(nil, prices, nil, discardLogger())
		got, err := svc.ScanPrices(context.Background(), []catalog.Game{{AppID: 400}})
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, 0, got[0].DiscountPercent)
		assert.Nil(t, got[0].UAPrice)
	})

	t.Run("ua unavailable, us says dlc is excluded not skipped", func(t *testing.T) {
		prices := &stubPrices{
			byKey: map[string]*steam.AppDetails{
				"401|us": {Type: "dlc", Price: &steam.PriceOverview{DiscountPercent: 50}},
			},
			errs: map[string]error{"401|ua": unavailableFake(401, "ua")},
		}
		svc := pipeline.New(nil, prices, nil, discardLogger())
		outcome, err := svc.ScanPricesDetailed(context.Background(), []catalog.Game{{AppID: 401}})
		require.NoError(t, err)
		assert.Empty(t, outcome.Scanned)
		assert.Empty(t, outcome.Skipped, "a visible non-game is an exclusion, not a skip")
	})

	t.Run("ua unavailable, us systemic failure still aborts", func(t *testing.T) {
		prices := &stubPrices{
			errs: map[string]error{
				"400|ua": unavailableFake(400, "ua"),
				"400|us": errors.New("steam down"),
			},
		}
		svc := pipeline.New(nil, prices, nil, discardLogger())
		_, err := svc.ScanPricesDetailed(context.Background(), []catalog.Game{{AppID: 400}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cc=us fallback")
	})

	t.Run("ua discounted, us unavailable keeps ua price only", func(t *testing.T) {
		prices := &stubPrices{
			byKey: map[string]*steam.AppDetails{"400|ua": paidGame(75, "249 ₴")},
			errs:  map[string]error{"400|us": unavailableFake(400, "us")},
		}
		svc := pipeline.New(nil, prices, nil, discardLogger())
		got, err := svc.ScanPrices(context.Background(), []catalog.Game{{AppID: 400}})
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.NotNil(t, got[0].UAPrice)
		assert.Equal(t, "249 ₴", got[0].UAPrice.FinalFormatted)
		assert.Nil(t, got[0].USPrice)
	})
}

// One app invisible in both regions must not abort the scan: it is
// skipped/logged/counted and the remaining apps are still scanned.
func TestScanPricesContinuesPastIndividualAppFailure(t *testing.T) {
	prices := &stubPrices{
		byKey: map[string]*steam.AppDetails{
			"400|ua": paidGame(50, "100 ₴"),
			"400|us": paidGame(50, "$2.99"),
			"402|ua": paidGame(0, "200 ₴"),
		},
		errs: map[string]error{
			"401|ua": unavailableFake(401, "ua"),
			"401|us": unavailableFake(401, "us"),
		},
	}
	svc := pipeline.New(nil, prices, nil, discardLogger())
	outcome, err := svc.ScanPricesDetailed(context.Background(), []catalog.Game{
		{AppID: 400}, {AppID: 401}, {AppID: 402},
	})
	require.NoError(t, err, "app 401 invisible in both regions must not abort the scan")
	require.Len(t, outcome.Scanned, 2, "games before and after the failed app are scanned")
	assert.Equal(t, 400, outcome.Scanned[0].Game.AppID)
	assert.Equal(t, 402, outcome.Scanned[1].Game.AppID)
	require.Len(t, outcome.Skipped, 1)
	assert.Equal(t, 401, outcome.Skipped[0].Game.AppID)
	assert.Contains(t, outcome.Skipped[0].Reason, "cc=ua")
	assert.Contains(t, outcome.Skipped[0].Reason, "cc=us")
	assert.Contains(t, prices.calls, "402|ua", "scan continued past the skipped app")

	// The legacy wrapper returns the same scanned set, no error.
	got, err := svc.ScanPrices(context.Background(), []catalog.Game{{AppID: 401}, {AppID: 402}})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 402, got[0].Game.AppID)
}

// Refresh preserves a skipped app's catalog entry and reported
// record (unknown discount != sale ended), and says so in the reply.
func TestRefreshCatalogPreservesSkippedAppState(t *testing.T) {
	seed := &state.State{
		Version: 1,
		Catalog: []catalog.Game{
			{AppID: 400, Name: "Sale Game", Positive: 20000},
			{AppID: 401, Name: "Invisible Game", Positive: 20000},
		},
		LastReportedDiscountPercent: map[int]int{400: 25, 401: 50},
		HasCompletedFirstDigest:     true,
	}
	store, _ := newStore(t, seed)
	cat := &stubCatalog{games: seed.Catalog}
	prices := &stubPrices{
		byKey: map[string]*steam.AppDetails{
			"400|ua": paidGame(75, "249 ₴"),
			"400|us": paidGame(75, "$5.99"),
		},
		errs: map[string]error{
			"401|ua": unavailableFake(401, "ua"),
			"401|us": unavailableFake(401, "us"),
		},
	}
	svc := pipeline.New(cat, prices, store, discardLogger())

	result, err := svc.RefreshCatalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, result.QualifiedCount)
	assert.Equal(t, 1, result.SkippedCount)

	snap := store.Snapshot()
	require.Len(t, snap.Catalog, 2, "skipped app keeps its catalog entry")
	assert.Equal(t, 400, snap.Catalog[0].AppID)
	assert.Equal(t, 401, snap.Catalog[1].AppID)
	assert.Equal(t, map[int]int{400: 25, 401: 50}, snap.LastReportedDiscountPercent,
		"refresh advances nothing and clears nothing for the skipped app")

	reply, err := svc.RefreshCatalogHandler()(context.Background(), bot.Request{})
	require.NoError(t, err)
	assert.Contains(t, reply, "Skipped 1 app Steam returned no data for in either region.")
}

// A catalog fetch failure with a persisted catalog falls back to
// that catalog instead of failing the refresh outright.
func TestRefreshCatalogFallsBackToPersistedCatalogOnFetchFailure(t *testing.T) {
	seed := &state.State{
		Version:                     1,
		Catalog:                     []catalog.Game{{AppID: 400, Name: "Sale Game", Positive: 20000}},
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := newStore(t, seed)
	cat := &stubCatalog{err: errors.New("steamspy down")}
	prices := &stubPrices{byKey: map[string]*steam.AppDetails{
		"400|ua": paidGame(0, "249 ₴"),
	}}
	svc := pipeline.New(cat, prices, store, discardLogger())

	result, err := svc.RefreshCatalog(context.Background())
	require.NoError(t, err, "persisted catalog is the fallback when SteamSpy fetch fails")
	assert.Equal(t, 1, result.QualifiedCount)
}

// Digest: a cc=ua-unavailable discounted game posts with only its
// USD price, and a both-regions-invisible app is skipped with its
// record preserved while the rest of the digest still posts.
func TestRunDigestRegionFallbackAndSkippedPreservation(t *testing.T) {
	seed := &state.State{
		Version: 1,
		Catalog: []catalog.Game{
			{AppID: 400, Name: "Game 400", Positive: 30000, TotalReviews: 30000},
			{AppID: 401, Name: "Game 401", Positive: 20000, TotalReviews: 20000},
			{AppID: 12140, Name: "Max Payne", Positive: 25000, TotalReviews: 25000},
		},
		LastReportedDiscountPercent: map[int]int{401: 50},
		HasCompletedFirstDigest:     true,
	}
	store, _ := newStore(t, seed)
	prices := &stubPrices{
		byKey: map[string]*steam.AppDetails{
			"400|ua":   paidGame(50, "249 ₴"),
			"400|us":   paidGame(50, "$5.99"),
			"12140|us": paidGame(65, "$3.49"),
		},
		errs: map[string]error{
			"401|ua":   unavailableFake(401, "ua"),
			"401|us":   unavailableFake(401, "us"),
			"12140|ua": unavailableFake(12140, "ua"),
		},
	}
	svc := pipeline.New(nil, prices, store, discardLogger())
	sender := &fakeSender{}

	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err, "one invisible app must not fail the digest (the /rescan bug)")
	assert.Equal(t, 1, result.SkippedCount)
	assert.Equal(t, 2, result.Shown)
	assert.Equal(t, []string{
		"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** / **$5.99**",
		"[Max Payne](https://store.steampowered.com/app/12140/) — **-65%** — **$3.49**",
	}, sender.lines(), "fallback game shows only the USD price Steam returned")

	snap := store.Snapshot()
	assert.Equal(t, map[int]int{400: 50, 401: 50, 12140: 65}, snap.LastReportedDiscountPercent,
		"shown games advance; the skipped game's record is preserved, not cleared")
	require.Len(t, snap.Catalog, 3, "skipped app keeps its catalog entry")
}

// Scheduled digest: catalog refresh fails but a persisted catalog
// exists, so the weekly digest still runs from it (and stamps its
// slot) instead of posting the scan-failed notice.
func TestScheduledDigestFallsBackToPersistedCatalogOnFetchFailure(t *testing.T) {
	seed := &state.State{
		Version:                     1,
		Catalog:                     []catalog.Game{{AppID: 400, Name: "Game 400", Positive: 30000, TotalReviews: 30000}},
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := newStore(t, seed)
	cat := &stubCatalog{err: errors.New("steamspy down")}
	prices := &stubPrices{byKey: map[string]*steam.AppDetails{
		"400|ua": paidGame(50, "249 ₴"),
		"400|us": paidGame(50, "$5.99"),
	}}
	svc := pipeline.New(cat, prices, store, discardLogger())
	sender := &fakeSender{}

	result, err := svc.RunScheduledDigest(context.Background(), mondaySlot(t, 5), sender, testChannelID)
	require.NoError(t, err, "persisted catalog fallback must not fail the scheduled digest")
	assert.False(t, result.ScanFailed)
	assert.Equal(t, 1, result.Shown)
	assert.Equal(t, []string{
		"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** / **$5.99**",
	}, sender.lines())
	assert.NotNil(t, store.Snapshot().LastScheduledDigestAt, "successful fallback run stamps the slot")
}

func TestRefreshCatalogAlreadyRunning(t *testing.T) {
	cat := &stubCatalog{entered: make(chan struct{}), release: make(chan struct{})}
	store, _ := newStore(t, nil)
	svc := pipeline.New(cat, &stubPrices{byKey: map[string]*steam.AppDetails{}}, store, discardLogger())

	done := make(chan error, 1)
	go func() {
		_, err := svc.RefreshCatalog(context.Background())
		done <- err
	}()
	<-cat.entered // first refresh is now in flight

	_, err := svc.RefreshCatalog(context.Background())
	assert.ErrorIs(t, err, pipeline.ErrAlreadyRunning)

	reply, err := svc.RefreshCatalogHandler()(context.Background(), bot.Request{UserID: ownerID, Command: "refresh-catalog"})
	require.NoError(t, err)
	assert.Contains(t, reply, "already in progress")

	close(cat.release)
	require.NoError(t, <-done)
}

func TestRefreshHandlerFailureReplyHidesInternals(t *testing.T) {
	cat := &stubCatalog{err: errors.New("internal detail hunter2")}
	store, _ := newStore(t, nil)
	svc := pipeline.New(cat, &stubPrices{}, store, discardLogger())

	reply, err := svc.RefreshCatalogHandler()(context.Background(), bot.Request{})
	require.NoError(t, err)
	assert.Equal(t, "Catalog refresh failed. Please try again later.", reply)
	assert.NotContains(t, reply, "hunter2")
}

func TestRefreshHandlerRateLimitedReplyHidesInternals(t *testing.T) {
	cat := &stubCatalog{err: fmt.Errorf("fetch SteamSpy page 0: %w", httpclient.ErrRateLimited)}
	store, _ := newStore(t, nil)
	svc := pipeline.New(cat, &stubPrices{}, store, discardLogger())

	reply, err := svc.RefreshCatalogHandler()(context.Background(), bot.Request{})
	require.NoError(t, err)
	assert.Equal(t, "Catalog refresh failed: rate-limited — please try again later.", reply)
}

func TestRefreshCatalogRequiresDependencies(t *testing.T) {
	svc := pipeline.New(nil, nil, nil, nil) // nil logger falls back to slog.Default
	_, err := svc.RefreshCatalog(context.Background())
	assert.Error(t, err)
}
