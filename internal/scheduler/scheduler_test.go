package scheduler_test

// Tests for the weekly scheduler. Everything is deterministic:
// the clock is a fake the test sets by hand, the timer is a
// channel the test fires explicitly, and the digest runner is a
// stub. No sleeping, no network (SPEC.md §5.2 "Scheduling").

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	// Test binaries must find Europe/Kyiv even on a machine with
	// no system tzdata; production embeds it in main (SPEC §4.9).
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/scheduler"
)

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

// --- NextRun: pure calendar maths -----------------------------------

func TestNextRun(t *testing.T) {
	kyiv := mustLocation(t, "Europe/Kyiv")
	tokyo := mustLocation(t, "Asia/Tokyo")
	newYork := mustLocation(t, "America/New_York")

	// at builds a wall-clock time in loc. wantOffset is the UTC
	// offset (seconds east of UTC) expected at the result, which
	// is how the DST cases prove the 09:00 is wall-clock-correct
	// rather than a fixed 7*24h later.
	at := func(loc *time.Location, year int, month time.Month, day, hour, min int) time.Time {
		return time.Date(year, month, day, hour, min, 0, 0, loc)
	}

	tests := []struct {
		name       string
		now        time.Time
		loc        *time.Location // nil exercises the UTC default
		want       time.Time
		wantOffset int
	}{
		{
			name:       "sunday before -> tomorrow monday",
			now:        at(kyiv, 2026, 1, 4, 10, 0), // Sunday
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 5, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "monday 08:59 -> today 09:00",
			now:        at(kyiv, 2026, 1, 5, 8, 59),
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 5, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "monday 09:00 exactly -> next monday (strictly after)",
			now:        at(kyiv, 2026, 1, 5, 9, 0),
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 12, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "monday 09:01 -> next monday",
			now:        at(kyiv, 2026, 1, 5, 9, 1),
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 12, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "friday after -> next monday",
			now:        at(kyiv, 2026, 1, 9, 12, 0), // Friday
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 12, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "wednesday night -> next monday",
			now:        at(kyiv, 2026, 1, 7, 23, 59),
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 12, 9, 0),
			wantOffset: 2 * 3600,
		},
		// Europe/Kyiv springs forward Sun 2026-03-29 03:00->04:00
		// (+02 -> +03), so Mon 2026-03-30 09:00 local is +03.
		{
			name:       "saturday before spring-forward -> monday 09:00 at +03",
			now:        at(kyiv, 2026, 3, 28, 12, 0),
			loc:        kyiv,
			want:       at(kyiv, 2026, 3, 30, 9, 0),
			wantOffset: 3 * 3600,
		},
		{
			name:       "sunday after spring-forward -> monday 09:00 at +03",
			now:        at(kyiv, 2026, 3, 29, 10, 0),
			loc:        kyiv,
			want:       at(kyiv, 2026, 3, 30, 9, 0),
			wantOffset: 3 * 3600,
		},
		{
			name:       "friday before spring-forward -> monday 09:00 wall clock, not 10:00",
			now:        at(kyiv, 2026, 3, 27, 9, 0),
			loc:        kyiv,
			want:       at(kyiv, 2026, 3, 30, 9, 0),
			wantOffset: 3 * 3600,
		},
		// Europe/Kyiv falls back Sun 2026-10-25 04:00->03:00
		// (+03 -> +02), so Mon 2026-10-26 09:00 local is +02.
		{
			name:       "saturday before fall-back -> monday 09:00 at +02",
			now:        at(kyiv, 2026, 10, 24, 12, 0),
			loc:        kyiv,
			want:       at(kyiv, 2026, 10, 26, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "sunday after fall-back -> monday 09:00 at +02",
			now:        at(kyiv, 2026, 10, 25, 10, 0),
			loc:        kyiv,
			want:       at(kyiv, 2026, 10, 26, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "friday before fall-back -> monday 09:00 wall clock, not 08:00",
			now:        at(kyiv, 2026, 10, 23, 9, 0),
			loc:        kyiv,
			want:       at(kyiv, 2026, 10, 26, 9, 0),
			wantOffset: 2 * 3600,
		},
		// now given in UTC: the slot is still Monday 09:00 Kyiv.
		{
			name:       "monday 06:59 UTC (08:59 Kyiv) -> today 09:00 Kyiv",
			now:        time.Date(2026, 1, 5, 6, 59, 0, 0, time.UTC),
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 5, 9, 0),
			wantOffset: 2 * 3600,
		},
		{
			name:       "monday 07:00 UTC (exactly 09:00 Kyiv) -> next monday",
			now:        time.Date(2026, 1, 5, 7, 0, 0, 0, time.UTC),
			loc:        kyiv,
			want:       at(kyiv, 2026, 1, 12, 9, 0),
			wantOffset: 2 * 3600,
		},
		// Injectable timezone: Tokyo has no DST, a fixed +09.
		{
			name:       "tokyo wednesday -> monday 09:00 +09",
			now:        at(tokyo, 2026, 1, 7, 12, 0),
			loc:        tokyo,
			want:       at(tokyo, 2026, 1, 12, 9, 0),
			wantOffset: 9 * 3600,
		},
		// Injectable timezone with its own DST: US springs forward
		// Sun 2026-03-08, so Mon 2026-03-09 09:00 New York is -04.
		{
			name:       "new york saturday before US spring-forward -> monday 09:00 at -04",
			now:        at(newYork, 2026, 3, 7, 12, 0),
			loc:        newYork,
			want:       at(newYork, 2026, 3, 9, 9, 0),
			wantOffset: -4 * 3600,
		},
		// Nil location falls back to UTC.
		{
			name:       "nil location -> UTC monday 09:00",
			now:        time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC),
			loc:        nil,
			want:       time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
			wantOffset: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scheduler.NextRun(tt.now, tt.loc)
			assert.True(t, got.Equal(tt.want),
				"got %s, want instant %s", got.Format(time.RFC3339), tt.want.Format(time.RFC3339))

			loc := tt.loc
			if loc == nil {
				loc = time.UTC
			}
			local := got.In(loc)
			assert.Equal(t, time.Monday, local.Weekday(), "slot is a Monday")
			assert.Equal(t, 9, local.Hour(), "slot is 09:00 wall clock")
			assert.Equal(t, 0, local.Minute())
			assert.Equal(t, 0, local.Second())
			_, offset := local.Zone()
			assert.Equal(t, tt.wantOffset, offset, "UTC offset at the slot (DST-correct)")
			assert.True(t, got.After(tt.now), "strictly after now")
		})
	}
}

