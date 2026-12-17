# 03: Digest engine and `/digest`

**What to build:** The digest generator and the `/digest` slash command that posts discounted popular games to the configured channel as plain Markdown hyperlink lines, applying the selection, sorting, capping, and chunking rules from the spec.

**Blocked by:** 02 (Popular catalog, price scan, and `/refresh-catalog`)

**Status:** ready-for-agent

**Acceptance criteria:**

- [ ] Digest includes only current active discounts that started or deepened since the last digest; a steady sale that was already reported does not repeat, and a discount that deepens is reported again
- [ ] First run with no saved state sends all current qualifying discounts, capped at 20
- [ ] Normal digest shows at most 15 entries sorted by total review count descending, with a `+N more` note when qualifying entries were left out
- [ ] `/digest` with `full:true` sends the full list with no cap
- [ ] Each entry is a plain Markdown line: `[Game Name](https://store.steampowered.com/app/<appid>/) — -75% — 249 ₴ / $5.99` using Steam's formatted UAH and USD final prices; no embeds
- [ ] Long digests are split into multiple messages under Discord's 2000-character limit without splitting an entry across messages
- [ ] If there are no qualifying discounts for the digest, nothing is posted
- [ ] Digest posts to the configured channel; the invoking command reply is ephemeral; only the owner can run `/digest`
- [ ] Per-game digest state advances only after the channel post succeeds
- [ ] Unit tests cover selection, first-run rule, sorting/capping, `+N more`, formatting, and chunking; integration tests cover `/digest` end to end against fakes; Testify is used
