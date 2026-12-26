# claude-pool

Your claude.ai accounts as one seamless pool: a Termux/terminal chat,
a project agent, and a local OpenAI/Anthropic-compatible API gateway
for other agents (Hermes, OpenCode, ...). Accounts rotate with no
primary; a limited account rests and rejoins; context carries over
through a local transcript, semantic summaries and Claude Projects.

> Built zero-to-finish by AI (khorkak, an AI assistant) at the
> owner's direction. Uses unofficial claude.ai web endpoints; they
> may change at any time. See SECURITY.md.

## Quick start (3 steps)

```sh
# 1. Install (Linux / Termux / macOS)
curl -fsSL https://raw.githubusercontent.com/SPARKY-CR/claude-pool/main/install.sh | bash
# 2. Add your account (paste the sessionKey cookie; input is hidden,
#    no account name is asked -- it is saved by its email)
claude setup
# 3. Chat, or serve the local API for other agents
claude          # terminal chat
claude serve    # OpenAI/Anthropic API on http://127.0.0.1:8787
```

Add more accounts with `claude setup` again; they rotate
automatically. `claude accounts` shows each account's email,
health and limit windows. `claude update` self-updates (accounts
kept); every push to `main` auto-releases a new version.

Termux notes: the installer picks the Android build automatically.
The optional browser-fingerprint sidecar (helps when Cloudflare
blocks direct requests) needs Python + `curl_cffi`; enable it in
one command, or let the installer do it:

```sh
pkg install python && pip install 'curl_cffi==0.13.0'
# or: curl -fsSL https://raw.githubusercontent.com/SPARKY-CR/claude-pool/main/install.sh | INSTALL_SIDECAR=1 bash
```

On a phone, keep WARP off inside the tool and use the WARP app VPN
if direct requests are blocked (see the WARP section below).

## Install (one line, Linux / Termux / macOS)

```sh
curl -fsSL https://raw.githubusercontent.com/SPARKY-CR/claude-pool/main/install.sh | bash
```

Detects your OS/architecture, downloads the latest release binary
plus the sidecar, verifies the checksum (mandatory, fail-closed),
and installs to
`~/.local/bin` (Termux: `$PREFIX/bin`). To install into your own
folder instead, set `INSTALL_DIR`, for example
`INSTALL_DIR=$HOME/claude`; the installer then prints the exact run
command for that folder. Pin a release instead of latest with
`CLAUDE_POOL_VERSION=vX.Y.Z` or
`curl -fsSL .../install.sh | bash -s -- --version vX.Y.Z`.
Releases are Ed25519-signed: the installer and `claude update`
verify `SHA256SUMS.txt.sig` against the embedded public key
before trusting checksums, and fail closed on a missing or
tampered signature (see SECURITY.md; optional extra:
`CLAUDE_POOL_REQUIRE_ATTESTATION=1`). Then:

```sh
claude setup    # add an account (sessionKey, hidden paste)
claude serve    # local API gateway on 127.0.0.1:8787
```

Windows: download `claude-pool-<ver>-windows-amd64.zip` from the
GitHub Releases page, verify it against `SHA256SUMS.txt`, unzip, and
run `claude.exe setup` then `claude.exe serve` in PowerShell.

## Install (manual archive, no Go needed)

Download the archive for your platform from the GitHub Releases page,
verify it against `SHA256SUMS.txt`, unpack, and run:

| Platform | Archive |
|---|---|
| Linux server (x86_64) | `claude-pool-<ver>-linux-amd64.tar.gz` |
| Linux ARM server | `claude-pool-<ver>-linux-arm64.tar.gz` |
| Termux on Android | `claude-pool-<ver>-android-arm64.tar.gz` |
| Windows | `claude-pool-<ver>-windows-amd64.zip` |
| macOS Intel | `claude-pool-<ver>-darwin-amd64.tar.gz` |
| macOS Apple Silicon | `claude-pool-<ver>-darwin-arm64.tar.gz` |

```sh
tar -xzf claude-pool-*-linux-amd64.tar.gz
cd claude-pool-*-linux-amd64
./claude --version
./claude setup            # add an account (sessionKey, hidden paste)
./claude serve            # local API gateway on 127.0.0.1:8787
```

Installed layout is clean -- only the binary at the root:

```
claude/
|-- claude                       # main program
`-- lib/
    |-- impersonate_proxy.py     # browser-fingerprint sidecar
    `-- claude-gateway-watchdog.sh
```

Termux: same steps with the `android-arm64` archive. The optional
browser-fingerprint sidecar (`lib/impersonate_proxy.py`, needs Python +
`curl_cffi`) is included in every archive for datacenter IPs.

