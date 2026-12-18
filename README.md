<div align="center">

# 🎮 Steam Sales Bot

**Never miss a great Steam sale again — a weekly Discord digest of genuinely popular games, on sale right now.**

![Go](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)
![discordgo](https://img.shields.io/badge/Discord%20API-discordgo-5865F2)
![Status](https://img.shields.io/badge/status-ticket%2005%20failure%20handling-brightgreen)

</div>

> Steam runs constant sales, but noticing a good discount on a game you actually care about means checking the store yourself — past thousands of discounted demos, DLC, and obscure free-to-play titles. This bot does the watching for you: every **Monday at 09:00 (Europe/Kyiv)** it posts a clean, plain-text digest of *newly discounted, genuinely popular* paid games to one Discord channel — complete with discount percent and prices in both UAH and USD. No repeats, no noise, no embeds — just clickable game links you can scan in seconds.

The full product and implementation specification lives in [SPEC.md](SPEC.md), and the incremental build plan in [.scratch/steam-sales-bot/issues/](.scratch/steam-sales-bot/issues/).

> **Current status:** Tickets 01–05 are implemented — the bot starts, validates its config, connects to Discord, registers the slash commands, answers `/help`, `/refresh-catalog` refreshes the popular paid-games catalog (SteamSpy ≥ 10,000 reviews, confirmed against Steam appdetails in UAH/USD) into the persisted `state.json`, `/digest` posts a digest of new/deepened discounts to the configured channel (top 15 normally, 20 on the first digest, no cap with `full: true`), advancing its reported-state only after the post succeeds, and the in-process scheduler fires that same digest path automatically **every Monday at 09:00 Europe/Kyiv** (DST-correct via the IANA timezone, catalog refreshed first, and the scheduled slot persisted in `state.json` so a restart never double-posts the same week). If a scan is rate-limited by Steam (HTTP 429) or otherwise fails partway — after polite retries with exponential backoff — the bot posts a short channel notice instead of a partial digest, advances no reported-state, and `/rescan` retries the pending digest when you are ready (see [Roadmap](#-roadmap)).

---

## 📋 Table of Contents

- [✨ Feature Highlights](#-feature-highlights)
- [💬 Slash Commands](#-slash-commands)
- [⚙️ Configuration](#-configuration)
- [🚀 Quick Start](#-quick-start)
- [🧪 Testing](#-testing)
- [🗂️ Project Structure](#-project-structure)
- [🛣️ Roadmap](#-roadmap)
- [📄 License & Status](#-license--status)

---

## ✨ Feature Highlights

- **📬 Weekly digest, automatically** — posted every Monday at 09:00 Europe/Kyiv to the configured channel. Silence means “nothing new” — an empty week sends nothing at all.
- **🎯 Only games worth your time** — paid base games (`type: game`, not free-to-play) with at least 10,000 total Steam reviews. No DLC, demos, bundles, or soundtracks.
- **🔔 New & deepened sales only** — a sale already reported at the same discount is never repeated, but if its discount deepens (−50% → −75%) it shows up again. Sales that ended are forgotten, so their next sale counts as new.
- **💱 Both prices, always** — every line shows the discount and Steam's own formatted final prices in UAH and USD, e.g. `[Game Name](https://store.steampowered.com/app/<appid>/) — -75% — 249 ₴ / $5.99`.
- **🔒 Owner-only by design** — a single configured user ID may run commands; everyone else gets an ephemeral refusal and nothing happens. All command replies are ephemeral, so control chatter never clutters the channel.
- **🛡️ All-or-nothing scans** — if Steam rate-limits a scan, no half-finished digest is posted and no state advances. You get a short channel notice, and `/rescan` retries when you're ready.
- **📖 Self-documenting** — `/help` lists every command and explains the digest rules, in Discord, whenever you need it.
- **🧑‍🎓 Written to be read** — small, well-commented, standard-library-first Go, structured so a Go beginner can follow the whole lifecycle and slot in new features cleanly.

---

## 💬 Slash Commands

All commands are owner-only and reply ephemerally (only you can see the reply).

| Command | What it does | Available today? |
|---|---|---|
| `/help` | Lists all commands and explains the weekly digest and its rules | ✅ Yes |
| `/digest [full]` | Posts a fresh digest to the configured channel now: only sales that started or deepened since the last digest, most-reviewed first, as plain Markdown lines split across messages at Discord's 2000-character limit. `full: true` removes the entry cap (normal cap: top 15; first-ever digest: 20) | ✅ Yes |
| `/rescan` | Retries the scan + digest after a failure such as a Steam rate limit, with the normal cap; replies ephemerally with the outcome and, on success, posts the pending digest normally | ✅ Yes |
| `/refresh-catalog` | Refreshes the popular-games catalog (≥ 10,000 total reviews) from SteamSpy, confirms paid base games and current UAH/USD prices via the official Steam appdetails API, persists the result, and replies with how many games qualified | ✅ Yes |

> When a scan fails, the digest commands (`/digest`, `/rescan`) and the weekly scheduled digest post a short notice to the configured channel instead of a digest — `Steam has scan rate-limits, we need to wait some time. Try /rescan later.` for HTTP 429 rate limits, `Steam scan failed. Try /rescan later.` otherwise — and advance no reported-state, so nothing is lost for the next successful scan.

---

## ⚙️ Configuration

Configuration comes **only from environment variables** — no secret is ever committed. Copy the template and fill it in:

```sh
cp .env.example .env
```

| Variable | Required | Default | Description |
|---|---|---|---|
| `DISCORD_TOKEN` | ✅ Yes | — | Bot token from the Discord Developer Portal. **Secret** — never commit it, share it, or log it. |
| `CHANNEL_ID` | ✅ Yes | — | ID of the Discord channel the digest posts to (numeric snowflake). |
| `OWNER_USER_ID` | ✅ Yes | — | *Your* Discord user ID — the only user allowed to run commands (numeric snowflake). |
| `DATA_DIR` | No | `./data` | Directory holding the bot's `state.json`. Created automatically at startup. In Docker this will be `/data`. |
| `TIMEZONE` | No | `Europe/Kyiv` | IANA timezone name used for the weekly Monday 09:00 digest. |

Startup validates everything up front: a missing or invalid required value exits immediately with an error naming the variable (never its secret value), before the bot ever connects to Discord.

> ⚠️ `.env` is gitignored. Never commit it — commit only `.env.example` with placeholder values.

---

## 🚀 Quick Start

### Prerequisites

- **Go 1.24+** (see the `go` directive in [`go.mod`](go.mod)) — check with `go version`
- A Discord account and a private server to invite the bot to

### 1. Create the Discord application & bot

1. Go to the [Discord Developer Portal](https://discord.com/developers/applications) → **New Application** (e.g. “Steam Sales Bot”).
2. In the **Bot** section, choose **Add Bot**. Copy the **token** — you'll put it in `.env` as `DISCORD_TOKEN`. (Resetting the token in the portal invalidates the old one.)
3. Leave all **Privileged Gateway Intents** switched off — this bot needs none of them.

### 2. Invite the bot to your server

1. In the portal, open **OAuth2 → URL Generator**.
2. Under **scopes**, select `bot` and `applications.commands`.
3. Under **bot permissions**, select **View Channel** and **Send Messages** (sufficient for plain-text digests).
4. Open the generated URL, pick your (private) server, and authorize. The URL already contains your application's client ID — just use the one Discord generates for you; don't hand-edit it.

### 3. Find your channel ID and user ID

1. In Discord, enable **Developer Mode** (Settings → Advanced).
2. Right-click your target channel → **Copy Channel ID** → `CHANNEL_ID` in `.env`.
3. Right-click your own profile → **Copy User ID** → `OWNER_USER_ID` in `.env`.
4. Make sure the bot's role can view and send messages in that channel.

Full setup notes: [SPEC.md §7.2](SPEC.md#72-discord-application-setup-owner-one-time).

### 4. Configure and run locally

The bot reads its environment directly (it doesn't parse `.env` itself), so load the file into your shell first:

```sh
cp .env.example .env        # fill in DISCORD_TOKEN, CHANNEL_ID, OWNER_USER_ID
set -a; source .env; set +a # load .env into this shell session
go run ./cmd/steam-bot
```

You'll see structured logs as it validates config, connects to the gateway, and registers the four global slash commands. Stop it with `Ctrl+C`.

### 5. Try it in Discord

Run `/help` in the server — only the configured owner gets the answer; anyone else gets an ephemeral denial. (New global commands can take up to an hour to appear everywhere in Discord — that's normal.)

---

## 🧪 Testing

The default suite is fully hermetic: no network, no real tokens, no live APIs.

```sh
go test ./...        # run all tests (config, owner auth, /help, catalog, price scan, state, digest, pipeline…)
go vet ./...         # static checks
go test -cover ./... # coverage per package
```

Tests use [Testify](https://github.com/stretchr/testify) (`require` for setup assertions, `assert` for observations) and run against fakes — a recording responder instead of Discord, a fake Discord API for command registration, a recording channel sender for digest posts, `httptest` fake SteamSpy/Steam servers for the catalog-to-state pipeline, and a fake clock + hand-fired timer for the weekly scheduler (next-Monday calculation, DST boundaries, and restart idempotency included). Failure handling is covered the same way: fake servers returning HTTP 429 (always, transiently, and mid-scan) verify the channel notice, that no partial digest posts and no state advances, that logs never leak response bodies, and that `/rescan` completes the pending digest once the fake recovers. An opt-in live smoke test against the real Steam/Discord APIs arrives with ticket 06.

---

## 🗂️ Project Structure

```text
.
├── cmd/steam-bot/main.go      # Wiring: config → Discord session → handlers → run
├── internal/
│   ├── config/                # Environment parsing + startup validation
│   ├── catalog/               # SteamSpy client + ≥10,000-review popularity filter
│   ├── steam/                 # Official Steam appdetails client (cc=ua / cc=us)
│   ├── httpclient/            # Shared polite throttling + bounded retry/backoff
│   ├── state/                 # JSON state file: atomic save, load on startup
│   ├── digest/                # Pure digest rules: selection, sort/cap, format, chunk
│   ├── pipeline/              # Shared catalog→price-scan→state pipeline (/refresh-catalog, /digest, weekly digest)
│   ├── scheduler/             # Monday 09:00 timer: next-run maths (DST-safe) + run loop
│   └── bot/                   # Slash commands, owner check, dispatch, Discord adapter
├── .scratch/steam-sales-bot/  # Tracer-bullet tickets (the build plan)
├── .env.example               # Every configuration variable, with placeholders
├── SPEC.md                    # The full specification — start here to understand the bot
└── README.md                  # You are here
```

Reading order for a newcomer: `cmd/steam-bot/main.go` → `internal/config` → `internal/bot` → `internal/pipeline` → `internal/scheduler` → `internal/digest` → `internal/catalog`, `internal/steam`, `internal/state` → `SPEC.md`.

---

## 🛣️ Roadmap

The bot is built ticket by ticket, each one a runnable slice:

| # | Ticket | Status |
|---|---|---|
| 01 | Walking skeleton: bot comes online, config validation, owner-only `/help` | ✅ Done |
| 02 | Popular catalog (SteamSpy), price scan (Steam appdetails), `/refresh-catalog` | ✅ Done |
| 03 | Digest engine and `/digest` (selection, sorting, caps, formatting, chunking) | ✅ Done |
| 04 | Weekly scheduler — automatic Monday 09:00 Europe/Kyiv digest | ✅ Done |
| 05 | Failure handling, rate-limit notice, and `/rescan` | ✅ Done |
| 06 | Docker deployment, docs, live smoke test, coverage gate | ⏳ Planned |

Ticket details: [.scratch/steam-sales-bot/issues/](.scratch/steam-sales-bot/issues/). The end state targets Docker Compose on an Oracle Cloud Always Free VM — see [SPEC.md §7.3–7.4](SPEC.md#73-local-development-and-deployment-concise).

---

## 📄 License & Status

- **Status:** Personal project, in active development from the ticket plan above. Tickets 01–05 are in: config, connection, registration, authorisation, `/help`, the SteamSpy catalog + Steam price scan pipeline, persisted state, the `/digest` posting path, the automatic Monday 09:00 Europe/Kyiv scheduler, and all-or-nothing failure handling with rate-limit/scan-failed channel notices and `/rescan` all work end to end.
- **License:** No license file yet — add one before any public release. Until then, treat the code as all-rights-reserved and ask before reusing it.
- **Spec:** [SPEC.md](SPEC.md) is the source of truth for behavior; where code and spec disagree, the spec wins (or the deviation is recorded in the PR).
