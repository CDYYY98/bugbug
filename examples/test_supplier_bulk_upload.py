from __future__ import annotations

import importlib.util
import sys
import unittest
from pathlib import Path
from unittest.mock import MagicMock, mock_open


SCRIPT_PATH = Path(__file__).with_name("supplier_bulk_upload.py")
SPEC = importlib.util.spec_from_file_location("supplier_bulk_upload", SCRIPT_PATH)
assert SPEC is not None and SPEC.loader is not None
supplier_bulk_upload = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(supplier_bulk_upload)


class SupplierBulkUploadCapacityTests(unittest.TestCase):
    def test_client_limit_matches_server_64_mib_contract(self) -> None:
        self.assertEqual(supplier_bulk_upload.MAX_UPLOAD_MIB, 64)
        self.assertEqual(
            supplier_bulk_upload.MAX_UPLOAD_BYTES,
            64 * 1024 * 1024,
        )

    def test_exact_limit_is_accepted_and_oversize_error_is_stable(self) -> None:
        exact = MagicMock()
        exact.is_file.return_value = True
        exact.stat.return_value.st_size = supplier_bulk_upload.MAX_UPLOAD_BYTES
        exact.name = "exact.json"
        exact.open = mock_open(read_data='{"accounts":[{}]}')
        self.assertEqual(supplier_bulk_upload.validate_upload_file(exact), 1)

        oversized = MagicMock()
        oversized.is_file.return_value = True
        oversized.stat.return_value.st_size = supplier_bulk_upload.MAX_UPLOAD_BYTES + 1
        oversized.name = "oversized.json"
        with self.assertRaisesRegex(
            supplier_bulk_upload.SupplierUploadError,
            r"^file exceeds 64 MiB: oversized\.json$",
        ):
            supplier_bulk_upload.validate_upload_file(oversized)

    def test_default_read_timeout_is_safe_for_large_uploads(self) -> None:
        original_argv = sys.argv
        try:
            sys.argv = [
                "supplier_bulk_upload.py",
                "batch.json",
                "--base-url",
                "https://example.test",
                "--product-code",
                "team_1h",
                "--service-expires-at",
                "2099-01-01T00:00:00Z",
            ]
            args = supplier_bulk_upload.parse_args()
        finally:
            sys.argv = original_argv
        self.assertEqual(args.connect_timeout, 10.0)
        self.assertEqual(args.read_timeout, 180.0)
        self.assertGreaterEqual(args.read_timeout, 120.0)


if __name__ == "__main__":
    unittest.main()
