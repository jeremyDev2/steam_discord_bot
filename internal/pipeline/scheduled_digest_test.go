package pipeline_test

// Tests for the weekly scheduler's digest path
// (pipeline.RunScheduledDigest, ticket 04). These reuse the
// fake SteamSpy/Steam/Discord world from digest_integration_test.go
// and integration_test.go; the "restart" scenarios build a fresh
// state.Store + Service over the same state.json file, exactly
// like a bot process restarting. No network, no waiting: the
// scheduled slot is passed in explicitly.

import (
	"context"
	"net/http"
	"testing"
	"time"

	// Ensures Europe/Kyiv resolves even without system tzdata.
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/pipeline"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
)

func kyivLocation(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Kyiv")
	require.NoError(t, err)
	return loc
}

// mondaySlot is Monday 09:00 Europe/Kyiv on the given day-of-month
// in January 2026 (5th, 12th and 19th are all Mondays, +02).
func mondaySlot(t *testing.T, day int) time.Time {
	t.Helper()
	return time.Date(2026, 1, day, 9, 0, 0, 0, kyivLocation(t))
}

// assertScheduledAt checks the persisted slot stamp exists and
// is the expected instant (compared by instant, not location).
func assertScheduledAt(t *testing.T, got *time.Time, want time.Time) {
	t.Helper()
	require.NotNil(t, got, "a scheduled slot must be stamped")
	assert.True(t, got.Equal(want), "got %s, want %s",
		got.Format(time.RFC3339), want.Format(time.RFC3339))
}

func scheduledSeed(specs []digestGameSpec) *state.State {
	return &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
}

// The scheduled run posts through the same path as /digest and
// stamps its slot in state.json in the same write.
func TestScheduledDigestPostsAndPersistsSlot(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	store, path := seedStore(t, scheduledSeed(specs))
	svc, spy, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}
	slot := mondaySlot(t, 5)

	result, err := svc.RunScheduledDigest(context.Background(), slot, sender, testChannelID)
	require.NoError(t, err)
	assert.True(t, result.Scheduled)
	assert.True(t, result.ScheduledFor.Equal(slot))
	assert.False(t, result.AlreadyRan)
	assert.Equal(t, 2, result.Shown)
	assert.Equal(t, []string{
		"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
		"[Game 401](https://store.steampowered.com/app/401/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
	}, sender.lines())

	// §4.3: the catalog is refreshed before a weekly digest even
	// though one was already persisted (a manual /digest would
	// have reused it silently).
	assert.Equal(t, []int{0, 1}, spy.pagesRequested(),
		"scheduled digest refreshes the catalog from SteamSpy first")

	reloaded, err := state.Load(path)
	require.NoError(t, err)
	assertScheduledAt(t, reloaded.LastScheduledDigestAt, slot)
	assert.Equal(t, 50, reloaded.LastReportedDiscountPercent[400])
}

// Restart idempotency: a brand-new Store+Service over the same
// state.json, asked to run the same slot again, must skip before
// any SteamSpy/Steam work or Discord post.
func TestScheduledDigestRestartDoesNotDoublePost(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	store, path := seedStore(t, scheduledSeed(specs))
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	slot := mondaySlot(t, 5)

	firstSender := &fakeSender{}
	_, err := svc.RunScheduledDigest(context.Background(), slot, firstSender, testChannelID)
	require.NoError(t, err)
	require.Len(t, firstSender.lines(), 2, "first run posts the digest")

	// --- simulated restart: fresh store/service, same file ---
	restarted, err := state.NewStore(path)
	require.NoError(t, err)
	svc2, spy2, steam2, cleanup2 := newDigestWorld(t, restarted, specs)
	defer cleanup2()
	secondSender := &fakeSender{}

	result, err := svc2.RunScheduledDigest(context.Background(), slot, secondSender, testChannelID)
	require.NoError(t, err)
	assert.True(t, result.AlreadyRan, "the same slot must be recognised after a restart")
	assert.True(t, result.Scheduled)
	assert.Equal(t, 0, result.Shown)
	assert.Empty(t, secondSender.sent(), "no double-post after restart")
	assert.Empty(t, spy2.pagesRequested(), "skip happens before the catalog refresh")
	assert.Empty(t, steam2.steamCalls(), "skip happens before any price scan")
	assertScheduledAt(t, restarted.Snapshot().LastScheduledDigestAt, slot)
}

// The following week's slot runs normally (a deepened sale is
// posted, the stamp advances), and an empty-but-successful week
// still stamps its slot.
func TestScheduledDigestNextWeekRunsAndEmptyWeekStamps(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	store, _ := seedStore(t, scheduledSeed(specs))
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}
	slot1, slot2, slot3 := mondaySlot(t, 5), mondaySlot(t, 12), mondaySlot(t, 19)

	_, err := svc.RunScheduledDigest(context.Background(), slot1, sender, testChannelID)
	require.NoError(t, err)
	require.Len(t, sender.lines(), 2)

	// Week 2: game 401 deepens; only it posts.
	st.setDiscount(digestGameSpec{
		appID: 401, name: "Game 401", reviews: 20_000, discount: 75,
		uaFinal: "100 ₴", usFinal: "$2.99",
	})
	sender.reset()
	result, err := svc.RunScheduledDigest(context.Background(), slot2, sender, testChannelID)
	require.NoError(t, err)
	assert.False(t, result.AlreadyRan, "a later slot is not blocked by the earlier stamp")
	assert.Equal(t, []string{
		"[Game 401](https://store.steampowered.com/app/401/) — **-75%** — **100 ₴** ~~10 ₴~~ / **$2.99** ~~$19.99~~",
	}, sender.lines())
	assertScheduledAt(t, store.Snapshot().LastScheduledDigestAt, slot2)

	// Week 3: nothing new. Silence, but the slot still stamps so
	// a restart that morning does not re-run the (empty) scan.
	sender.reset()
	result, err = svc.RunScheduledDigest(context.Background(), slot3, sender, testChannelID)
	require.NoError(t, err)
	assert.False(t, result.AlreadyRan)
	assert.Equal(t, 0, result.Shown)
	assert.Empty(t, sender.sent(), "silence means nothing new")
	assertScheduledAt(t, store.Snapshot().LastScheduledDigestAt, slot3)
}

