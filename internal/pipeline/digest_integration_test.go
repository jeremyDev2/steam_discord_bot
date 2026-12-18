package pipeline_test

// Integration tests for /digest end to end: fake SteamSpy and
// Steam appdetails servers (httptest, reused from
// integration_test.go), a fake Discord channel sender recording
// every message, the real bot dispatch (owner check included),
// and a real state.json in a temp directory. No network.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/pipeline"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

const testChannelID = "111222333444555666"

// --- fake Discord channel sender -----------------------------------

type sentMessage struct {
	channelID string
	message   bot.Message
}

// fakeSender records posted channel messages. failOnCall (1-based,
// 0 = never) makes that call fail instead of recording, simulating
// a Discord post error.
type fakeSender struct {
	mu         sync.Mutex
	messages   []sentMessage
	calls      int
	failOnCall int
}

func (f *fakeSender) SendMessage(channelID string, message bot.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.failOnCall > 0 && f.calls == f.failOnCall {
		return fmt.Errorf("fake discord: post failed")
	}
	f.messages = append(f.messages, sentMessage{channelID: channelID, message: message})
	return nil
}

func (f *fakeSender) sent() []sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMessage(nil), f.messages...)
}

func (f *fakeSender) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeSender) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = nil
	f.calls = 0
	f.failOnCall = 0
}

// lines flattens every posted message into lines: plain-content
// messages (the failure notices) contribute their content, digest
// messages contribute each embed's description lines in order.
func (f *fakeSender) lines() []string {
	var out []string
	for _, m := range f.sent() {
		if m.message.Content != "" {
			out = append(out, strings.Split(m.message.Content, "\n")...)
		}
		for _, e := range m.message.Embeds {
			out = append(out, strings.Split(e.Description, "\n")...)
		}
	}
	return out
}

// assertMessagesWithinEmbedLimits checks every recorded message
// against Discord's rich-embed limits: message content ≤ 2000
// characters (when used), at most 10 embeds per message, each
// embed description ≤ 4096 characters, and at most 6000 combined
// embed characters (title + description + footer) per message.
func assertMessagesWithinEmbedLimits(t *testing.T, msgs []sentMessage) {
	t.Helper()
	for _, m := range msgs {
		assert.Equal(t, testChannelID, m.channelID, "posts go to the configured channel")
		assert.LessOrEqual(t, len([]rune(m.message.Content)), 2000, "message content limit")
		assert.LessOrEqual(t, len(m.message.Embeds), 10, "at most 10 embeds per message")
		total := 0
		for _, e := range m.message.Embeds {
			assert.LessOrEqual(t, len([]rune(e.Description)), 4096, "embed description limit")
			total += len([]rune(e.Title)) + len([]rune(e.Description)) + len([]rune(e.FooterText))
		}
		assert.LessOrEqual(t, total, 6000, "combined embed characters per message")
	}
}

// embeds flattens every embed across every posted message, in
// posting order.
func (f *fakeSender) embeds() []bot.Embed {
	var out []bot.Embed
	for _, m := range f.sent() {
		out = append(out, m.message.Embeds...)
	}
	return out
}

// --- fake world builder --------------------------------------------

// digestGameSpec describes one popular paid base game in the fake
// world: review count (popularity/sort key), current discount and
// Steam's formatted final prices.
type digestGameSpec struct {
	appID    int
	name     string
	reviews  int
	discount int
	uaFinal  string
	usFinal  string
}

func discountedSpec(appID, reviews, discount int) digestGameSpec {
	return digestGameSpec{
		appID: appID, name: fmt.Sprintf("Game %d", appID), reviews: reviews,
		discount: discount, uaFinal: "249 ₴", usFinal: "$5.99",
	}
}

func (s digestGameSpec) catalogGame() catalog.Game {
	return catalog.Game{AppID: s.appID, Name: s.name, Positive: s.reviews, TotalReviews: s.reviews}
}

// locked setters so a test can mutate the fake world between
// digest runs (deepening discount, Steam recovering, …).
func (f *fakeSteam) setBody(key, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bodies == nil {
		f.bodies = map[string]string{}
	}
	f.bodies[key] = body
}

