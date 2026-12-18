// Package digest holds the pure digest rules (SPEC.md §4.5–§4.6, §4.8):
// which discounted games are new or deepened enough to report, how they
// sort and cap, how each entry line is formatted, and how lines are
// packed into Discord-sized messages.
//
// "Pure" means data in, data out, no I/O: the pipeline package scans
// Steam prices and posts the result, and this package decides what
// that result should look like. Keeping the rules here makes them
// trivially testable with table-driven tests and easy to read.
package digest

import (
	"fmt"
	"sort"
	"strings"
)

// Entry caps (SPEC.md §4.6). A normal digest shows at most the top 15
// candidates; the very first digest ever shows up to 20 so the owner
// gets a useful overview; /digest with full:true has no cap.
const (
	NormalCap = 15
	FirstCap  = 20

	// DiscordMessageLimit is Discord's maximum message length, in
	// characters. Digest messages must never exceed it (see
	// ChunkLines).
	DiscordMessageLimit = 2000
)

// Entry is one currently discounted game, reduced to the fields a
// digest line and the selection rules need. The pipeline builds
// these from scan results: the name is the persisted catalog name
// (the display name, SPEC.md §4.3) and the prices are Steam's own
// formatted final prices, used verbatim.
type Entry struct {
	AppID            int
	Name             string
	TotalReviews     int // positive + negative reviews, for sorting
	DiscountPercent  int
	UAFinalFormatted string // e.g. "249 ₴"; empty only for single-region fallback games
	USFinalFormatted string // e.g. "$5.99"; empty only for single-region fallback games
}

// Plan is one digest, fully decided before anything is posted: the
// qualifying candidates in display order, the slice actually shown
// after capping, how many were left out, and the ready-to-send
// lines (entries plus the "+N more" line when truncated).
type Plan struct {
	Candidates []Entry
	Shown      []Entry
	LeftOut    int
	Lines      []string
}

// Cap returns the entry cap for a digest: 0 means "no cap". The
// full option overrides both the normal and the first-digest cap.
func Cap(full, isFirst bool) int {
	if full {
		return 0
	}
	if isFirst {
		return FirstCap
	}
	return NormalCap
}

// IsCandidate reports whether e should appear in the next digest
// (SPEC.md §4.5): it must currently be discounted, and either it
// has no last-reported record (the sale started since the last
// digest) or its discount has deepened beyond the recorded one.
// A steady sale (equal) or a shallower one (recorded > current)
// is not reported again.
func IsCandidate(e Entry, lastReported map[int]int) bool {
	if e.DiscountPercent <= 0 {
		return false
	}
	recorded, ok := lastReported[e.AppID]
	if !ok {
		return true
	}
	return e.DiscountPercent > recorded
}

// SelectCandidates filters entries to candidates and sorts them by
// total reviews descending, most popular first, with app ID
// ascending as a deterministic tie-break. The input slice is not
// modified.
func SelectCandidates(entries []Entry, lastReported map[int]int) []Entry {
	candidates := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if IsCandidate(e, lastReported) {
			candidates = append(candidates, e)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].TotalReviews != candidates[j].TotalReviews {
			return candidates[i].TotalReviews > candidates[j].TotalReviews
		}
		return candidates[i].AppID < candidates[j].AppID
	})
	return candidates
}

// Build decides a whole digest: select candidates, apply the cap
// for this run (full / first / normal), and format the lines,
// appending one "+N more" line when the cap left entries out.
// Zero candidates produces zero lines — "send nothing" is decided
// by checking len(plan.Lines) == 0, never by posting empty text.
func Build(entries []Entry, lastReported map[int]int, full, isFirst bool) Plan {
	candidates := SelectCandidates(entries, lastReported)

	shown := candidates
	leftOut := 0
	if cap := Cap(full, isFirst); cap > 0 && len(candidates) > cap {
		shown = append([]Entry(nil), candidates[:cap]...)
		leftOut = len(candidates) - cap
	}

	lines := make([]string, 0, len(shown)+1)
	for _, e := range shown {
		lines = append(lines, FormatLine(e))
	}
	if leftOut > 0 {
		lines = append(lines, MoreLine(leftOut))
	}

	return Plan{Candidates: candidates, Shown: shown, LeftOut: leftOut, Lines: lines}
}

// MoreLine is the final line appended when the cap truncated the
// list (SPEC.md §4.6), e.g. "+3 more".
func MoreLine(leftOut int) string {
	return fmt.Sprintf("+%d more", leftOut)
}

// FormatLine renders one entry exactly as it appears in the
// channel: a Markdown link to the store page, the discount, and
// Steam's formatted UAH/USD final prices. Example:
//
//	[Game Name](https://store.steampowered.com/app/570/) — -75% — 249 ₴ / $5.99
//
// Single-region fallback: when Steam returned no price for one
// region (cc=ua success:false apps retried with cc=us, or the
// reverse), that side's formatted price is empty and the line
// shows only the price that exists — e.g. "— -65% — $3.49". A
// price is never duplicated into the other region's slot.
func FormatLine(e Entry) string {
	ua := strings.TrimSpace(e.UAFinalFormatted)
	us := strings.TrimSpace(e.USFinalFormatted)
	prices := ua
	switch {
	case ua != "" && us != "":
		prices = ua + " / " + us
	case ua == "":
		prices = us
	}
	return fmt.Sprintf("[%s](https://store.steampowered.com/app/%d/) — -%d%% — %s",
		SanitizeName(e.Name), e.AppID, e.DiscountPercent, prices)
}

// SanitizeName makes a display name safe to embed in Markdown link
// text: square brackets become parentheses (a stray "]" would end
// the link early) and newlines become spaces (a digest must stay
// one game per line).
func SanitizeName(name string) string {
	r := strings.NewReplacer(
		"[", "(",
		"]", ")",
		"\r\n", " ",
		"\n", " ",
		"\r", " ",
	)
	return strings.TrimSpace(r.Replace(name))
}

// ChunkLines packs whole lines greedily into messages of at most
// limit characters, joined by newlines, preserving order. A line
// is never split across messages (SPEC.md §4.8). A limit <= 0
// selects DiscordMessageLimit.
//
// Lengths are counted in runes, not bytes: "—" and "₴" are
// multi-byte in UTF-8, so len(s) would over-count real characters
// and post shorter messages than Discord allows (or, worse, the
// inverse confusion in reverse). len([]rune(s)) is the character
// count Discord applies its limit to.
//
// A single line longer than the limit cannot be split without
// breaking the "never split a line" rule, so it is placed alone
// in its own message. Real digest lines (a name plus prices)
// never approach 2000 characters; this case is only a guard.
func ChunkLines(lines []string, limit int) []string {
	if limit <= 0 {
		limit = DiscordMessageLimit
	}

	messages := make([]string, 0, 1)
	var current []string
	currentRunes := 0
	flush := func() {
		if len(current) == 0 {
			return
		}
		messages = append(messages, strings.Join(current, "\n"))
		current = nil
		currentRunes = 0
	}

	for _, line := range lines {
		if line == "" {
			continue // nothing to post; an empty line would only waste a character
		}
		lineRunes := len([]rune(line))
		if len(current) > 0 {
			// +1 accounts for the newline joining this line.
			if currentRunes+1+lineRunes > limit {
				flush()
			} else {
				current = append(current, line)
				currentRunes += 1 + lineRunes
				continue
			}
		}
		current = []string{line}
		currentRunes = lineRunes
	}
	flush()
	return messages
}
