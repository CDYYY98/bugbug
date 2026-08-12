#!/usr/bin/env python3
"""Smoke checks for supplier_bulk_upload NDJSON preparation (no network)."""

from __future__ import annotations

import hashlib
import json
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(Path(__file__).resolve().parent))

import supplier_bulk_upload as client  # noqa: E402


class PrepareUploadFileTests(unittest.TestCase):
    def test_accounts_json_becomes_ndjson_with_sha(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "sample.json"
            accounts = [
                {"credentials": {"email": "a@example.test", "access_token": "t1"}},
                {"credentials": {"email": "b@example.test", "access_token": "t2"}},
            ]
            path.write_text(json.dumps({"accounts": accounts}), encoding="utf-8")
            body, count, digest = client.prepare_upload_file(path)
            self.assertEqual(count, 2)
            self.assertEqual(body.count(b"\n"), 2)
            self.assertEqual(digest, hashlib.sha256(body).hexdigest())
            lines = body.splitlines()
            self.assertEqual(json.loads(lines[0])["credentials"]["email"], "a@example.test")
            self.assertEqual(json.loads(lines[1])["credentials"]["email"], "b@example.test")

    def test_rejects_missing_accounts_array(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "bad.json"
            path.write_text(json.dumps({"items": []}), encoding="utf-8")
            with self.assertRaises(client.SupplierUploadError):
                client.prepare_upload_file(path)


if __name__ == "__main__":
    raise SystemExit(unittest.main())
