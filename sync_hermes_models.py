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
"""

import argparse
import json
import os
import re
import urllib.request


def fetch_models(base, key):
    req = urllib.request.Request(
        base.rstrip("/") + "/v1/models?refresh=1",
        headers={"Authorization": "Bearer " + key},
    )
    with urllib.request.urlopen(req, timeout=60) as resp:
        return json.loads(resp.read())["data"]


def sync(config_text, models):
    ids = [m["id"] for m in models]
    default = next((m["id"] for m in models if m.get("default")), ids[0])
    models_block = "\n".join('      - "%s"' % i for i in ids)
    text, n = re.subn(
        r'(?m)^(    default_model: )"[^"]*"',
        r'\g<1>"%s"' % default, config_text, count=1)
    text, n2 = re.subn(
        r'(?ms)^(    models:\n)(?:      - "[^"]*"\n?)+',
        r'\g<1>' + models_block + "\n", text, count=1)
    text, n3 = re.subn(
        r'(?ms)(^  claudepool:\n    model: )"[^"]*"',
        r'\g<1>"%s"' % default, text, count=1)
    if not (n and n2 and n3):
        raise SystemExit("claude-pool provider/alias not found in config")
    return text, default


def main():
    parser = argparse.ArgumentParser()
    default_config = "/home/ubuntu/.hermes/config.yaml"
    if not os.path.exists(default_config):
        default_config = os.path.expanduser("~/.hermes/config.yaml")
    parser.add_argument("--config", default=default_config)
    parser.add_argument("--base", default="http://127.0.0.1:8787")
    parser.add_argument("--key-file", default=os.path.expanduser("~/.claude_api_key"))
    args = parser.parse_args()
    with open(args.key_file, encoding="utf-8") as fh:
        key = fh.read().strip()
    models = fetch_models(args.base, key)
    if not models:
        raise SystemExit("gateway returned no models")
    with open(args.config, encoding="utf-8") as fh:
        text = fh.read()
    new_text, default = sync(text, models)
    if new_text != text:
        with open(args.config + ".bak-models", "w", encoding="utf-8") as fh:
            fh.write(text)
        with open(args.config, "w", encoding="utf-8") as fh:
            fh.write(new_text)
    print("Hermes models synced: %d models, default %s" % (len(models), default))


if __name__ == "__main__":
    main()
