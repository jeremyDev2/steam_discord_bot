// Package httpclient is the small HTTP helper shared by the SteamSpy
// and Steam appdetails clients.
//
// It exists for one reason: both APIs ask callers to be polite
// (throttle requests) and both can fail transiently (HTTP 429, 5xx,
// network blips). Centralising that policy here means the catalog and
// steam packages only describe *what* to fetch, while this package
// decides *how politely* to fetch it. Keeping it tiny and explicit is
// deliberate — a beginner should be able to read the whole retry loop
// in one sitting (SPEC.md §4.4: ~100 ms between requests, bounded
// exponential backoff, honour Retry-After when present).
package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Defaults used by New. They are constants (not config variables)
// because the spec fixes this behaviour; tests override the fields
// on a Client to run fast and deterministically.
const (
	DefaultMinInterval    = 100 * time.Millisecond
	DefaultMaxRetries     = 3 // retries *after* the first attempt
	DefaultInitialBackoff = 1 * time.Second
	DefaultMaxBackoff     = 30 * time.Second
	DefaultTimeout        = 15 * time.Second
	// MaxRetryAfter caps a server-supplied Retry-After wait. It is
	// separate from MaxBackoff (which caps our own exponential
	// backoff) so a polite server instruction is honoured as sent,
	// up to a sane bound, instead of being shrunk by test-scale
	// backoff settings.
	MaxRetryAfter = 30 * time.Second
)

// fallbackHTTP is used when a Client is built as a struct literal
// with HTTP left nil. It is never mutated after creation.
var fallbackHTTP = &http.Client{Timeout: DefaultTimeout}

// ErrRateLimited marks a failure caused by HTTP 429 (Too Many
// Requests) after all retries were exhausted. Callers wrap it with
// %w at every layer, so errors.Is / IsRateLimited still recognise
// it at the pipeline level — that classification is what lets a
// scan-failure notice say "rate-limited" instead of a generic
// "scan failed" (SPEC.md §4.10). It deliberately carries no
// server-response body or headers: those are discarded on a
// non-200 status, so nothing a server puts in a 429 body can leak
// into logs, channel notices, or ephemeral replies.
var ErrRateLimited = errors.New("rate limited (HTTP 429)")

// IsRateLimited reports whether err is (or wraps) ErrRateLimited.
func IsRateLimited(err error) bool { return errors.Is(err, ErrRateLimited) }

// ErrInvalidResponse marks a 200 response whose body was not valid
// JSON for the caller's target (for example SteamSpy answering 200
// with the plain text "Connection failed: Too many connections"
// while overloaded). Whether such failures are retried is the
// client's RetryDecodeErrors choice; the response body itself is
// never included in the error, so nothing from it can leak into
// logs or notices.
var ErrInvalidResponse = errors.New("invalid (non-JSON) response body")

// IsInvalidResponse reports whether err is (or wraps)
// ErrInvalidResponse.
func IsInvalidResponse(err error) bool { return errors.Is(err, ErrInvalidResponse) }

// Client performs throttled, retrying GET requests against one base
// URL and decodes JSON responses.
//
// The zero value is usable (no throttle delay, no retries), but
// production code should use New so the polite defaults apply.
type Client struct {
	// BaseURL is scheme + host (+ optional path prefix), e.g.
	// "https://steamspy.com". A trailing slash is ignored.
	BaseURL string
	// HTTP executes the requests. Nil means a default client with a
	// timeout. Tests usually leave it nil and point BaseURL at an
	// httptest server instead.
	HTTP *http.Client
	// MinInterval is the minimum time between the start of two
	// requests. This is the polite throttle.
	MinInterval time.Duration
	// MaxRetries is how many times a transient failure is retried
	// after the first attempt fails.
	MaxRetries int
	// InitialBackoff is the wait before the first retry; each
	// further retry doubles it, up to MaxBackoff.
	InitialBackoff time.Duration
	// MaxBackoff caps both exponential backoff and any
	// server-supplied Retry-After wait.
	MaxBackoff time.Duration
	// Logger, when set, records each retry. Nil disables logging.
	Logger *slog.Logger
	// RetryDecodeErrors, when true, treats a 200 response that
	// fails to decode as JSON as transient and retries it with the
	// usual backoff (the MinInterval throttle still spaces every
	// attempt). SteamSpy-when-overloaded needs this: it answers
	// HTTP 200 with plain text instead of JSON. The default
	// (false) keeps the stricter fail-fast decode behaviour the
	// Steam appdetails client relies on.
	RetryDecodeErrors bool

	// throttleMu guards lastRequest so concurrent callers cannot
	// bunch their requests together.
	throttleMu  sync.Mutex
	lastRequest time.Time
}