func (f *fakeSteam) setDiscount(spec digestGameSpec) {
	ua := priceBody(1000, 500, spec.uaFinal, spec.discount)
	us := priceBody(1999, 599, spec.usFinal, spec.discount)
	f.setBody(fmt.Sprintf("%d|ua", spec.appID), appDetailsBody(spec.appID, "game", false, &ua))
	f.setBody(fmt.Sprintf("%d|us", spec.appID), appDetailsBody(spec.appID, "game", false, &us))
}

func (f *fakeSteam) setStatus(key string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status == nil {
		f.status = map[string]int{}
	}
	f.status[key] = status
}

// newDigestWorld builds the fake SteamSpy + Steam servers for
// specs and a pipeline.Service on top of store.
func newDigestWorld(t *testing.T, store *state.Store, specs []digestGameSpec) (*pipeline.Service, *fakeSteamSpy, *fakeSteam, func()) {
	t.Helper()

	var page strings.Builder
	page.WriteString("{")
	for i, s := range specs {
		if i > 0 {
			page.WriteString(",")
		}
		nameJSON, err := json.Marshal(s.name)
		require.NoError(t, err)
		fmt.Fprintf(&page, `%q:{"appid":%d,"name":%s,"positive":%d,"negative":0}`,
			fmt.Sprint(s.appID), s.appID, nameJSON, s.reviews)
	}
	page.WriteString("}")
	spy := &fakeSteamSpy{pages: map[int]string{0: page.String()}}

	st := &fakeSteam{bodies: map[string]string{}}
	for _, s := range specs {
		ua := priceBody(1000, 500, s.uaFinal, s.discount)
		us := priceBody(1999, 599, s.usFinal, s.discount)
		st.bodies[fmt.Sprintf("%d|ua", s.appID)] = appDetailsBody(s.appID, "game", false, &ua)
		st.bodies[fmt.Sprintf("%d|us", s.appID)] = appDetailsBody(s.appID, "game", false, &us)
	}

	spyServer := httptest.NewServer(http.HandlerFunc(spy.handler))
	steamServer := httptest.NewServer(http.HandlerFunc(st.handler))
	svc := pipeline.New(
		catalog.NewClientWithHTTP(fastHTTP(spyServer.URL)),
		steam.NewClientWithHTTP(fastHTTP(steamServer.URL)),
		store,
		discardLogger(),
	)
	return svc, spy, st, func() { spyServer.Close(); steamServer.Close() }
}

// specsToCatalog builds the persisted catalog matching specs, for
// seeding a store that already has a catalog (normal digests).
func specsToCatalog(specs []digestGameSpec) []catalog.Game {
	games := make([]catalog.Game, 0, len(specs))
	for _, s := range specs {
		games = append(games, s.catalogGame())
	}
	return games
}

// seedStore writes seed (used verbatim) as the store's state file.
func seedStore(t *testing.T, seed *state.State) (*state.Store, string) {
	t.Helper()
	return newStore(t, seed)
}

// dispatchDigest runs /digest through the real bot dispatch —
// owner check, ephemeral reply text — with the given sender.
func dispatchDigest(t *testing.T, svc *pipeline.Service, sender *fakeSender, userID string, full bool) string {
	t.Helper()
	b := bot.New(ownerID, nil, discardLogger())
	b.Register("digest", svc.DigestHandler(sender, testChannelID))
	reply, err := b.Dispatch(context.Background(), bot.Request{UserID: userID, Command: "digest", Full: full})
	require.NoError(t, err)
	return reply
}

