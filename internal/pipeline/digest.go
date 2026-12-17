package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/digest"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
)

// DigestResult summarises one digest run, whether it posted
// anything or not.
type DigestResult struct {
	// Shown is how many entries were (or would be) posted: the
	// candidate count after capping.
	Shown int
	// CandidateCount is how many games qualified before capping.
	CandidateCount int
	// LeftOut is CandidateCount − Shown, reported as "+N more".
	LeftOut int
	// MessagesSent is how many channel messages were actually
	// posted. It stays below the chunk count when a post fails
	// midway.
	MessagesSent int
	// Posted reports that every chunk of the digest reached the
	// channel. It is the dividing line between "the digest
	// failed" and "the digest posted but saving state failed"
	// (the latter can only happen at the persist step, after
	// posting): the handler words its reply accordingly.
	Posted bool
	// First reports that this was the first digest ever (the
	// 20-entry cap applies unless full overrides it).
	First bool
	// Full reports that the caller asked for no cap.
	Full bool
}

// RunDigest scans the catalog for current discounts, selects the
// new/deepened candidates, posts the digest to channelID through
// sender, and only then advances the persisted state.
//
// The order is the safety property of the whole feature
// (SPEC.md §4.5): per-game reported-discount state moves only
// after every chunk has been posted successfully. A failed scan
// or a failed post leaves the state file untouched, so nothing
// is silently lost and the next run retries the same digest.
//
// Catalog handling (SPEC.md §4.3): the persisted catalog is
// reused; only when none exists yet is SteamSpy fetched first.
// The scan runs under the same mutex as RefreshCatalog, so a
// digest and a refresh can never overlap.
func (s *Service) RunDigest(ctx context.Context, full bool, sender bot.MessageSender, channelID string) (DigestResult, error) {
	if s.steam == nil || s.store == nil {
		return DigestResult{}, fmt.Errorf("pipeline: steam client and store are required")
	}
	if sender == nil {
		return DigestResult{}, fmt.Errorf("pipeline: a message sender is required to post a digest")
	}
	if strings.TrimSpace(channelID) == "" {
		return DigestResult{}, fmt.Errorf("pipeline: a channel ID is required to post a digest")
	}
	if !s.scanMu.TryLock() {
		return DigestResult{}, ErrAlreadyRunning
	}
	defer s.scanMu.Unlock()

	start := time.Now()
	prev := s.store.Snapshot()
	isFirst := !prev.HasCompletedFirstDigest
	s.logger.Info("digest starting", "full", full, "first", isFirst)

	games := prev.Catalog
	if len(games) == 0 {
		// No persisted catalog yet: refresh it first, exactly as
		// /refresh-catalog would, then scan the fresh list. This
		// is inlined rather than calling RefreshCatalog because
		// that method takes the scan lock we already hold (and
		// would persist state before the digest posts).
		if s.catalog == nil {
			return DigestResult{}, fmt.Errorf("digest: no persisted catalog and no catalog source configured")
		}
		popular, err := s.catalog.FetchPopularCatalog(ctx)
		if err != nil {
			return DigestResult{}, fmt.Errorf("digest: fetch SteamSpy catalog: %w", err)
		}
		games = popular
	}

	scanned, err := s.scanPrices(ctx, games)
	if err != nil {
		return DigestResult{}, fmt.Errorf("digest: %w", err)
	}

	// Convert discounted games to digest entries. scanPrices
	// guarantees both regional prices for a discounted game; the
	// nil check here keeps a future scan change from ever
	// formatting a half-empty line instead of failing loudly.
	entries := make([]digest.Entry, 0, len(scanned))
	for _, g := range scanned {
		if !g.IsDiscounted() {
			continue
		}
		if g.UAPrice == nil || g.USPrice == nil {
			return DigestResult{}, fmt.Errorf("digest: app %d is discounted but missing a UA/USD price", g.Game.AppID)
		}
		entries = append(entries, digest.Entry{
			AppID:            g.Game.AppID,
			Name:             g.Game.Name,
			TotalReviews:     g.Game.TotalReviews,
			DiscountPercent:  g.DiscountPercent,
			UAFinalFormatted: g.UAPrice.FinalFormatted,
			USFinalFormatted: g.USPrice.FinalFormatted,
		})
	}

	plan := digest.Build(entries, prev.LastReportedDiscountPercent, full, isFirst)
	result := DigestResult{
		Shown:          len(plan.Shown),
		CandidateCount: len(plan.Candidates),
		LeftOut:        plan.LeftOut,
		First:          isFirst,
		Full:           full,
	}

	if len(plan.Shown) > 0 {
		chunks := digest.ChunkLines(plan.Lines, digest.DiscordMessageLimit)
		for i, chunk := range chunks {
			if err := ctx.Err(); err != nil {
				return result, fmt.Errorf("digest: %w", err)
			}
			if err := sender.SendMessage(channelID, chunk); err != nil {
				s.logger.Error("digest post failed; reported state not advanced",
					"chunk", i+1, "chunks", len(chunks), "error", err)
				return result, fmt.Errorf("digest: post message %d of %d to channel %s: %w", i+1, len(chunks), channelID, err)
			}
			result.MessagesSent++
		}
		result.Posted = true
	}

	// Every chunk posted (or there was nothing to post): now —
	// and only now — the state may advance.
	next := nextStateAfterDigest(prev, scanned, plan.Shown)
	if err := s.store.Replace(next); err != nil {
		return result, fmt.Errorf("digest: persist state: %w", err)
	}

	s.logger.Info("digest finished",
		"candidates", result.CandidateCount, "shown", result.Shown,
		"left_out", result.LeftOut, "messages_sent", result.MessagesSent,
		"duration", time.Since(start))
	return result, nil
}