// New creates a Client for baseURL with the spec's polite defaults:
// 100 ms between requests, up to 3 retries starting at 1 s backoff.
func New(baseURL string) *Client {
	return &Client{
		BaseURL:        baseURL,
		HTTP:           &http.Client{Timeout: DefaultTimeout},
		MinInterval:    DefaultMinInterval,
		MaxRetries:     DefaultMaxRetries,
		InitialBackoff: DefaultInitialBackoff,
		MaxBackoff:     DefaultMaxBackoff,
	}
}

// GetJSON fetches baseURL+path with the given query, retrying
// transient failures, and decodes a 200 response body as JSON into
// out. path should start with "/" (e.g. "/api/appdetails").
//
// Transient means: network errors, HTTP 429, and HTTP 5xx. Other
// statuses (e.g. 404) fail immediately. JSON decode errors also fail
// immediately unless RetryDecodeErrors is set (SteamSpy's overloaded
// plain-text 200 responses), in which case they retry like other
// transient failures — always spaced by MinInterval/backoff, never
// faster than the client's polite rate allows.
func (c *Client) GetJSON(ctx context.Context, path string, query url.Values, out any) error {
	return c.getJSON(ctx, path, query, out, c.effectiveMaxRetries())
}

// GetJSONOnce is GetJSON with no retries: exactly one attempt,
// still throttled by MinInterval. It exists for callers that probe
// a page they expect to be past the end of a listing, where a
// failure is itself the answer — retrying it (spaced a minute
// apart at SteamSpy's request=all rate) would only burn minutes
// re-asking a question the server already answered.
func (c *Client) GetJSONOnce(ctx context.Context, path string, query url.Values, out any) error {
	return c.getJSON(ctx, path, query, out, 0)
}

func (c *Client) getJSON(ctx context.Context, path string, query url.Values, out any, maxRetries int) error {
	if strings.TrimSpace(c.BaseURL) == "" {
		return fmt.Errorf("httpclient: base URL is required")
	}
	urlStr := strings.TrimRight(c.BaseURL, "/") + path
	if len(query) > 0 {
		urlStr += "?" + query.Encode()
	}

	var lastErr error
	attempts := maxRetries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("GET %s: %w", path, err)
		}
		if err := c.waitForSlot(ctx); err != nil {
			return fmt.Errorf("GET %s: %w", path, err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
		if err != nil {
			return fmt.Errorf("GET %s: build request: %w", path, err)
		}
		req.Header.Set("Accept", "application/json")

		resp, err := c.httpClient().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("GET %s: %w", path, ctx.Err())
			}
			lastErr = fmt.Errorf("GET %s: %w", path, err)
		} else {
			if resp.StatusCode == http.StatusOK {
				decodeErr := decodeAndClose(resp, out)
				if decodeErr != nil {
					lastErr = fmt.Errorf("GET %s: decode JSON response: %w: %w", path, ErrInvalidResponse, decodeErr)
					if !c.RetryDecodeErrors || attempt == attempts-1 {
						if attempt == attempts-1 && c.RetryDecodeErrors {
							return fmt.Errorf("GET %s: failed after %d attempt(s): %w", path, attempts, lastErr)
						}
						return lastErr
					}
					delay := c.backoff(attempt)
					c.logRetry(path, attempt+1, lastErr, delay)
					if err := sleepContext(ctx, delay); err != nil {
						return fmt.Errorf("GET %s: %w", path, err)
					}
					continue
				}
				return nil
			}
			status := resp.StatusCode
			retryAfter, hasRetryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
			discardAndClose(resp)
			if status == http.StatusTooManyRequests {
				lastErr = fmt.Errorf("GET %s: unexpected HTTP status %d: %w", path, status, ErrRateLimited)
			} else {
				lastErr = fmt.Errorf("GET %s: unexpected HTTP status %d", path, status)
			}
			if !isRetryableStatus(status) {
				return lastErr
			}
			if attempt == attempts-1 {
				break
			}
			delay := c.backoff(attempt)
			if hasRetryAfter {
				delay = retryAfter
				if delay > MaxRetryAfter {
					delay = MaxRetryAfter
				}
			}
			c.logRetry(path, attempt+1, lastErr, delay)
			if err := sleepContext(ctx, delay); err != nil {
				return fmt.Errorf("GET %s: %w", path, err)
			}
			continue
		}

		// Network-error path, reached only when err != nil above.
		if attempt == attempts-1 {
			break
		}
		delay := c.backoff(attempt)
		c.logRetry(path, attempt+1, lastErr, delay)
		if err := sleepContext(ctx, delay); err != nil {
			return fmt.Errorf("GET %s: %w", path, err)
		}
	}
	return fmt.Errorf("GET %s: failed after %d attempt(s): %w", path, attempts, lastErr)
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return fallbackHTTP
}

