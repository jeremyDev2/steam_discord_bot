package state_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
)

func sampleState() state.State {
	// 2026-01-05 09:00 Europe/Kyiv (+02) expressed in UTC, so
	// the DeepEqual round-trip comparisons below stay exact.
	scheduled := time.Date(2026, 1, 5, 7, 0, 0, 0, time.UTC)
	return state.State{
		Version: 1,
		Catalog: []catalog.Game{
			{AppID: 730, Name: "Counter-Strike 2", Positive: 8000, Negative: 2000, TotalReviews: 10000},
			{AppID: 570, Name: "Dota 2", Positive: 9000, Negative: 1000, TotalReviews: 10000},
		},
		LastReportedDiscountPercent: map[int]int{730: 75, 570: 50},
		HasCompletedFirstDigest:     true,
		LastScheduledDigestAt:       &scheduled,
		UpdatedAt:                   time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC),
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json") // dir does not exist yet
	require.NoError(t, state.Save(path, sampleState()))

	loaded, err := state.Load(path)
	require.NoError(t, err)
	assert.Equal(t, sampleState(), loaded)
}

func TestLoadMissingFileIsFirstRun(t *testing.T) {
	loaded, err := state.Load(filepath.Join(t.TempDir(), "state.json"))
	require.NoError(t, err)
	assert.Equal(t, state.EmptyState(), loaded)
	assert.Equal(t, 1, loaded.Version)
	assert.NotNil(t, loaded.Catalog)
	assert.NotNil(t, loaded.LastReportedDiscountPercent)
}

func TestLoadCorruptFileFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"catalog": [`), 0o644))

	_, err := state.Load(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "corrupt")

	// NewStore must surface the same failure so startup fails fast.
	_, err = state.NewStore(path)
	require.Error(t, err)
}

func TestLoadFutureVersionFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"version":99,"catalog":[]}`), 0o644))
	_, err := state.Load(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "version 99")
}

func TestSaveLeavesNoTempFilesAndOverwrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	require.NoError(t, state.Save(path, sampleState()))

	next := sampleState()
	next.LastReportedDiscountPercent[730] = 90
	require.NoError(t, state.Save(path, next))

	loaded, err := state.Load(path)
	require.NoError(t, err)
	assert.Equal(t, 90, loaded.LastReportedDiscountPercent[730])

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "only state.json may remain; temp files must not litter the data dir")
	assert.Equal(t, "state.json", entries[0].Name())
}

func TestFailedReplaceKeepsPreviousStateIntact(t *testing.T) {
	// Point Path at a location whose parent is a regular file, so
	// creating the directory (and thus writing the temp file)
	// fails. The previously saved state must remain readable and
	// the in-memory snapshot must not advance.
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "state.json")
	require.NoError(t, state.Save(goodPath, sampleState()))

	blocker := filepath.Join(dir, "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	store, err := state.NewStore(goodPath)
	require.NoError(t, err)
	store.Path = filepath.Join(blocker, "state.json")

	next := sampleState()
	next.LastReportedDiscountPercent[730] = 10
	require.Error(t, store.Replace(next))

	assert.Equal(t, 75, store.Snapshot().LastReportedDiscountPercent[730],
		"in-memory state must not advance when the write fails")
	loaded, err := state.Load(goodPath)
	require.NoError(t, err)
	assert.Equal(t, 75, loaded.LastReportedDiscountPercent[730])
}

func TestStoreSnapshotIsIsolatedCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store, err := state.NewStore(path)
	require.NoError(t, err)
	fixed := time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return fixed }

	require.NoError(t, store.Replace(sampleState()))
	snap := store.Snapshot()
	assert.Equal(t, fixed, snap.UpdatedAt, "Replace stamps UpdatedAt from the store clock")

	// Mutating the snapshot must not leak back into the store.
	snap.Catalog[0].Name = "Mutated"
	snap.LastReportedDiscountPercent[730] = 1
	again := store.Snapshot()
	assert.Equal(t, "Counter-Strike 2", again.Catalog[0].Name)
	assert.Equal(t, 75, again.LastReportedDiscountPercent[730])
}

func TestEmptyStateMarshalsCollectionsNotNull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, state.Save(path, state.State{}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"catalog": []`)
	assert.Contains(t, string(data), `"last_reported_discount_percent": {}`)
}

func TestLastScheduledDigestAtOmittedWhenZeroAndLegacyLoadsZero(t *testing.T) {
	// Zero stamp: the key is omitted entirely, so state files
	// written before the scheduler existed keep their shape.
	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, state.Save(path, state.EmptyState()))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "last_scheduled_digest_at")

	// A pre-scheduler file (no such key) loads as "never ran".
	legacy := filepath.Join(t.TempDir(), "legacy.json")
	require.NoError(t, os.WriteFile(legacy,
		[]byte(`{"version":1,"catalog":[],"last_reported_discount_percent":{},"has_completed_first_digest":true}`), 0o644))
	loaded, err := state.Load(legacy)
	require.NoError(t, err)
	assert.Nil(t, loaded.LastScheduledDigestAt, "no stamp in the file means never ran")
}

func TestLoadLegacyAndEmptyObjectsNormalize(t *testing.T) {
	for _, body := range []string{`{}`, `{"version":1}`} {
		path := filepath.Join(t.TempDir(), "state.json")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
		loaded, err := state.Load(path)
		require.NoError(t, err, "body %s", body)
		assert.Equal(t, 1, loaded.Version)
		assert.NotNil(t, loaded.Catalog)
		assert.NotNil(t, loaded.LastReportedDiscountPercent)
	}
}

func TestLoadDirectoryPathAndEmptyPathsFail(t *testing.T) {
	_, err := state.Load(t.TempDir())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read state file")

	_, err = state.NewStore("")
	assert.ErrorContains(t, err, "state path is required")
	assert.ErrorContains(t, state.Save("", state.State{}), "state path is required")
}
