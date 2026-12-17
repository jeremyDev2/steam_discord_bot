# 06: Docker, deployment docs, live smoke test, and coverage gate

**What to build:** The packaging and documentation that lets the owner run the bot locally with Docker and deploy it to an Oracle Cloud Always Free VM, plus an opt-in live smoke test and an enforced >=80% test coverage check.

**Blocked by:** 04 (Weekly scheduler), 05 (Failure handling, rate-limit notice, and `/rescan`)

**Status:** ready-for-agent

**Acceptance criteria:**

- [ ] Multi-stage Dockerfile produces a small static Go binary image and builds cleanly
- [ ] `docker-compose.yml` uses `.env` and mounts a named volume for the data directory so state survives container restarts
- [ ] `.env.example` is complete and `.dockerignore` keeps `.env`, `.git`, and local data out of the image
- [ ] README / docs cover: creating the Discord application and bot token, inviting the bot with needed permissions, finding channel ID and owner user ID, running locally with Docker, and deploying on Oracle Cloud Always Free with Docker Compose
- [ ] Docs include a short appendix on free hosting options (including GitHub Actions scheduled workflow) with caveats
- [ ] Optional live smoke test is gated behind an environment flag, hits real Steam/SteamSpy/Discord, and is skipped by default in `go test ./...`
- [ ] A documented check (script or command) enforces total test coverage >= 80% and `go test ./...` passes with the gate
