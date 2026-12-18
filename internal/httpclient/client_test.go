package httpclient_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
)

// fastClient points a Client at a test server with tiny delays, so
// retry/throttle tests stay fast while still proving the timing
// behaviour is wired up.
func fastClient(baseURL string) *httpclient.Client {
	c := httpclient.New(baseURL)
	c.MinInterval = 15 * time.Millisecond
	c.InitialBackoff = 5 * time.Millisecond
	c.MaxBackoff = 20 * time.Millisecond
	return c
}

func TestGetJSONDecodesOKResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "ua", r.URL.Query().Get("cc"))
		fmt.Fprint(w, `{"ok":true,"n":7}`)
	}))
	defer server.Close()

	var out struct {
		OK bool `json:"ok"`
		N  int  `json:"n"`
	}
	err := fastClient(server.URL).GetJSON(context.Background(), "/thing", url.Values{"cc": {"ua"}}, &out)
	require.NoError(t, err)
	assert.True(t, out.OK)
	assert.Equal(t, 7, out.N)
}

func TestGetJSONOnceMakesExactlyOneAttempt(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	// fastClient allows 3 retries; GetJSONOnce must ignore that
	// budget — the caller's probe wants one answer, fast.
	err := fastClient(server.URL).GetJSONOnce(context.Background(), "/api.php", nil, &struct{}{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
	assert.Equal(t, int32(1), calls.Load(), "exactly one attempt, no retries")
}

func TestGetJSONOnceDecodesOKResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	var out struct {
		OK bool `json:"ok"`
	}
	require.NoError(t, fastClient(server.URL).GetJSONOnce(context.Background(), "/x", nil, &out))
	assert.True(t, out.OK)
}

func TestGetJSONRetriesTransient5xxThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	var out struct {
		OK bool `json:"ok"`
	}
	err := fastClient(server.URL).GetJSON(context.Background(), "/flaky", nil, &out)
	require.NoError(t, err)
	assert.True(t, out.OK)
	assert.Equal(t, int32(3), calls.Load(), "two failures then one success")
}

func TestGetJSONGivesUpAfterBoundedRetries(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	c := fastClient(server.URL)
	c.MaxRetries = 2
	err := c.GetJSON(context.Background(), "/down", nil, &struct{}{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "503")
	assert.Equal(t, int32(3), calls.Load(), "1 initial attempt + 2 retries")
}

// An exhausted 429 stays classifiable as ErrRateLimited through
// the "failed after N attempt(s)" wrap, while other statuses
// (503 here) do not — the pipeline picks its channel-notice
// wording (rate-limit vs generic scan-failed) from exactly this.
func TestGetJSONRateLimitedErrorIsClassifiable(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer limited.Close()

	c := fastClient(limited.URL)
	c.MaxRetries = 1
	err := c.GetJSON(context.Background(), "/limited", nil, &struct{}{})
	require.Error(t, err)
	assert.ErrorIs(t, err, httpclient.ErrRateLimited)
	assert.True(t, httpclient.IsRateLimited(err))
	assert.Contains(t, err.Error(), "429")

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()

	c = fastClient(down.URL)
	c.MaxRetries = 1
	err = c.GetJSON(context.Background(), "/down", nil, &struct{}{})
	require.Error(t, err)
	assert.False(t, httpclient.IsRateLimited(err))
	assert.NotErrorIs(t, err, httpclient.ErrRateLimited)
}

func TestGetJSONDoesNotRetry4xx(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	err := fastClient(server.URL).GetJSON(context.Background(), "/missing", nil, &struct{}{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
	assert.Equal(t, int32(1), calls.Load())
}

func TestGetJSONHonoursRetryAfter(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	start := time.Now()
	var out struct {
		OK bool `json:"ok"`
	}
	err := fastClient(server.URL).GetJSON(context.Background(), "/limited", nil, &out)
	require.NoError(t, err)
	assert.True(t, out.OK)
	assert.GreaterOrEqual(t, time.Since(start), 900*time.Millisecond,
		"the 1s Retry-After wait must be honoured, not the tiny test backoff")
}

func TestGetJSONThrottlesBetweenRequests(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	c := fastClient(server.URL) // 15ms minimum interval
	start := time.Now()
	for i := 0; i < 3; i++ {
		require.NoError(t, c.GetJSON(context.Background(), "/x", nil, &struct{}{}))
	}
	elapsed := time.Since(start)
	assert.Equal(t, int32(3), calls.Load())
	assert.GreaterOrEqual(t, elapsed, 25*time.Millisecond,
		"requests 2 and 3 must each wait for their throttle slot; took %s", elapsed)
	assert.Less(t, elapsed, 5*time.Second)
}

func TestGetJSONMalformedJSONFailsWithoutRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `not json`)
	}))
	defer server.Close()

	err := fastClient(server.URL).GetJSON(context.Background(), "/bad", nil, &struct{}{})
	require.Error(t, err)
	assert.Equal(t, int32(1), calls.Load())
}

