package digest_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/digest"
)

// entry builds a discounted entry with the example prices from the
// spec, overridable per field where a test needs it.
func entry(appID int, reviews, discount int) digest.Entry {
	return digest.Entry{
		AppID:            appID,
		Name:             fmt.Sprintf("Game %d", appID),
		TotalReviews:     reviews,
		DiscountPercent:  discount,
		UAFinalFormatted: "249 ₴",
		USFinalFormatted: "$5.99",
	}
}

func TestIsCandidateSelectionTable(t *testing.T) {
	// Every row of the SPEC.md §4.5 selection table that the
	// digest package decides: candidate or not, from the current
	// discount and the last-reported record.
	tests := []struct {
		name     string
		discount int
		last     map[int]int
		want     bool
	}{
		{name: "new sale, no record", discount: 50, last: map[int]int{}, want: true},
		{name: "first run (nil records), any discount", discount: 10, last: nil, want: true},
		{name: "deepened 50 -> 75", discount: 75, last: map[int]int{400: 50}, want: true},
		{name: "steady sale 75 == 75 does not repeat", discount: 75, last: map[int]int{400: 75}},
		{name: "shallower 75 -> 50 same sale does not repeat", discount: 50, last: map[int]int{400: 75}},
		{name: "sale ended (0) is never a candidate", discount: 0, last: map[int]int{400: 75}},
		{name: "no discount and no record", discount: 0, last: map[int]int{}},
		{name: "record for a different game does not count", discount: 50, last: map[int]int{401: 90}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, digest.IsCandidate(entry(400, 20_000, tt.discount), tt.last))
		})
	}
}

func TestSelectCandidatesSortsByReviewsDescThenAppID(t *testing.T) {
	entries := []digest.Entry{
		entry(403, 30_000, 50),
		entry(401, 50_000, 50),
		entry(404, 10_000, 50),
		entry(402, 30_000, 50), // tie with 403: lower app ID first
		entry(405, 99_000, 0),  // not discounted: filtered out
		entry(406, 99_000, 50), // steady: filtered out below
	}
	last := map[int]int{406: 50}

	got := digest.SelectCandidates(entries, last)

	require.Len(t, got, 4)
	var ids []int
	for _, e := range got {
		ids = append(ids, e.AppID)
	}
	assert.Equal(t, []int{401, 402, 403, 404}, ids,
		"total reviews descending, app ID ascending on ties")

	// The caller's slice order must be untouched.
	assert.Equal(t, 403, entries[0].AppID)
	assert.Equal(t, 401, entries[1].AppID)
}

func TestCap(t *testing.T) {
	tests := []struct {
		name    string
		full    bool
		isFirst bool
		want    int
	}{
		{name: "normal digest caps at 15", want: 15},
		{name: "first digest caps at 20", isFirst: true, want: 20},
		{name: "full removes the normal cap", full: true, want: 0},
		{name: "full overrides the first cap", full: true, isFirst: true, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, digest.Cap(tt.full, tt.isFirst))
		})
	}
}

// manyEntries builds n discounted, candidate games with strictly
// decreasing review counts by app ID, so sorted order is 400, 401…
func manyEntries(n int) []digest.Entry {
	entries := make([]digest.Entry, 0, n)
	for i := 0; i < n; i++ {
		entries = append(entries, entry(400+i, 100_000-i*1000, 25))
	}
	return entries
}

