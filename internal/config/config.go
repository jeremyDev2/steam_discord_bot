// Package config loads and validates the bot's configuration.
//
// All configuration comes from environment variables (see SPEC.md §4.7):
// never commit secrets, and never log the Discord token. If anything
// required is missing or invalid, Load fails at startup with an error
// naming the offending variable, so misconfiguration is obvious
// immediately instead of failing mysteriously later.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Defaults applied when the optional variables are not set.
const (
	DefaultDataDir  = "./data"
	DefaultTimezone = "Europe/Kyiv"
	// DefaultScanLimit is the default SCAN_LIMIT: each refresh,
	// digest, rescan and weekly run scans at most this many games —
	// the first ones in SteamSpy catalog order (owners descending,
	// so the top games), instead of the whole ~2,000-game catalog.
	DefaultScanLimit = 100
)

// Config is the validated bot configuration.
type Config struct {
	// DiscordToken is the bot token. Secret: never committed, never logged.
	DiscordToken string
	// ChannelID is the Discord channel the digest posts to (a snowflake ID).
	ChannelID string
	// OwnerUserID is the only Discord user allowed to run commands.
	OwnerUserID string
	// DataDir holds state.json (created later by the state package).
	DataDir string
	// Timezone is the IANA name of Timezone's location, e.g. "Europe/Kyiv".
	Timezone string
	// Location is Timezone loaded via time.LoadLocation. The weekly
	// scheduler computes Monday 09:00 in this location.
	Location *time.Location
	// ScanLimit caps how many catalog games one scan processes: the
	// first ScanLimit games in SteamSpy catalog order. Validated > 0;
	// see DefaultScanLimit.
	ScanLimit int
}

// Load reads the configuration from the real process environment.
func Load() (Config, error) {
	return Parse(os.Getenv)
}

// Parse builds a Config using getenv (usually os.Getenv). Taking the
// lookup function as a parameter keeps the tests hermetic: they pass a
// fake environment backed by a map instead of touching os.Setenv.
func Parse(getenv func(string) string) (Config, error) {
	var cfg Config

	// Required variables. The error names the variable but never includes
	// its value, so the token can never leak into logs via an error.
	cfg.DiscordToken = strings.TrimSpace(getenv("DISCORD_TOKEN"))
	if cfg.DiscordToken == "" {
		return Config{}, fmt.Errorf("DISCORD_TOKEN is required but not set")
	}

	cfg.ChannelID = strings.TrimSpace(getenv("CHANNEL_ID"))
	if cfg.ChannelID == "" {
		return Config{}, fmt.Errorf("CHANNEL_ID is required but not set")
	}
	if !isSnowflake(cfg.ChannelID) {
		return Config{}, fmt.Errorf("CHANNEL_ID must be a numeric Discord ID")
	}

	cfg.OwnerUserID = strings.TrimSpace(getenv("OWNER_USER_ID"))
	if cfg.OwnerUserID == "" {
		return Config{}, fmt.Errorf("OWNER_USER_ID is required but not set")
	}
	if !isSnowflake(cfg.OwnerUserID) {
		return Config{}, fmt.Errorf("OWNER_USER_ID must be a numeric Discord ID")
	}

	// Optional variables fall back to their defaults.
	cfg.DataDir = strings.TrimSpace(getenv("DATA_DIR"))
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir
	}

	cfg.Timezone = strings.TrimSpace(getenv("TIMEZONE"))
	if cfg.Timezone == "" {
		cfg.Timezone = DefaultTimezone
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return Config{}, fmt.Errorf("TIMEZONE %q is not a valid IANA timezone name: %w", cfg.Timezone, err)
	}
	cfg.Location = loc

	// SCAN_LIMIT is optional and defaults to DefaultScanLimit. When
	// set it must be a positive integer: zero or negative would mean
	// "scan nothing" (or an unbounded scan), neither of which is a
	// sane operator choice to accept silently — to scan the whole
	// catalog, set a limit larger than it instead.
	scanLimit := strings.TrimSpace(getenv("SCAN_LIMIT"))
	if scanLimit == "" {
		cfg.ScanLimit = DefaultScanLimit
	} else {
		n, err := strconv.Atoi(scanLimit)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("SCAN_LIMIT must be a positive number of games (e.g. %d)", DefaultScanLimit)
		}
		cfg.ScanLimit = n
	}

	return cfg, nil
}

// isSnowflake reports whether s looks like a Discord snowflake ID: a
// non-empty string of decimal digits that fits in a uint64 and is not
// zero. We keep IDs as strings everywhere (never parse them into ints
// for storage) because snowflakes can exceed what float64/int32 hold
// exactly; parsing here is only a validity check.
func isSnowflake(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n > 0
}