func stateBytes(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

// --- scenarios ------------------------------------------------------

// First run ever (empty store, no persisted catalog): /digest
// refreshes the catalog from SteamSpy, then posts all current
// qualifying discounts capped at 20, sorted by reviews desc,
// with a "+N more" line — and records only the 20 sent.
func TestIntegrationDigestFirstRunCapsAt20(t *testing.T) {
	specs := make([]digestGameSpec, 0, 23)
	for i := 0; i < 23; i++ {
		// Reviews increase with app ID, so sorted order is the
		// reverse of app-ID order — sorting is really exercised.
		specs = append(specs, discountedSpec(400+i, 20_000+i*1000, 50))
	}
	store, path := seedStore(t, nil)
	svc, spy, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 20 games.", reply)

	msgs := sender.sent()
	require.NotEmpty(t, msgs)
	assertMessagesWithinEmbedLimits(t, msgs)

	lines := sender.lines()
	require.Len(t, lines, 21, "20 entries + the +N more line, in a single digest")
	assert.Equal(t,
		"[Game 422](https://store.steampowered.com/app/422/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
		lines[0], "most-reviewed game first, in the digest embed")
	assert.Equal(t,
		"[Game 403](https://store.steampowered.com/app/403/) — **-50%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
		lines[19])
	assert.Equal(t, "+3 more", lines[20])

	assert.Equal(t, []int{0, 1}, spy.pagesRequested(),
		"no persisted catalog on first run: SteamSpy is fetched (page 0, then the empty page 1)")

	reloaded, err := state.Load(path)
	require.NoError(t, err)
	assert.True(t, reloaded.HasCompletedFirstDigest)
	assert.Len(t, reloaded.Catalog, 23, "the refreshed catalog is persisted")
	require.Len(t, reloaded.LastReportedDiscountPercent, 20,
		"only the 20 sent games are recorded as reported")
	assert.Equal(t, 50, reloaded.LastReportedDiscountPercent[422])
	assert.NotContains(t, reloaded.LastReportedDiscountPercent, 400,
		"the capped-out games (400, 401, 402) stay unreported")
	assert.NotContains(t, reloaded.LastReportedDiscountPercent, 402)
}

// A steady second run posts nothing; a deepened discount is
// reported again, alone.
func TestIntegrationDigestSteadyThenDeepened(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
		discountedSpec(402, 10_000, 50),
	}
	store, _ := seedStore(t, nil)
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 3 games.", reply)
	require.Len(t, sender.lines(), 3)

	// Identical data again: nothing new, nothing posted.
	sender.reset()
	reply = dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "No new discounts.", reply)
	assert.Empty(t, sender.sent(), "a steady sale must not repeat")

	// Game 401 deepens 50% -> 75% with new formatted prices.
	st.setDiscount(digestGameSpec{
		appID: 401, name: "Game 401", reviews: 20_000, discount: 75,
		uaFinal: "100 ₴", usFinal: "$2.99",
	})
	reply = dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 1 game.", reply)
	assert.Equal(t,
		[]string{"[Game 401](https://store.steampowered.com/app/401/) — **-75%** — **100 ₴** ~~10 ₴~~ / **$2.99** ~~$19.99~~"},
		sender.lines(), "only the deepened game is reported")

	snap := store.Snapshot()
	assert.Equal(t, 75, snap.LastReportedDiscountPercent[401])
	assert.Equal(t, 50, snap.LastReportedDiscountPercent[400], "unrelated records are untouched")
}

// Normal (non-first) digest caps at 15; the capped-out candidates
// remain unreported and surface in the next digest.
func TestIntegrationDigestNormalCapThenRemainder(t *testing.T) {
	specs := make([]digestGameSpec, 0, 17)
	for i := 0; i < 17; i++ {
		specs = append(specs, discountedSpec(400+i, 20_000+i*1000, 25))
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)
	svc, spy, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 15 games.", reply)
	lines := sender.lines()
	require.Len(t, lines, 16)
	assert.Equal(t, "+2 more", lines[15])
	assert.Empty(t, spy.pagesRequested(),
		"with a persisted catalog, /digest reuses it and never calls SteamSpy")
	require.Len(t, store.Snapshot().LastReportedDiscountPercent, 15)

	// Second run: the two capped-out (least-reviewed) games only.
	sender.reset()
	reply = dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 2 games.", reply)
	assert.Equal(t, []string{
		"[Game 401](https://store.steampowered.com/app/401/) — **-25%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
		"[Game 400](https://store.steampowered.com/app/400/) — **-25%** — **249 ₴** ~~10 ₴~~ / **$5.99** ~~$19.99~~",
	}, sender.lines())
	require.Len(t, store.Snapshot().LastReportedDiscountPercent, 17)

	// Third run: everything reported, silence.
	sender.reset()
	reply = dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "No new discounts.", reply)
	assert.Empty(t, sender.sent())
}