func TestBuildCapsAndMoreLine(t *testing.T) {
	tests := []struct {
		name        string
		candidates  int
		full        bool
		isFirst     bool
		wantShown   int
		wantLeftOut int
	}{
		{name: "normal cap 15 of 17", candidates: 17, wantShown: 15, wantLeftOut: 2},
		{name: "first cap 20 of 23", candidates: 23, isFirst: true, wantShown: 20, wantLeftOut: 3},
		{name: "normal exactly at cap: no left out", candidates: 15, wantShown: 15},
		{name: "first exactly at cap: no left out", candidates: 20, isFirst: true, wantShown: 20},
		{name: "under the cap shows everything", candidates: 14, wantShown: 14},
		{name: "full shows all 30, no cap", candidates: 30, full: true, wantShown: 30},
		{name: "full on first digest shows all 30", candidates: 30, full: true, isFirst: true, wantShown: 30},
		{name: "zero candidates, zero lines", candidates: 0, wantShown: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := digest.Build(manyEntries(tt.candidates), nil, tt.full, tt.isFirst)

			assert.Len(t, plan.Candidates, tt.candidates)
			assert.Len(t, plan.Shown, tt.wantShown)
			assert.Equal(t, tt.wantLeftOut, plan.LeftOut)

			wantLines := tt.wantShown
			if tt.wantLeftOut > 0 {
				wantLines++
				assert.Equal(t, fmt.Sprintf("+%d more", tt.wantLeftOut), plan.Lines[len(plan.Lines)-1],
					"the +N more line is the final line")
			}
			assert.Len(t, plan.Lines, wantLines)
			if tt.wantShown > 0 {
				// Highest review count (app 400) is shown first.
				assert.Equal(t, 400, plan.Shown[0].AppID)
			}
		})
	}
}

func TestBuildFirstRunAndSteadySecondRun(t *testing.T) {
	entries := manyEntries(5)

	// First run, no saved state: every discounted game qualifies.
	first := digest.Build(entries, nil, false, true)
	require.Len(t, first.Shown, 5)

	// Simulate "those 5 were reported at 25%" — rebuilding with
	// those records must select nothing (no repeats).
	last := map[int]int{}
	for _, e := range first.Shown {
		last[e.AppID] = e.DiscountPercent
	}
	second := digest.Build(entries, last, false, false)
	assert.Empty(t, second.Candidates)
	assert.Empty(t, second.Lines, "no candidates means no lines, so nothing is posted")

	// One game deepens to 60%: exactly that game is a candidate.
	entries[2].DiscountPercent = 60
	third := digest.Build(entries, last, false, false)
	require.Len(t, third.Shown, 1)
	assert.Equal(t, 402, third.Shown[0].AppID)
}

func TestFormatLineExact(t *testing.T) {
	e := digest.Entry{
		AppID:            570,
		Name:             "Dota 2",
		TotalReviews:     1_000_000,
		DiscountPercent:  75,
		UAFinalFormatted: "249 ₴",
		USFinalFormatted: "$5.99",
	}
	assert.Equal(t,
		"[Dota 2](https://store.steampowered.com/app/570/) — **-75%** — **249 ₴** / **$5.99**",
		digest.FormatLine(e))
}

func TestFormatLineTrimsPricesAndSanitizesName(t *testing.T) {
	e := entry(400, 10_000, 50)
	e.Name = "Half-Life [Game]\nAlex"
	e.UAFinalFormatted = "  10 ₴ "
	e.USFinalFormatted = " $0.50\n"

	line := digest.FormatLine(e)
	assert.Equal(t,
		"[Half-Life (Game) Alex](https://store.steampowered.com/app/400/) — **-50%** — **10 ₴** / **$0.50**",
		line)
	assert.NotContains(t, line, "\n", "one game per line, always")
}

// Single-region fallback games (Steam returned success:false for
// cc=ua, so only cc=us data exists — app 12140 in production) show
// only the price that exists, never a duplicated currency.
func TestFormatLineSingleRegionFallback(t *testing.T) {
	usOnly := digest.Entry{
		AppID:            12140,
		Name:             "Max Payne",
		DiscountPercent:  65,
		USFinalFormatted: "$3.49",
	}
	assert.Equal(t,
		"[Max Payne](https://store.steampowered.com/app/12140/) — **-65%** — **$3.49**",
		digest.FormatLine(usOnly))

	uaOnly := usOnly
	uaOnly.UAFinalFormatted = "100 ₴"
	uaOnly.USFinalFormatted = ""
	assert.Equal(t,
		"[Max Payne](https://store.steampowered.com/app/12140/) — **-65%** — **100 ₴**",
		digest.FormatLine(uaOnly))
}

