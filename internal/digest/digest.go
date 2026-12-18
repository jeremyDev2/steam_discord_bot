// Package digest holds the pure digest rules (SPEC.md §4.5–§4.6, §4.8):
// which discounted games are new or deepened enough to report, how they
// sort and cap, how each entry line is formatted, and how lines are
// packed into Discord-sized rich embeds split across messages.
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
	"time"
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

	// Rich-embed presentation limits (Discord embed limits). The
	// digest is normally a single embed; only a long (full:true)
	// digest spills into more embeds and then more messages.
	EmbedTitle            = "Steam Sales Digest"
	EmbedTitleContinued   = "Steam Sales Digest (continued)"
	SteamEmbedColor       = 0x66C0F4 // Steam's light-blue accent colour
	EmbedDescriptionLimit = 4096     // max characters in one embed's description
	EmbedTotalLimit       = 6000     // max combined embed characters per message
	EmbedsPerMessageLimit = 10       // max embeds attached to one message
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
	// Original (pre-discount) formatted prices, shown struck
	// through next to the bold final prices. Empty when Steam
	// returned no initial_formatted (or only for the fallback
	// region); the line then simply omits the struck price.
	UAInitialFormatted string // e.g. "996 ₴"
	USInitialFormatted string // e.g. "$19.99"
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
// digest embed: a Markdown link to the store page, the emphasized
// discount, and Steam's formatted UAH/USD prices with the current
// price in bold and the original price struck through. Example:
//
//	[Game Name](https://store.steampowered.com/app/570/) — **-75%** — **249 ₴** ~~996 ₴~~ / **$5.99** ~~$19.99~~
//
// Single-region fallback: when Steam returned no price for one
// region (cc=ua success:false apps retried with cc=us, or the
// reverse), that side's formatted price is empty and the line
// shows only the price that exists — e.g. "— **-65%** — **$3.49**".
// A price is never duplicated into the other region's slot. When
// Steam returned no original price for a region, that region shows
// just the bold current price.
func FormatLine(e Entry) string {
	ua := formatPrice(e.UAFinalFormatted, e.UAInitialFormatted)
	us := formatPrice(e.USFinalFormatted, e.USInitialFormatted)
	prices := ua
	switch {
	case ua != "" && us != "":
		prices = ua + " / " + us
	case ua == "":
		prices = us
	}
	return fmt.Sprintf("[%s](https://store.steampowered.com/app/%d/) — **-%d%%** — %s",
		SanitizeName(e.Name), e.AppID, e.DiscountPercent, prices)
}

// formatPrice renders one regional price for FormatLine: the final
// price bold, the original struck through after it when Steam
// reported a different original. An empty final price (single-
// region fallback) renders nothing at all.
func formatPrice(final, initial string) string {
	final = cleanPrice(final)
	if final == "" {
		return ""
	}
	if initial = cleanPrice(initial); initial != "" && initial != final {
		return "**" + final + "** ~~" + initial + "~~"
	}
	return "**" + final + "**"
}

// cleanPrice trims a Steam formatted price and flattens any
// newlines, so a stray newline can never break the one-game-per-
// line layout of the embed description.
func cleanPrice(s string) string {
	r := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")
	return strings.TrimSpace(r.Replace(s))
}

// Embed is one rich Discord embed of a digest, in transport-neutral
// form: the pipeline hands these to the bot.MessageSender seam,
// whose production adapter translates them to discordgo embeds.
// Title/Description/Footer are the fields Discord counts towards
// its 6000-character per-message total (no author is used).
type Embed struct {
	Title       string
	Description string
	Color       int
	Timestamp   time.Time
	Footer      string
}

// CharCount is the number of characters Discord counts this embed
// towards the 6000-character per-message total, in runes.
func (e Embed) CharCount() int {
	return runeLen(e.Title) + runeLen(e.Description) + runeLen(e.Footer)
}

func runeLen(s string) int { return len([]rune(s)) }

// BuildEmbeds renders a decided Plan as rich embeds: the shown
// entries (plus the "+N more" line when truncated) packed whole
// into embed descriptions of at most EmbedDescriptionLimit
// characters, never splitting a line and never dropping a deal.
// The first embed carries EmbedTitle, continuations carry
// EmbedTitleContinued; every embed carries the Steam accent
// colour, the scan timestamp now, and a footer summarising how
// many games are shown (and, when truncated, "+N more"). A plan
// with nothing shown produces no embeds — "send nothing" stays
// decided by len(plan.Shown) == 0, exactly as before.
func BuildEmbeds(plan Plan, now time.Time) []Embed {
	if len(plan.Shown) == 0 {
		return nil
	}
	lines := make([]string, 0, len(plan.Shown)+1)
	for _, e := range plan.Shown {
		lines = append(lines, FormatLine(e))
	}
	if plan.LeftOut > 0 {
		lines = append(lines, MoreLine(plan.LeftOut))
	}

	descriptions := ChunkLines(lines, EmbedDescriptionLimit)
	footer := footerText(plan)
	embeds := make([]Embed, 0, len(descriptions))
	for i, description := range descriptions {
		title := EmbedTitle
		if i > 0 {
			title = EmbedTitleContinued
		}
		embeds = append(embeds, Embed{
			Title:       title,
			Description: description,
			Color:       SteamEmbedColor,
			Timestamp:   now,
			Footer:      footer,
		})
	}
	return embeds
}

// footerText summarises a plan for the embed footer: the shown
// count, and — when the cap truncated the list — the total and
// the "+N more" left out, e.g. "Showing 20 of 23 games • +3 more".
func footerText(plan Plan) string {
	shown := len(plan.Shown)
	if plan.LeftOut > 0 {
		return fmt.Sprintf("Showing %d of %d games • +%d more", shown, shown+plan.LeftOut, plan.LeftOut)
	}
	if shown == 1 {
		return "1 game"
	}
	return fmt.Sprintf("%d games", shown)
}

// ChunkEmbeds groups embeds into messages respecting Discord's
// limits: at most EmbedsPerMessageLimit embeds per message and at
// most EmbedTotalLimit combined characters (see Embed.CharCount)
// per message, preserving order. A single embed that on its own
// exceeds the total limit stands alone unsplit rather than being
// dropped — real digest embeds never do (descriptions are already
// capped at EmbedDescriptionLimit).
func ChunkEmbeds(embeds []Embed) [][]Embed {
	if len(embeds) == 0 {
		return nil
	}
	messages := make([][]Embed, 0, 1)
	var current []Embed
	currentChars := 0
	flush := func() {
		if len(current) == 0 {
			return
		}
		messages = append(messages, current)
		current = nil
		currentChars = 0
	}
	for _, e := range embeds {
		if len(current) > 0 && (len(current) >= EmbedsPerMessageLimit || currentChars+e.CharCount() > EmbedTotalLimit) {
			flush()
		}
		current = append(current, e)
		currentChars += e.CharCount()
	}
	flush()
	return messages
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