// full:true removes the cap entirely.
func TestIntegrationDigestFullSendsEverything(t *testing.T) {
	specs := make([]digestGameSpec, 0, 17)
	for i := 0; i < 17; i++ {
		specs = append(specs, discountedSpec(400+i, 20_000+i*1000, 25))
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, true)
	assert.Equal(t, "Digest sent: 17 games.", reply)
	lines := sender.lines()
	require.Len(t, lines, 17)
	for _, line := range lines {
		assert.NotEqual(t, "+0 more", line)
		assert.False(t, strings.HasPrefix(line, "+"), "no +N more line when nothing was left out: %s", line)
	}
	require.Len(t, store.Snapshot().LastReportedDiscountPercent, 17)
}

// No qualifying discounts: nothing is posted to the channel at
// all, and the ephemeral reply says so.
func TestIntegrationDigestNoQualifyingPostsNothing(t *testing.T) {
	specs := []digestGameSpec{
		{appID: 400, name: "Game 400", reviews: 30_000, discount: 0, uaFinal: "996 ₴", usFinal: "$19.99"},
		{appID: 401, name: "Game 401", reviews: 20_000, discount: 0, uaFinal: "500 ₴", usFinal: "$9.99"},
	}
	store, _ := seedStore(t, nil)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "No new discounts.", reply)
	assert.Empty(t, sender.sent(), "silence means nothing new: no channel message at all")

	snap := store.Snapshot()
	assert.Len(t, snap.Catalog, 2, "the catalog refreshed on this first run is still persisted for reuse")
	assert.Empty(t, snap.LastReportedDiscountPercent)
	assert.False(t, snap.HasCompletedFirstDigest,
		"the first-digest flag flips only once a digest is actually posted")
}

// A sale that ended is forgotten (record cleared on the
// successful scan), so its next, shallower sale counts as new.
func TestIntegrationDigestEndedSaleForgottenThenRereported(t *testing.T) {
	specs := []digestGameSpec{
		{appID: 400, name: "Game 400", reviews: 30_000, discount: 0, uaFinal: "996 ₴", usFinal: "$19.99"},
		{appID: 401, name: "Game 401", reviews: 20_000, discount: 0, uaFinal: "500 ₴", usFinal: "$9.99"},
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{400: 75},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "No new discounts.", reply)
	assert.Empty(t, store.Snapshot().LastReportedDiscountPercent,
		"the ended sale's record (75%) is deleted after the successful scan")

	// A new sale at 50% — shallower than the forgotten 75% — must
	// still be reported: with the record gone it is a new sale.
	st.setDiscount(digestGameSpec{
		appID: 400, name: "Game 400", reviews: 30_000, discount: 50,
		uaFinal: "498 ₴", usFinal: "$9.99",
	})
	reply = dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 1 game.", reply)
	assert.Equal(t,
		[]string{"[Game 400](https://store.steampowered.com/app/400/) — **-50%** — **498 ₴** ~~10 ₴~~ / **$9.99** ~~$19.99~~"},
		sender.lines())
	assert.Equal(t, 50, store.Snapshot().LastReportedDiscountPercent[400])
}

// Per-game state advances only after the channel post succeeds:
// a failed post leaves the state file byte-for-byte untouched.
func TestIntegrationDigestPostFailureDoesNotAdvanceState(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{401: 25}, // 401 deepened
		HasCompletedFirstDigest:     true,
	}
	store, path := seedStore(t, seed)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	before := stateBytes(t, path)

	sender := &fakeSender{failOnCall: 1}
	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest failed. Please try again later.", reply)
	assert.Equal(t, 1, sender.callCount())
	assert.Empty(t, sender.sent())
	assert.Equal(t, before, stateBytes(t, path),
		"a failed post must not touch the persisted state at all")
	assert.Equal(t, map[int]int{401: 25}, store.Snapshot().LastReportedDiscountPercent)

	// Discord recovers: the same digest goes out in full.
	sender.failOnCall = 0
	sender.reset()
	reply = dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 2 games.", reply)
	require.Len(t, sender.lines(), 2)
	assert.Equal(t, map[int]int{400: 50, 401: 50}, store.Snapshot().LastReportedDiscountPercent)
}