Build from source: `bash ci/build.sh` cross-compiles every platform
into `dist/` with checksums. CI does the same on GitHub Actions and
auto-releases on every push to main.

---

# Claude CLI (Go) — Termux agent

Chat with claude.ai from Termux, with a seamless account pool and a
project agent mode. Single static binary, Go standard library only.
English UI, no emojis. The cookie stays on your phone.

## Install (Termux)

```sh
unzip -o ~/storage/downloads/claude-go.zip -d ~/claude-go
cd ~/claude-go && chmod +x claude-arm64
./claude-arm64 setup
./claude-arm64 --account muse
```

No Python, curl or jq needed. Existing account files
(`~/.claude_session_key_<name>`), config (`~/.claude_cli.conf`),
transcript (`~/.claude_cli_transcript`) and proxy file from the Python
version keep working unchanged.

## Account pool

Accounts rotate in a pool; there is no primary account. Each message
uses the least-recently-used healthy account. A rate-limited account
is skipped until its reset, then rejoins automatically. The local
transcript is the source of truth, so context carries over on every
switch and you only see the result.

- `/pool list`, `/pool order <names...>`, `/pool quiet on|off`, `/pool on|off`
- `/autoswitch on|off`
- Save at least two accounts with `setup` for rotation. Setup never
  asks for an account name: it reads the account email from Claude,
  saves under an email-derived safe name, shows the email in
  `accounts`/`serve`, and re-running setup with the same email
  updates that account instead of duplicating it. Legacy named
  accounts keep working and learn their email on the next check.
  Emails stay in the private local config/backup and are masked in logs.
- `claude accounts` (or `claude health`) validates every pooled
  account read-only (organizations + bootstrap; no chat quota) and
  prints status (`ok`, `invalid`, `limited`, `cloudflare`,
  `network`), default model, known limit windows and last
  success/failure. `--json` for scripts, `--account <name>` for one.
  An `invalid` account is skipped by the pool until a later check
  finds it valid again; fix it with `claude setup`. Only a 401 or a
  403 that explicitly says the session is invalid/expired counts as
  `invalid` — a bare 403 (Cloudflare/WAF/network block) is reported
  as `cloudflare`/`network` and never benches the account.

## Controls inside the tool

`/model`, `/effort` (thinking amount), `/think` (thinking display),
`/usage`, `/account`, `/proxy` (http/https/socks5/socks5h), `/style`
(warm/pro/full/bubbles palettes), `/theme`, `/settings`, `/attach`,
`/export`, `/copy`, `/retry`, `/search`, `/list`, `/open`, `/expand`.
Tab completes slash commands; arrows/Home/End/history edit the line.

## Project agent mode

Run inside a project folder (auto-on in a git repo, or `/project on`).
The agent reads the file tree and `@file` mentions, proposes edits as
diffs, and runs commands — every write and command needs your y/N
approval. Sensitive files (.env, keys, credentials, .git internals)
are never read or sent. `/git` shows status and diff summary.

## Architecture

```
cmd/claude          entry point
internal/config     ~/.claude_cli.conf, private file writes
internal/transport  claude.ai API, SSE streaming, proxy (incl. SOCKS5)
internal/accounts   pool rotation, limited-until + health tracking
internal/health     read-only account validation and classification
internal/session    local transcript (source of truth), recap
internal/render     markdown, tables, code highlight, palettes
internal/term       line editing (arrows, history, Tab) via termios
internal/agent      project tools: tree, read, diff/edit, run, git
internal/commands   app, slash commands, setup, agent loop
internal/gateway    local OpenAI/Anthropic API for other agents
```

## API gateway for other agents (serve)

Instead of being the agent, this tool can be the model: a local API
server backed by the account pool. Hermes, OpenCode or any
OpenAI/Anthropic-compatible agent connects to it; accounts rotate
behind it and a rate-limited account is skipped until its reset.
The agent sends the full history with every request, so switching
accounts is invisible to it.

```sh
./claude-arm64 serve                  # 127.0.0.1:8787
./claude-arm64 serve --port 8787 --host 127.0.0.1
```

On first start a local API key is generated and saved to
`~/.claude_api_key` (chmod 600) and printed once. Every request
needs it (`Authorization: Bearer <key>` or `x-api-key: <key>`).
Binding beyond localhost is refused unless you explicitly pass
`--allow-remote` (or `CLAUDE_ALLOW_REMOTE=1`): it is plain HTTP and
anyone with the key can spend your accounts, so use a TLS reverse
proxy or SSH tunnel. The `Host` header is checked (loopback by
default; `CLAUDE_ALLOWED_HOSTS=host1,host2` for a proxy hostname).
Use `--api-key <key>` to override the stored key. The key and the
session cookies are plaintext chmod 600 files, not an OS keychain
(see SECURITY.md).

