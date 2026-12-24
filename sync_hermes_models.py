#!/usr/bin/env python3
"""Sync Hermes' static provider model list from the live gateway.

Hermes shows the models listed in ~/.hermes/config.yaml for a named
provider; it does not reliably read /v1/models for the picker. The
gateway list itself is dynamic from Claude, so run this after a
model release (or periodically) to mirror it into Hermes:

    python3 sync_hermes_models.py [--config ~/.hermes/config.yaml]

It rewrites only the claude-pool provider's default_model/models
and the claudepool alias model. The API key is read from
~/.claude_api_key and never printed.

Security: --base must be https, or http to loopback only (the key
must not travel in plaintext or to an arbitrary host); redirects
are refused; model ids are validated before they are written into
YAML; the config and its backup are written atomically with the
config's existing permissions (backup always 0600); symlinked
config/key paths are refused.
"""

import argparse
import json
import os
import re
import stat
import tempfile
import urllib.request
from urllib.parse import urlparse

MODEL_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
MAX_RESPONSE = 2 * 1024 * 1024


def valid_base(base):
    """https anywhere, http only to loopback, no credentials."""
    try:
        u = urlparse(base)
        _ = u.port
    except ValueError:
        return False
    if not u.hostname or u.username or u.password or u.query or u.fragment:
        return False
    if u.scheme == "https":
        return True
    if u.scheme == "http":
        host = u.hostname.lower()
        return host in ("127.0.0.1", "localhost", "::1") or \
            host.endswith(".localhost") or host.startswith("127.")
    return False


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise SystemExit("gateway redirected; refusing to follow "
                         "with the API key")


def fetch_models(base, key):
    if not valid_base(base):
        raise SystemExit(
            "--base must be https, or http to loopback "
            "(e.g. http://127.0.0.1:8787); refusing to send the "
            "API key there")
    req = urllib.request.Request(
        base.rstrip("/") + "/v1/models?refresh=1",
        headers={"Authorization": "Bearer " + key},
    )
    opener = urllib.request.build_opener(_NoRedirect)
    with opener.open(req, timeout=60) as resp:
        data = resp.read(MAX_RESPONSE + 1)
    if len(data) > MAX_RESPONSE:
        raise SystemExit("gateway model list too large")
    models = json.loads(data)["data"]
    if not isinstance(models, list) or not models:
        raise SystemExit("gateway returned no models")
    for m in models:
        if not isinstance(m, dict) or not MODEL_ID_RE.match(
                str(m.get("id", ""))):
            raise SystemExit("gateway returned an invalid model id; "
                             "not writing it into the config")
    return models


def sync(config_text, models):
    ids = [m["id"] for m in models]
    for i in ids:
        if not MODEL_ID_RE.match(i):
            raise SystemExit("invalid model id %r" % i)
    default = next((m["id"] for m in models if m.get("default")), ids[0])
    models_block = "\n".join('      - "%s"' % i for i in ids)
    text, n = re.subn(
        r'(?m)^(    default_model: )"[^"]*"',
        lambda _m: _m.group(1) + '"%s"' % default, config_text, count=1)
    text, n2 = re.subn(
        r'(?ms)^(    models:\n)(?:      - "[^"]*"\n?)+',
        lambda _m: _m.group(1) + models_block + "\n", text, count=1)
    text, n3 = re.subn(
        r'(?ms)(^  claudepool:\n    model: )"[^"]*"',
        lambda _m: _m.group(1) + '"%s"' % default, text, count=1)
    if not (n and n2 and n3):
        raise SystemExit("claude-pool provider/alias not found in config")
    return text, default


def _write_atomic(path, text, mode):
    directory = os.path.dirname(os.path.abspath(path))
    fd, tmp = tempfile.mkstemp(dir=directory, prefix=".hermes-sync-")
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--config",
        default=os.path.expanduser("~/.hermes/config.yaml"))
    parser.add_argument("--base", default="http://127.0.0.1:8787")
    parser.add_argument(
        "--key-file", default=os.path.expanduser("~/.claude_api_key"))
    args = parser.parse_args()
    for path, what in ((args.key_file, "key file"),
                       (args.config, "config")):
        if os.path.islink(path):
            raise SystemExit("refusing symlinked %s: %s" % (what, path))
    # Tighten a loosened key file before trusting it (L3).
    try:
        if stat.S_IMODE(os.stat(args.key_file).st_mode) & 0o077:
            os.chmod(args.key_file, 0o600)
    except OSError:
        pass
    with open(args.key_file, encoding="utf-8") as fh:
        key = fh.read().strip()
    if not key:
        raise SystemExit("API key file is empty")
    models = fetch_models(args.base, key)
    with open(args.config, encoding="utf-8") as fh:
        text = fh.read()
    config_mode = stat.S_IMODE(os.stat(args.config).st_mode)
    new_text, default = sync(text, models)
    if new_text != text:
        _write_atomic(args.config + ".bak-models", text, 0o600)
        _write_atomic(args.config, new_text, config_mode)
    print("Hermes models synced: %d models, default %s"
          % (len(models), default))


if __name__ == "__main__":
    main()
