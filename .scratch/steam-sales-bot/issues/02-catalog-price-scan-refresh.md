# 02: Popular catalog, price scan, and `/refresh-catalog`

**What to build:** The data pipeline that finds popular paid base games on Steam and checks their current discounts in UAH and USD, persisted across restarts, plus a `/refresh-catalog` slash command that refreshes the catalog and runs a price scan and reports the result ephemerally.

**Blocked by:** 01 (Walking skeleton: bot comes online and `/help` works)

**Status:** ready-for-agent

**Acceptance criteria:**

- [x] Catalog is fetched from the SteamSpy API (all pages until empty) and filtered to total reviews (positive + negative) >= 10,000
- [x] Only paid base games qualify: DLC, demos, bundles, soundtracks, and free-to-play titles are excluded, and Steam appdetails confirms type is game and the app is not free
- [x] Prices are fetched from the official Steam store appdetails API with `cc=ua` and `cc=us`, reading `discount_percent`, `final`, and `final_formatted` for each region
- [x] HTTP requests are politely throttled and transient failures are retried; no scraping is used
- [x] Catalog and per-game last-reported discount information are saved to a JSON state file in the configured data directory using atomic writes, and reloaded on startup
- [x] `/refresh-catalog` (owner only) refreshes the catalog, scans prices, replies ephemerally with how many games qualified, and is wired to the shared pipeline
- [x] HTTP clients for SteamSpy and Steam appdetails are injectable (base URLs) so tests use `httptest` fake servers with no network
- [x] Unit tests cover filtering, throttling/retry, state load/save, and command reply; integration tests cover the full catalog-to-state pipeline against fakes; Testify is used throughout
