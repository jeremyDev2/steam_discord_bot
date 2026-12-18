package digest_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/digest"
)

// The rich line format: clickable name, emphasized discount, bold
// current prices, struck-through originals — per region.
func TestFormatLineBoldCurrentStrikethroughOriginal(t *testing.T) {
	e := digest.Entry{
		AppID:              570,
		Name:               "Dota 2",
		TotalReviews:       1_000_000,
		DiscountPercent:    75,
		UAFinalFormatted:   "249 ₴",
		UAInitialFormatted: "996 ₴",
		USFinalFormatted:   "$5.99",
		USInitialFormatted: "$19.99",
	}
	assert.Equal(t,
		"[Dota 2](https://store.steampowered.com/app/570/) — **-75%** — **249 ₴** ~~996 ₴~~ / **$5.99** ~~$19.99~~",
		digest.FormatLine(e))
}

// Without an original price from Steam (empty, or already equal
// to the final price), the line shows just the bold current price
// — never an invented or duplicated struck-through amount.
func TestFormatLineOmitsOriginalWhenMissingOrEqual(t *testing.T) {
	tests := []struct {
		name  string
		entry digest.Entry
		want  string
	}{
		{
			name: "no initials at all",
			entry: digest.Entry{
				AppID: 400, Name: "Game 400", DiscountPercent: 50,
				UAFinalFormatted: "249 ₴", USFinalFormatted: "$5.99",
			},
			want: "[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** / **$5.99**",
		},
		{
			name: "initials equal to finals are not struck through",
			entry: digest.Entry{
				AppID: 400, Name: "Game 400", DiscountPercent: 50,
				UAFinalFormatted: "249 ₴", UAInitialFormatted: "249 ₴",
				USFinalFormatted: "$5.99", USInitialFormatted: "$5.99",
			},
			want: "[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** / **$5.99**",
		},
		{
			name: "original shown only for the region that reported one",
			entry: digest.Entry{
				AppID: 400, Name: "Game 400", DiscountPercent: 50,
				UAFinalFormatted: "249 ₴",
				USFinalFormatted: "$5.99", USInitialFormatted: "$19.99",
			},
			want: "[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **249 ₴** / **$5.99** ~~$19.99~~",
		},
		{
			name: "single-region fallback keeps its original",
			entry: digest.Entry{
				AppID: 12140, Name: "Max Payne", DiscountPercent: 65,
				USFinalFormatted: "$3.49", USInitialFormatted: "$9.99",
			},
			want: "[Max Payne](https://store.steampowered.com/app/12140/) — **-65%** — **$3.49** ~~$9.99~~",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, digest.FormatLine(tt.entry))
		})
	}
}

var embedNow = time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)

func TestBuildEmbedsSingleEmbedPresentation(t *testing.T) {
	plan := digest.Build(manyEntries(3), nil, false, false)
	require.Len(t, plan.Shown, 3)

	embeds := digest.BuildEmbeds(plan, embedNow)
	require.Len(t, embeds, 1, "a normal digest is one compact embed")
	e := embeds[0]
	assert.Equal(t, "Steam Sales Digest", e.Title)
	assert.Equal(t, digest.SteamEmbedColor, e.Color)
	assert.True(t, e.Timestamp.Equal(embedNow), "the embed carries the scan time")
	assert.Equal(t, "3 games", e.Footer)
	assert.Equal(t, strings.Join(plan.Lines, "\n"), e.Description)
	assert.NotContains(t, e.Description, "+0 more")
}

func TestBuildEmbedsFooterSummarisesTruncation(t *testing.T) {
	// Normal cap: 17 candidates, 15 shown, 2 left out. The footer
	// summarises the truncation and the "+N more" line still
	// closes the description, as before.
	plan := digest.Build(manyEntries(17), nil, false, false)
	require.Equal(t, 2, plan.LeftOut)

	embeds := digest.BuildEmbeds(plan, embedNow)
	require.Len(t, embeds, 1)
	assert.Equal(t, "Showing 15 of 17 games • +2 more", embeds[0].Footer)
	lines := strings.Split(embeds[0].Description, "\n")
	require.Len(t, lines, 16)
	assert.Equal(t, "+2 more", lines[len(lines)-1])
}

func TestBuildEmbedsSingularAndNoDeals(t *testing.T) {
	one := digest.Build(manyEntries(1), nil, false, false)
	embeds := digest.BuildEmbeds(one, embedNow)
	require.Len(t, embeds, 1)
	assert.Equal(t, "1 game", embeds[0].Footer)

	none := digest.Build(nil, nil, false, false)
	assert.Empty(t, digest.BuildEmbeds(none, embedNow),
		"no deals means no embeds at all (silence, as before)")
	assert.Empty(t, digest.BuildEmbeds(digest.Plan{}, embedNow))
}

