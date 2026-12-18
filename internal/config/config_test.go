package config_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/config"
)

// getenvFrom turns a plain map into the getenv function Parse wants,
// so tests describe a fake environment without touching os.Setenv.
func getenvFrom(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

// validEnv is a minimal valid environment: only the required values.
func validEnv() map[string]string {
	return map[string]string{
		"DISCORD_TOKEN": "test-token-value",
		"CHANNEL_ID":    "123456789012345678",
		"OWNER_USER_ID": "987654321098765432",
	}
}

func TestParseValidMinimalAppliesDefaults(t *testing.T) {
	cfg, err := config.Parse(getenvFrom(validEnv()))
	require.NoError(t, err)

	assert.Equal(t, "test-token-value", cfg.DiscordToken)
	assert.Equal(t, "123456789012345678", cfg.ChannelID)
	assert.Equal(t, "987654321098765432", cfg.OwnerUserID)
	// Optional variables fall back to the documented defaults.
	assert.Equal(t, "./data", cfg.DataDir)
	assert.Equal(t, "Europe/Kyiv", cfg.Timezone)
	assert.Equal(t, 100, cfg.ScanLimit, "SCAN_LIMIT defaults to the first 100 catalog games")
	assert.Equal(t, config.DefaultScanLimit, cfg.ScanLimit)
	assert.Equal(t, config.DefaultAppDetailsMinInterval, cfg.AppDetailsMinInterval,
		"APPDETAILS_MIN_INTERVAL defaults to the conservative pacing")
	assert.Equal(t, 2*time.Second, cfg.AppDetailsMinInterval)
	require.NotNil(t, cfg.Location)
	assert.Equal(t, "Europe/Kyiv", cfg.Location.String())
}

func TestParseValidExplicitOptionalValues(t *testing.T) {
	env := validEnv()
	env["DATA_DIR"] = "/var/lib/steam-bot"
	env["TIMEZONE"] = "UTC"
	env["SCAN_LIMIT"] = "250"
	env["APPDETAILS_MIN_INTERVAL"] = "500ms"

	cfg, err := config.Parse(getenvFrom(env))
	require.NoError(t, err)

	assert.Equal(t, "/var/lib/steam-bot", cfg.DataDir)
	assert.Equal(t, "UTC", cfg.Timezone)
	require.NotNil(t, cfg.Location)
	assert.Equal(t, "UTC", cfg.Location.String())
	assert.Equal(t, 250, cfg.ScanLimit)
	assert.Equal(t, 500*time.Millisecond, cfg.AppDetailsMinInterval)
}

func TestParseAppDetailsMinIntervalValidation(t *testing.T) {
	// Garbage, unit-less numbers, zero and negatives are rejected:
	// each would silently disable or break the pacing that keeps
	// scans under Steam's appdetails rate limit.
	for _, value := range []string{"abc", "100", "0", "0s", "-1s", "10.5", "1 second"} {
		t.Run(value, func(t *testing.T) {
			env := validEnv()
			env["APPDETAILS_MIN_INTERVAL"] = value

			_, err := config.Parse(getenvFrom(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "APPDETAILS_MIN_INTERVAL",
				"the error must name the offending variable")
		})
	}

	// Whitespace around a valid value is trimmed, like every
	// other variable Parse reads.
	env := validEnv()
	env["APPDETAILS_MIN_INTERVAL"] = " 3s "
	cfg, err := config.Parse(getenvFrom(env))
	require.NoError(t, err)
	assert.Equal(t, 3*time.Second, cfg.AppDetailsMinInterval)
}

func TestParseScanLimitValidation(t *testing.T) {
	for _, value := range []string{"0", "-1", "-100", "abc", "10.5", "100 games", "1e3"} {
		t.Run(value, func(t *testing.T) {
			env := validEnv()
			env["SCAN_LIMIT"] = value

			_, err := config.Parse(getenvFrom(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "SCAN_LIMIT",
				"the error must name the offending variable")
		})
	}

	// Whitespace around a valid value is trimmed, like every other
	// variable Parse reads.
	env := validEnv()
	env["SCAN_LIMIT"] = " 7 "
	cfg, err := config.Parse(getenvFrom(env))
	require.NoError(t, err)
	assert.Equal(t, 7, cfg.ScanLimit)
}

func TestParseMissingRequiredVariableFails(t *testing.T) {
	for _, missing := range []string{"DISCORD_TOKEN", "CHANNEL_ID", "OWNER_USER_ID"} {
		t.Run(missing, func(t *testing.T) {
			env := validEnv()
			delete(env, missing)

			_, err := config.Parse(getenvFrom(env))
			require.Error(t, err)
			// The error must name the offending variable so the
			// operator knows what to fix.
			assert.Contains(t, err.Error(), missing)
		})
	}
}

func TestParseBlankRequiredVariableFails(t *testing.T) {
	env := validEnv()
	env["CHANNEL_ID"] = "   "

	_, err := config.Parse(getenvFrom(env))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CHANNEL_ID")
}

func TestParseNonNumericIDsFail(t *testing.T) {
	tests := []struct {
		name    string
		varName string
		value   string
	}{
		{name: "channel not numeric", varName: "CHANNEL_ID", value: "general"},
		{name: "channel negative", varName: "CHANNEL_ID", value: "-123"},
		{name: "owner not numeric", varName: "OWNER_USER_ID", value: "123abc"},
		{name: "owner zero", varName: "OWNER_USER_ID", value: "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			env[tt.varName] = tt.value

			_, err := config.Parse(getenvFrom(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.varName)
		})
	}
}

func TestParseInvalidTimezoneFails(t *testing.T) {
	env := validEnv()
	env["TIMEZONE"] = "Mars/Olympus_Mons"

	_, err := config.Parse(getenvFrom(env))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "TIMEZONE")
	assert.Contains(t, err.Error(), "Mars/Olympus_Mons")
}

// TestParseErrorsNeverLeakToken guards the spec rule "never log the
// token": even when a *different* variable is invalid, the error
// text must not contain the token value.
func TestParseErrorsNeverLeakToken(t *testing.T) {
	env := validEnv()
	env["DISCORD_TOKEN"] = "super-secret-token-value"
	env["CHANNEL_ID"] = "not-numeric"

	_, err := config.Parse(getenvFrom(env))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "super-secret-token-value")
}
