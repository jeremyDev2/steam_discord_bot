package steam_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

func price(final int, formatted string, discount int) *steam.PriceOverview {
	return &steam.PriceOverview{Final: final, FinalFormatted: formatted, DiscountPercent: discount}
}

func TestAppDetailsQualification(t *testing.T) {
	tests := []struct {
		name     string
		details  *steam.AppDetails
		wantPaid bool
		wantDisc int
	}{
		{
			name:     "paid game with discount kept",
			details:  &steam.AppDetails{Type: "game", IsFree: false, Price: price(24900, "249 ₴", 75)},
			wantPaid: true, wantDisc: 75,
		},
		{
			name:     "paid game without discount is still a paid base game",
			details:  &steam.AppDetails{Type: "game", IsFree: false, Price: price(1000, "$10.00", 0)},
			wantPaid: true, wantDisc: 0,
		},
		{
			name:     "paid game without price_overview",
			details:  &steam.AppDetails{Type: "game", IsFree: false},
			wantPaid: true, wantDisc: 0,
		},
		{name: "dlc dropped", details: &steam.AppDetails{Type: "dlc", Price: price(100, "$1.00", 50)}},
		{name: "demo dropped", details: &steam.AppDetails{Type: "demo", Price: price(0, "Free", 90)}},
		{name: "bundle dropped", details: &steam.AppDetails{Type: "bundle", Price: price(100, "$1.00", 50)}},
		{name: "soundtrack dropped", details: &steam.AppDetails{Type: "soundtrack", Price: price(100, "$1.00", 50)}},
		{name: "free-to-play game dropped even with a discount field", details: &steam.AppDetails{Type: "game", IsFree: true, Price: price(0, "Free To Play", 0)}},
		{name: "nil details dropped", details: nil},
		{name: "empty type dropped", details: &steam.AppDetails{Type: "", Price: price(1, "$0.01", 99)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantPaid, tt.details.IsPaidBaseGame())
			assert.Equal(t, tt.wantDisc, tt.details.DiscountPercent())
			assert.Equal(t, tt.wantDisc > 0, tt.details.IsDiscounted())
		})
	}
}

// regionServer answers appdetails keyed by appid+cc, like the real
// API, and records the cc values it was asked for.
func regionServer(t *testing.T, seenCC *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/appdetails", r.URL.Path)
		assert.Equal(t, "en", r.URL.Query().Get("l"))
		cc := r.URL.Query().Get("cc")
		*seenCC = append(*seenCC, cc)
		appID := r.URL.Query().Get("appids")
		switch {
		case appID == "400" && cc == "ua":
			fmt.Fprint(w, `{"400":{"success":true,"data":{"type":"game","name":"Sale Game","is_free":false,"price_overview":{"initial":99600,"final":24900,"initial_formatted":" 996 ₴ ","final_formatted":" 249 ₴ ","discount_percent":75}}}}`)
		case appID == "400" && cc == "us":
			fmt.Fprint(w, `{"400":{"success":true,"data":{"type":"game","name":"Sale Game","is_free":false,"price_overview":{"initial":1999,"final":599,"initial_formatted":"$19.99","final_formatted":"$5.99","discount_percent":75}}}}`)
		case appID == "401":
			fmt.Fprint(w, `{"401":{"success":false}}`)
		case appID == "402":
			fmt.Fprint(w, `{"999":{"success":true,"data":{"type":"game"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func testSteamClient(baseURL string) *steam.Client {
	h := httpclient.New(baseURL)
	h.MinInterval = 0
	h.InitialBackoff = time.Millisecond
	h.MaxBackoff = 5 * time.Millisecond
	h.MaxRetries = 1
	return steam.NewClientWithHTTP(h)
}

func TestFetchAppDetailsReadsBothRegions(t *testing.T) {
	var seen []string
	server := regionServer(t, &seen)
	defer server.Close()
	c := testSteamClient(server.URL)

	ua, err := c.FetchAppDetails(context.Background(), 400, "ua")
	require.NoError(t, err)
	assert.True(t, ua.IsPaidBaseGame())
	assert.Equal(t, 75, ua.DiscountPercent())
	require.NotNil(t, ua.Price)
	assert.Equal(t, 24900, ua.Price.Final)
	assert.Equal(t, "249 ₴", ua.Price.FinalFormatted, "final_formatted is trimmed")

	us, err := c.FetchAppDetails(context.Background(), 400, "US") // case-insensitive
	require.NoError(t, err)
	require.NotNil(t, us.Price)
	assert.Equal(t, 599, us.Price.Final)
	assert.Equal(t, "$5.99", us.Price.FinalFormatted)
	assert.Equal(t, 75, us.Price.DiscountPercent)
	assert.Equal(t, []string{"ua", "us"}, seen)
}

func TestFetchAppDetailsErrorsAreNotSilentSkips(t *testing.T) {
	var seen []string
	server := regionServer(t, &seen)
	defer server.Close()
	c := testSteamClient(server.URL)

	_, err := c.FetchAppDetails(context.Background(), 401, "ua")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "success=false")
	assert.ErrorIs(t, err, steam.ErrUnavailable, "success=false is app-specific unavailability, not a systemic failure")
	assert.True(t, steam.IsUnavailable(err))

	_, err = c.FetchAppDetails(context.Background(), 402, "ua")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no entry")
	assert.ErrorIs(t, err, steam.ErrUnavailable)
}

func TestFetchAppDetailsRejectsBadArguments(t *testing.T) {
	c := testSteamClient("http://127.0.0.1:1")
	_, err := c.FetchAppDetails(context.Background(), 0, "ua")
	assert.ErrorContains(t, err, "app ID")
	_, err = c.FetchAppDetails(context.Background(), 400, " ")
	assert.ErrorContains(t, err, "region")
}

func TestNewClientDefaultsAndInjectableBaseURL(t *testing.T) {
	assert.Equal(t, steam.DefaultBaseURL, steam.NewClient("").HTTP.BaseURL,
		"empty base URL selects the real Steam store host used by main")
	assert.Equal(t, "http://example.test", steam.NewClient("http://example.test").HTTP.BaseURL)
}