func TestSanitizeName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain name unchanged", in: "Portal 2", want: "Portal 2"},
		{name: "brackets become parentheses", in: "Game [Ed.]", want: "Game (Ed.)"},
		{name: "newlines and CR become spaces", in: "A\nB\r\nC\rD", want: "A B C D"},
		{name: "surrounding space trimmed", in: "  Game  ", want: "Game"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, digest.SanitizeName(tt.in))
		})
	}
}

func TestMoreLine(t *testing.T) {
	assert.Equal(t, "+1 more", digest.MoreLine(1))
	assert.Equal(t, "+12 more", digest.MoreLine(12))
}

func TestChunkLinesEmptyAndSingle(t *testing.T) {
	assert.Empty(t, digest.ChunkLines(nil, 2000))
	assert.Empty(t, digest.ChunkLines([]string{}, 2000))
	assert.Equal(t, []string{"one line"}, digest.ChunkLines([]string{"one line"}, 2000))
	assert.Equal(t, []string{"one line"}, digest.ChunkLines([]string{"one line"}, 0),
		"a non-positive limit falls back to Discord's 2000")
	// Empty lines carry nothing to post and are skipped.
	assert.Equal(t, []string{"a"}, digest.ChunkLines([]string{"", "a", ""}, 2000))
}

func TestChunkLinesJoinsWithNewlinesUnderLimit(t *testing.T) {
	got := digest.ChunkLines([]string{"a", "b", "c"}, 2000)
	assert.Equal(t, []string{"a\nb\nc"}, got)
}

func TestChunkLinesExactLimitBoundary(t *testing.T) {
	// 1000 + 1 newline + 999 = exactly 2000 runes: still one message.
	a := strings.Repeat("a", 1000)
	b := strings.Repeat("b", 999)
	got := digest.ChunkLines([]string{a, b}, 2000)
	require.Len(t, got, 1)
	assert.Equal(t, 2000, len([]rune(got[0])))

	// One character more forces the second line into its own message.
	bLong := b + "b"
	got = digest.ChunkLines([]string{a, bLong}, 2000)
	require.Len(t, got, 2)
	assert.Equal(t, a, got[0])
	assert.Equal(t, bLong, got[1])
}

func TestChunkLinesNeverSplitsALine(t *testing.T) {
	lines := []string{
		strings.Repeat("x", 900),
		strings.Repeat("y", 900),
		strings.Repeat("z", 900),
		"+1 more",
	}
	got := digest.ChunkLines(lines, 2000)
	require.Len(t, got, 2, "900+900 fits one message; the third line and +N more go to the next")

	for _, msg := range got {
		assert.LessOrEqual(t, len([]rune(msg)), 2000)
	}
	// Rejoining the messages with newlines must reproduce the
	// input lines exactly: nothing split, nothing lost or moved.
	assert.Equal(t, strings.Join(lines, "\n"), strings.Join(got, "\n"))
	assert.Contains(t, got[1], "+1 more", "the +N more line chunks like any other line")
}

func TestChunkLinesCountsRunesNotBytes(t *testing.T) {
	// "—" is 3 bytes in UTF-8 but 1 character. 2000 of them are
	// 2000 runes (fits) but 6000 bytes (would not fit a byte count).
	line := strings.Repeat("—", 2000)
	require.Equal(t, 6000, len(line), "precondition: the line is 6000 bytes")
	got := digest.ChunkLines([]string{line}, 2000)
	require.Len(t, got, 1, "runes are counted, so the line fits exactly at the limit")

	// 2001 runes do not fit alongside anything; the line still
	// stands alone unsplit rather than being cut in two.
	got = digest.ChunkLines([]string{line + "—", "next"}, 2000)
	require.Len(t, got, 2)
	assert.Equal(t, line+"—", got[0])
	assert.Equal(t, "next", got[1])
}

func TestChunkLinesOversizedLineStandsAlone(t *testing.T) {
	big := strings.Repeat("g", 2500)
	got := digest.ChunkLines([]string{"before", big, "after"}, 2000)
	assert.Equal(t, []string{"before", big, "after"}, got,
		"an over-limit line is never split; it gets a message of its own")
}
