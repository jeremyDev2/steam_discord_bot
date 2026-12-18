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
	// Scheduled reports that this run was the automatic weekly
	// digest (RunScheduledDigest), as opposed to a manual
	// /digest. Both share the exact same scan/select/post core.
	Scheduled bool
	// ScheduledFor is the Monday 09:00 instant this scheduled
	// run was for (zero for manual runs).
	ScheduledFor time.Time
	// AlreadyRan reports that the persisted state showed this
	// scheduled slot (or a later one) had already completed, so
	// the run was skipped without scanning or posting — the
	// restart guard. It is only ever true together with
	// Scheduled, and Shown/MessagesSent stay zero then.
	AlreadyRan bool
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
	return s.runDigest(ctx, digestRunOptions{full: full, sender: sender, channelID: channelID})
}

// RunScheduledDigest is the weekly scheduler's entry point: the
// same digest /digest posts, for one scheduled slot (a Monday
// 09:00 in the scheduler's timezone).
//
// Two differences from a manual run, both from SPEC.md:
//
//   - The catalog is always refreshed from SteamSpy first
//     (§4.3: refreshed automatically before each weekly digest),
//     even when one is persisted. The fetch is inlined under the
//     lock we already hold rather than calling RefreshCatalog,
//     which would take the scan lock again and scan twice.
//   - Idempotency across restarts: if the persisted
//     last-scheduled slot is this slot or later, the run is
//     skipped (AlreadyRan) before any scan or post. Otherwise
//     the slot is stamped into state in the same atomic Replace
//     that advances the reported-discount records — only after
//     the post succeeded, so a failed scan/post leaves the slot
//     unstamped and a later retry (or restart) may run it. An
//     empty-but-successful digest also stamps the slot, so it
//     is not re-attempted until next week.
//
// The check runs inside the scan lock, against the same snapshot
// the run then uses, so a manual scan interleaving cannot race
// it. A scan already in flight returns ErrAlreadyRunning, and
// the scheduler simply skips that week (§4.8).
func (s *Service) RunScheduledDigest(ctx context.Context, scheduledFor time.Time, sender bot.MessageSender, channelID string) (DigestResult, error) {
	if scheduledFor.IsZero() {
		return DigestResult{}, fmt.Errorf("pipeline: a scheduled digest time is required")
	}
	return s.runDigest(ctx, digestRunOptions{
		sender: sender, channelID: channelID,
		scheduledFor: scheduledFor, refreshCatalog: true,
	})
}

// digestRunOptions selects the flavour of one digest run. The
// zero scheduledFor means "manual" (/digest); a set scheduledFor
// means the weekly scheduler owns this run.
type digestRunOptions struct {
	full           bool
	sender         bot.MessageSender
	channelID      string
	scheduledFor   time.Time // zero for manual runs
	refreshCatalog bool      // scheduled runs always refresh (§4.3)
}

