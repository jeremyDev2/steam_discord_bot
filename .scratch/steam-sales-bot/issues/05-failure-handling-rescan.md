# 05: Failure handling, rate-limit notice, and `/rescan`

**What to build:** Robust failure behavior for the scan and digest pipeline: polite retry with backoff, no partial digest and no state advance on failure, a clear notice in the Discord channel when Steam rate-limits or a scan fails, and a `/rescan` slash command to retry.

**Blocked by:** 03 (Digest engine and `/digest`)

**Status:** ready-for-agent

**Acceptance criteria:**

- [ ] Transient errors are retried with backoff before giving up
- [ ] If a scan is rate-limited (HTTP 429) or fails partway, no partial digest is posted and no per-game digest state advances, so nothing is lost for the next successful scan
- [ ] On Steam rate limits the bot posts a channel notice like `Steam has scan rate-limits, we need to wait some time`; on other scan failures it posts a concise scan-failed notice
- [ ] `/rescan` (owner only) retries the failed scan, replies ephemerally with the outcome, and on success completes the pending digest flow normally
- [ ] Error/rate-limit logging is clear and does not leak secrets
- [ ] Integration tests with fake servers returning 429 and mid-scan failures verify: notice posted, no state advance, no partial digest, and `/rescan` succeeding once the fake recovers; Testify is used
