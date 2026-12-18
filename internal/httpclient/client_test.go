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
	c.RateLimitInitialBackoff = 5 * time.Millisecond
	c.RateLimitMaxBackoff = 20 * time.Millisecond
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
	c := fastClient(server.URL)
	c.RateLimitMaxBackoff = 5 * time.Second // let the 1s Retry-After through uncapped
	err := c.GetJSON(context.Background(), "/limited", nil, &out)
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

// Retry-After on a non-429 transient status (503 here) keeps its
// pre-existing behaviour: honoured as sent up to MaxRetryAfter,
// instead of the tiny generic backoff.
func TestGetJSONHonoursRetryAfterOn5xx(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	start := time.Now()
	var out struct {
		OK bool `json:"ok"`
	}
	require.NoError(t, fastClient(server.URL).GetJSON(context.Background(), "/flaky", nil, &out))
	assert.True(t, out.OK)
	assert.GreaterOrEqual(t, time.Since(start), 900*time.Millisecond,
		"the 1s Retry-After on a 503 must be honoured, not the tiny test backoff")
}

// The 429 defaults must be materially longer than the generic
// transient backoff (the old 1s/2s/4s sequence re-tripped Steam's
// appdetails limit seconds after being told to slow down).
func TestRateLimitDefaultsAreMateriallyLongerThanGenericBackoff(t *testing.T) {
	c := httpclient.New("http://example.test")
	assert.Equal(t, httpclient.DefaultRateLimitInitialBackoff, c.RateLimitInitialBackoff)
	assert.Equal(t, httpclient.DefaultRateLimitMaxBackoff, c.RateLimitMaxBackoff)
	assert.True(t, c.RateLimitInitialBackoff >= 10*httpclient.DefaultInitialBackoff,
		"first 429 wait (%s) must dwarf the generic first backoff (%s)", c.RateLimitInitialBackoff, httpclient.DefaultInitialBackoff)
	assert.True(t, c.RateLimitMaxBackoff >= httpclient.DefaultMaxBackoff,
		"429 cap (%s) must be at least the generic cap (%s)", c.RateLimitMaxBackoff, httpclient.DefaultMaxBackoff)
	assert.Equal(t, httpclient.DefaultRateLimitMaxBackoff, httpclient.MaxRetryAfter,
		"Retry-After is honoured up to the rate-limit cap")
}

// A persistent 429 retries on the long doubling sequence (not the
// tiny generic backoff the client also carries) and then stops:
// exactly 1+MaxRetries attempts, classifiable as ErrRateLimited.
func TestGetJSON429UsesLongDoublingBackoffAndStopsBounded(t *testing.T) {
	var mu sync.Mutex
	var hits []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, time.Now())
		mu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	c := fastClient(server.URL)
	c.MinInterval = 0
	c.InitialBackoff = time.Millisecond // generic backoff: must NOT be used for 429
	c.MaxBackoff = 5 * time.Millisecond
	c.RateLimitInitialBackoff = 120 * time.Millisecond
	c.RateLimitMaxBackoff = 10 * time.Second
	c.MaxRetries = 2

	start := time.Now()
	err := c.GetJSON(context.Background(), "/api/appdetails", nil, &struct{}{})
	require.Error(t, err)
	assert.ErrorIs(t, err, httpclient.ErrRateLimited)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, hits, 3, "1 initial attempt + 2 retries, then the terminal rate-limit error")
	gap1 := hits[1].Sub(hits[0])
	gap2 := hits[2].Sub(hits[1])
	assert.GreaterOrEqual(t, gap1, 100*time.Millisecond,
		"first 429 retry waited only %s", gap1)
	assert.GreaterOrEqual(t, gap2, 200*time.Millisecond,
		"second 429 retry must wait roughly double the first, waited %s", gap2)
	assert.Less(t, time.Since(start), 5*time.Second)
}