// A failed scheduled scan stamps nothing and touches no state,
// so the same slot can be retried after Steam recovers. The only
// channel message is the scan-failed notice (ticket 05) — never a
// partial digest.
func TestScheduledDigestFailureDoesNotStampSlot(t *testing.T) {
	specs := []digestGameSpec{discountedSpec(400, 30_000, 50)}
	store, path := seedStore(t, scheduledSeed(specs))
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	slot := mondaySlot(t, 5)
	before := stateBytes(t, path)

	st.setStatus("400|ua", http.StatusInternalServerError)
	sender := &fakeSender{}
	_, err := svc.RunScheduledDigest(context.Background(), slot, sender, testChannelID)
	require.Error(t, err)
	require.Len(t, sender.sent(), 1, "a failed scheduled scan posts its notice, not a digest")
	assert.Equal(t, pipeline.ScanFailedNotice, sender.sent()[0].message.Content)
	assert.Equal(t, []string{pipeline.ScanFailedNotice}, sender.lines(),
		"no partial digest on a failed scan")
	assert.Equal(t, before, stateBytes(t, path),
		"a failed scheduled run must not touch state.json (slot stays unstamped)")
	assert.Nil(t, store.Snapshot().LastScheduledDigestAt, "failed run stamps nothing")

	st.setStatus("400|ua", 0) // Steam recovers
	result, err := svc.RunScheduledDigest(context.Background(), slot, sender, testChannelID)
	require.NoError(t, err)
	assert.False(t, result.AlreadyRan, "the failed attempt did not consume the slot")
	assert.Equal(t, 1, result.Shown)
	assertScheduledAt(t, store.Snapshot().LastScheduledDigestAt, slot)
}

// Clock-rollback guard: if a later slot is already stamped, an
// earlier slot (however it arose) is skipped too.
func TestScheduledDigestEarlierSlotAfterLaterStampSkips(t *testing.T) {
	specs := []digestGameSpec{discountedSpec(400, 30_000, 50)}
	seed := scheduledSeed(specs)
	laterSlot := mondaySlot(t, 12)
	seed.LastScheduledDigestAt = &laterSlot
	seed.LastReportedDiscountPercent = map[int]int{400: 50}
	store, _ := seedStore(t, seed)
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	result, err := svc.RunScheduledDigest(context.Background(), mondaySlot(t, 5), sender, testChannelID)
	require.NoError(t, err)
	assert.True(t, result.AlreadyRan)
	assert.Empty(t, sender.sent())
	assert.Empty(t, st.steamCalls())
}

// A manual /digest on the same day posts through the shared core
// but must not advance (or clear) the scheduled-slot stamp.
func TestManualDigestDoesNotAdvanceScheduledSlot(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	store, _ := seedStore(t, scheduledSeed(specs))
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}
	slot := mondaySlot(t, 5)

	_, err := svc.RunScheduledDigest(context.Background(), slot, sender, testChannelID)
	require.NoError(t, err)
	assertScheduledAt(t, store.Snapshot().LastScheduledDigestAt, slot)

	st.setDiscount(digestGameSpec{
		appID: 400, name: "Game 400", reviews: 30_000, discount: 90,
		uaFinal: "50 ₴", usFinal: "$1.99",
	})
	sender.reset()
	result, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
	require.NoError(t, err)
	assert.False(t, result.Scheduled, "manual runs are not scheduled runs")
	assert.Equal(t, 1, result.Shown, "the deepened sale posts via the shared path")
	assertScheduledAt(t, store.Snapshot().LastScheduledDigestAt, slot)
}

// First-ever scheduled digest (empty store): catalog fetch,
// first-run cap of 20, "+N more", and the slot stamp — the same
// rules as a first manual /digest.
func TestScheduledDigestFirstRunCapsAt20AndStamps(t *testing.T) {
	specs := make([]digestGameSpec, 0, 23)
	for i := 0; i < 23; i++ {
		specs = append(specs, discountedSpec(400+i, 20_000+i*1000, 50))
	}
	store, _ := seedStore(t, nil)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}
	slot := mondaySlot(t, 5)

	result, err := svc.RunScheduledDigest(context.Background(), slot, sender, testChannelID)
	require.NoError(t, err)
	assert.True(t, result.First)
	assert.Equal(t, 20, result.Shown)
	lines := sender.lines()
	require.Len(t, lines, 21)
	assert.Equal(t, "+3 more", lines[20])
	snap := store.Snapshot()
	assert.True(t, snap.HasCompletedFirstDigest)
	assertScheduledAt(t, snap.LastScheduledDigestAt, slot)
}

func TestRunScheduledDigestRequiresSlot(t *testing.T) {
	store, _ := seedStore(t, nil)
	svc := pipeline.New(nil, nil, store, nil)
	_, err := svc.RunScheduledDigest(context.Background(), time.Time{}, &fakeSender{}, testChannelID)
	assert.ErrorContains(t, err, "scheduled")
}
