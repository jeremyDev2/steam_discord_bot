package pipeline

// Scan-failure channel notices (SPEC.md §4.10, ticket 05).
//
// When a scan or catalog fetch fails after the HTTP clients have
// exhausted their polite retries, the digest run posts exactly one
// of these short notices to the configured channel — and nothing
// else: no partial digest, and the persisted state is untouched, so
// the next successful scan (manual /digest, /rescan, or the next
// scheduled run) loses nothing. /rescan is the recovery path the
// notices point at.
//
// The rate-limit wording is used only when the failure is
// classifiably HTTP 429 (httpclient.ErrRateLimited, preserved
// through every %w wrap in the steam/catalog clients). Every other
// scan failure gets the generic wording. The texts are fixed
// strings: they never interpolate the underlying error, so no
// internal detail — and never a secret — can reach the channel.

import (
	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/httpclient"
)

// RateLimitNotice is posted to the channel when a scan is
// rate-limited by Steam (HTTP 429, retries exhausted).
const RateLimitNotice = "Steam has scan rate-limits, we need to wait some time. Try /rescan later."

// ScanFailedNotice is posted to the channel for any other failed
// scan (catalog fetch failure, 5xx/network errors after retries,
// malformed responses, a mid-scan failure partway through the
// catalog).
const ScanFailedNotice = "Steam scan failed. Try /rescan later."

// scanFailureNotice picks the notice text for a failed scan: the
// rate-limit wording only for a classifiable 429, generic otherwise.
func scanFailureNotice(scanErr error) string {
	if httpclient.IsRateLimited(scanErr) {
		return RateLimitNotice
	}
	return ScanFailedNotice
}

// postScanFailureNotice posts the notice for scanErr to the channel
// through sender. It is called from runDigest while the scan lock
// is still held, so no other scan can interleave a digest between
// the failure and its notice.
//
// A notice that itself fails to post is logged only (SPEC.md
// §4.10): the original scan error is still the one runDigest
// returns, and command handlers word their ephemeral reply from
// the scan result, not from the notice outcome. Logging here
// records the notice kind, the channel ID (not a secret) and the
// error values — HTTP-layer errors contain only a path and a
// status code, never a response body, token, or query string.
func (s *Service) postScanFailureNotice(sender bot.MessageSender, channelID string, scanErr error) {
	notice := scanFailureNotice(scanErr)
	rateLimited := httpclient.IsRateLimited(scanErr)
	s.logger.Warn("digest scan failed; posting channel notice",
		"rate_limited", rateLimited, "notice", notice, "error", scanErr)
	if err := sender.SendMessage(channelID, bot.Message{Content: notice}); err != nil {
		s.logger.Error("failed to post scan-failure channel notice",
			"rate_limited", rateLimited, "channel_id", channelID, "error", err)
	}
}
