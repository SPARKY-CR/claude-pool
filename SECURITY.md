# Security

- Your session cookie is like a password. It is stored only on your
  device, in plaintext `chmod 600` files — **not** in an OS
  keychain. That stops other local users, not anyone with access
  to your user account, an unencrypted disk image, or a home-folder
  backup. Keep the device encrypted; loosened secret files are
  tightened back to 0600 when read. Cookies are never logged and
  never sent anywhere except claude.ai (through the optional
  localhost sidecar).
- The gateway binds to localhost by default, requires a local API
  key (`Authorization: Bearer` or `x-api-key`), and checks the
  `Host` header (DNS-rebinding defence; allow extra names with
  `CLAUDE_ALLOWED_HOSTS=host1,host2`). A non-loopback `--host` is
  refused unless you explicitly pass `--allow-remote` (or
  `CLAUDE_ALLOW_REMOTE=1`): it is plain HTTP, so put a TLS reverse
  proxy or SSH tunnel in front. `/health` without the key returns
  status only.
- Claude Projects header docs are **off by default** (opt in with
  `project_mode=on` / `CLAUDE_PROJECT_MODE=on`): when on, the
  slimmed system+tools header is stored in a Claude Project on
  your account. Project mode is never carried in backups.
- Project mode: sensitive files (`.env`, keys, credential stores,
  this tool's own cookie/key files), gitignored files, and
  symlink targets that are sensitive are refused for `@file`
  mentions, `/attach`, model reads and the file tree. Commands
  still need your approval; command output is redacted
  (credential-shaped values) and control-escaped before it is
  shown or sent to the model. The denylist is defence in depth —
  read the command you approve.
- Gateway memory/summaries redact credential-shaped values before
  storage or injection; cookie/authorization lines are dropped.
  This is shape-based and cannot catch a secret with no
  recognisable shape.
- Account backups (`claude backup`) are encrypted with a passphrase
  (PBKDF2-HMAC-SHA256, 600k iterations, AES-256-GCM). Anyone with
  the backup file still needs the passphrase. Keep both private.
- Official API fallback is off by default. `ANTHROPIC_BASE_URL`
  must be https (http only to loopback); redirects stay on the
  same host so the API key cannot be bounced elsewhere.
- DNS: if system DNS is broken, lookups may fall back to public
  resolvers (8.8.8.8 / 1.1.1.1), which then see the query names.
  Set `CLAUDE_PUBLIC_DNS=off` to forbid that.
- The sidecar binds 127.0.0.1 only, checks `Host`, requires a
  local token, forwards only to https://claude.ai, and validates
  `IMPERSONATE_PROXY` (known scheme, host, port, no path/query).
  `curl_cffi` is version-pinned (`curl_cffi==0.13.0`) but **not**
  hash-pinned: wheels are platform-specific, so a single
  `--require-hashes` lock cannot cover Termux/Linux/macOS from
  one file. If you need hash pinning, generate a lock for your
  platform (`pip download` + `pip hash`) and install with
  `--require-hashes`; do not install an unpinned `curl_cffi`.

## Release integrity (no signing key)

There is no release signing key, so releases cannot be signed
today. What exists, and its limits:

- Every release carries `SHA256SUMS.txt` covering the archives
  and `install.sh`. The installer verifies the archive checksum
  (mandatory, fail-closed, exactly one entry) and refuses unsafe
  tar entries; `claude update` downloads the installer from the
  release assets and checksum-verifies it before executing, then
  pins the installer to that exact tag. Pin a version yourself
  with `CLAUDE_POOL_VERSION=vX.Y.Z` or `install.sh --version
  vX.Y.Z` instead of tracking latest.
- A checksum in the same release proves integrity against
  corruption or a swapped asset, **not** provenance: whoever can
  replace the release can replace the sums too.

### Maintainer step still needed: build-provenance attestation

The GitHub workflow cannot be pushed by the connector used for
day-to-day work, so this step is documented here for the
maintainer to apply by hand (web UI or a local clone). It needs
no signing key: GitHub's OIDC identity signs the provenance.

In `.github/workflows/ci.yml`, after the `build all platforms`
step and before the release step, add (permissions at job level;
keep the existing `contents: write` for the release step):

```yaml
    permissions:
      contents: write
      id-token: write
      attestations: write
    steps:
      # ... existing steps ...
      - name: attest build provenance
        if: github.event_name == 'push'
        uses: actions/attest-build-provenance@4d101475d8b20a2381f78447822ac1eab6504dd8 # v4.2.2
        with:
          subject-path: |
            dist/claude-pool-*.tar.gz
            dist/claude-pool-*.zip
            dist/install.sh
            dist/SHA256SUMS.txt
```

Users can then verify a download with
`gh attestation verify <file> --repo SPARKY-CR/claude-pool`, or
require it in the installer with
`CLAUDE_POOL_REQUIRE_ATTESTATION=1` (needs `gh`). Until the
maintainer applies this, that flag will fail closed — by design.

- CI checks (vet, race tests, pinned `govulncheck`, Python and
  shell tests) run from `ci/build.sh` when `CI=true` or
  `RUN_CHECKS=1`, so they do not depend on editing the workflow.
- This tool uses unofficial claude.ai web endpoints. They may
  change or stop working at any time. Use at your own risk and
  respect Anthropic's terms for your account.
- Report issues privately to the repository owner; do not paste
  cookies, API keys or backup files into issues.