// runDigest is the one digest core shared by /digest and the
// weekly scheduler — there is intentionally no second copy of
// the scan/select/post/persist logic anywhere.
func (s *Service) runDigest(ctx context.Context, opts digestRunOptions) (DigestResult, error) {
	if s.steam == nil || s.store == nil {
		return DigestResult{}, fmt.Errorf("pipeline: steam client and store are required")
	}
	if opts.sender == nil {
		return DigestResult{}, fmt.Errorf("pipeline: a message sender is required to post a digest")
	}
	if strings.TrimSpace(opts.channelID) == "" {
		return DigestResult{}, fmt.Errorf("pipeline: a channel ID is required to post a digest")
	}
	if !s.scanMu.TryLock() {
		return DigestResult{}, ErrAlreadyRunning
	}
	defer s.scanMu.Unlock()

	scheduled := !opts.scheduledFor.IsZero()
	start := time.Now()
	prev := s.store.Snapshot()
	isFirst := !prev.HasCompletedFirstDigest

	// Restart guard, before any scanning or posting: this slot
	// (or a later one — e.g. the clock stepped backwards after a
	// successful run) is already on record.
	if scheduled && prev.LastScheduledDigestAt != nil && !prev.LastScheduledDigestAt.Before(opts.scheduledFor) {
		s.logger.Info("scheduled digest skipped: already ran for this slot",
			"scheduled_for", opts.scheduledFor.Format(time.RFC3339),
			"last_scheduled_digest_at", prev.LastScheduledDigestAt.Format(time.RFC3339))
		return DigestResult{Scheduled: true, ScheduledFor: opts.scheduledFor, AlreadyRan: true}, nil
	}

	if scheduled {
		s.logger.Info("scheduled digest starting",
			"scheduled_for", opts.scheduledFor.Format(time.RFC3339), "first", isFirst)
	} else {
		s.logger.Info("digest starting", "full", opts.full, "first", isFirst)
	}

	games := prev.Catalog
	if opts.refreshCatalog || len(games) == 0 {
		// Fetch a fresh popular catalog, then scan just that
		// list (scanPrices confirms paid base games). This is
		// inlined rather than calling RefreshCatalog because
		// that method takes the scan lock we already hold (and
		// would persist state before the digest posts).
		if s.catalog == nil {
			if opts.refreshCatalog {
				return DigestResult{}, fmt.Errorf("scheduled digest: no catalog source configured to refresh the catalog")
			}
			return DigestResult{}, fmt.Errorf("digest: no persisted catalog and no catalog source configured")
		}
		popular, err := s.catalog.FetchPopularCatalog(ctx)
		if err != nil {
			if scheduled {
				return DigestResult{}, fmt.Errorf("scheduled digest: fetch SteamSpy catalog: %w", err)
			}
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

	plan := digest.Build(entries, prev.LastReportedDiscountPercent, opts.full, isFirst)
	result := DigestResult{
		Shown:          len(plan.Shown),
		CandidateCount: len(plan.Candidates),
		LeftOut:        plan.LeftOut,
		First:          isFirst,
		Full:           opts.full,
		Scheduled:      scheduled,
		ScheduledFor:   opts.scheduledFor,
	}

	if len(plan.Shown) > 0 {
		chunks := digest.ChunkLines(plan.Lines, digest.DiscordMessageLimit)
		for i, chunk := range chunks {
			if err := ctx.Err(); err != nil {
				return result, fmt.Errorf("digest: %w", err)
			}
			if err := opts.sender.SendMessage(opts.channelID, chunk); err != nil {
				s.logger.Error("digest post failed; reported state not advanced",
					"chunk", i+1, "chunks", len(chunks), "error", err)
				return result, fmt.Errorf("digest: post message %d of %d to channel %s: %w", i+1, len(chunks), opts.channelID, err)
			}
			result.MessagesSent++
		}
		result.Posted = true
	}

	// Every chunk posted (or there was nothing to post): now —
	// and only now — the state may advance. For a scheduled run
	// the same atomic write also stamps the slot, so the
	// reported records and the restart guard can never disagree.
	next := nextStateAfterDigest(prev, scanned, plan.Shown, opts.scheduledFor)
	if err := s.store.Replace(next); err != nil {
		return result, fmt.Errorf("digest: persist state: %w", err)
	}

	finishArgs := []any{
		"candidates", result.CandidateCount, "shown", result.Shown,
		"left_out", result.LeftOut, "messages_sent", result.MessagesSent,
		"duration", time.Since(start),
	}
	if scheduled {
		finishArgs = append(finishArgs, "scheduled_for", opts.scheduledFor.Format(time.RFC3339))
	}
	s.logger.Info("digest finished", finishArgs...)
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
//     entries was actually posted, and only then;
//   - for a scheduled run (scheduledFor set), the slot is
//     stamped as last_scheduled_digest_at. Manual runs pass a
//     zero time and leave the previous stamp untouched (Clone
//     already carried it over).
func nextStateAfterDigest(prev state.State, scanned []ScannedGame, shown []digest.Entry, scheduledFor time.Time) state.State {
	next := prev.Clone()
	next.Catalog = make([]catalog.Game, 0, len(scanned))
	for _, g := range scanned {
		next.Catalog = append(next.Catalog, g.Game)
	}
	next.LastReportedDiscountPercent = nextReportedRecords(prev.LastReportedDiscountPercent, scanned, shown)
	if len(shown) > 0 {
		next.HasCompletedFirstDigest = true
	}
	if !scheduledFor.IsZero() {
		stamp := scheduledFor
		next.LastScheduledDigestAt = &stamp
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