func TestNextRunJustBeforeSlotWithNanos(t *testing.T) {
	kyiv := mustLocation(t, "Europe/Kyiv")
	now := time.Date(2026, 1, 5, 8, 59, 59, 999_000_000, kyiv)
	got := scheduler.NextRun(now, kyiv)
	assert.True(t, got.Equal(time.Date(2026, 1, 5, 9, 0, 0, 0, kyiv)))
}

// --- Run loop with a fake clock and hand-fired timer -----------------

// fakeClock is a mutex-guarded hand-set "now".
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// fakeTimer records every After call and hands the test a channel
// to fire. called receives each requested duration in order, so
// the test can synchronise with the scheduler goroutine without
// sleeping.
type fakeTimer struct {
	mu        sync.Mutex
	chans     []chan time.Time
	durations []time.Duration
	called    chan time.Duration
}

func newFakeTimer() *fakeTimer {
	return &fakeTimer{called: make(chan time.Duration, 16)}
}

func (f *fakeTimer) after(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	f.mu.Lock()
	f.chans = append(f.chans, ch)
	f.durations = append(f.durations, d)
	f.mu.Unlock()
	f.called <- d
	return ch
}

func (f *fakeTimer) fire(t *testing.T, i int) {
	t.Helper()
	f.mu.Lock()
	require.Less(t, i, len(f.chans), "timer %d must have been created", i)
	ch := f.chans[i]
	f.mu.Unlock()
	ch <- time.Unix(0, 0) // value is ignored; firing is the signal
}

// syncBuffer is a goroutine-safe log sink (the race detector
// would otherwise flag a plain bytes.Buffer written by the
// scheduler goroutine).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// stubRunner records the slots it was asked to run. behave (when
// set) decides the outcome and may advance the fake clock the
// way real elapsed time would during a scan.
type stubRunner struct {
	mu     sync.Mutex
	calls  []time.Time
	behave func(call int, scheduledFor time.Time) (bool, error)
}

func (r *stubRunner) run(_ context.Context, scheduledFor time.Time) (bool, error) {
	r.mu.Lock()
	call := len(r.calls)
	r.calls = append(r.calls, scheduledFor)
	r.mu.Unlock()
	if r.behave != nil {
		return r.behave(call, scheduledFor)
	}
	return false, nil
}

func (r *stubRunner) slots() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.calls...)
}

func newTestScheduler(t *testing.T, kyiv *time.Location, clock *fakeClock, timer *fakeTimer, logs *syncBuffer, runner *stubRunner) *scheduler.Scheduler {
	t.Helper()
	s := scheduler.New(kyiv, slog.New(slog.NewTextHandler(logs, nil)), runner.run)
	s.Now = clock.Now
	s.After = timer.after
	return s
}

