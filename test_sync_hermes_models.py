#!/usr/bin/env python3
"""Unit tests for sync_hermes_models.py. No network, fake key."""

import os
import unittest

import sync_hermes_models as syncmod

CONFIG = """providers:
  claude-pool:
    default_model: "old-model"
    models:
      - "old-model"
aliases:
  claudepool:
    model: "old-model"
"""


class SyncTest(unittest.TestCase):
    def test_valid_base(self):
        for ok in ("http://127.0.0.1:8787", "http://localhost:8787",
                   "https://gateway.example.com"):
            self.assertTrue(syncmod.valid_base(ok), ok)
        for bad in ("http://192.168.1.5:8787", "http://evil.example.com",
                    "https://user:pass@gateway.example.com",
                    "ftp://127.0.0.1", "http://127.0.0.1:8787?x=1"):
            self.assertFalse(syncmod.valid_base(bad), bad)

    def test_fetch_refuses_plaintext_remote(self):
        with self.assertRaises(SystemExit):
            syncmod.fetch_models("http://evil.example.com", "fake-key")

    def test_sync_rewrites_only_model_fields(self):
        models = [{"id": "claude-sonnet-4-5", "default": True},
                  {"id": "claude-opus-4-5"}]
        text, default = syncmod.sync(CONFIG, models)
        self.assertEqual(default, "claude-sonnet-4-5")
        self.assertIn('default_model: "claude-sonnet-4-5"', text)
        self.assertIn('- "claude-opus-4-5"', text)
        self.assertNotIn("old-model", text)

    def test_sync_refuses_yaml_injection_id(self):
        for bad in ('x"\n    evil: "y', "a b", "../etc", ""):
            with self.assertRaises(SystemExit):
                syncmod.sync(CONFIG, [{"id": bad}])

    def test_atomic_write_mode(self):
        import tempfile
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "config.yaml")
            syncmod._write_atomic(path, "a: b\n", 0o600)
            self.assertEqual(oct(os.stat(path).st_mode & 0o777), "0o600")
            with open(path, encoding="utf-8") as fh:
                self.assertEqual(fh.read(), "a: b\n")


if __name__ == "__main__":
    unittest.main()