// A failure on a later message also leaves state untouched (the
// first message already reached the channel — an accepted v1
// limitation — but nothing is marked as reported). The names are
// long enough that 15 lines spill past one embed description and
// past the 6000-character per-message total, forcing two messages
// under the embed limits.
func TestIntegrationDigestMidChunkPostFailureDoesNotAdvanceState(t *testing.T) {
	specs := make([]digestGameSpec, 0, 15)
	for i := 0; i < 15; i++ {
		s := discountedSpec(400+i, 20_000+i*1000, 25)
		s.name = fmt.Sprintf("Game %d %s", 400+i, strings.Repeat("LongName", 60))
		specs = append(specs, s)
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, path := seedStore(t, seed)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	before := stateBytes(t, path)

	sender := &fakeSender{failOnCall: 2}
	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest failed. Please try again later.", reply)
	require.Len(t, sender.sent(), 1, "the first message posted before the failure")
	assert.Equal(t, before, stateBytes(t, path),
		"but no reported state advanced for any entry")
	assert.Empty(t, store.Snapshot().LastReportedDiscountPercent)
}

// A failed scan (Steam 500) posts no digest — only the generic
// scan-failed channel notice (ticket 05) — and advances no state;
// once Steam recovers, the same command succeeds.
func TestIntegrationDigestScanFailurePostsOnlyNoticeAndAdvancesNothing(t *testing.T) {
	specs := []digestGameSpec{
		discountedSpec(400, 30_000, 50),
		discountedSpec(401, 20_000, 50),
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, path := seedStore(t, seed)
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	st.setStatus("400|ua", http.StatusInternalServerError)
	before := stateBytes(t, path)

	sender := &fakeSender{}
	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Scan failed — see the channel notice, try /rescan later.", reply)
	require.Len(t, sender.sent(), 1, "a failed scan posts exactly one channel notice and no digest")
	assert.Equal(t, sentMessage{channelID: testChannelID, message: bot.Message{Content: pipeline.ScanFailedNotice}}, sender.sent()[0])
	assert.Equal(t, []string{pipeline.ScanFailedNotice}, sender.lines(),
		"no partial digest may be posted after a failed scan")
	assert.Equal(t, before, stateBytes(t, path))

	st.setStatus("400|ua", 0) // Steam recovers
	sender.reset()
	reply = dispatchDigest(t, svc, sender, ownerID, false)
	assert.Equal(t, "Digest sent: 2 games.", reply)
	require.Len(t, sender.lines(), 2)
}

// Long digests (full:true with many long-named games) are split
// into multiple channel messages, each within Discord's embed
// limits, no line split across embeds or messages.
func TestIntegrationDigestLongDigestChunksAcrossMessages(t *testing.T) {
	specs := make([]digestGameSpec, 0, 40)
	for i := 0; i < 40; i++ {
		s := discountedSpec(400+i, 50_000-i*100, 90)
		s.name = fmt.Sprintf("Game %d %s", 400+i, strings.Repeat("VeryLongGameName", 4))
		specs = append(specs, s)
	}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, ownerID, true)
	assert.Equal(t, "Digest sent: 40 games.", reply)

	msgs := sender.sent()
	require.Greater(t, len(msgs), 1, "40 long lines cannot fit one embed/message under Discord's limits")
	assertMessagesWithinEmbedLimits(t, msgs)
	lines := sender.lines()
	require.Len(t, lines, 40, "every entry survives chunking exactly once")
	// No duplicates, none lost: names carry their app ID.
	seen := map[string]bool{}
	for _, line := range lines {
		assert.False(t, seen[line], "duplicate line after chunking: %s", line)
		seen[line] = true
	}
	assert.Equal(t, 40, len(store.Snapshot().LastReportedDiscountPercent))
}

// Only the owner can run /digest: a non-owner gets the ephemeral
// denial, and no scan, post or state change happens.
func TestIntegrationDigestNonOwnerDenied(t *testing.T) {
	specs := []digestGameSpec{discountedSpec(400, 30_000, 50)}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, path := seedStore(t, seed)
	svc, _, st, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()
	before := stateBytes(t, path)
	sender := &fakeSender{}

	reply := dispatchDigest(t, svc, sender, "123456789012345678", false)
	assert.Equal(t, bot.DenialMessage, reply)
	assert.Empty(t, sender.sent())
	assert.Empty(t, st.steamCalls(), "a denied command must do no scan work")
	assert.Equal(t, before, stateBytes(t, path))
}

// The digest handler reports an in-flight scan instead of
// starting a second one (shared one-scan-at-a-time guard).
func TestDigestAlreadyRunningReply(t *testing.T) {
	cat := &stubCatalog{entered: make(chan struct{}), release: make(chan struct{})}
	store, _ := newStore(t, nil)
	svc := pipeline.New(cat, &stubPrices{byKey: map[string]*steam.AppDetails{}}, store, discardLogger())
	sender := &fakeSender{}

	done := make(chan error, 1)
	go func() {
		// Empty catalog: this blocks inside the catalog fetch,
		// holding the scan lock.
		_, err := svc.RunDigest(context.Background(), false, sender, testChannelID)
		done <- err
	}()
	<-cat.entered

	reply, err := svc.DigestHandler(sender, testChannelID)(context.Background(), bot.Request{UserID: ownerID, Command: "digest"})
	require.NoError(t, err)
	assert.Contains(t, reply, "already in progress")

	close(cat.release)
	require.NoError(t, <-done)
}

// Miswiring (no sender / no channel) fails cleanly, never panics.
func TestRunDigestRequiresSenderAndChannel(t *testing.T) {
	store, _ := newStore(t, nil)
	svc := pipeline.New(nil, &stubPrices{byKey: map[string]*steam.AppDetails{}}, store, discardLogger())

	_, err := svc.RunDigest(context.Background(), false, nil, testChannelID)
	assert.ErrorContains(t, err, "message sender")

	_, err = svc.RunDigest(context.Background(), false, &fakeSender{}, "  ")
	assert.ErrorContains(t, err, "channel ID")

	reply, err := svc.DigestHandler(nil, "")(context.Background(), bot.Request{UserID: ownerID, Command: "digest"})
	require.NoError(t, err)
	assert.Equal(t, "Digest failed. Please try again later.", reply)
}

// If every chunk posts but persisting the state then fails, the
// reply says so honestly (the digest is in the channel; it may
// repeat next time because nothing was recorded).
func TestIntegrationDigestPersistFailureAfterPost(t *testing.T) {
	specs := []digestGameSpec{discountedSpec(400, 30_000, 50)}
	seed := &state.State{
		Version:                     1,
		Catalog:                     specsToCatalog(specs),
		LastReportedDiscountPercent: map[int]int{},
		HasCompletedFirstDigest:     true,
	}
	store, _ := seedStore(t, seed)
	svc, _, _, cleanup := newDigestWorld(t, store, specs)
	defer cleanup()

	// Make the next state write fail: its parent path is a file.
	blocker := filepath.Join(t.TempDir(), "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))
	store.Path = filepath.Join(blocker, "state.json")

	sender := &fakeSender{}
	reply := dispatchDigest(t, svc, sender, ownerID, false)
	assert.Contains(t, reply, "Digest sent: 1 game")
	assert.Contains(t, reply, "saving the updated state failed")
	require.Len(t, sender.lines(), 1, "the digest did reach the channel")
	assert.Empty(t, store.Snapshot().LastReportedDiscountPercent,
		"in-memory state must not advance when the write fails")
}

// With no persisted catalog and no catalog source, a digest
// cannot refresh-and-scan; it fails instead of posting nothing
// silently as if there were no discounts.
func TestRunDigestNoCatalogAndNoSourceFails(t *testing.T) {
	store, _ := newStore(t, nil)
	svc := pipeline.New(nil, &stubPrices{byKey: map[string]*steam.AppDetails{}}, store, discardLogger())

	_, err := svc.RunDigest(context.Background(), false, &fakeSender{}, testChannelID)
	assert.ErrorContains(t, err, "no persisted catalog")
}