Endpoints:

- `POST /v1/chat/completions` — OpenAI shape, stream and non-stream,
  tools/tool_choice translated to a strict delimited prompt protocol,
  validated against the tool schemas, and parsed back into
  `tool_calls`. Malformed tool output gets one automatic repair retry
  inside the same conversation; the protocol never reaches the client.
- `POST /v1/messages` — Anthropic shape, stream and non-stream,
  `tool_use` blocks, thinking blocks when thinking is enabled.
- `GET /v1/models` — the exact live model catalog from Claude
  itself. The gateway reads each pooled account's claude.ai
  bootstrap payload (`claude_ai_available_models` for catalog order
  and `minimum_tier`, the chat `model_selector_config` for display
  name/disabled state, `model_selector_state` for the account
  default), merges across accounts, caches for 15 minutes
  (`models_ttl_minutes` / `CLAUDE_MODELS_TTL_MINUTES`), refreshes
  periodically in the background and on `?refresh=1`. A model
  Claude releases appears automatically, free or paid, exactly as
  the site lists it; `available`/`disabled`/`disabled_reason`
  reflect the account's own picker state. Anthropic shape is
  returned when an `anthropic-version` header is present. Only if
  every fetch fails does it serve the last-known cache, then a
  small built-in fallback. Selecting a catalog model sends that
  exact web model id upstream and prefers a pooled account where
  Claude says it is selectable; unknown/API-style ids send no
  model (account default), because the web endpoint rejects them.
- `GET /v1/usage` — real per-account quota windows (percent used,
  reset time) from the usage endpoint. Auth required.
- `GET /v1/limits` — self-measured rate-limit timing (see below).
  Auth required.
- `GET /v1/accounts` — per-account health (fresh read-only check;
  `?cached=1` for the last known picture). Auth required. The
  gateway also checks in the background every 15 minutes
  (`account_health_interval_minutes` in config or
  `CLAUDE_ACCOUNT_HEALTH_INTERVAL_MINUTES`; `0`/`off` disables;
  while any account is `invalid` it rechecks every 2 minutes so a
  fixed account readmits quickly),
  logs status transitions only, and skips `invalid` accounts until
  they validate again. At startup, account validation and catalog
  refresh first wait (bounded, 15s) for a configured sidecar to
  answer `/health` — `/health` reports degraded meanwhile — so
  validation does not race a still-booting sidecar.
- `GET /health` — deep liveness for the watchdog. Without the
  API key it returns status only (`{"status":"ok"}` / 503
  `{"status":"degraded"}`); with the key (`Authorization: Bearer`
  or `x-api-key`) it also returns
  `{"sidecar":"ok|off|down","accounts":N,"account_health":{...}}`
  (per-account status summary from the last check, no secrets, no
  network here; a configured-but-unreachable sidecar is probed
  with a 2s timeout, no cookie sent).

Session affinity and quota saving: the gateway remembers which web
conversation on which pooled account holds each agent conversation
(only turn hashes are stored, in `~/.claude_gateway_sessions`,
chmod 600, 7-day TTL, max 64 sessions). Each request then sends only
the new turns, not the full history. Agents may send an
`X-Session-Id` header; without it, the conversation is matched by
history prefix. If the pinned account is rate limited, the next
healthy account receives a compact recap once, then delta again;
switching back to an account reuses that account's existing chat
for the session instead of creating a new one. A
rewritten/forked history falls back to a full-context conversation.
Long histories are compressed deterministically: system and recent
turns verbatim, older turns as one-line summaries, with a clear note.

Different sessions complete concurrently; only requests for the
same session are serialized (session header, or system + first-turn
history prefix), so delta sending into one web conversation cannot
interleave. Each completion is bounded by an upstream timeout
(default 10 minutes; `upstream_timeout_seconds` in config or
`CLAUDE_UPSTREAM_TIMEOUT_SECONDS`, 0 disables) and a client
disconnect cancels the upstream request. Quick calls (usage, model
catalog, reset checks) use a shorter timeout (default 30s;
`short_timeout_seconds` / `CLAUDE_SHORT_TIMEOUT_SECONDS`).

