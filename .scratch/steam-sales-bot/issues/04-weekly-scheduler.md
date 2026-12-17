# 04: Weekly scheduler (Monday 09:00 Europe/Kyiv)

**What to build:** An in-process scheduler that runs the weekly digest automatically every Monday at 09:00 Europe/Kyiv through the same digest path used by `/digest`, without double-posting across restarts.

**Blocked by:** 03 (Digest engine and `/digest`)

**Status:** ready-for-agent

**Acceptance criteria:**

- [ ] The bot schedules the automatic digest for Monday 09:00 Europe/Kyiv and runs the same digest generation and posting path as `/digest`
- [ ] The scheduler uses the Europe/Kyiv timezone correctly and stays correct across daylight-saving changes
- [ ] Restarting the bot does not double-post the same scheduled digest (the last scheduled run is persisted and checked)
- [ ] Scheduled runs are logged clearly
- [ ] Clock and timezone are injectable so tests can verify next-run calculation and restart behavior deterministically, without waiting or network access
- [ ] Unit tests with Testify cover next-run calculation, DST boundary, and restart idempotency
