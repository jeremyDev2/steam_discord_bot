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
	err   error
	calls []string
}

func (s *stubPrices) FetchAppDetails(_ context.Context, appID int, cc string) (*steam.AppDetails, error) {
	key := fmt.Sprintf("%d|%s", appID, cc)
	s.calls = append(s.calls, key)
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