// nextStateAfterDigest builds the state to persist after a
// successful digest scan (SPEC.md §4.5):
//
//   - the catalog becomes the freshly scanned qualified games;
//   - shown games are recorded at their current discount;
//   - discounted games that were not shown (steady, shallower,
//     or cut off by the cap) keep any previous record unchanged,
//     so a capped-out candidate stays a candidate next time;
//   - games whose sale ended (discount 0), or that left the
//     qualified scan, lose their record, so their next sale
//     counts as new;
//   - has_completed_first_digest flips true once a digest with
//     entries was actually posted, and only then.
func nextStateAfterDigest(prev state.State, scanned []ScannedGame, shown []digest.Entry) state.State {
	next := prev.Clone()
	next.Catalog = make([]catalog.Game, 0, len(scanned))
	for _, g := range scanned {
		next.Catalog = append(next.Catalog, g.Game)
	}
	next.LastReportedDiscountPercent = nextReportedRecords(prev.LastReportedDiscountPercent, scanned, shown)
	if len(shown) > 0 {
		next.HasCompletedFirstDigest = true
	}
	return next
}

// nextReportedRecords computes the per-app records for
// nextStateAfterDigest; see its rules above. Rebuilding the map
// from the scanned list (rather than mutating the old one) is
// what makes departed games' records disappear.
func nextReportedRecords(prev map[int]int, scanned []ScannedGame, shown []digest.Entry) map[int]int {
	sent := make(map[int]int, len(shown))
	for _, e := range shown {
		sent[e.AppID] = e.DiscountPercent
	}

	next := make(map[int]int, len(scanned))
	for _, g := range scanned {
		if !g.IsDiscounted() {
			continue // sale ended: any old record is dropped
		}
		if pct, ok := sent[g.Game.AppID]; ok {
			next[g.Game.AppID] = pct
		} else if pct, ok := prev[g.Game.AppID]; ok {
			next[g.Game.AppID] = pct // not shown: record unchanged
		}
		// Not shown and never reported (cut off by the cap as a
		// new sale): stays absent, so it remains a candidate.
	}
	return next
}

// DigestHandler adapts RunDigest to bot.Handler for /digest, so
// main can slot it in with b.Register("digest", ...). Owner
// enforcement and the ephemeral reply (deferred for slow
// commands) happen in the bot package; this handler only decides
// the reply text and mirrors RefreshCatalogHandler's contract:
// user-facing failures are returned as text with a nil error,
// never leaking internals to Discord.
func (s *Service) DigestHandler(sender bot.MessageSender, channelID string) bot.Handler {
	return func(ctx context.Context, req bot.Request) (string, error) {
		result, err := s.RunDigest(ctx, req.Full, sender, channelID)
		if errors.Is(err, ErrAlreadyRunning) {
			s.logger.Info("digest requested while a scan is already running")
			return "A scan is already in progress. Try again in a moment.", nil
		}
		if err != nil {
			s.logger.Error("digest failed", "error", err)
			if result.Posted {
				// The digest reached the channel but the state
				// could not be saved: say so honestly instead
				// of claiming nothing was posted.
				return fmt.Sprintf("Digest sent: %s, but saving the updated state failed — the same digest may repeat next time.", gamesWord(result.Shown)), nil
			}
			return "Digest failed. Please try again later.", nil
		}
		if result.Shown == 0 {
			return "No new discounts.", nil
		}
		return fmt.Sprintf("Digest sent: %s.", gamesWord(result.Shown)), nil
	}
}

// gamesWord renders a count the way the reply sentences need it —
// "1 game" but "12 games".
func gamesWord(n int) string {
	if n == 1 {
		return "1 game"
	}
	return fmt.Sprintf("%d games", n)
}
