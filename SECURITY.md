# Security

- Your session cookie is like a password. It is stored only on your
  device in `chmod 600` files, never logged, never sent anywhere
  except claude.ai (through the optional localhost sidecar).
- The gateway binds to localhost by default and requires a local
  API key. Do not expose it to a network.
- Account backups (`claude backup`) are encrypted with a passphrase
  (PBKDF2-HMAC-SHA256, 600k iterations, AES-256-GCM). Anyone with
  the backup file still needs the passphrase. Keep both private.
- This tool uses unofficial claude.ai web endpoints. They may change
  or stop working at any time. Use at your own risk and respect
  Anthropic's terms for your account.
- Report issues privately to the repository owner; do not paste
  cookies, API keys or backup files into issues.
