// Package state persists the bot's single JSON state file
// (SPEC.md §4.7): the popular-games catalog plus, per app, the last
// discount percent the bot actually reported in a digest, plus the
// scheduled slot of the last completed automatic weekly digest.
//
// One file, no database — simple and inspectable for a
// single-instance bot. Writes are atomic (temp file in the same
// directory, then rename over state.json), so a crash mid-write can
// never corrupt the previous state. A missing file means "first run
// ever"; a corrupt file is a startup error, never silently reset —
// resetting would forget what was already reported and re-spam sales
// the owner has seen.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
)

// FileName is the state file's name inside the configured data dir.
const FileName = "state.json"

// CurrentVersion is the state format version written by this build.
const CurrentVersion = 1

// State is the whole persisted bot memory.
type State struct {
	Version int `json:"version"`
	// Catalog is the persisted popular-games list. Names here are
	// the display names used in digest lines.
	Catalog []catalog.Game `json:"catalog"`
	// LastReportedDiscountPercent maps app ID -> discount percent
	// last actually reported to the owner. A scanned game is a
	// candidate when it has no record, or its current discount is
	// greater than the recorded one (the sale deepened).
	LastReportedDiscountPercent map[int]int `json:"last_reported_discount_percent"`
	// HasCompletedFirstDigest flips true forever after the first
	// successful digest (which uses the larger first-run cap).
	HasCompletedFirstDigest bool `json:"has_completed_first_digest"`
	// LastScheduledDigestAt is the instant the most recent
	// automatic (scheduled) Monday 09:00 digest was scheduled
	// for, stamped only after that digest posted successfully.
	// The scheduler/pipeline compare it against a slot before
	// running, so restarting the bot can never double-post the
	// same scheduled digest. Nil means no scheduled digest has
	// completed yet; a pointer (with omitempty) is used so that
	// "never" is absent from state.json rather than a zero
	// "0001-01-01" timestamp, and pre-scheduler files load as
	// nil. Manual /digest runs never touch it.
	LastScheduledDigestAt *time.Time `json:"last_scheduled_digest_at,omitempty"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// EmptyState returns the first-run state: version set, empty
// (non-nil) catalog and records, so it marshals as [] / {} rather
// than null.
func EmptyState() State {
	return State{
		Version:                     CurrentVersion,
		Catalog:                     []catalog.Game{},
		LastReportedDiscountPercent: map[int]int{},
	}
}

// Clone returns a deep copy: catalog slice, record map and the
// scheduled-slot pointer are copied so callers can mutate the
// copy without touching the original (or vice versa).
func (s State) Clone() State {
	out := s
	out.Catalog = make([]catalog.Game, len(s.Catalog))
	copy(out.Catalog, s.Catalog)
	out.LastReportedDiscountPercent = make(map[int]int, len(s.LastReportedDiscountPercent))
	for appID, pct := range s.LastReportedDiscountPercent {
		out.LastReportedDiscountPercent[appID] = pct
	}
	if s.LastScheduledDigestAt != nil {
		stamp := *s.LastScheduledDigestAt
		out.LastScheduledDigestAt = &stamp
	}
	out.normalize()
	return out
}

// normalize fills zero-value collection/version fields. It is the
// one place that decides what "empty" looks like on disk.
func (s *State) normalize() {
	if s.Version == 0 {
		s.Version = CurrentVersion
	}
	if s.Catalog == nil {
		s.Catalog = []catalog.Game{}
	}
	if s.LastReportedDiscountPercent == nil {
		s.LastReportedDiscountPercent = map[int]int{}
	}
}

// Load reads the state file at path.
//
//   - Missing file: first run — returns EmptyState, no error.
//   - Corrupt/unreadable file or unknown future version: an error.
//     Startup must fail fast rather than silently reset history.
func Load(path string) (State, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return EmptyState(), nil
	}
	if err != nil {
		return State{}, fmt.Errorf("read state file %q: %w", path, err)
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return State{}, fmt.Errorf("state file %q is corrupt (refusing to reset reported history): %w", path, err)
	}
	if s.Version > CurrentVersion {
		return State{}, fmt.Errorf("state file %q has version %d, this build understands up to %d", path, s.Version, CurrentVersion)
	}
	s.normalize()
	return s, nil
}

// Save writes s to path atomically (see package doc). It creates
// the parent directory if needed. UpdatedAt is stamped with the
// current time when the caller left it zero; otherwise the caller's
// value is kept, which lets Store.Replace control the clock.
func Save(path string, s State) error {
	s = s.Clone()
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = time.Now().UTC()
	}
	return writeAtomic(path, s)
}

// writeAtomic marshals s and replaces path via temp-file + rename
// in the same directory. Renaming within one filesystem is atomic,
// so a reader (or a crash after a partial write) only ever sees the
// old complete file or the new complete file — never a torn one.
func writeAtomic(path string, s State) error {
	if path == "" {
		return fmt.Errorf("state path is required")
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create state directory %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	// On success the rename consumes tmpName and this Remove is a
	// harmless no-op; on failure it cleans up the partial temp file
	// so no ".state-*.tmp" litter is left behind.
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace state file %q: %w", path, err)
	}
	// Best-effort directory sync so the rename itself survives a
	// power loss. Ignored where the platform does not support it.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Store owns the in-memory state plus its file. All access goes
// through Snapshot/Replace under a RWMutex, so a scan running in
// the background and a command handler reading state can never
// race (go test -race is the proof).
type Store struct {
	// Path is the state.json location, e.g. <DATA_DIR>/state.json.
	Path string
	// Now supplies the current time for UpdatedAt stamps. Nil means
	// time.Now. Tests may pin it for deterministic timestamps.
	Now func() time.Time

	mu    sync.RWMutex
	state State
}

// NewStore loads the state file at path (missing = first run) and
// returns a Store ready for use. A corrupt file is an error.
func NewStore(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("state path is required")
	}
	s, err := Load(path)
	if err != nil {
		return nil, err
	}
	return &Store{Path: path, state: s}, nil
}

// Snapshot returns a deep copy of the current state. Mutating the
// copy never affects the store.
func (st *Store) Snapshot() State {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.state.Clone()
}

// Replace atomically persists next as the new state and, only if
// the write succeeds, swaps it into memory. If the write fails the
// in-memory (and on-disk) state is left exactly as it was — that
// pairing is what makes "failed scan advances nothing" true.
func (st *Store) Replace(next State) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	next = next.Clone()
	next.UpdatedAt = st.now()
	if err := writeAtomic(st.Path, next); err != nil {
		return err
	}
	st.state = next.Clone()
	return nil
}

func (st *Store) now() time.Time {
	if st.Now != nil {
		return st.Now()
	}
	return time.Now().UTC()
}
