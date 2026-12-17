# 01: Walking skeleton: bot comes online and `/help` works

**What to build:** A runnable Go bot that loads configuration from environment variables, connects to the Discord gateway using discordgo, registers the slash commands, enforces owner-only command use, and answers `/help` ephemerally. This proves the whole bot lifecycle end to end: process starts, config validates, bot connects, commands register, and the owner gets a reply in Discord.

**Blocked by:** None (can start immediately)

**Status:** ready-for-agent

**Acceptance criteria:**

- [x] Go module builds with `go build ./...` and `go test ./...` passes
- [x] Configuration comes from environment variables (Discord bot token, channel ID, owner user ID, data directory); missing required values fail at startup with a clear error message
- [x] `.env.example` lists every variable; `.env` is gitignored and no secrets are committed
- [x] Bot connects to the Discord gateway and registers the slash commands
- [x] `/help` responds ephemerally to the owner and lists `/digest` (with optional `full`), `/rescan`, `/refresh-catalog`, and `/help`, and explains the weekly Monday 09:00 Europe/Kyiv digest
- [x] Any non-owner who runs a slash command gets an ephemeral denial and no action is taken
- [x] Unit tests with Testify cover config validation, owner authorization, and the `/help` response without touching the network
- [x] Package layout is clear and beginner-friendly for a Go newcomer