// A long digest packs whole lines into several embeds: every
// description within 4096 runes, no line split or dropped, first
// title plain, continuations marked, and every embed carrying
// the same footer/timestamp/colour.
func TestBuildEmbedsChunksLongDigestWithoutLosingLines(t *testing.T) {
	entries := make([]digest.Entry, 0, 40)
	for _, e := range manyEntries(40) {
		e.Name = fmt.Sprintf("Game %d %s", e.AppID, strings.Repeat("LongGameName", 8))
		entries = append(entries, e)
	}
	plan := digest.Build(entries, nil, true, false)
	require.Len(t, plan.Shown, 40)

	embeds := digest.BuildEmbeds(plan, embedNow)
	require.Greater(t, len(embeds), 1, "40 long lines do not fit one 4096-character description")
	assert.Equal(t, digest.EmbedTitle, embeds[0].Title)
	for i, e := range embeds {
		assert.LessOrEqual(t, len([]rune(e.Description)), digest.EmbedDescriptionLimit,
			"embed %d description within Discord's limit", i)
		assert.Equal(t, digest.SteamEmbedColor, e.Color)
		assert.True(t, e.Timestamp.Equal(embedNow))
		assert.Equal(t, "40 games", e.Footer)
		if i > 0 {
			assert.Equal(t, digest.EmbedTitleContinued, e.Title)
		}
	}

	// Rejoining the descriptions must reproduce every formatted
	// line exactly once, in order: nothing split, nothing lost.
	got := make([]string, 0, len(plan.Lines))
	for _, e := range embeds {
		got = append(got, strings.Split(e.Description, "\n")...)
	}
	assert.Equal(t, plan.Lines, got)
}

func TestEmbedCharCountCountsRunes(t *testing.T) {
	// "—" and "₴" are multibyte: runes, not bytes, are counted.
	e := digest.Embed{Title: "—", Description: "₴₴", Footer: "x"}
	assert.Equal(t, 4, e.CharCount())
}

func embedOf(descriptionRunes int) digest.Embed {
	return digest.Embed{
		Title:       "T",
		Description: strings.Repeat("x", descriptionRunes),
		Footer:      "F",
	}
}

func groupSizes(messages [][]digest.Embed) []int {
	sizes := make([]int, 0, len(messages))
	for _, m := range messages {
		sizes = append(sizes, len(m))
	}
	return sizes
}

func TestChunkEmbedsRespectsMessageLimits(t *testing.T) {
	tests := []struct {
		name   string
		embeds []digest.Embed
		want   []int // embeds per message, in order
	}{
		{
			name:   "empty in, nothing out",
			embeds: nil,
			want:   []int{},
		},
		{
			name:   "small embeds pack into one message",
			embeds: []digest.Embed{embedOf(100), embedOf(100), embedOf(100)},
			want:   []int{3},
		},
		{
			name: "at most ten embeds per message",
			embeds: func() []digest.Embed {
				out := make([]digest.Embed, 12)
				for i := range out {
					out[i] = embedOf(10)
				}
				return out
			}(),
			want: []int{10, 2},
		},
		{
			// Each embed counts 1500+2 towards the 6000 total:
			// three fit (4506), a fourth would exceed it (6008).
			name:   "6000-character total per message",
			embeds: []digest.Embed{embedOf(1500), embedOf(1500), embedOf(1500), embedOf(1500), embedOf(1500)},
			want:   []int{3, 2},
		},
		{
			name:   "near-full descriptions each get their own message",
			embeds: []digest.Embed{embedOf(4000), embedOf(4000), embedOf(4000)},
			want:   []int{1, 1, 1},
		},
		{
			// A single oversized embed is never dropped or split:
			// it stands alone (real digest embeds cannot be this
			// big — descriptions are capped at 4096).
			name:   "oversized single embed stands alone, not dropped",
			embeds: []digest.Embed{embedOf(7000)},
			want:   []int{1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := digest.ChunkEmbeds(tt.embeds)
			assert.Equal(t, tt.want, groupSizes(got))
			for _, msg := range got {
				total := 0
				for _, e := range msg {
					total += e.CharCount()
				}
				if total > digest.EmbedTotalLimit {
					// Only the lone-oversized-embed case may exceed.
					assert.Len(t, msg, 1, "only a single oversized embed may exceed the total")
				}
				assert.LessOrEqual(t, len(msg), digest.EmbedsPerMessageLimit)
			}
			// Nothing dropped, order preserved.
			count := 0
			for _, msg := range got {
				count += len(msg)
			}
			assert.Equal(t, len(tt.embeds), count)
		})
	}
}
