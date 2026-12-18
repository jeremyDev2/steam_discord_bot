# Steam Sales Discord Bot — Specification

Status: agreed specification, pre-implementation. This document is the complete
product and implementation spec. A separate implementation step will build the
bot from this spec; this spec-writing step does not include the code.

Audience note: the owner is a **Go beginner** and wants to learn Go by reading
and eventually modifying this project. Every implementation note below therefore
favours clear, idiomatic, well-commented Go, the standard library first, and a
simple package layout over cleverness. Where a choice could be either "simple"
or "fancy", choose simple and explain it in a comment.

All bot messages and UI are in English.

---

## 1. Problem Statement

Steam runs constant sales, and the only way to notice a good discount on a game
you care about is to keep opening the Steam store. Checking manually has three
problems for the owner:

1. **Noise vs. signal.** The store promotes thousands of discounted items,
   including obscure titles, demos, DLC, and free-to-play games the owner does
   not care about. There is no easy built-in view of "genuinely popular games
   that just went on sale".
2. **Prices in two currencies.** The owner shops in Ukrainian hryvnia (UAH) but
   also wants the USD price for comparison. Steam's website shows one or the
   other depending on store region.
3. **Repeated checking.** A weekly manual check is easy to forget, and a sale
   that deepened mid-week (for example −50% becoming −75%) is easy to miss.

The owner wants a small, private, single-user Discord bot that:

- automatically posts a **weekly digest** (Monday 09:00, Europe/Kyiv) of
  newly discounted, genuinely popular paid Steam games to one configured
  Discord channel;
- shows each game's discount percent and its final price formatted by Steam
  in both UAH and USD;
- also answers on-demand slash commands (`/digest`, `/rescan`,
  `/refresh-catalog`, `/help`) for the owner only;
- never repeats a sale it already reported, but does report a sale when the
  discount deepens;
- runs for free (local Docker for development, Oracle Cloud Always Free VM in
  production), keeps its state between restarts, and fails safely: if Steam
  rate-limits it, it posts no half-finished digest and loses nothing.

Non-goals are listed in §6 (Out of Scope).

**Success criteria:** the owner trusts the Monday digest enough to stop
checking Steam manually; every line in the digest is a popular paid base game
currently on sale, with a correct discount and both prices; the owner can
force a fresh digest at any time with `/digest`; and the codebase is readable
enough for a Go beginner to learn from and modify.

---

## 2. Solution

A standalone Discord bot written in **Go**, using the
[`discordgo`](https://github.com/bwmarrin/discordgo) library. The bot keeps a
gateway connection to Discord (required for slash commands), runs an
in-process weekly scheduler, and posts digests as a compact rich embed
(one embed normally) with Discord's automatic Steam link-preview cards
suppressed, so the clickable game links never spawn a preview card per game.

### 2.1 Pipeline overview

```text
                    ┌─────────────────────────────────────────────┐
  weekly (Mon 09:00 │  1. Refresh catalog from SteamSpy API       │
  Europe/Kyiv) ─────┤     (enough pages to cover SCAN_LIMIT;      │
  or /digest,       │      the whole catalog only when the        │
  /rescan           │      limit exceeds it)                      │
                    │  2. Filter: positive + negative reviews     │
                    │     >= 10,000  →  popular catalog (persist) │
                    │  3. For each catalog game, fetch Steam      │
                    │     appdetails (cc=ua; cc=us if discounted) │
                    │     keep paid base games with discount > 0   │
                    │  4. Compare with persisted "last reported"  │
                    │     discount per app → new/deepened only     │
                    │  5. Sort by total reviews desc, cap         │
                    │     (15 normal / 20 first / none if full)   │
                    │  6. Format lines into embeds, chunk at      │
                    │     Discord's embed limits, post to the      │
                    │     configured channel                       │
                    │  7. Only now advance reported-discount      │
                    │     state and persist it atomically          │
                    └─────────────────────────────────────────────┘
```

Slash commands `/refresh-catalog`, `/digest`, `/rescan`, and `/help` trigger
steps of this pipeline on demand (see §4.8). Only the owner (one Discord user
ID from configuration) may run any command.

### 2.2 Key choices in one paragraph each

- **Catalog source — SteamSpy API.** One bulk, clean data source for review
  counts (`positive` + `negative` per app). Paginate
  `https://steamspy.com/api.php?request=all&page=N` (N = 0, 1, 2, …),
  stopping once `SCAN_LIMIT` games are covered (see §4.3; page 0 alone at
  the default). A game is *popular* when total reviews ≥ 10,000.
- **Prices/discounts — official Steam store API only**
  (`appdetails?appids=<id>&cc=ua` and `cc=us`, English). No scraping anywhere;
  if the official API covers the data, scraping is never used.
- **State — one JSON file** in a data directory (a Docker volume in
  production), written atomically (temp file + rename). It holds the catalog
  cache and the per-app last-reported discount. Simple, inspectable, and
  enough for a single-instance bot; no database.
- **Failure posture — all-or-nothing.** A throttled or partially failed price
  scan posts no partial digest, does not advance state, and posts a short
  channel notice explaining that Steam rate-limited the scan and `/rescan`
  can retry it.
- **Deployment — multi-stage Docker build** producing a small static binary,
  run via Docker Compose on Oracle Cloud Always Free.

### 2.3 Principles for the implementer

1. Explicit over implicit: config is validated at startup and fails fast with
   a clear log line (never logging secrets).
2. Official APIs only; polite request throttling with bounded retries and
   exponential backoff on transient errors.
3. Hermetic by default: the default test suite runs fully offline against
   fake HTTP servers (§5 explains why).
4. Small files, small functions, comments that explain *why*, especially
   where a Go beginner would otherwise be stuck.

---

## 3. User Stories

The owner is both the sole user and the operator. "Owner" below means the
single Discord user whose ID is configured in `OWNER_USER_ID`.

1. As the owner, I want a digest posted automatically every Monday at 09:00
   Europe/Kyiv, so that I see the week's best new Steam discounts without
   remembering to check.
2. As the owner, I want the weekly digest to appear in the one Discord channel
   configured for the bot, so that all digests live in one easy-to-find place.
3. As the owner, I want to run `/digest` at any time, so that I can get a
   fresh digest on demand instead of waiting until Monday.
4. As the owner, I want `/digest` with `full: true` to show every qualifying
   new discount with no cap, so that I can browse the long tail when I want to.
5. As the owner, on the very first digest (no saved state) I want all current
   qualifying discounts shown, capped at 20, so that the first digest is a
   useful overview without flooding the channel.
6. As the owner, I want a normal weekly digest capped at the top 15 entries,
   so that it stays a quick read.
7. As the owner, I want digest entries ordered by total review count
   descending (most popular first), so that the games most people rate appear
   at the top.
8. As the owner, when more entries qualify than the cap allows, I want a
   final `+N more` line saying how many were left out, so that I know the
   list was truncated.
9. As the owner, I want entries cut off by the cap to remain unreported, so
   that they can still surface in a later digest instead of being silently
   marked as seen.
10. As the owner, if there are no qualifying new discounts, I want the bot to
    send nothing at all on the schedule, so that silence means "nothing new".
11. As the owner, I want a sale that was already reported at the same discount
    not to be reported again, so that the digest never repeats itself.
12. As the owner, I want a sale reported again when its discount deepens
    (e.g. −50% → −75%), so that mid-sale price drops do not slip past me.
13. As the owner, I want a game whose sale has ended to be forgotten, so that
    its next sale is treated as new and reported.
14. As the owner, I want only popular games in the digest — total reviews
    (positive + negative) of at least 10,000 — so that the list is about
    games with a real player base.
15. As the owner, I want only paid base games in the digest, so that DLC,
    demos, bundles, soundtracks, and free-to-play titles (anything whose
    Steam `appdetails` type is not `game`, or that is free) never appear.
16. As the owner, I want any discount percent above 0% and any price to
    qualify (no minimum discount, no maximum price), so that the popularity
    and game-type filters alone decide inclusion.
17. As the owner, I want each digest line to link the game name to its Steam
    store page, show the emphasized discount percent, and show Steam's own
    formatted prices in UAH and USD — current price bold, original price
    struck through — e.g.
    `[Game Name](https://store.steampowered.com/app/<appid>/) — **-75%** — **249 ₴** ~~996 ₴~~ / **$5.99** ~~$19.99~~`,
    so that I can click through and compare both currencies at a glance.
18. As the owner, I want the digest to be one compact rich embed titled
    "Steam Sales Digest" (Steam-blue accent, scan timestamp, and a footer
    counting the deals shown), one game per line and no per-game cards,
    so that it is readable in any Discord client and scan-friendly — and
    I want Discord's automatic Steam preview cards suppressed, so the
    links do not bury the list under a card per game.
19. As the owner, I want long digests split across multiple embeds/messages
    at Discord's embed limits (4096-character descriptions, 6000 combined
    characters and at most 10 embeds per message) without ever splitting
    a line or dropping a deal, so that no entry is ever mangled.
