// Package httpclient is the small HTTP helper shared by the SteamSpy
// and Steam appdetails clients.
//
// It exists for one reason: both APIs ask callers to be polite
// (throttle requests) and both can fail transiently (HTTP 429, 5xx,
// network blips). Centralising that policy here means the catalog and
// steam packages only describe *what* to fetch, while this package
// decides *how politely* to fetch it. Keeping it tiny and explicit is
// deliberate — a beginner should be able to read the whole retry loop
// in one sitting (SPEC.md §4.4: polite spacing between requests,
// bounded exponential backoff for transient errors, and a much
// longer, capped backoff plus a shared cooldown for HTTP 429 —
// honouring Retry-After when the server sends one).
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
	// Defaults for HTTP 429 (rate limited). These are deliberately
	// far longer than the generic transient backoff above: the old
	// 1s/2s/4s sequence is exactly what kept re-tripping Steam's
	// appdetails limit during repeated scans. A 429 now waits
	// 30s, then 60s, then 120s (capped) before the client gives up
	// and the caller fails the scan with the rate-limit notice.
	// Callers that need a different pace (the Steam appdetails
	// client sets its own request interval) override the fields,
	// never these constants.
	DefaultRateLimitInitialBackoff = 30 * time.Second
	DefaultRateLimitMaxBackoff     = 2 * time.Minute
	// MaxRetryAfter caps a server-supplied Retry-After wait. A
	// Retry-After value is honoured as sent up to this bound (and,
	// for clients configured with a smaller RateLimitMaxBackoff,
	// up to that smaller cap instead), so a polite server
	// instruction is never shrunk by test-scale backoff settings —
	// but a bug or hostile server also cannot park a scan for
	// hours.
	MaxRetryAfter = DefaultRateLimitMaxBackoff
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
	// MaxBackoff caps the generic exponential backoff (used for
	// 5xx and network errors). HTTP 429 uses the separate
	// RateLimit* pair below instead.
	MaxBackoff time.Duration
	// RateLimitInitialBackoff is the wait before the first retry
	// after an HTTP 429; each further 429 retries after double the
	// previous wait, up to RateLimitMaxBackoff. Zero means
	// DefaultRateLimitInitialBackoff. This is deliberately much
	// longer than InitialBackoff: a 429 means the server has told
	// us to slow down, and retrying seconds later just re-trips
	// the limit.
	RateLimitInitialBackoff time.Duration
	// RateLimitMaxBackoff caps both the HTTP 429 exponential
	// backoff and any server-supplied Retry-After wait. Zero
	// means DefaultRateLimitMaxBackoff.
	RateLimitMaxBackoff time.Duration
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

	// throttleMu guards lastRequest and cooldownUntil so
	// concurrent callers cannot bunch their requests together —
	// and, after a 429, cannot keep hammering the host during
	// the cooldown (see beginRateLimitCooldown).
	throttleMu    sync.Mutex
	lastRequest   time.Time
	cooldownUntil time.Time
}

// New creates a Client for baseURL with the spec's polite defaults:
// 100 ms between requests, up to 3 retries starting at 1 s generic
// backoff, and the much longer 429 backoff above. Per-host callers
// override MinInterval for their own documented rate (SteamSpy:
// 60s; Steam appdetails: see internal/steam).
func New(baseURL string) *Client {
	return &Client{
		BaseURL:                 baseURL,
		HTTP:                    &http.Client{Timeout: DefaultTimeout},
		MinInterval:             DefaultMinInterval,
		MaxRetries:              DefaultMaxRetries,
		InitialBackoff:          DefaultInitialBackoff,
		MaxBackoff:              DefaultMaxBackoff,
		RateLimitInitialBackoff: DefaultRateLimitInitialBackoff,
		RateLimitMaxBackoff:     DefaultRateLimitMaxBackoff,
	}
}