func (c *Client) effectiveMaxRetries() int {
	if c.MaxRetries < 0 {
		return 0
	}
	return c.MaxRetries
}

func (c *Client) effectiveInitialBackoff() time.Duration {
	if c.InitialBackoff <= 0 {
		return 100 * time.Millisecond
	}
	return c.InitialBackoff
}

func (c *Client) effectiveMaxBackoff() time.Duration {
	if c.MaxBackoff <= 0 {
		return DefaultMaxBackoff
	}
	return c.MaxBackoff
}

// backoff returns InitialBackoff doubled attempt times, capped at
// MaxBackoff. attempt is 0 for the wait before the first retry.
func (c *Client) backoff(attempt int) time.Duration {
	delay := c.effectiveInitialBackoff()
	for i := 0; i < attempt; i++ {
		delay *= 2
		if delay >= c.effectiveMaxBackoff() {
			return c.effectiveMaxBackoff()
		}
	}
	return c.capDelay(delay)
}

func (c *Client) capDelay(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	if max := c.effectiveMaxBackoff(); d > max {
		return max
	}
	return d
}

// waitForSlot reserves the next allowed request start time and
// sleeps until it arrives. Reserving under the mutex (rather than
// sleeping while holding it) keeps concurrent callers evenly spaced
// instead of letting them all wake up at once.
func (c *Client) waitForSlot(ctx context.Context) error {
	interval := c.MinInterval
	if interval <= 0 {
		return ctx.Err()
	}
	c.throttleMu.Lock()
	now := time.Now()
	slot := now
	if c.lastRequest.Add(interval).After(now) {
		slot = c.lastRequest.Add(interval)
	}
	c.lastRequest = slot
	c.throttleMu.Unlock()
	return sleepContext(ctx, time.Until(slot))
}

func (c *Client) logRetry(path string, nextAttempt int, err error, delay time.Duration) {
	if c.Logger == nil {
		return
	}
	c.Logger.Warn("retrying HTTP request",
		"path", path, "next_attempt", nextAttempt, "delay", delay,
		"rate_limited", IsRateLimited(err), "error", err)
}

// ParseRetryAfter parses a Retry-After header value, which is either
// a number of seconds or an HTTP date. The second return value is
// false when the header is empty or unparseable, so callers can fall
// back to exponential backoff. The result is relative to now.
func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(value); err == nil {
		if secs < 0 {
			return 0, true
		}
		return time.Duration(secs) * time.Second, true
	}
	if when, err := http.ParseTime(value); err == nil {
		d := when.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

func decodeAndClose(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if out == nil {
		_, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func discardAndClose(resp *http.Response) {
	// Draining a bounded amount lets the transport reuse the
	// connection even though we are about to retry or fail.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}

// sleepContext sleeps for d or until ctx is done, whichever is first.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