// Retry-After is honoured as sent — but only up to the rate-limit
// cap, so a server asking for 30s against a client capped at
// 80ms (in production: 2m) waits 80ms, not 30s and not the tiny
// generic backoff either.
func TestGetJSONRetryAfterIsCappedByRateLimitMax(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	c := fastClient(server.URL)
	c.MinInterval = 0
	c.RateLimitInitialBackoff = 5 * time.Millisecond
	c.RateLimitMaxBackoff = 80 * time.Millisecond
	c.MaxRetries = 1

	start := time.Now()
	require.NoError(t, c.GetJSON(context.Background(), "/limited", nil, &struct{}{}))
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, 60*time.Millisecond, "the capped Retry-After wait must still happen, took %s", elapsed)
	assert.Less(t, elapsed, 5*time.Second, "Retry-After 30s must be capped at 80ms, took %s", elapsed)
}

// When retries are exhausted the cooldown outlives the failed
// call: the very next request on the same client (the next app, a
// cc fallback, a fresh scan) waits it out instead of hammering
// the host that just said 429. This client has MinInterval=0, so
// only the cooldown can be doing the spacing.
func TestGetJSONTerminal429CooldownBlocksNextCall(t *testing.T) {
	var mu sync.Mutex
	var hits []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, time.Now())
		n := len(hits)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	c := fastClient(server.URL)
	c.MinInterval = 0
	c.MaxRetries = 0 // the first 429 is terminal for this call
	c.RateLimitInitialBackoff = 300 * time.Millisecond
	c.RateLimitMaxBackoff = 300 * time.Millisecond

	start := time.Now()
	err := c.GetJSON(context.Background(), "/api/appdetails", nil, &struct{}{})
	require.Error(t, err)
	assert.ErrorIs(t, err, httpclient.ErrRateLimited)
	assert.Less(t, time.Since(start), 250*time.Millisecond,
		"a terminal 429 returns promptly; the wait is the cooldown, not a sleep")

	secondStart := time.Now()
	require.NoError(t, c.GetJSON(context.Background(), "/api/appdetails", nil, &struct{}{}))
	assert.GreaterOrEqual(t, time.Since(secondStart), 220*time.Millisecond,
		"the next call must wait out the terminal cooldown")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, hits, 2)
	assert.GreaterOrEqual(t, hits[1].Sub(hits[0]), 220*time.Millisecond,
		"server-side gap between the 429 and the next request")
}

// Concurrent callers arriving during a cooldown all wait for it,
// and are then released one MinInterval apart — not as a burst
// that re-trips the limit the moment the cooldown expires.
func TestGetJSONConcurrentCallersWaitOutCooldownSpreadOut(t *testing.T) {
	var mu sync.Mutex
	var hits []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, time.Now())
		n := len(hits)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()

	c := fastClient(server.URL)
	c.MinInterval = 60 * time.Millisecond
	c.MaxRetries = 0
	c.RateLimitInitialBackoff = 400 * time.Millisecond
	c.RateLimitMaxBackoff = 400 * time.Millisecond

	// One synchronous 429 puts the client into cooldown.
	require.ErrorIs(t, c.GetJSON(context.Background(), "/x", nil, &struct{}{}), httpclient.ErrRateLimited)

	const workers = 4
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

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, hits, 1+workers)
	assert.GreaterOrEqual(t, hits[1].Sub(hits[0]), 330*time.Millisecond,
		"no concurrent caller may fire during the cooldown")
	for i := 2; i < len(hits); i++ {
		assert.GreaterOrEqual(t, hits[i].Sub(hits[i-1]), 45*time.Millisecond,
			"post-cooldown callers are released one interval apart, not bunched")
	}
}

// A zero-value client (no fields set) falls back to the long
// production 429 defaults: the terminal cooldown it records is
// the default 30s first wait, so a follow-up call sits in
// waitForSlot until its context cancels — and never reaches the
// server.
func TestGetJSONZeroValueClientUsesLongRateLimitDefault(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	c := &httpclient.Client{BaseURL: server.URL}
	err := c.GetJSON(context.Background(), "/limited", nil, &struct{}{})
	require.ErrorIs(t, err, httpclient.ErrRateLimited)
	require.Equal(t, int32(1), calls.Load(), "zero-value client makes exactly one attempt")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = c.GetJSON(ctx, "/limited", nil, &struct{}{})
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second, "the default cooldown wait must respect context cancellation")
	assert.Equal(t, int32(1), calls.Load(), "no second request may fire during the default cooldown")
}
