# 100 rounds debug / test / trace

Order: scan and debug first, then test.

## Scan (3 parallel audits: core, security, concurrency)

Bugs found and fixed, each verified by the test suite:

| Area | Fix |
|---|---|
| Backup restore | Config allowlist (no paths/URLs/fallback import), proxy validated, newline injection rejected, session charset/length caps, validate before replace-delete, error propagation |
| Sidecar | No redirect following, fresh session per request (no shared cookie jar), token header never forwarded, target port/userinfo rejected, envelope size cap |
| Pool | Explicit account beats env cookie; failover on account-local/5xx errors; short-429 retry when no healthy alternative; reset = latest exhausted window; pacing bucket key fixed |
| Delta/projects | Tool-list changes sent on delta even in project mode; slimming keeps parameters named title/default/example; orphan conversation claimed atomically; session Convs deep-copied (map race) |
| Tool protocol | No tool calls surfaced when no tools offered |
| Semantic summary | Burst 429 no longer benches the account |
| Agent | Symlink containment (EvalSymlinks), own credential files sensitive |
| Transport | MaskProxy never returns raw credentials; CLAUDE_BASE_URL restricted to https://claude.ai (loopback http for tests) |
| Config | Newline/equals injection in keys/values dropped |
| Watchdog | Health body read on 503 so degraded branch works |

Known remaining limits (documented, not hidden): unofficial web
endpoints; project cache TTL; aux conversation shared per account;
no global concurrency cap; state load-once per process (one gateway
per host assumed).

## Test rounds

- 117 Go tests + 11 sidecar tests, all green.
- `go vet` clean; `-race` on gateway/accounts/config green.
- Full suite `-count=3`, `-shuffle=on` green.
- 100 rotating rounds across 9 packages (shuffle, count=1): 100/100 ok.
- Backup end-to-end with fake account: encrypt, no plaintext in
  file, chmod 600, restore into fresh HOME, account restored.
- Cross-compile linux/amd64 + linux/arm64.
- Privacy scan: no personal identifiers, no real cookies/keys in
  source, tests or docs (fake data only).
