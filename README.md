<div align="center">

# 🎮 Steam Sales Bot

**Never miss a great Steam sale again — a weekly Discord digest of genuinely popular games, on sale right now.**

![Go](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)
![discordgo](https://img.shields.io/badge/Discord%20API-discordgo-5865F2)
![Status](https://img.shields.io/badge/status-tickets%2001%E2%80%9306%20done-brightgreen)

</div>

> Steam runs constant sales, but noticing a good discount on a game you actually care about means checking the store yourself — past thousands of discounted demos, DLC, and obscure free-to-play titles. This bot does the watching for you: every **Monday at 09:00 (Europe/Kyiv)** it posts a clean, plain-text digest of *newly discounted, genuinely popular* paid games to one Discord channel — complete with discount percent and prices in both UAH and USD. No repeats, no noise, no embeds — just clickable game links you can scan in seconds.

The full product and implementation specification lives in [SPEC.md](SPEC.md), and the incremental build plan in [.scratch/steam-sales-bot/issues/](.scratch/steam-sales-bot/issues/).

> **Current status:** Tickets 01–06 are implemented — the bot starts, validates its config, connects to Discord, registers the slash commands, answers `/help`, `/refresh-catalog` refreshes the popular paid-games catalog (SteamSpy ≥ 10,000 reviews, confirmed against Steam appdetails in UAH/USD) into the persisted `state.json`, `/digest` posts a digest of new/deepened discounts to the configured channel (top 15 normally, 20 on the first digest, no cap with `full: true`), advancing its reported-state only after the post succeeds, and the in-process scheduler fires that same digest path automatically **every Monday at 09:00 Europe/Kyiv** (DST-correct via the IANA timezone, catalog refreshed first, and the scheduled slot persisted in `state.json` so a restart never double-posts the same week). If a scan is rate-limited by Steam (HTTP 429) or otherwise fails partway — after polite retries with exponential backoff — the bot posts a short channel notice instead of a partial digest, advances no reported-state, and `/rescan` retries the pending digest when you are ready. Packaging is done too: a multi-stage [`Dockerfile`](Dockerfile) builds a small static binary, [`docker-compose.yml`](docker-compose.yml) runs it with state in a named volume, and the bot is ready for the Oracle Cloud Always Free VM described below — plus an opt-in live smoke test and an enforced ≥80% coverage gate (see [Testing](#-testing)).

---

## 📋 Table of Contents

- [✨ Feature Highlights](#-feature-highlights)
- [💬 Slash Commands](#-slash-commands)
- [⚙️ Configuration](#-configuration)
- [🚀 Quick Start](#-quick-start)
- [☁️ Deploying on Oracle Cloud Always Free](#-deploying-on-oracle-cloud-always-free)
- [🌐 Appendix: Free Hosting Options](#-appendix-free-hosting-options)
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
| `DATA_DIR` | No | `./data` | Directory holding the bot's `state.json`. Created automatically at startup. Docker Compose forces this to `/data` (the named volume) regardless of what `.env` says — see [`docker-compose.yml`](docker-compose.yml). |
| `TIMEZONE` | No | `Europe/Kyiv` | IANA timezone name used for the weekly Monday 09:00 digest. |

Startup validates everything up front: a missing or invalid required value exits immediately with an error naming the variable (never its secret value), before the bot ever connects to Discord.

> ⚠️ `.env` is gitignored. Never commit it — commit only `.env.example` with placeholder values.

---

## 🚀 Quick Start

### Prerequisites

Pick one way to run the bot — you don't need both:

- **Docker + Docker Compose** (recommended; steps 4A below) — check with `docker compose version`
- **Go 1.24+** (see the `go` directive in [`go.mod`](go.mod); step 4B below) — check with `go version`

Either way you'll need a Discord account and a private server to invite the bot to.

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

### 4. Configure, then run — Docker or plain Go

First create your config (same file for both options):

```sh
cp .env.example .env        # fill in DISCORD_TOKEN, CHANNEL_ID, OWNER_USER_ID
```

#### Option A — Docker Compose (recommended)

```sh
docker compose up -d --build   # build the image and start the bot in the background
docker compose logs -f         # watch structured startup logs (Ctrl+C only stops watching)
```

Inside the container the bot writes `state.json` to `/data`, which Compose mounts as the **named volume `bot-data`** — so your catalog and reported-discount history survive restarts, rebuilds, and container replacement. Stopping with `docker compose down` keeps the volume; `docker compose down -v` deletes it (and the state with it) — only use that when you truly want a first-run reset. Compose forces `DATA_DIR=/data` for you, whatever `.env` says, and passes the rest of `.env` through untouched. No ports are published: the bot only dials out to Discord and Steam.

#### Option B — plain Go (no Docker)

The bot reads its environment directly (it doesn't parse `.env` itself), so load the file into your shell first:

```sh
set -a; source .env; set +a # load .env into this shell session
go run ./cmd/steam-bot
```

You'll see the same structured logs as it validates config, connects to the gateway, and registers the four global slash commands. Stop it with `Ctrl+C`; state lives in `./data/state.json` on your machine.

### 5. Try it in Discord

Run `/help` in the server — only the configured owner gets the answer; anyone else gets an ephemeral denial. (New global commands can take up to an hour to appear everywhere in Discord — that's normal.)

---

## ☁️ Deploying on Oracle Cloud Always Free

The production home for this bot is a free-tier Oracle Cloud VM running the same Docker Compose setup from [Quick Start](#-quick-start) — no code changes, just a server that stays on. Shape and capacity availability vary by region and over time; pick any available **Always Free** shape with an Ubuntu image.

1. **Create the VM** in the Oracle Cloud console (Always Free compartment/shape, Ubuntu image), then SSH in as the default user (`ubuntu` on Ubuntu images). Note your SSH key path — you'll reuse it for `scp`/`ssh` below.
2. **Install Docker Engine + the Compose plugin** following the official [Docker Engine on Ubuntu](https://docs.docker.com/engine/install/ubuntu/) guide (add Docker's apt repository, then install `docker-ce`, `docker-ce-cli`, `containerd.io`, and the `docker-compose-plugin`). Verify with `docker compose version`, then add yourself to the docker group and re-login so you can run Docker without `sudo`:
   ```sh
   sudo usermod -aG docker "$USER"
   # log out and back in, then:
   docker run --rm hello-world
   ```
3. **Get the code and config onto the server:**
   ```sh
   git clone <this-repo-url> steam_discord_bot
   cd steam_discord_bot
   cp .env.example .env   # fill in DISCORD_TOKEN, CHANNEL_ID, OWNER_USER_ID on the server
   chmod 600 .env         # keep the token readable only by you
   ```
   (Copying `.env` with `scp` from your machine works too — just never commit it anywhere.)
4. **Do not open inbound ports for the bot.** It needs none: only outbound HTTPS/WebSocket to Discord and Steam. Leave the VM's security list / firewall inbound rules at their defaults.
5. **Start it:**
   ```sh
   docker compose up -d --build
   docker compose logs -f   # expect: state loaded → bot connected → slash commands registered
   ```
   Then run `/help` and `/digest` in Discord to confirm end-to-end behaviour.
6. **Updates and backups:**
   ```sh
   git pull && docker compose up -d --build   # update: state survives in the bot-data volume
   docker volume ls                            # inspect the volume
   docker compose cp steam-bot:/data/state.json ./state-backup.json   # back up state before risky changes
   docker compose restart                      # quick bounce without rebuilding
   ```

> ⚠️ The `bot-data` volume is where the “already reported” history lives. If you ever run `docker compose down -v`, that history is gone and the next digest behaves like a first run. Back up `state.json` first (step 6).

---

## 🌐 Appendix: Free Hosting Options

Why not just host it anywhere free? Two hard requirements shape the answer: slash commands need a **long-lived gateway connection** (only an always-on process can receive them), and the no-repeat history needs a **persistent disk**. Options that lack either can't run this bot as-is:

| Option | Slash commands? | State persistence | Caveats |
|---|---|---|---|
| **Oracle Cloud Always Free VM + Docker Compose (this README's primary target)** | ✅ Yes — long-lived gateway process | ✅ Named Docker volume (`/data`) holds `state.json` | Free shapes/capacity vary by region; the VM is yours to patch and monitor. Best fit for this design. |
| GitHub Actions scheduled workflow | ❌ No — a scheduled job has no gateway connection, so `/digest`, `/rescan`, etc. cannot work | ⚠️ Awkward — artifacts/cache are ephemeral; state would need committing back to the repo or an external store | Schedules are best-effort and can be delayed; jobs have time limits; the token would live in Actions secrets. Viable only for a redesigned post-only variant (weekly one-shot REST digest, no slash commands). |
| Serverless jobs (e.g. Cloud Run Jobs) + external scheduler | ❌ No, for the same gateway reason | ❌ No persistent local disk between runs — state must live in object storage/a database you wire up | Adds a storage service plus scheduler plumbing, and still can't serve slash commands without a separate always-on service — at which point the free VM is simpler. |
| Always-on home machine / Raspberry Pi (local Docker) | ✅ Yes | ✅ Local volume | Power, home internet, and hardware are your responsibility; fine for development, less robust as the production home. |

Rule of thumb: anything that isn't an always-on process can't receive slash commands, and anything without a persistent volume can't keep the no-repeat history. That's why the Always Free VM is the primary target — the GitHub Actions route is worth knowing about, but it means redesigning the bot, not just redeploying it.

---

## 🧪 Testing

The default suite is fully hermetic: no network, no real tokens, no live APIs.

```sh
go test ./...              # run all tests (config, owner auth, /help, catalog, price scan, state, digest, pipeline…)
go vet ./...               # static checks
go test -cover ./...       # coverage per package
./scripts/coverage.sh      # full suite + enforce the ≥80% total-coverage gate (below)
```

**Coverage gate:** `./scripts/coverage.sh` runs the whole suite with `-count=1`, computes total statement coverage from the profile, prints it, and exits non-zero if it drops below **80%** — so a coverage regression breaks the gate instead of slipping by. (The suite currently sits at ~84–85% total; `cmd/steam-bot` wiring counts toward the total at 0%, which is why the honest total is below every library package's number.)

Tests use [Testify](https://github.com/stretchr/testify) (`require` for setup assertions, `assert` for observations) and run against fakes — a recording responder instead of Discord, a fake Discord API for command registration, a recording channel sender for digest posts, `httptest` fake SteamSpy/Steam servers for the catalog-to-state pipeline, and a fake clock + hand-fired timer for the weekly scheduler (next-Monday calculation, DST boundaries, and restart idempotency included). Failure handling is covered the same way: fake servers returning HTTP 429 (always, transiently, and mid-scan) verify the channel notice, that no partial digest posts and no state advances, that logs never leak response bodies, and that `/rescan` completes the pending digest once the fake recovers.

**Opt-in live smoke test** ([`internal/livesmoke`](internal/livesmoke)): the one test that hits the real APIs, gated behind an environment flag and **skipped in the default `go test ./...` run**:

```sh
LIVE_SMOKE=1 go test ./internal/livesmoke/ -run TestLiveSmoke -v
```

It fetches the first real SteamSpy catalog page, asks the real Steam appdetails API about two well-known paid games (Portal = 400, Portal 2 = 620) in both `cc=ua` and `cc=us`, and — if `DISCORD_TOKEN`/`CHANNEL_ID` are also in your environment — verifies Discord authentication **read-only** (`GET /users/@me` and the channel fetch; it posts nothing, ever). Run it manually before a release to catch real-world API drift; never in the default suite, where live calls would be slow, credentialed, and flaky by nature (see [SPEC.md §5.4–5.5](SPEC.md#54-live-smoke-test-opt-in)).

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
│   ├── livesmoke/             # Opt-in LIVE_SMOKE=1 live test (skipped by default; no production code)
│   └── bot/                   # Slash commands, owner check, dispatch, Discord adapter
├── scripts/coverage.sh      # Coverage gate: full suite, fails below 80% total coverage
├── Dockerfile               # Multi-stage build → small static binary (Alpine + CA certs)
├── docker-compose.yml       # One service, .env, named volume at /data, restart unless-stopped
├── .dockerignore            # Keeps .env, .git, and local data out of the image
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
| 06 | Docker deployment, docs, live smoke test, coverage gate | ✅ Done |

Ticket details: [.scratch/steam-sales-bot/issues/](.scratch/steam-sales-bot/issues/). The bot is packaged for its target end state — Docker Compose on an Oracle Cloud Always Free VM (see [Deploying on Oracle Cloud Always Free](#-deploying-on-oracle-cloud-always-free) and [SPEC.md §7.3–7.4](SPEC.md#73-local-development-and-deployment-concise)).

---

## 📄 License & Status

- **Status:** Personal project, in active development from the ticket plan above. Tickets 01–06 are in: config, connection, registration, authorisation, `/help`, the SteamSpy catalog + Steam price scan pipeline, persisted state, the `/digest` posting path, the automatic Monday 09:00 Europe/Kyiv scheduler, all-or-nothing failure handling with rate-limit/scan-failed channel notices and `/rescan`, plus Docker/Compose deployment (named-volume state, Oracle Cloud Always Free runbook), an opt-in live smoke test, and an enforced ≥80% coverage gate — all working end to end.
- **License:** No license file yet — add one before any public release. Until then, treat the code as all-rights-reserved and ask before reusing it.
- **Spec:** [SPEC.md](SPEC.md) is the source of truth for behavior; where code and spec disagree, the spec wins (or the deviation is recorded in the PR).