// With RetryDecodeErrors (the SteamSpy client's setting), a 200
// serving plain text — SteamSpy's overloaded "Connection failed:
// Too many connections" — is transient: retried within the retry
// budget, then a clear ErrInvalidResponse error, never leaking the
// body text beyond the JSON decoder's own message.
func TestGetJSONRetriesNonJSONWhenEnabled(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			fmt.Fprint(w, `Connection failed: Too many connections`)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	c := fastClient(server.URL)
	c.RetryDecodeErrors = true
	var out struct {
		OK bool `json:"ok"`
	}
	require.NoError(t, c.GetJSON(context.Background(), "/api.php", nil, &out))
	assert.True(t, out.OK)
	assert.Equal(t, int32(3), calls.Load(), "two non-JSON responses then one success")

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body>Connection failed: Too many connections</body></html>`)
	}))
	defer down.Close()
	c = fastClient(down.URL)
	c.RetryDecodeErrors = true
	c.MaxRetries = 1
	err := c.GetJSON(context.Background(), "/api.php", nil, &struct{}{})
	require.Error(t, err)
	assert.ErrorIs(t, err, httpclient.ErrInvalidResponse)
	assert.True(t, httpclient.IsInvalidResponse(err))
	assert.Contains(t, err.Error(), "failed after 2 attempt(s)")
	assert.NotContains(t, err.Error(), "<html>", "response body must not leak into the error")
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		value  string
		want   time.Duration
		wantOK bool
	}{
		{name: "seconds", value: "7", want: 7 * time.Second, wantOK: true},
		{name: "zero", value: "0", want: 0, wantOK: true},
		{name: "negative clamps to zero", value: "-3", want: 0, wantOK: true},
		{name: "http date", value: now.Add(90 * time.Second).Format(http.TimeFormat), want: 90 * time.Second, wantOK: true},
		{name: "past date clamps to zero", value: now.Add(-time.Minute).Format(http.TimeFormat), want: 0, wantOK: true},
		{name: "empty", value: "", wantOK: false},
		{name: "garbage", value: "soon", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := httpclient.ParseRetryAfter(tt.value, now)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				diff := got - tt.want
				if diff < 0 {
					diff = -diff
				}
				assert.LessOrEqual(t, diff, 1500*time.Millisecond, "expected %s, got %s", tt.want, got)
			}
		})
	}
}

func TestGetJSONNetworkErrorRetriesThenFails(t *testing.T) {
	// Start then immediately close a server so every connection is
	// refused: a transient network error on every attempt.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := server.URL
	server.Close()

	c := fastClient(url)
	c.MaxRetries = 2
	err := c.GetJSON(context.Background(), "/unreachable", nil, &struct{}{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed after 3 attempt(s)")
}

func TestGetJSONContextCancelsDuringBackoff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	c := fastClient(server.URL)
	c.MaxRetries = 10
	c.InitialBackoff = 10 * time.Second // would hang the test if ctx were ignored
	c.MaxBackoff = 10 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.GetJSON(ctx, "/down", nil, &struct{}{})
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second, "context cancellation must interrupt the backoff sleep")
}

func TestGetJSONStructLiteralClientAndMissingBaseURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	// A struct-literal client (HTTP nil) uses the fallback client.
	var out struct {
		OK bool `json:"ok"`
	}
	require.NoError(t, (&httpclient.Client{BaseURL: server.URL}).GetJSON(context.Background(), "/x", nil, &out))
	assert.True(t, out.OK)

	err := (&httpclient.Client{}).GetJSON(context.Background(), "/x", nil, &out)
	assert.ErrorContains(t, err, "base URL is required")
}

func TestGetJSONConcurrentCallersAreThrottled(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	c := fastClient(server.URL) // 15ms minimum interval
	const workers = 6
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.GetJSON(context.Background(), "/x", nil, &struct{}{})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(workers), calls.Load())
	assert.GreaterOrEqual(t, time.Since(start), 60*time.Millisecond,
		"concurrent callers must be spread across throttle slots, not bunched (first request is immediate, the rest wait)")
}

func TestGetJSONLogsRetriesWhenLoggerSet(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	var buf bytes.Buffer
	c := fastClient(server.URL)
	c.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	require.NoError(t, c.GetJSON(context.Background(), "/flaky", nil, &struct{}{}))
	assert.Contains(t, buf.String(), "retrying HTTP request")
}