// Monday 2026-01-05 08:00 Kyiv, one hour before the slot. The
// runner advances the clock to 09:05 (as a real 5-minute scan
// would), so the loop's next wait is a week minus five minutes.
func TestSchedulerRunsAtSlotAndReschedules(t *testing.T) {
	kyiv := mustLocation(t, "Europe/Kyiv")
	clock := &fakeClock{now: time.Date(2026, 1, 5, 8, 0, 0, 0, kyiv)}
	timer := newFakeTimer()
	logs := &syncBuffer{}
	runner := &stubRunner{behave: func(_ int, scheduledFor time.Time) (bool, error) {
		clock.Set(scheduledFor.Add(5 * time.Minute))
		return false, nil
	}}
	s := newTestScheduler(t, kyiv, clock, timer, logs, runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	// First wait: exactly one hour until Monday 09:00.
	assert.Equal(t, time.Hour, <-timer.called)
	timer.fire(t, 0)

	// After the run the loop recomputes: next Monday 09:00 is
	// 7 days minus the 5 minutes the fake scan "took".
	assert.Equal(t, 7*24*time.Hour-5*time.Minute, <-timer.called)

	cancel()
	require.NoError(t, <-done, "cancellation is a clean shutdown, not an error")

	slots := runner.slots()
	require.Len(t, slots, 1)
	assert.True(t, slots[0].Equal(time.Date(2026, 1, 5, 9, 0, 0, 0, kyiv)),
		"runner got the Monday 09:00 Kyiv slot, got %s", slots[0].Format(time.RFC3339))
	out := logs.String()
	assert.Contains(t, out, "weekly digest scheduled")
	assert.Contains(t, out, "weekly digest starting")
	assert.Contains(t, out, "weekly digest finished")
	assert.Contains(t, out, "scheduled_for=2026-01-05T09:00:00+02:00")
}

// When the pipeline reports the slot already ran (restart
// guard), the scheduler logs a skip and carries on to next week.
func TestSchedulerLogsSkipWhenAlreadyRan(t *testing.T) {
	kyiv := mustLocation(t, "Europe/Kyiv")
	clock := &fakeClock{now: time.Date(2026, 1, 5, 8, 0, 0, 0, kyiv)}
	timer := newFakeTimer()
	logs := &syncBuffer{}
	runner := &stubRunner{behave: func(_ int, scheduledFor time.Time) (bool, error) {
		clock.Set(scheduledFor.Add(time.Minute))
		return true, nil // already ran: persisted slot matched
	}}
	s := newTestScheduler(t, kyiv, clock, timer, logs, runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	<-timer.called
	timer.fire(t, 0)
	<-timer.called // rescheduled for next week

	cancel()
	require.NoError(t, <-done)
	require.Len(t, runner.slots(), 1)
	out := logs.String()
	assert.Contains(t, out, "weekly digest skipped: already ran for this slot")
	assert.NotContains(t, out, "weekly digest finished")
}

// A failed run is logged and the loop survives to schedule the
// following week; it must not exit or spin.
func TestSchedulerSurvivesFailedRun(t *testing.T) {
	kyiv := mustLocation(t, "Europe/Kyiv")
	clock := &fakeClock{now: time.Date(2026, 1, 5, 8, 0, 0, 0, kyiv)}
	timer := newFakeTimer()
	logs := &syncBuffer{}
	runner := &stubRunner{behave: func(_ int, scheduledFor time.Time) (bool, error) {
		clock.Set(scheduledFor.Add(time.Minute))
		return false, errors.New("steam unavailable")
	}}
	s := newTestScheduler(t, kyiv, clock, timer, logs, runner)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	<-timer.called
	timer.fire(t, 0)
	// The loop must come back with a fresh wait, not die.
	assert.Equal(t, 7*24*time.Hour-time.Minute, <-timer.called)

	cancel()
	require.NoError(t, <-done, "a failed weekly run is not a scheduler error")

	out := logs.String()
	assert.Contains(t, out, "weekly digest failed")
	assert.Contains(t, out, "steam unavailable")
}

func TestSchedulerCancelledBeforeStartRunsNothing(t *testing.T) {
	kyiv := mustLocation(t, "Europe/Kyiv")
	clock := &fakeClock{now: time.Date(2026, 1, 5, 8, 0, 0, 0, kyiv)}
	timer := newFakeTimer()
	logs := &syncBuffer{}
	runner := &stubRunner{}
	s := newTestScheduler(t, kyiv, clock, timer, logs, runner)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, s.Run(ctx))
	assert.Empty(t, runner.slots(), "no digest runs on an already-cancelled context")
	select {
	case d := <-timer.called:
		t.Fatalf("no timer should be armed, got wait %s", d)
	default:
	}
}

func TestSchedulerRequiresRunner(t *testing.T) {
	kyiv := mustLocation(t, "Europe/Kyiv")
	s := scheduler.New(kyiv, nil, nil)
	assert.ErrorContains(t, s.Run(context.Background()), "RunScheduled")
}