Why new Claude chats appear, and what bounds them: a web
conversation is created only for a new session, a forked/rewritten
history, a quality rotation, the first switch to an account, a
vanished conversation (404), a failover retry, or the first
auxiliary call on an account -- and every creation/reuse is logged
with its reason (`event=conv_create` / `conv_reuse`). Agent side
calls that are not the user conversation (title generation,
conversation summarization/compression, detected narrowly and only
when they do not continue a stored session) reuse one dedicated
auxiliary conversation per account and never overwrite the real
session mapping, even when they carry the same session header. A
conversation created for an attempt whose send then fails before
any text streams (429, auth, network) is remembered as an orphan
and reused for the next fresh conversation on that account, so
failed attempts do not leave a new empty chat each time.

Claude Projects mode (default off; `project_mode=on` in
`~/.claude_cli.conf` or `CLAUDE_PROJECT_MODE=on` enables): one
fixed Claude Project (`agent-gateway`) per pooled account is the
agent's home. The system+tools header, slimmed (short tool
descriptions; schema examples/defaults/titles dropped, names,
types, required fields and enums kept), is seeded once into
project knowledge (`agent-header.md`, versioned by header hash
and updated only when the agent header changes). Every new or
rotated chat is created inside that project and inherits the
header, so the heavy header is not resent; delta reuse inside a
chat is unchanged, rotation is a new chat in the same project
plus summary/anchors, and an account switch uses that account's
project. Any project API failure falls back to the previous
full-header mode and is logged (`event=project_fallback`).
Project knowledge still occupies context and counts toward
usage (cached on reuse); free accounts allow up to five
projects, and chats in a project do not see each other.

Growth safeguards: the header doc is replaced, never appended,
and duplicate/stale/corrupted header docs are pruned on every
seed. The slimmed header is capped (`project_header_max_chars`,
default 120000) and total project knowledge is capped
(`project_knowledge_max_chars`, default 200000); past a cap the
gateway falls back to the full-header prompt instead of filling
every chat's context. Different agent headers split into their
own projects (`agent-gateway-<hash8>`), capped at
`project_max_projects` (default 4, leaving one of the free
five); at the cap the oldest gateway project is evicted by
replacing its header, and other cached headers for it are
invalidated so nothing silently inherits the wrong header.
Cached project UUIDs expire after 6 hours, so a project deleted
or renamed by hand is re-discovered. Project health (header
hash/size, seeding, fallback count and last error class, no
content) is recorded in `~/.claude_gateway_project_health`
(chmod 600) and shown by `claude limits`. Old gateway chats are
not auto-deleted: no verified archive/delete endpoint is used,
sessions are capped locally (64, 7-day TTL), and rotation is
capped and spaced; delete old chats in the Claude UI if the
project chat list grows.

