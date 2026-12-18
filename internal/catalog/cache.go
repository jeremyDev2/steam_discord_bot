package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// CacheFileName is the on-disk cache's name inside the configured
// data directory (main wires it as <DATA_DIR>/steamspy-catalog-cache.json,
// i.e. /data/steamspy-catalog-cache.json in Docker). It lives next
// to state.json so it inherits exactly the same persistence: the
// named Compose volume survives restarts and rebuilds.
const CacheFileName = "steamspy-catalog-cache.json"

// DefaultCacheTTL is SteamSpy's own refresh cadence: its data is
// refreshed once a day, and its API rules say not to request the
// same information more than once per 24 hours. FetchPopularCatalog
// therefore serves a cache younger than this without any HTTP, and
// only refetches at most once per TTL.
const DefaultCacheTTL = 24 * time.Hour

// RequestAllMinInterval is the documented poll rate for
// `request=all` pages: at most one request per 60 seconds (most
// other SteamSpy requests allow one per second). The production
// client built by NewClient enforces it as the HTTP client's
// MinInterval, which spaces *every* attempt — page fetches and
// retries alike — so a retry can never go faster than this.
const RequestAllMinInterval = time.Minute

// cacheVersion is the on-disk cache format version written by this
// build.
const cacheVersion = 1

// catalogCacheFile is the persisted popular catalog: the filtered
// (>= MinTotalReviews) games plus when they were fetched, which is
// what the 24h freshness check compares against.
type catalogCacheFile struct {
	Version   int       `json:"version"`
	FetchedAt time.Time `json:"fetched_at"`
	Games     []Game    `json:"games"`
}

// cacheEnabled reports whether this client has a cache file wired.
func (c *Client) cacheEnabled() bool { return c.CachePath != "" }

// cacheTTL is the effective freshness window.
func (c *Client) cacheTTL() time.Duration {
	if c.CacheTTL > 0 {
		return c.CacheTTL
	}
	return DefaultCacheTTL
}

// now is the client's clock (injectable in tests).
func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) logWarn(msg string, args ...any) {
	if c.HTTP != nil && c.HTTP.Logger != nil {
		c.HTTP.Logger.Warn(msg, args...)
	}
}

func (c *Client) logInfo(msg string, args ...any) {
	if c.HTTP != nil && c.HTTP.Logger != nil {
		c.HTTP.Logger.Info(msg, args...)
	}
}

// loadCache reads the cache file. A missing, unreadable, or corrupt
// file is a cache *miss*, not an error: the caller then fetches
// fresh data, and a failed fetch reports its own clear error rather
// than a stale-file error masking it. A hit returns the filtered
// popular games (re-validated on the way in, in the order they were
// cached in — catalog order, which the scan limit selects on; see
// FilterPopularLimited) and the fetch timestamp.
func (c *Client) loadCache() (games []Game, fetchedAt time.Time, ok bool) {
	data, err := os.ReadFile(c.CachePath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.logWarn("steamspy catalog cache unreadable; treating as miss", "path", c.CachePath, "error", err)
		}
		return nil, time.Time{}, false
	}
	var f catalogCacheFile
	if err := json.Unmarshal(data, &f); err != nil {
		c.logWarn("steamspy catalog cache corrupt; treating as miss", "path", c.CachePath, "error", err)
		return nil, time.Time{}, false
	}
	if f.FetchedAt.IsZero() {
		return nil, time.Time{}, false
	}
	return filterPopular(f.Games, 0), f.FetchedAt, true
}

// cacheFresh reports whether a cache stamped at fetchedAt may be
// served without a refetch: younger than the TTL. A stamp in the
// future (clock skew) counts as fresh — refetching immediately
// would violate the once-per-24h rule for no benefit.
func (c *Client) cacheFresh(fetchedAt time.Time) bool {
	age := c.now().Sub(fetchedAt)
	return age < c.cacheTTL()
}

// saveCache persists games (already filtered) atomically: temp file
// in the same directory, then rename — the same pattern as
// internal/state, so a crash mid-write never leaves a torn cache.
func (c *Client) saveCache(games []Game, fetchedAt time.Time) error {
	if games == nil {
		games = []Game{}
	}
	data, err := json.MarshalIndent(catalogCacheFile{
		Version:   cacheVersion,
		FetchedAt: fetchedAt.UTC(),
		Games:     games,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal catalog cache: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(c.CachePath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create catalog cache directory %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".steamspy-cache-*.tmp")
	if err != nil {
		return fmt.Errorf("create catalog cache temp file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write catalog cache temp file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod catalog cache temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync catalog cache temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close catalog cache temp file: %w", err)
	}
	if err := os.Rename(tmpName, c.CachePath); err != nil {
		return fmt.Errorf("replace catalog cache file %q: %w", c.CachePath, err)
	}
	return nil
}