// GetJSON fetches baseURL+path with the given query, retrying
// transient failures, and decodes a 200 response body as JSON into
// out. path should start with "/" (e.g. "/api/appdetails").
//
// Transient means: network errors, HTTP 429, and HTTP 5xx. A 429
// is retried after a much longer, capped wait (Retry-After when
// sent, otherwise 30s doubling to a 2m cap by default) and starts
// a client-wide cooldown every other caller must honour; exhausting
// the retries still leaves that cooldown in force for the next
// call, and the error wraps ErrRateLimited. Other statuses (e.g.
// 404) fail immediately. JSON decode errors also fail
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
			if status == http.StatusTooManyRequests {
				// A 429 gets the long, capped rate-limit
				// treatment — never the 1s/2s/4s generic
				// backoff, which re-tripped Steam's limit
				// almost immediately. The wait is the
				// server's Retry-After when it sent one,
				// otherwise our exponential sequence
				// (30s, 60s, 120s capped by default). It is
				// recorded as a client-wide cooldown
				// *before* sleeping or giving up, so other
				// callers — the next app, a cc fallback, a
				// concurrent goroutine — cannot keep
				// hammering this host during the wait, and
				// so the cooldown survives even when this
				// call exhausts its retries and the scan
				// aborts: the next attempt starts only
				// after the cooldown expires.
				delay := c.rateLimitDelay(attempt, retryAfter, hasRetryAfter)
				c.beginRateLimitCooldown(path, delay, hasRetryAfter)
				if attempt == attempts-1 {
					break
				}
				c.logRetry(path, attempt+1, lastErr, delay)
				if err := sleepContext(ctx, delay); err != nil {
					return fmt.Errorf("GET %s: %w", path, err)
				}
				continue
			}
			if attempt == attempts-1 {
				break
			}
			delay := c.backoff(attempt)
			if hasRetryAfter {
				// A Retry-After on a non-429 transient
				// status (e.g. 503) is honoured too, up
				// to MaxRetryAfter, as before.
				delay = retryAfter
				if delay > MaxRetryAfter {
					delay = MaxRetryAfter
				}
				if delay < 0 {
					delay = 0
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

func (c *Client) effectiveRateLimitInitialBackoff() time.Duration {
	if c.RateLimitInitialBackoff <= 0 {
		return DefaultRateLimitInitialBackoff
	}
	return c.RateLimitInitialBackoff
}

func (c *Client) effectiveRateLimitMaxBackoff() time.Duration {
	if c.RateLimitMaxBackoff <= 0 {
		return DefaultRateLimitMaxBackoff
	}
	return c.RateLimitMaxBackoff
}

// rateLimitDelay is the wait after a 429 on attempt (0-based): the
// server's Retry-After when present, otherwise the 429 exponential
// sequence. Either way the result is capped at the effective
// rate-limit maximum, so waits stay bounded even against a server
// asking for something absurd.
func (c *Client) rateLimitDelay(attempt int, retryAfter time.Duration, hasRetryAfter bool) time.Duration {
	var delay time.Duration
	if hasRetryAfter {
		delay = retryAfter
	} else {
		delay = exponentialBackoff(c.effectiveRateLimitInitialBackoff(), c.effectiveRateLimitMaxBackoff(), attempt)
	}
	if delay < 0 {
		delay = 0
	}
	if max := c.effectiveRateLimitMaxBackoff(); delay > max {
		delay = max
	}
	return delay
}

// beginRateLimitCooldown records that no request may start until
// delay has elapsed from now. Every caller sharing this client
// honours it in waitForSlot, reservations included, so concurrent
// goroutines are spread out after the cooldown instead of waking
// as a burst. The longest outstanding cooldown wins: a later,
// shorter 429 never shortens an earlier wait the server asked for.
func (c *Client) beginRateLimitCooldown(path string, delay time.Duration, hasRetryAfter bool) {
	if delay <= 0 {
		return
	}
	until := time.Now().Add(delay)
	c.throttleMu.Lock()
	if until.After(c.cooldownUntil) {
		c.cooldownUntil = until
	}
	c.throttleMu.Unlock()
	if c.Logger != nil {
		c.Logger.Warn("rate-limit cooldown started; requests to this host will wait",
			"path", path, "delay", delay, "retry_after_honoured", hasRetryAfter)
	}
}

// backoff returns InitialBackoff doubled attempt times, capped at
// MaxBackoff. attempt is 0 for the wait before the first retry.
func (c *Client) backoff(attempt int) time.Duration {
	delay := exponentialBackoff(c.effectiveInitialBackoff(), c.effectiveMaxBackoff(), attempt)
	return c.capDelay(delay)
}

// exponentialBackoff returns initial doubled attempt times, capped
// at max. attempt is 0 for the wait before the first retry.
func exponentialBackoff(initial, max time.Duration, attempt int) time.Duration {
	delay := initial
	for i := 0; i < attempt; i++ {
		delay *= 2
		if delay >= max {
			return max
		}
	}
	if delay > max {
		return max
	}
	return delay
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
// instead of letting them all wake up at once. The reserved slot is
// the latest of: now, the previous request start plus MinInterval,
// and any outstanding 429 cooldown — so no caller can start a
// request during a rate-limit cooldown, and callers queued behind
// one are released one MinInterval apart, not as a burst. The
// cooldown applies even when MinInterval is zero.
func (c *Client) waitForSlot(ctx context.Context) error {
	interval := c.MinInterval
	if interval < 0 {
		interval = 0
	}
	c.throttleMu.Lock()
	now := time.Now()
	slot := now
	if next := c.lastRequest.Add(interval); next.After(slot) {
		slot = next
	}
	if c.cooldownUntil.After(slot) {
		slot = c.cooldownUntil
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