Long-session rotation (quality): context rot degrades model quality
well before the window fills (Chroma's 18-model study), and middle
context is recalled worst (Lost in the Middle). Following
Anthropic's layered guidance, when a session's estimated size
crosses a conservative threshold (default 60000 estimated tokens),
the gateway rotates to a fresh web conversation before quality
drops. Before rotating it asks Claude itself, in the old
conversation (one attempt, never shown to the client, not a client
turn), for a semantic summary in a strict template: goal,
decisions and reasons, constraints, files and code state, open
items, exact names/numbers/commands. The summary is validated and
size-capped; on any failure or rate limit rotation falls back to
the deterministic structured state note with stale tool outputs
cleared to tool name + one-line result. Either way, verbatim
anchors ride beside the summary: exact user instructions,
commands, identifiers and short code snippets, deduped and capped,
never summarized. System, the recent tail and the new message stay
verbatim. Disable the model summary with `semantic_summary=off` in
`~/.claude_cli.conf` or `CLAUDE_SEMANTIC_SUMMARY=off` (it costs a
little quota per rotation).

Retrieval: rotated-out older turns are indexed locally in
`~/.claude_gateway_memory` (chmod 600, hashed session key, capped
segments, 7-day TTL, secrets and tool protocol stripped). When a
later message references earlier detail, deterministic keyword /
entity matching injects only the relevant original excerpt(s),
capped and framed, into that request; unrelated messages inject
nothing and the same excerpt is not repeated. It is keyword-based,
not semantic search, so a reference in completely different words
can miss.

Rotation never happens mid tool-call sequence or on the first
turn, is capped and spaced against loops, and is seamless: the
only sign is an `X-Claude-Pool-Rotation: rotated` response header.
Tune with `rotation_threshold_tokens` in `~/.claude_cli.conf` or
`CLAUDE_ROTATION_THRESHOLD_TOKENS` (0 disables; lower rotates
earlier with more summaries, higher keeps more verbatim context
but risks more context rot).

Usage reporting: token counts in completions are estimates (chars/4
of what was actually sent). Real quota windows, when the usage
endpoint provides them, come back in the `X-Claude-Pool-Usage`
response header and from `GET /v1/usage`.

Rate-limit marks and stale-mark revalidation: when an account hits
a real upstream 429, the gateway records when it frees up and where
that time came from -- the usage endpoint (`usage`), the
`Retry-After` header (`retry_after`), or a short guess
(`guessed`, default 5 minutes, `limited_guess_seconds` /
`CLAUDE_LIMITED_GUESS_SECONDS`; it used to be a blind 30 minutes).
A guessed/unknown mark, or one older than 5 minutes
(`limited_revalidate_after_seconds` /
`CLAUDE_LIMITED_REVALIDATE_SECONDS`), is revalidated with a
read-only usage check before it causes a session to abandon its
account or the pool to answer all-limited: if usage shows the
account free, the mark is cleared and the account is used; if it
is still limited, the mark is refreshed from real usage data. A
fresh usage-sourced mark is trusted without extra calls.

Self-measured rate-limit timing and adaptive pacing: Claude's free
web account exposes no usage windows or reset times (the usage
endpoint returns nulls), and a burst 429 may say `Retry-After: 0`.
So the gateway measures itself. Every upstream attempt is recorded
in `~/.claude_gateway_telemetry.json` (chmod 600, capped at 2000
records; timestamp, account, model, mode, input size, turns,
outcome, Retry-After, timings, gap since the previous attempt --
never content, cookies or ids; `telemetry_path` /
`CLAUDE_TELEMETRY_PATH`, `off` disables). From that history it
infers the burst window: fastest gap that succeeded, slowest gap
that still got a 429, success rate by gap and by input size,
recommended spacing and a confidence level that grows with samples.
Read it with `./claude limits` or `GET /v1/limits`.

Sends are paced per account and model family: initial spacing 2s,
a modest large-context floor (12s/15s/20s by effective size),
widening after a real 429 (30s quiet cooldown, spacing capped at
60s), relaxing 50% per success toward the floor (`pacing=off`,
`pacing_initial_seconds`, `pacing_min_seconds`,
`pacing_max_seconds` / `CLAUDE_PACING*`). A request never queues
behind a long learned wait when another healthy account can send
now: ready-account dispatch prefers it (affinity switches only
past a 15s wait, since switching costs a recap). Measured live
2026-12-24 with four accounts: four parallel small requests
finished in 2.4-4.4s; before ready-account dispatch a sequential
small request could wait ~25s behind a near-limit account's 60s
spacing. A short 429 (Retry-After absent or <= 60s) never marks
the account limited; with no other healthy account to fail over
to, the gateway retries it internally after 30s, then 60s
(honoring a longer
Retry-After; `rate_limit_retry_seconds` / `CLAUDE_429_RETRY_SECONDS`,
`off` disables) before answering 429, so the agent does not sleep
minutes on a burst limit. The sidecar passes through every
rate-limit response header, so a reset time Claude ever sends is
kept.

Logging (diagnose everything, leak nothing): the gateway writes
structured one-line `key=value` events to `~/.claude_gateway.log`
(chmod 600, rotated at 5 MiB with one `.1` copy kept;
`gateway_log_path` / `CLAUDE_GATEWAY_LOG`, `off` disables the file,
`gateway_log_max_bytes` / `CLAUDE_GATEWAY_LOG_MAX_BYTES` sets the
cap) and mirrors them to stdout unless `gateway_log_stdout=off`.
Read them with:

```sh
./claude logs              # last 100 lines
./claude logs --tail 500
./claude logs --follow     # live, rotation-aware
```

Events, all carrying timestamp, `request_id` (also returned as the
`X-Request-Id` response header) and a short session hash:
`request` (endpoint, account, model requested/sent, mode
delta/full/recap/rotation/auxiliary/official, attempts, failover,
queue/first-token/upstream/total timings, Hermes-facing status and
result, rotated flag), `session` (affinity outcome
new/delta/fork/rotation/auxiliary, turn counts), `pool_decision`
(account chosen and why -- affinity, model_enabled, pool_lru,
auxiliary -- plus limited accounts skipped with reset time and
source), `upstream` (per attempt: mode, conversation create/reuse
and reason, upstream status, sanitized error code/message, timing;
also semantic-summary, repair and official-fallback calls),
`rate_limit` (kind: upstream_429, affinity_limited_skip,
all_limited, mark_cleared_revalidated, still_limited_revalidated,
revalidate_failed/unknown; reset time and its source),
`conv_create` / `conv_reuse` / `conv_orphan_saved` (explicit reason
for every web chat created or reused), and `startup`. Healthy
`/health` polls are not logged; degraded ones are. Logs never
contain content, prompts, cookies, keys or raw organization /
conversation ids. Disable with `request_log=off` /
`CLAUDE_REQUEST_LOG=off`.

Config safety: `~/.claude_cli.conf` read-modify-write (settings
and pool state: sequence numbers, limited marks) is serialized
across processes with an flock and written atomically (tmp +
rename, chmod 600), so running the CLI while the gateway serves
cannot lose settings. Session/memory state files are likewise
atomic and file-locked.

Official API fallback (off by default): set `official_fallback=on`
in `~/.claude_cli.conf` (or `CLAUDE_OFFICIAL_FALLBACK=1`) and provide
`ANTHROPIC_API_KEY`. If the web route then fails with proven
auth-invalid (401, or 403 explicitly saying the session is dead —
never a bare 403 WAF block) on every account, the request is
retried on the official
Anthropic API with native tools. It never triggers on rate limits,
the cookie is never sent anywhere, and official usage is billed
separately by Anthropic. `ANTHROPIC_BASE_URL` must be https
(http only to loopback) and redirects stay on the same host.

Connect Hermes (custom provider in `~/.hermes/config.yaml`):

```yaml
model:
  provider: custom
  base_url: http://127.0.0.1:8787/v1
  api_key: sk-local-PASTE-YOUR-KEY
  default: claude-sonnet-5-6
```

Connect OpenCode (`opencode.json`):

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "claude-pool": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "Claude Pool",
      "options": {
        "baseURL": "http://127.0.0.1:8787/v1",
        "apiKey": "sk-local-PASTE-YOUR-KEY"
      },
      "models": {
        "claude-sonnet-5-6": { "name": "Sonnet 5.6" }
      }
    }
  }
}
```

### Cloudflare-blocked server? Browser-fingerprint sidecar

On a datacenter server, Cloudflare may block plain Go requests to
claude.ai even with a valid cookie. The optional Python sidecar
`lib/impersonate_proxy.py` (curl_cffi) replays the gateway's requests
with a real Chrome TLS/HTTP fingerprint, which reaches the API from
the same server. It is the only Python piece and it is off by
default; direct behavior is unchanged without it.

```sh
pip install 'curl_cffi==0.13.0'
python3 lib/impersonate_proxy.py        # 127.0.0.1:8790, keep running
./claude setup --impersonate http://127.0.0.1:8790
./claude serve --impersonate http://127.0.0.1:8790
```

Chat works the same way: `./claude --impersonate
http://127.0.0.1:8790`. Instead of the flag you can set
`CLAUDE_IMPERSONATE_URL=http://127.0.0.1:8790` or
`impersonate_url=http://127.0.0.1:8790` in `~/.claude_cli.conf`;
`--impersonate off` forces direct requests.

