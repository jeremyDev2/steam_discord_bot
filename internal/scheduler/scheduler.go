// Package scheduler runs the automatic weekly digest in-process
// (SPEC.md §4.9): every Monday at 09:00 in the configured
// timezone (Europe/Kyiv by default), through the exact same
// digest path as /digest.
//
// This package deliberately knows nothing about Steam, Discord
// or state files. It owns only the calendar question — "when is
// the next Monday 09:00?" — plus the sleep/run/recompute loop.
// The caller supplies the digest work as a Runner (main wires it
// to pipeline.RunScheduledDigest), which is also where the
// persisted last-scheduled slot is checked, inside the pipeline
// scan lock. That split keeps the tricky parts (timezone maths,
// restart idempotency) independently testable with a fake clock
// and a stub runner: no waiting, no network.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// slotHour is the local wall-clock hour of the weekly digest:
// Monday 09:00. 09:00 never falls in a DST gap or overlap in
// Europe/Kyiv (transitions happen at 03:00/04:00 on Sundays), so
// the slot is always unambiguous in the default timezone.
const slotHour = 9

// Runner performs one scheduled digest for scheduledFor (a
// Monday 09:00 in the scheduler's location). It returns
// alreadyRan=true when that slot was already completed (the
// pipeline found it stamped in state.json), so the scheduler can
// log a skip instead of a success. A non-nil error means the run
// failed and was not recorded; the scheduler logs it and moves
// on to the following week (manual recovery is /digest and
// /rescan, per SPEC.md §4.10).
type Runner func(ctx context.Context, scheduledFor time.Time) (alreadyRan bool, err error)

// Scheduler is the in-process weekly timer. Location, Now and
// After are injectable seams: tests pin a fake clock and a
// channel they fire by hand, so the loop is exercised
// deterministically without sleeping for a week. Nil fields get
// production defaults (UTC, time.Now, time.After).
type Scheduler struct {
	// Location is the timezone the Monday 09:00 slot is
	// computed in (config's TIMEZONE, loaded via
	// time.LoadLocation). Nil means UTC.
	Location *time.Location
	// Now supplies the current time. Nil means time.Now.
	Now func() time.Time
	// After waits d and signals on the returned channel. Nil
	// means time.After. Tests substitute a hand-fired channel.
	After func(d time.Duration) <-chan time.Time
	// Logger may be nil, in which case slog.Default is used.
	Logger *slog.Logger
	// RunScheduled is the digest work for one slot. Required.
	RunScheduled Runner
}

// New builds a Scheduler for loc (nil means UTC). The run
// function is where the caller plugs in the real digest path.
func New(loc *time.Location, logger *slog.Logger, run Runner) *Scheduler {
	return &Scheduler{Location: loc, Logger: logger, RunScheduled: run}
}

// NextRun returns the next Monday 09:00 in loc strictly after
// now. "Strictly after" matters: if now is exactly Monday
// 09:00 (the loop recomputing right after a run, say), the slot
// is the following Monday, never the same one twice. A nil loc
// means UTC.
//
// The maths is calendar arithmetic, not fixed durations: the
// candidate is built with time.Date(y, m, d, 9, 0, 0, 0, loc),
// so Go resolves the correct UTC offset for that wall-clock
// time. Adding 7*24h instead would drift by an hour across a
// DST change (the week containing the transition is 167 or 169
// hours long), and would post at 10:00 or 08:00 local — the bug
// the DST tests below pin down.
func NextRun(now time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	local := now.In(loc)

	// Days since the most recent Monday: Monday=1...Saturday=6,
	// Sunday=0 in time.Weekday, so this maps Mon->0 ... Sun->6.
	daysSinceMonday := (int(local.Weekday()) + 6) % 7

	// This week's Monday 09:00 local. time.Date normalises the
	// day offset and picks the DST-correct offset for 09:00.
	candidate := time.Date(local.Year(), local.Month(), local.Day()-daysSinceMonday,
		slotHour, 0, 0, 0, loc)
	if !candidate.After(local) {
		// Today is past (or exactly at) this slot: next week.
		// Rebuilding via Date with +7 days keeps the 09:00 wall
		// clock even if an offset change intervenes.
		candidate = time.Date(local.Year(), local.Month(), local.Day()-daysSinceMonday+7,
			slotHour, 0, 0, 0, loc)
	}
	return candidate
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Scheduler) location() *time.Location {
	if s.Location != nil {
		return s.Location
	}
	return time.UTC
}

func (s *Scheduler) after(d time.Duration) <-chan time.Time {
	if s.After != nil {
		return s.After(d)
	}
	return time.After(d)
}

func (s *Scheduler) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Run blocks until ctx is cancelled, firing the digest at each
// Monday 09:00 slot on the way. It returns nil on cancellation
// (graceful shutdown) and an error only for misconfiguration
// (no runner). A failed digest run is logged and the loop
// continues with the next slot — one bad week (say Steam is
// rate-limiting) must not kill the scheduler for every
// following week, and NextRun being strictly after now means a
// failure can never spin in a tight retry loop.
//
// There is deliberately no catch-up run on startup: if the bot
// was down at Monday 09:00, the next slot is next Monday
// (SPEC.md §4.9). The persisted-slot check in the pipeline is
// the second line of defence against double-posting the same
// slot (restart within the same morning, clock stepping
// backwards, a spurious extra firing).
func (s *Scheduler) Run(ctx context.Context) error {
	if s.RunScheduled == nil {
		return fmt.Errorf("scheduler: a RunScheduled function is required")
	}
	loc := s.location()
	logger := s.logger()

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		now := s.now()
		next := NextRun(now, loc)
		wait := next.Sub(now)
		if wait < 0 {
			wait = 0 // clock moved between now() and NextRun; fire now
		}
		logger.Info("weekly digest scheduled",
			"scheduled_for", next.Format(time.RFC3339),
			"wait", wait, "timezone", loc.String())

		select {
		case <-ctx.Done():
			return nil
		case <-s.after(wait):
		}

		logger.Info("weekly digest starting",
			"scheduled_for", next.Format(time.RFC3339))
		start := s.now()
		alreadyRan, err := s.RunScheduled(ctx, next)
		switch {
		case err != nil:
			logger.Error("weekly digest failed",
				"scheduled_for", next.Format(time.RFC3339),
				"duration", s.now().Sub(start), "error", err)
			if ctx.Err() != nil {
				return nil // shutting down mid-run; main logs the signal
			}
		case alreadyRan:
			logger.Info("weekly digest skipped: already ran for this slot",
				"scheduled_for", next.Format(time.RFC3339),
				"duration", s.now().Sub(start))
		default:
			logger.Info("weekly digest finished",
				"scheduled_for", next.Format(time.RFC3339),
				"duration", s.now().Sub(start))
		}
		// Loop and recompute from the then-current time. Doing
		// this after every run (rather than adding a fixed week)
		// is what keeps the slot at 09:00 local across DST
		// transitions and clock changes.
	}
}
