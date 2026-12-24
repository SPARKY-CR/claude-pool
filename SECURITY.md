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

## Release integrity (Ed25519 signing)

Every release carries `SHA256SUMS.txt` covering the archives and
`install.sh`, plus `SHA256SUMS.txt.sig`: a detached Ed25519
signature over the exact checksum file, made in CI with the
maintainer's private key. The matching public key is embedded in
`install.sh` (`RELEASE_PUBKEY_B64`) and in
`internal/commands/release_signing.go` (`releasePublicKeyB64`).

- The installer verifies the signature (needs `openssl`; Termux:
  `pkg install openssl`) before trusting any checksum, then
  verifies the archive checksum (mandatory, fail-closed, exactly
  one entry) and refuses unsafe tar entries. `claude update`
  verifies the signature, downloads the installer from the
  release assets, checksum-verifies it before executing, and pins
  the installer to that exact tag. A missing, malformed,
  wrong-key or tampered signature fails closed once a public key
  is embedded. Pin a version yourself with
  `CLAUDE_POOL_VERSION=vX.Y.Z` or `install.sh --version vX.Y.Z`.
- The private key exists only as the GitHub Actions secret
  `RELEASE_SIGNING_KEY` and in the maintainer's offline backup.
  It is never in this repo, chat or logs. If it is lost, a new
  key pair must be generated, the new public key embedded, and
  users update once by hand (old binaries refuse new signatures).
- Transition: until the maintainer completes the steps below and
  the public key is embedded, releases are checksum-only and the
  installer/updater print a warning saying so.

### Maintainer steps to enable signing (in this order)

1. On your own device: `bash ci/gen-signing-key.sh` (Termux:
   `pkg install openssl` first). It writes the private key to a
   chmod-600 file, prints only the public key, and refuses to
   overwrite an existing key.
2. GitHub repo -> Settings -> Secrets and variables -> Actions ->
   New repository secret: name `RELEASE_SIGNING_KEY`, value = the
   whole private-key file contents. Keep an offline backup of
   that file; never send it anywhere else.
3. Apply the workflow change by hand (the connector used for
   day-to-day work cannot push workflow files): in
   `.github/workflows/ci.yml`, give the `build all platforms`
   step the secret:

   ```yaml
      - name: build all platforms
        env:
          VERSION: ${{ steps.version.outputs.version }}
          RELEASE_SIGNING_KEY: ${{ secrets.RELEASE_SIGNING_KEY }}
        run: bash ci/build.sh
   ```

4. Embed the printed public key in both `install.sh`
   (`RELEASE_PUBKEY_B64`) and `internal/commands/release_signing.go`
   (`releasePublicKeyB64`) in one commit. From that push on, CI
   fails closed if the secret is missing, and installer/updater
   refuse unsigned or tampered releases.

Optional extra: GitHub build-provenance attestation (OIDC, no
key) can be required in the installer with
`CLAUDE_POOL_REQUIRE_ATTESTATION=1` (needs `gh`); it complements,
not replaces, the signature above.

- CI checks (vet, race tests, pinned `govulncheck`, Python and
  shell tests) run from `ci/build.sh` when `CI=true` or
  `RUN_CHECKS=1`, so they do not depend on editing the workflow.
- This tool uses unofficial claude.ai web endpoints. They may
  change or stop working at any time. Use at your own risk and
  respect Anthropic's terms for your account.
- Report issues privately to the repository owner; do not paste
  cookies, API keys or backup files into issues.