Security: the sidecar binds 127.0.0.1 only, requires a local token
shared through `~/.claude_impersonate_token` (chmod 600, created by
the sidecar; or `CLAUDE_IMPERSONATE_TOKEN` on both sides), forwards
only to https://claude.ai, and never logs cookies or bodies. Its
request log is one structured line per forward (timestamp,
`request_id` matching the gateway log, method, masked path --
organization/conversation ids and any non-literal segment become
`*` -- status, duration); upstream errors log only the exception
type. The gateway's request-id header is stripped before
forwarding and never reaches claude.ai. `--log-file PATH` makes
the sidecar write its own log file (created chmod 600, rotated at
`IMPERSONATE_LOG_MAX_BYTES`, default 5 MiB); if you redirect stdout
to a file instead, chmod 600 that file. Upstream timeout:
`IMPERSONATE_TIMEOUT_SECONDS` (default 600). The Go
tool refuses a non-loopback sidecar URL so cookie headers cannot be
sent to another machine. `--impersonate chrome154` (pinned; must match the gateway
User-Agent version, the `chrome` alias shifts on library
upgrades) on the
sidecar picks the fingerprint; `IMPERSONATE_PROXY=socks5h://host:port`
(validated: known scheme, host and port, no path/query — an invalid
value fails closed) adds an upstream proxy for the sidecar's egress (the gateway's own
`--proxy` does not apply while the sidecar is on). Streaming (SSE)
passes through chunked. Tests: `python3 -m unittest
test_impersonate_proxy`.

### Still Cloudflare-blocked? WARP egress (off / on / auto)

Cloudflare WARP in proxy mode exposes a local SOCKS5 proxy
(`warp-cli mode proxy`, then `warp-cli connect`; default
`127.0.0.1:40000`). Egressing through it gives requests a WARP
address, which passes challenges that block some datacenter or
phone addresses. It is off by default and nothing changes
without it:

