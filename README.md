# Steam Sales Bot

A private, single-user Discord bot that posts a weekly digest of newly
discounted, genuinely popular Steam games. The full product and
implementation specification is in [SPEC.md](SPEC.md); the incremental
build plan is in [.scratch/steam-sales-bot/issues/](.scratch/steam-sales-bot/issues/).

**Status: ticket 01 (walking skeleton).** The bot starts up, validates
its configuration, connects to the Discord gateway, registers the
slash commands, enforces owner-only use, and answers `/help`
ephemerally. `/digest`, `/rescan`, and `/refresh-catalog` are
registered but are safe stubs until their tickets land — they reply
that they are not available yet and do nothing else.

Commands (owner only, all replies ephemeral):

| Command | What it will do |
|---|---|
| `/digest [full]` | Post the digest now; `full: true` removes the entry cap |
| `/rescan` | Retry a failed scan, with the normal cap |
| `/refresh-catalog` | Refresh the popular-games catalog |
| `/help` | List the commands and explain the weekly Monday 09:00 Europe/Kyiv digest |

## Run locally

Prerequisite: Go (see the `go` directive in `go.mod`).

1. Create the Discord application and bot token (Developer Portal →
   your application → **Bot** → **Add Bot**; leave all privileged
   intents off), invite the bot to your server with the `bot` and
   `applications.commands` scopes, then find your channel ID and your
   own user ID (Discord Settings → Advanced → Developer Mode, then
   right-click → Copy ID). See SPEC.md §7.2 for the full steps.
2. Configure the bot from environment variables. The bot reads its
   environment directly (it does not parse `.env` itself), so load
   `.env` into your shell:

   ```sh
   cp .env.example .env   # then fill in DISCORD_TOKEN, CHANNEL_ID, OWNER_USER_ID
   set -a; source .env; set +a
   ```

3. Run it:

   ```sh
   go run ./cmd/steam-bot
   ```

   On startup it validates the configuration (a missing or invalid
   required variable exits immediately, naming the variable), creates
   the data directory (`DATA_DIR`, default `./data`), connects to
   Discord, and registers the four global slash commands. Try `/help`
   in Discord — only the configured owner gets an answer; everyone
   else gets an ephemeral denial. Stop with Ctrl+C.

## Test

```sh
go test ./...
go vet ./...
```

The test suite is hermetic: config validation, owner authorisation,
the `/help` reply, option parsing, and command registration all run
against fakes with no network access.

## Layout

```text
cmd/steam-bot/main.go     wiring: config -> Discord session -> handlers -> run
internal/config/          environment parsing + validation
internal/bot/             slash commands, owner check, dispatch, Discord adapter
SPEC.md                   the specification (read this first)
```