20. As the owner, I want the popular-games catalog refreshed automatically
    before each weekly digest, so that the popularity filter stays current.
21. As the owner, I want to refresh the catalog on demand with
    `/refresh-catalog`, so that I can pull in newly popular games between
    Mondays.
22. As the owner, I want the catalog persisted between runs, so that restarts
    (or a failed catalog refresh) do not start from an empty list.
23. As the owner, I want reported-discount state persisted between runs, so
    that restarting the bot never causes already-reported sales to repeat.
24. As the owner, I want only my Discord user ID to be able to run commands,
    and anyone else's attempt rejected with an ephemeral (only-visible-to-
    them) message, so that nobody else in the server can drive my bot.
25. As the owner, I want command replies to be ephemeral — visible only to
    me — while the digest itself posts in the configured channel, so that
    control chatter does not clutter the channel.
26. As the owner, I want `/help` to list the commands and explain what the
    digest is and how its rules work, so that the bot is self-documenting.
27. As the owner, if Steam rate-limits a price scan or it otherwise fails or
    partially fails, I want **no partial digest** posted, so that I never act
    on a half-scanned list.
28. As the owner, after such a failure I want a short notice in the channel
    (e.g. "Steam has scan rate-limits, we need to wait some time. Try /rescan
    later."), so that I know why the digest is missing.
29. As the owner, I want a failed scan to leave reported-discount state
    untouched, so that no discount is lost because a scan failed.
30. As the owner, I want `/rescan` available at any time to retry a failed
    scan, so that I am not stuck waiting until next Monday.
31. As the owner, I want to be told ephemerally if a scan is already running
    when I issue a command, so that I never trigger duplicate digests by
    double-clicking.
32. As the owner, I want every bot message in English, so that the bot has one
    consistent language.
33. As the operator (the owner deploying the bot), I want all configuration
    supplied through environment variables — Discord token, channel ID, owner
    user ID, optional data directory and timezone — so that no secret is ever
    committed to the repository.
34. As the operator, I want the bot to refuse to start with a clear log
    message when required configuration is missing or invalid, so that
    misconfiguration is obvious immediately instead of failing mysteriously
    later.
35. As the operator, I want the whole bot deployed with one Docker Compose
    command and its state kept in a persistent volume, so that updates and
    restarts on the free VM are trivial and reporting history survives them.
36. As the operator, I want structured logs to stdout showing scan starts,
    finishes, and errors (without secrets), so that I can debug from
    `docker compose logs` on the server.
37. As a Go beginner reading this codebase, I want small idiomatic packages,
    standard-library-first code, and comments explaining non-obvious choices,
    so that I can follow the code and learn Go from it.
38. As a developer, I want the default test suite to run offline and fast
    against fake Steam/SteamSpy/Discord servers, with at least 80% coverage,
    so that changes can be validated safely anywhere.
39. As a developer, I want an optional live smoke test, gated behind an
    environment flag, that hits the real APIs, so that real-world API drift
    can be checked deliberately without making normal test runs flaky.
40. As the owner setting the bot up for the first time, I want short steps to
    create the Discord application, obtain the bot token and invite URL,
    find the channel ID and my own user ID, and fill in `.env`, so that setup
    takes minutes (see §7.2).

---

## 4. Implementation Decisions

Decisions are binding for the implementation unless a code-level discovery
(e.g. an API response shape differs from this spec) forces a deviation, in
which case the deviation and its reason belong in the commit/PR description.

### 4.1 Language, style, and package layout

- **Go**, standard library preferred; external dependencies limited to
  `discordgo` (Discord gateway/API) and `stretchr/testify` (tests only).
  No web framework, no ORM, no DI framework, no job queue.
- Clear, idiomatic, well-commented code for a beginner reader:
  - Return errors with context: `fmt.Errorf("fetch appdetails for %d: %w", id, err)`.
  - No `panic` in normal operation; `panic`/`log.Fatal` only for unrecoverable
    startup misconfiguration, after logging why.
  - Small functions with descriptive names; exported identifiers get doc
    comments (`// FetchCatalog ...`).
  - Comments explain *why* a thing is done, not *what* the next line does.
- Suggested simple layout (the implementer may flatten further, but keep the
  seams in §5):

  ```text
  cmd/steam-bot/main.go        wiring: config → clients → scheduler → bot
  internal/config/             env parsing + validation
  internal/catalog/            SteamSpy client + popularity filter
  internal/steam/              appdetails client (cc=ua / cc=us)
  internal/state/              JSON state load/save (atomic), change detection
  internal/digest/             candidate selection, sort/cap, format, chunk
  internal/bot/                discordgo session, slash commands, scheduler glue
  Dockerfile
  docker-compose.yml
  .env.example
  .gitignore                   (.env, data/, state temp files)
  ```

### 4.2 Discord bot basics

- Connect with the bot token via the Discord **gateway** using `discordgo`
  (`discordgo.New("Bot " + token)`). The gateway connection is required for
  slash-command interactions; a REST-only bot cannot receive them.
- No privileged intents are needed: the bot only sends messages and handles
  slash commands, never reads message content. Do not request the Message
  Content, Presence, or Server Members privileged intents.
- Register the four slash commands at startup as global application commands
  (name, description, options per §4.8). The implementer should verify the
  current `discordgo` registration behaviour (e.g. that re-running startup
  does not create duplicate commands) and handle it accordingly.
- Graceful shutdown on `SIGINT`/`SIGTERM`: stop the scheduler, close the
  Discord session, exit 0. Docker/Compose sends SIGTERM on stop.

### 4.3 Popular-games catalog (SteamSpy)

- Source: `GET https://steamspy.com/api.php?request=all&page=N` for
  N = 0, 1, 2, … until a page returns no entries. Each entry provides at
  least `appid`, `name`, `positive`, `negative`.
- Filter: `totalReviews = positive + negative`; keep the game only when
  `totalReviews >= 10000`.
- Persisted catalog entry: `appid`, display `name`, `positive`, `negative`,
  `totalReviews`. The persisted name is the display name used in digest
  lines.
- The catalog is refreshed (a) automatically before each scheduled weekly
  digest and (b) on demand via `/refresh-catalog`. `/digest` and `/rescan`
  reuse the persisted catalog; if none exists yet, they refresh it first.
- *Deviation (scan/rescan fix):* SteamSpy's API rules are followed — its
  data refreshes once a day, so the popular catalog is cached in
  `<DATA_DIR>/steamspy-catalog-cache.json` and refetched at most once per
  24 hours; `request=all` pages are polled at most once per 60 seconds
  (retries included). Page numbering was verified live: `page=0` is the
  first page (1,000 entries; later pages may be short), with no overlap
  between pages, so pagination still runs 0, 1, 2, … (entries are
  deduplicated by app ID regardless). *Deviation (scan limit):* a scan
  prices only the first `SCAN_LIMIT` games in SteamSpy catalog order
  (owners descending — the top games; default 100, validated > 0). The
  fetch stops once the limit is covered — for a limit ≤ 1,000 that is
  page 0 alone, so the first refresh no longer waits 60 s per page — and
  the same cap is applied to a reused persisted/cached catalog before
  pricing, logging `selected N of M catalog games`. The catalog is now
  persisted in catalog order (not app-ID order) so later limited scans
  select the same top games. *Deviation (past-the-end fix):*
  the live catalog does not always end with an empty page — after
  short final pages (1,000 / 942 / 10 entries) the past-the-end page
  answers HTTP 500 or the overloaded plain text instead of `{}`. So
  after a short page (< 1,000 entries) the next page is probed exactly
  once, without retries: an empty or failed probe (anything but
  cancellation) completes the fetch successfully with the entries
  collected so far. Errors on any other page still retry and fall
  back to cache as below.
- A failed catalog refresh falls back to the cached catalog when one
  exists (24h cache first, then the catalog persisted in `state.json`)
  and the scan continues over it. Only with no catalog at all does a
  failed refresh abort the triggering digest the same way a failed
  price scan does (§4.10): no partial digest, no state advance, channel
  notice. A previously persisted catalog remains intact on disk.

### 4.4 Price scan (Steam appdetails)

- Source: official Steam store API only, no scraping:
  `GET https://store.steampowered.com/api/appdetails?appids=<appid>&cc=ua&l=en`
  and the same with `cc=us`.
- Only these `price_overview` fields are needed: `initial`, `final`,
  `final_formatted`, `discount_percent`, and `initial_formatted`
  (the original price, displayed struck through next to the final price).
- Qualification, applied after the catalog filter:
  1. `data.type == "game"` (excludes DLC, demos, bundles, soundtracks, …);
  2. `data.is_free == false` (excludes free-to-play);
  3. `price_overview` present and `discount_percent > 0` (any percent, any
     price).
- Fetch `cc=ua` first for every catalog game. Only if that response qualifies
  as discounted, also fetch `cc=us` to obtain the USD `final_formatted`. This
  halves requests for non-discounted games while still providing both prices
  for every reported game. The discount percent is the same in both regions;
  use the UA response's `discount_percent` for selection and display, and log
  (do not fail on) a mismatch.
- Display prices are Steam's own formatted strings used verbatim
  (trimmed of surrounding whitespace): `final_formatted` for the current
  price and, when present and different, `initial_formatted` for the
  struck-through original. Never format currency ourselves — locale
  formatting errors are thereby impossible.
- **Politeness and retries:** scan sequentially (simplest correct approach)
  with a conservative delay between requests (see the rate-limit
  deviation below; the interval is the `APPDETAILS_MIN_INTERVAL`
  setting, default 2 s). On HTTP 429, retry only after a materially
  longer capped wait — Steam's `Retry-After` when present, otherwise
  30 s doubling to a 2 min cap — under a client-wide cooldown no
  caller may fire during; on 5xx or network errors, retry with the
  bounded generic exponential backoff (start 1 s, doubling). Attempts
  stay bounded (3 retries after the first). Exhausted retries or an
  unexpected/malformed response for any game fails the whole scan
  (§4.10) with the rate-limit outcome preserved for the notice.
- *Deviation (scan/rescan fix):* a `success: false` (or missing-entry /
  missing-data) appdetails response is app-specific, not systemic — it
  wraps `steam.ErrUnavailable`. When `cc=ua` is unavailable the app is
  retried with `cc=us` and scanned from that response (type/discount
  from cc=us; the USD price is the only price, never relabelled as UAH,
  and the digest line then shows that single price). When both regions
  are unavailable the app is skipped — logged and counted, its
  persisted catalog entry and last-reported record preserved — and the
  scan continues with the remaining apps. A discounted cc=ua game whose
  cc=us fetch is unavailable is likewise kept with its UAH price only.
  Systemic failures (429/5xx/network/malformed after retries) still fail
  the whole scan (§4.10).
- *Deviation (appdetails rate-limit fix):* repeated owner scans at the
  original ~100 ms spacing with 1 s/2 s/4 s retries tripped Steam's
  appdetails limit (HTTP 429) almost immediately and aborted the scan.
  All appdetails calls — cc=ua, the discounted-game cc=us follow-up,
  and the cc=ua → cc=us fallback — now share one paced HTTP client:
  requests start at least `APPDETAILS_MIN_INTERVAL` apart (default
  2 s, chosen so even back-to-back scans stay under the commonly
  reported ~200-requests-per-5-minutes store limit). On HTTP 429 the
  client honours `Retry-After` when present (capped at 2 min),
  otherwise waits 30 s doubling to a 2 min cap, and records a
  client-wide cooldown: no caller on that client — next app,
  fallback, concurrent goroutine, or the next scan attempt — may
  start a request until it expires, and queued callers are released
  one interval apart. The cooldown is set on every 429, including
  the terminal one, so a scan that exhausts its retries still leaves
  the client quiet until the wait has elapsed; the next run then
  proceeds normally (no unbounded spinning: at most 3 retries after
  the first attempt, then the §4.10 rate-limit notice). The cc
  fallback and per-app missing-region behaviour above are unchanged.

### 4.5 Discount-change detection and state

Persisted state (single JSON file, §4.7) holds, per app ID, the last
*reported* discount percent, plus the catalog and a
`has_completed_first_digest` flag.

A scanned game is a **candidate** for the next digest iff it currently has
`discount_percent > 0` and either:

- it has no last-reported record (sale started since the last digest, or ever
  for the first digest), or
- its current discount is **greater than** its last-reported discount
  (the sale deepened — including a sale that deepened mid-sale).

State transitions after a **successful** scan:

| Situation | Candidate? | Last-reported after success |
|---|---|---|
| No record, discount > 0 | yes | set to current discount **if actually sent** (see cap rule) |
| Record < current discount | yes (deepened) | set to current **if sent** |
| Record == current discount (steady sale) | no | unchanged |
| Record > current discount > 0 (shallower, same sale) | no | unchanged (already saw a better price for this sale) |
| Discount == 0 / no `price_overview` | no | record deleted (next sale will be "new") |
| Candidate cut off by the cap | yes, but not sent | **unchanged** — remains a candidate next time (story 9) |
| Scan or post failed | — | **no changes at all** (story 29) |

"No saved state" (first run ever) means every currently discounted qualifying
game is a candidate with no record, and the cap is 20 (§4.6). After the first
successful digest, `has_completed_first_digest` becomes true permanently.

### 4.6 Selection, sorting, capping

- Sort candidates by `totalReviews` descending. Tie-break by app ID ascending
  so ordering is deterministic (matters for tests and stable digests).
- Caps:
  - normal digest: **15** entries;
  - first-ever digest: **20** entries;
  - `/digest` with `full: true`: **no cap** (full overrides both).
- If candidates exceed the shown count, append one final line `+N more`
  (N = candidates − shown) after the last entry line and summarise the
  truncation in the embed footer (e.g. `Showing 15 of 17 games • +2 more`).
  The line participates in embed chunking like any other line.
- Zero candidates → send nothing to the channel (scheduled runs stay silent;
  a slash command still gets its ephemeral reply, §4.8).

### 4.7 State file and configuration

State file: `<DATA_DIR>/state.json`, e.g.

```json
{
  "version": 1,
  "catalog": [
    {"appid": 730, "name": "Counter-Strike 2", "positive": 0, "negative": 0, "total_reviews": 0}
  ],
  "last_reported_discount_percent": {"730": 75},
  "has_completed_first_digest": true,
  "updated_at": "2026-01-05T09:00:00+02:00"
}
```

(`total_reviews` can be recomputed from positive+negative; storing it is a
convenience, not a requirement. JSON object keys are strings — a
`map[int]int` marshals fine and the implementer may keep the in-memory map
keyed by `int`.)

- **Atomic writes:** write to a temp file in the same directory, then
  `os.Rename` over `state.json`. Create `DATA_DIR` with `os.MkdirAll` if
  missing. A crash mid-write therefore never corrupts the previous state.
- Missing state file on startup = first run (empty catalog, no records), not
  an error. A corrupt/unreadable state file = fail fast with a clear log
  (better than silently resetting reporting history and re-spamming sales).
- Single-instance assumption: state is designed for exactly one running bot
  process; do not run two replicas against one data directory.

Configuration is environment-only:

| Variable | Required | Default | Meaning |
|---|---|---|---|
| `DISCORD_TOKEN` | yes | — | Bot token. Secret; never committed, never logged. |
| `CHANNEL_ID` | yes | — | Discord channel the digest posts to. |
| `OWNER_USER_ID` | yes | — | The only Discord user allowed to run commands. |
| `DATA_DIR` | no | `./data` | Directory for `state.json`. In Docker: `/data`. |
| `TIMEZONE` | no | `Europe/Kyiv` | Scheduler timezone (IANA name). |
| `SCAN_LIMIT` | no | `100` | Catalog games priced per scan: the first `SCAN_LIMIT` in SteamSpy catalog order (owners descending). Positive integer; larger values fetch more 60 s-paced pages. |
| `APPDETAILS_MIN_INTERVAL` | no | `2s` | Minimum spacing between the start of two Steam appdetails requests (`cc=ua`, `cc=us` and fallback calls alike). Positive Go duration (e.g. `2s`, `500ms`). |

Startup validation: all required variables non-empty; `CHANNEL_ID` and
`OWNER_USER_ID` must be numeric Discord snowflakes; `TIMEZONE` must load via
`time.LoadLocation`; `SCAN_LIMIT`, when set, must be a positive integer;
`APPDETAILS_MIN_INTERVAL`, when set, must be a positive duration.
Any failure → log the variable name (never the token
value) and exit non-zero before connecting to Discord.

`.env` holds local secrets and is **gitignored**; `.env.example` is committed
with placeholder values only. Docker Compose reads the same `.env` via
`env_file`.

### 4.8 Slash commands and Discord delivery

Commands (all English descriptions, all owner-only):

| Command | Args | Behaviour |
|---|---|---|
| `/digest` | `full` (boolean, optional) | Run a price scan over the persisted catalog (refreshing it first if none exists), compute candidates, post the digest to the configured channel if any, reply ephemerally with the outcome. `full: true` removes the cap. |
| `/rescan` | — | Retry the scan + digest with normal rules (normal cap). This is the recovery path after a rate-limit notice. |
| `/refresh-catalog` | — | Refresh the SteamSpy catalog, persist it, reply ephemerally with the resulting popular-games count. Posts no digest. |
| `/help` | — | Reply ephemerally listing the commands and explaining the weekly digest, its caps, and its no-repeat/no-deepening rules. |

Rules:

- **Owner check first**, before any work: if the interaction user ID differs
  from `OWNER_USER_ID`, reply ephemerally with a refusal (e.g. "Only the bot
  owner can use this command.") and do nothing else.
- **Ephemeral replies:** every interaction reply is ephemeral. The digest
  itself is *not* an interaction reply — it is a normal channel message to
  `CHANNEL_ID`, so it persists in the channel.
- **Slow operations:** price scans take far longer than Discord's interaction
  acknowledgement window. The handler must acknowledge ephemerally first
  (deferred ephemeral response), do the work, then edit/follow up the
  original response with the outcome ("Digest sent: 12 games." / "No new
  discounts." / "Scan failed — see the channel notice, retry with /rescan.").
- **One scan at a time:** a mutex/in-flight guard shared by the scheduler and
  all commands. A command arriving while a scan runs gets an ephemeral
  "A scan is already in progress." reply; the scheduled run simply skips if
  a manual scan is in flight.
- **Message format:** one compact rich embed (continuation embeds only when
  Discord's limits require them), titled "Steam Sales Digest" with a
  Steam-blue accent colour, the scan time as the embed timestamp, and a
  footer summarising the deals shown (and any `+N more` truncation, §4.6).
  No per-game cards/images. One game per line in the embed description,
  exactly:

  ```text
  [Game Name](https://store.steampowered.com/app/<appid>/) — **-75%** — **249 ₴** ~~996 ₴~~ / **$5.99** ~~$19.99~~
  ```

  i.e. a Markdown link to the store page, an em dash (`—`), the emphasized
  `-<percent>%`, an em dash, then per region the bold current price and —
  when Steam reported a different original — the struck-through original:
  `<UAH final_formatted>` / `<USD final_formatted>`, each optionally
  followed by its struck-through `initial_formatted`. A region Steam
  returned no data for contributes nothing (single-region fallback).
  Every digest message is sent via `ChannelMessageSendComplex` with
  `discordgo.MessageFlagsSuppressEmbeds` (SUPPRESS_EMBEDS, 1<<2) set, so
  Discord does not auto-render a large Steam preview card per link; the
  explicitly attached digest embed still renders and the links stay
  clickable. (Item 12 deviation: this replaces the original plain-text,
  no-embeds format.)
- Sanitize display names minimally before embedding them in Markdown link
  text: replace `[` and `]` and strip newlines (game names will not normally
  contain them, but a stray `]` would break the link).
- **Chunking:** pack whole lines greedily into embed descriptions of at
  most 4096 characters, never splitting a line and never dropping a deal,
  then group embeds into messages of at most 6000 combined characters
  (title + description + footer) and at most 10 embeds, posting them
  sequentially to `CHANNEL_ID` (plain-content notices must still fit the
  2000-character message limit). Count runes, not bytes
  (`len([]rune(s))`), because `—` and `₴` are multi-byte in UTF-8 — a
  beginner-friendly detail worth a comment.

### 4.9 Scheduler

- In-process: on startup, compute the next Monday 09:00 in `TIMEZONE`
  (`Europe/Kyiv` by default) strictly after now, sleep until then with a
  timer/select on a shutdown context, run the weekly digest (catalog refresh
  first, §4.3), then recompute. Recomputing after each run handles DST
  transitions and clock changes correctly — `time.LoadLocation` plus normal
  `time.Date` arithmetic is all that is needed.
- Import `_ "time/tzdata"` so the IANA database is embedded in the static
  binary; the bot then works in a minimal container with no tzdata installed.
- No external cron inside the container, and no second process.

### 4.10 Failure handling

| Failure | Behaviour |
|---|---|
| SteamSpy catalog fetch fails (after retries) | Fall back to the cached catalog (24h disk cache, else the persisted `state.json` catalog) and continue; only with no catalog at all: abort the digest, post the channel notice, reported-discount state untouched. |
| Appdetails `success:false` / missing data for one app | Retry with the other region (`cc=ua` → `cc=us`); if both are unavailable, skip/log/count that app (history preserved) and continue the scan. |
| Appdetails rate-limited (429) / 5xx / network, retries exhausted; malformed/unexpected response | Abort the **whole** scan. **No partial digest.** Post the channel notice. Reported-discount state does not advance. A 429 is retried only after `Retry-After` or the long capped backoff (30 s doubling to 2 min) under a client-wide cooldown, and the terminal 429's cooldown remains in force for the next attempt — bounded by the attempt limit, never unbounded spinning (§4.4 deviation). |
| SteamSpy answers 200 with non-JSON (e.g. overloaded plain text) | Retried within the `request=all` rate limit (one request per 60s) like other transient failures; exhausted retries behave as a catalog fetch failure (cache fallback above). Exception: the single probe page after a short page (§4.3) is not retried — its failure (500/non-JSON/empty) completes the fetch with the entries collected so far. |
| One or more messages fail to post to Discord | Log the error with context; do not advance reported state for entries not successfully posted (a retry may re-send a message — an accepted v1 limitation; keep the code simple). |
| Channel notice itself fails to post | Log only. |
| Invalid/missing config at startup | Log the offending variable name, exit non-zero, never print `DISCORD_TOKEN`. |
| Corrupt persisted state at startup | Log and exit non-zero (do not silently reset history). |

Channel notice for a failed scan (canonical text; keep it short and English):

```text
Steam has scan rate-limits, we need to wait some time. Try /rescan later.
```

For a generic (non-rate-limit) scan failure, a generic variant such as
"Steam scan failed. Try /rescan later." is acceptable, following the same
shape. On-demand commands additionally report the failure in their ephemeral
reply. Recovery paths: `/rescan` any time, `/refresh-catalog` for catalog
problems, and the next scheduled Monday-digest attempt.

Logging: `log/slog` to stdout. Log scan start/finish (counts, duration),
catalog refresh counts, retries, and errors with context. Never log the bot
token or full `.env` contents.

### 4.11 Deployment shape (decisions; steps in §7.3)

- Multi-stage `Dockerfile`: build a `CGO_ENABLED=0` static Go binary in a
  `golang:*-alpine` builder, copy it into a small final image with CA
  certificates (the binary must verify TLS to Steam/Discord — a bare
  `scratch` image has no CA bundle). Final image: `alpine` with
  `ca-certificates` is the beginner-friendly choice. Run as a non-root user.
- `docker-compose.yml`: one service built from the Dockerfile, `env_file:
  .env`, `DATA_DIR=/data`, a named volume mounted at `/data`,
  `restart: unless-stopped`. No ports are published — the bot only makes
  outbound connections (Discord gateway + Steam APIs).
- Primary production target: **Oracle Cloud Always Free VM** running Docker
  Compose (§7.3, Appendix A).

---

## 5. Testing Decisions

### 5.1 Stack and conventions

- Go's standard `testing` package plus **`stretchr/testify`**:
  `require.*` for setup/precondition assertions (fail fast via `FailNow`),
  `assert.*` for the multiple observations a test wants to collect. This
  split is standard testify practice and keeps failures readable.
- Table-driven tests wherever a function maps inputs to outputs.
- Tests live next to the code (`foo.go` / `foo_test.go`); `package foo` or
  `package foo_test` — either is fine, be consistent.
- **Coverage target: ≥ 80%** of statements overall
  (`go test -cover ./...`). The target exists to force the important branches
  (filtering, change detection, chunking, failure paths) to be exercised —
  not to justify filler tests. `gofmt` and `go vet ./...` must pass.

### 5.2 Unit tests (all hermetic, no network)

- **Catalog filtering:** totals at the boundary (9,999 excluded; 10,000 and
  10,001 included); positive+negative summation; pagination stops at the
  first empty page; entries below threshold never reach the catalog.
- **Appdetails qualification:** `type` values `game` (kept) vs `dlc`, `demo`,
  `bundle`, `soundtrack` (dropped); `is_free: true` dropped even for
  `type: game`; missing `price_overview` dropped; `discount_percent: 0`
  dropped; positive discount kept with any price.
- **Discount-change detection:** every row of the §4.5 table — new, deepened,
  steady, shallower, sale ended (record cleared), capped-out candidate
  (record unchanged), and failed scan (no record changes).
- **Sorting/capping:** review-count descending; app-ID tie-break;
  normal cap 15, first-digest cap 20, `full: true` uncapped; `+N more` count
  exact (including the "exactly at cap → no `+N more`" case).
- **Formatting:** exact expected rich line for a known game/discount/prices
  (link, em dashes, emphasized `-<percent>%`, bold UAH/USD current prices
  with struck-through originals when Steam reports them, omitted when
  missing/equal); name sanitization; embed title/colour/timestamp/footer
  (including the `+N more` summary) and the SUPPRESS_EMBEDS payload flag.
- **Chunking:** lines landing exactly on the 4096-rune embed-description
  limit; multiple embeds/messages when over the limit; at most 6000
  combined embed characters and 10 embeds per message; no line ever split
  and no deal dropped; multi-byte characters (`—`, `₴`) counted as runes;
  `+N more` line chunked correctly.
- **Scheduling:** next-Monday-09:00 computation from representative "now"
  values — e.g. Sunday before, Monday 08:59, Monday 09:00 exactly, Monday
  09:01, Friday after — and across a Europe/Kyiv DST transition weekend.
- **Config:** each required variable missing → error naming it; non-numeric
  IDs rejected; bad timezone rejected; defaults applied for optional vars
  (their values, never the token, appear in errors).
- **State:** save/load round-trip; missing file = first-run state; atomic
  write leaves no temp file behind and the previous file intact if a write
  is interrupted (test the rename-based approach at the level practical in a
  unit test).

### 5.3 Integration tests (fake servers, full pipeline, no network)

Design seams so the pipeline is testable end-to-end offline:

- HTTP clients are structs with injectable base URL and `*http.Client`
  (defaults point at the real SteamSpy/Steam hosts). Tests point them at
  `net/http/httptest` servers serving canned SteamSpy pages and appdetails
  responses keyed by app ID and `cc` parameter.
- The digest pipeline depends on a tiny message-sender seam
  (`SendMessage(channelID, bot.Message) error`, where a message is plain
  content — the failure notices — and/or rich embeds — the digest),
  implemented in production by a thin `discordgo` adapter that sends via
  `ChannelMessageSendComplex` with SUPPRESS_EMBEDS set, and in tests by a
  fake that records messages. This is the one deliberate interface in the
  design; it exists because `discordgo` sessions talk to the real Discord
  API.

Scenarios to cover:

1. **First run:** fake SteamSpy + appdetails with more than 20 discounted
   popular games → exactly one digest of 20 lines + `+N more`, sorted
   correctly; state records only the 20 sent.
2. **Steady second run:** identical fake data → no channel messages at all.
3. **Deepening:** one game's discount increases → second digest contains
   exactly that game.
4. **Rate limit:** fake appdetails always returns 429 → zero digest messages,
   exactly one channel notice, reported state byte-identical to before; then
   the fake recovers and `/rescan` (the same code path) posts the digest.
5. **Catalog refresh:** `/refresh-catalog` path replaces the persisted
   catalog with the fake SteamSpy result ≥ 10,000 only.

### 5.4 Live smoke test (opt-in)

- A single smoke test gated by an environment flag (e.g. `LIVE_SMOKE=1`):
  when unset it calls `t.Skip`. When set, it hits the real SteamSpy and
  appdetails endpoints for a small fixed set of well-known app IDs and, if
  `DISCORD_TOKEN`/`CHANNEL_ID` are also present, verifies Discord
  authentication **read-only** (no digest is posted by the test).
- Run manually before releases; never in the default suite/CI.

### 5.5 Why this split is standard practice

Hermetic default tests are fast, deterministic, and runnable offline with no
secrets — they cannot be flaked or rate-limited by Steam, and they make
regressions reproducible. Live tests against real APIs are the opposite:
slow, credentialed, and at the mercy of third-party uptime and rate limits,
so the industry-standard pattern is to gate them behind an explicit opt-in
and use them as a smoke check that real response shapes still match what the
code expects. The seams in §5.3 (injectable base URLs, one small sender
interface) are what make the hermetic 95% possible without contorting the
production design.

---

## 6. Out of Scope

Explicitly **not** part of this bot (v1 or later, unless re-specified):

- Wishlist tracking, price alerts, or per-user subscriptions.
- Direct messages to users; multi-user, multi-server, or multi-channel bots.
- Per-game cards/images in digest messages (the digest itself is one
  compact rich embed, §4.8).
- A web dashboard or any HTTP server/UI.
- Scraping Steam (or any site) — official APIs only, no scraping fallbacks.
- Non-discount news: release announcements, reviews, upcoming/free-game
  promotions, or anything that is not a current price discount.
- Games below the 10,000-review popularity threshold, however good the deal.
- Free-to-play games and non-`game` app types (DLC, demos, bundles,
  soundtracks), even if discounted.
- Currencies/regions beyond UAH (`cc=ua`) and USD (`cc=us`); languages beyond
  English UI text.
- Price history, charts, or "lowest ever" tracking beyond the
  last-reported-discount state needed for no-repeat/deepening detection.
- Highly available or multi-instance deployment (the design assumes a single
  instance; see §4.7).
- Paid hosting procurement or recommendations beyond the free-hosting
  appendix in §7.4.

---

## 7. Further Notes

### 7.1 Notes for the implementer (and for the owner learning Go)

- This document is the spec only; implementation is a separate step. Build
  exactly what is described here; if a real API contradicts an assumption
  (§7.5), adjust the code and record the deviation, don't silently redesign
  the product.
- **Reading order for a beginner:** `cmd/steam-bot/main.go` (wiring) →
  `internal/config` → `internal/bot` (commands) →
  `internal/digest` (the pure logic) → `internal/catalog`, `internal/steam`,
  `internal/state`. The `digest`/`state` logic is deliberately pure
  (data in, data out) so it is easy to test and easy to read.
- Go concepts this project exercises, and where to look them up while
  learning: modules (`go mod`), structs + JSON tags, error wrapping with
  `%w`, `time.LoadLocation` and time zones, `context.Context` for shutdown,
  a `sync.Mutex` guarding a scan in flight, atomic file replacement via
  rename, and table-driven tests. Standard-library-first is a feature: if a
  problem needs a new dependency, stop and reconsider the design.
- Keep functions short and files focused; prefer copying a small pattern
  twice over inventing a premature abstraction. Comments should teach: note
  *why* chunking counts runes, *why* state is written after posting, *why*
  `time/tzdata` is imported.

### 7.2 Discord application setup (owner, one time)

1. Go to the Discord Developer Portal → **New Application**; name it, e.g.
   `Steam Sales Bot`.
2. In the **Bot** section, choose **Add Bot**. Copy the **token** once into
   `.env` as `DISCORD_TOKEN`. Never commit it, share it, or paste it into
   issues/chat. (Resetting the token in the portal invalidates the old one.)
3. Leave all **Privileged Gateway Intents** off — this bot needs none.
4. In **OAuth2 → URL Generator**, select scopes `bot` and
   `applications.commands`, and bot permissions **View Channel** and
   **Send Messages** and **Embed Links** (the digest posts as a rich
   embed). Open the generated URL to invite the bot to your
   (private) server.
5. In Discord, enable **Developer Mode** (User Settings → Advanced). Right-
   click your target channel → **Copy Channel ID** → `CHANNEL_ID` in `.env`.
   Right-click your own profile → **Copy User ID** → `OWNER_USER_ID`.
6. Make sure the bot's role can view and send messages in that channel.
7. Copy `.env.example` to `.env`, fill in the three values, start the bot
   (§7.3). Try `/help` in the server — only you should get an answer.

### 7.3 Local development and deployment (concise)

Local (Docker):

```sh
cp .env.example .env        # fill in the three required values
docker compose up -d --build
docker compose logs -f      # watch startup + first scan
```

Primary production target — **Oracle Cloud Always Free VM**:

1. Create an Always Free VM (shape/availability vary; pick an available
   Always Free shape, Ubuntu image). SSH in as the default user.
2. Install Docker Engine + the Compose plugin (official Docker apt repo),
   add your user to the `docker` group, log back in.
3. Clone this repository onto the VM; create `.env` **on the server** with
   the values from §7.2 (`chmod 600 .env`). The bot needs no inbound ports —
   only outbound HTTPS/WebSocket — so do not open firewall ports for it.
4. `docker compose up -d --build`; verify with `docker compose logs` and by
   running `/help` and `/digest` in Discord.
5. Updates: `git pull && docker compose up -d --build`. State survives in the
   Compose volume (`docker volume ls` to inspect); back it up by copying
   `state.json` out of the volume before risky changes.

### 7.4 Appendix A — free hosting options and caveats

| Option | Slash commands? | State persistence | Caveats |
|---|---|---|---|
| **Oracle Cloud Always Free VM + Docker Compose (primary)** | Yes — long-lived gateway process | Named Docker volume (`/data`) holds `state.json` | Free tier shapes/capacity vary by region; the VM is yours to patch and monitor. Best fit for this design. |
| GitHub Actions scheduled workflow | **No** — a scheduled job has no gateway connection, so `/digest` etc. cannot work; at best a one-shot weekly REST post (requires redesign) | Awkward: artifacts/cache are ephemeral and not a database; state would need committing back or an external store | Schedules are best-effort/delayed; job time limits; token lives in Actions secrets. Viable only for a post-only variant of the bot. |
| Serverless jobs (e.g. Cloud Run Jobs) + external scheduler | **No** for the same reason — slash commands need an always-on process | No persistent local disk between runs; state must live in external storage (object storage/database you wire up) | Adds storage service + scheduler plumbing; still cannot serve slash commands without a separate always-on service, at which point the free VM is simpler. |
| Always-on home machine / Raspberry Pi (local Docker) | Yes | Local volume | Power, home internet, and hardware are your responsibility; fine for development, less robust as the production home. |

Rule of thumb: anything that is not an always-on process cannot receive
slash commands, and anything without a persistent volume cannot keep the
no-repeat history. That is why the Always Free VM is the primary target.

### 7.5 Assumptions the implementer should verify while building

These are verification tasks during implementation, not product questions:

- SteamSpy `request=all` pagination really terminates with an empty page and
  returns `appid`/`name`/`positive`/`negative` as assumed. (Verified
  during the scan/rescan fix: entry fields hold, but the past-the-end
  page may answer HTTP 500/overloaded text instead of an empty page —
  handled by the short-page probe in §4.3.)
- The current `appdetails` response shape still carries `data.type`,
  `data.is_free`, and `price_overview.{initial,final,final_formatted,discount_percent}`
  for `cc=ua`/`cc=us` with English, including how `final_formatted` is
  spelled/formatted in each region.
- `discordgo`'s current application-command registration and deferred
  ephemeral interaction-response APIs match §4.8 (check the library docs for
  the pinned version).
- Oracle Cloud Always Free shape availability at deploy time (§7.3).