```sh
./claude serve --warp auto   # direct first; WARP only after a Cloudflare block
./claude serve --warp on     # always egress through WARP
./claude serve --warp off    # never use WARP (default)
```

The choice is saved (`warp=` in `~/.claude_cli.conf`; or
`CLAUDE_WARP=auto`), so chat, setup, accounts and serve agree,
and each screen shows the current WARP status. Setup also asks.
`--warp-proxy socks5h://host:port` (or `CLAUDE_WARP_PROXY` /
`warp_proxy=`) overrides the endpoint — e.g. a wireproxy WARP
setup usually listens on `socks5h://127.0.0.1:1081`, not the
warp-cli default 40000. Setup probes the endpoint before
validating: if it does not answer, setup asks for the right
address, and WARP `on` with no reachable proxy fails with a
clear error instead of a Cloudflare-block message. The proxy is global: set it once with
`claude proxy socks5h://host:port` (or `claude proxy off`) and
every account uses it; setup never asks for a proxy per
account, it only shows the global one. One account can differ:
`claude proxy --account NAME <url|off|clear>`. An explicit
`--proxy` for a single run always wins over WARP and the
global proxy. In auto mode only a Cloudflare block is
retried through WARP, once; rate limits, bad cookies and
network errors are not. With the sidecar available, on/auto
keep the browser fingerprint (auto uses a second sidecar on
127.0.0.1:8791 whose egress is WARP); without it, WARP is used
directly. If the WARP proxy is not running, the error says so
and how to start it.

Termux/Android: `warp-cli` does not run there and the WARP app
is a VPN with no local proxy endpoint, so `--warp` has nothing
to connect to on a phone. Keep it off there: with the WARP app
VPN on, direct mode already egresses through WARP; otherwise
use `--proxy` with a proxy app that provides a local endpoint.

### Keep it alive without systemd: watchdog

`lib/claude-gateway-watchdog.sh` starts the sidecar
(127.0.0.1:8790) and the gateway (127.0.0.1:8787), polls the deep
`/health` endpoints, and restarts whichever is down with
exponential backoff (a degraded gateway whose sidecar is healthy
again is restarted; a down sidecar is restarted first). Logs go to
`logs/gateway.log` and `logs/sidecar.log` next to the script
(chmod 600, copy-truncate rotation at 5 MiB, one old copy kept).
One instance at a time (lock dir with stale-pid takeover, pid
ownership checked before any kill, symlinked log/pid paths
refused); no systemd, no root, localhost only (a non-loopback
`GATEWAY_HOST` needs `CLAUDE_ALLOW_REMOTE=1`) -- safe on a small
sandbox. Run
it as the same user that ran `setup` so HOME finds the accounts:

```sh
chmod +x lib/claude-gateway-watchdog.sh
nohup ./lib/claude-gateway-watchdog.sh >> watchdog.log 2>&1 &
./lib/claude-gateway-watchdog.sh status
./lib/claude-gateway-watchdog.sh stop
./claude logs --follow     # the structured gateway log
```

Configuration via environment: `CLAUDE_GATEWAY_DIR`, `CLAUDE_BIN`,
`PYTHON`, `SIDECAR_SCRIPT`, `WATCHDOG_SIDECAR=auto|on|off` (auto
uses the sidecar when python3 + curl_cffi are present, else runs
the gateway direct), `GATEWAY_HOST`, `GATEWAY_PORT`,
`SIDECAR_PORT`, `WATCHDOG_LOG_DIR`, `WATCHDOG_INTERVAL` (default
10s), `WATCHDOG_MAX_LOG_BYTES`, `WATCHDOG_START_WAIT`,
`GATEWAY_EXTRA_ARGS`, `SIDECAR_EXTRA_ARGS`. A reboot still needs a
manual start or a cron `@reboot` line; there is no service
manager to hook into. Note the gateway also writes its structured
log to `~/.claude_gateway.log`; set `CLAUDE_GATEWAY_LOG_STDOUT=off`
in the watchdog's environment if you do not want the stdout copy
in `logs/gateway.log` as well.

### On-demand instead of always-on: wake proxy

If you do not want a watchdog polling all day, run the gateway on a
private port (e.g. 8788) and put `lib/claude_wake_proxy.py` on the
public port (8787). The proxy sleeps in `accept()` -- no polling,
near-zero CPU. The first connection runs your start command, waits
for `/health`, then forwards; after `--idle-seconds` (default 1800)
with no active connection it runs your stop command. Trade-off: the
first request after idle waits for startup (seconds); the rest are
unaffected.

```sh
python3 lib/claude_wake_proxy.py --listen 8787 --upstream 8788 \
    --start-cmd ./start-gateway.sh --stop-cmd ./stop-gateway.sh \
    --idle-seconds 1800
```

### Verify an agent pass actually applied its fix

A coding-agent pass can describe a fix in text without applying it
and still look successful. `scripts/agent-pass.sh` (driving-tooling
layer only; it never touches agent internals) snapshots the
worktree before/after a pass and, when edits were expected but no
file changed, relaunches once with an explicit "apply, do not just
describe" instruction appended to a copy of the prompt. A second
talk-only pass exits 3 instead of pretending success:

```sh
scripts/agent-pass.sh --dir /path/to/repo --prompt-file task.md -- \
  your-agent-command   # prompt path arrives as $AGENT_PASS_PROMPT_FILE
scripts/agent-pass.sh --no-expect-changes --dir . -- review-command
```

Gateway limits, honestly:

- Tool calling is prompt-based, not native: the model is instructed
  to emit tool calls in a strict delimited format, the gateway
  validates them against the schemas and repairs malformed output
  once. It works, but it is less reliable than a native tool API, and
  with tools enabled replies are buffered before streaming so the
  protocol never leaks. A repair retry costs a little extra quota.
- Session affinity means most requests send only the new turns. The
  first request of a conversation, a fork, and each account switch
  still send context (compressed history or a recap), which costs
  quota; very long histories are summarized, so early detail can be
  lost.
- Token counts in responses are estimates (chars/4 of what was
  sent); real quota windows are in `X-Claude-Pool-Usage` and
  `GET /v1/usage` when the usage endpoint provides them.
- Images in requests are noted as omitted; there is no image upload.
- Unofficial endpoints can change or block scripts at any time.

## Build

```sh
go test ./...
RUN_CHECKS=1 bash ci/build.sh   # vet + race + govulncheck (pinned) + python/shell tests, then build
python3 -m unittest test_impersonate_proxy test_sync_hermes_models
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o claude-amd64 ./cmd/claude
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o claude-arm64 ./cmd/claude
```

## Honest limits

- Unofficial claude.ai web endpoints; they can change or block scripts.
- Auxiliary-call detection is a narrow heuristic (title/summary/
  compression phrasing, no tools, short history, only when no
  stored session continues). An agent side call phrased differently
  still creates its own chat -- the conv_create reason in the log
  shows exactly which case happened.
- A model-catalog refresh after its TTL can delay the first
  request that needs it (bounded by the short timeout per account);
  other sessions are not blocked by completions, only by that
  one refresh.
- One gateway process at a time: session state is loaded once per
  process (the watchdog enforces a single instance).
- On account switch the new account gets a compact recap (recent
  messages, capped), not the original server-side conversation; each
  switch costs a little quota to re-read context.
- Model/effort/thinking availability depends on your plan.
- Rename/hide are local only; nothing is deleted online.
- Attach sends text-file contents inside the message; no image upload.
- Agent edits/commands always need approval; step cap is 8 per turn.

## Browser-shaped requests + message_limit

Completion requests match the claude.ai web client's shape:
browser field order, fresh `completion_request_id`, thinking
`auto` with medium effort by default, inline conversation
creation, client build/capability/device headers, gzip body.
The stream's `message_limit` event (real limit windows and
reset times, the only place a free account exposes them) is
parsed into telemetry and shown by `claude limits` and
`GET /v1/limits`. Pacing buckets are per account and model
family (Sonnet and Haiku do not queue behind each other).

## Account backup / restore

Move accounts to another device (for example Termux) without
extracting sessionKeys again:

```sh
claude update          # self-update to latest release (accounts kept)
claude backup                 # encrypted file, passphrase asked hidden twice
claude backup --stdout        # base64 text for copy/paste transfer
claude restore claude-backup-YYYYMMDD-HHMMSS.json
claude restore --stdin        # paste the base64 text, then passphrase
```

The backup is one encrypted file (PBKDF2-HMAC-SHA256, 600k
iterations, AES-256-GCM, chmod 600). It holds account names,
sessionKey/cf_clearance, proxy and settings. Restore validates each
account read-only before writing it, asks merge vs replace when
accounts already exist (`--merge` / `--replace` to skip the prompt),
and rejects a wrong passphrase or a tampered file. Treat the backup
file plus passphrase like a password.

Restore is a numbered 4-step flow and never waits silently:
`[1/4]` paste the backup text and press Enter (one-line base64 needs
Enter only; multi-line finishes with Ctrl+D, in Termux tap CTRL then
D), `[2/4]` hidden passphrase, `[3/4]` merge or replace, `[4/4]`
read-only account check with per-account progress, then a summary.
