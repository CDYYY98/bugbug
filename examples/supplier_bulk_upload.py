#!/usr/bin/env python3
"""Batch-upload team-sub2 JSON exports with a supplier-scope API key.

The script deliberately logs only safe batch metadata. It never prints the
Admin API token, request headers, uploaded JSON, workspace IDs, or account
credentials.
"""

from __future__ import annotations

import argparse
import glob
import hashlib
import json
import os
import sys
import time
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Iterable

import requests


MAX_UPLOAD_MIB = 256
MAX_UPLOAD_BYTES = MAX_UPLOAD_MIB * 1024 * 1024
MAX_UPLOAD_ACCOUNTS = 10_000
RETRYABLE_STATUS_CODES = {429, 500, 502, 503, 504}
TOKEN_ENVIRONMENT_VARIABLE = "CODEXFLOW_SUPPLIER_TOKEN"


class SupplierUploadError(RuntimeError):
    """A safe-to-display supplier upload failure."""


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Upload team-sub2 JSON files with a supplier-scope key without logging credentials.",
    )
    parser.add_argument("paths", nargs="+", help="JSON files, directories, or glob patterns")
    parser.add_argument(
        "--base-url",
        required=True,
        help="Service origin, for example https://example.com",
    )
    parser.add_argument("--product-code", required=True, help="Enabled sub2_bundle_v1 product code")
    parser.add_argument(
        "--service-expires-at",
        required=True,
        help="Team expiry in RFC3339 or YYYY-MM-DDTHH:mm format",
    )
    parser.add_argument(
        "--token",
        default=os.environ.get(TOKEN_ENVIRONMENT_VARIABLE, ""),
        help=f"supplier-scope Admin API token; prefer the {TOKEN_ENVIRONMENT_VARIABLE} environment variable",
    )
    parser.add_argument("--connect-timeout", type=float, default=10.0, help="Connect timeout in seconds")
    parser.add_argument("--read-timeout", type=float, default=180.0, help="Response read timeout in seconds")
    parser.add_argument("--wait-timeout", type=float, default=300.0, help="Batch completion timeout in seconds")
    parser.add_argument("--retries", type=int, default=3, help="Retries after the first attempt")
    parser.add_argument("--backoff", type=float, default=1.0, help="Initial exponential backoff in seconds")
    parser.add_argument(
        "--continue-on-error",
        action="store_true",
        help="Continue with remaining files after one upload fails",
    )
    return parser.parse_args()


def validate_args(args: argparse.Namespace) -> None:
    if not args.token.strip():
        raise SupplierUploadError(
            f"missing supplier-scope token: set {TOKEN_ENVIRONMENT_VARIABLE} or pass --token"
        )
    if args.connect_timeout <= 0 or args.read_timeout <= 0 or args.wait_timeout <= 0:
        raise SupplierUploadError("timeouts must be greater than zero")
    if args.retries < 0 or args.retries > 10:
        raise SupplierUploadError("--retries must be between 0 and 10")
    if args.backoff < 0 or args.backoff > 60:
        raise SupplierUploadError("--backoff must be between 0 and 60 seconds")
    validate_expiry(args.service_expires_at)


def validate_expiry(value: str) -> None:
    candidate = value.strip()
    if not candidate:
        raise SupplierUploadError("service expiry is required")
    try:
        normalized = candidate[:-1] + "+00:00" if candidate.endswith("Z") else candidate
        parsed = datetime.fromisoformat(normalized)
    except ValueError as exc:
        raise SupplierUploadError(
            "service expiry must be RFC3339 or YYYY-MM-DDTHH:mm"
        ) from exc
    if parsed.tzinfo is None:
        parsed = parsed.astimezone()
    if parsed.astimezone(timezone.utc) <= datetime.now(timezone.utc):
        raise SupplierUploadError("service expiry must be in the future")


def expand_paths(raw_paths: Iterable[str]) -> list[Path]:
    expanded: list[Path] = []
    for raw_path in raw_paths:
        matches = [Path(value) for value in glob.glob(raw_path)]
        candidates = matches or [Path(raw_path)]
        for candidate in candidates:
            if candidate.is_dir():
                expanded.extend(sorted(candidate.glob("*.json")))
            else:
                expanded.append(candidate)
    unique: list[Path] = []
    seen: set[str] = set()
    for candidate in expanded:
        resolved = candidate.expanduser().resolve()
        key = os.path.normcase(str(resolved))
        if key not in seen:
            seen.add(key)
            unique.append(resolved)
    if not unique:
        raise SupplierUploadError("no JSON files matched")
    return unique


def prepare_upload_file(path: Path) -> tuple[bytes, int, str]:
    if not path.is_file():
        raise SupplierUploadError(f"file not found: {path}")
    size = path.stat().st_size
    if size == 0:
        raise SupplierUploadError(f"file is empty: {path.name}")
    if size > MAX_UPLOAD_BYTES:
        raise SupplierUploadError(f"file exceeds {MAX_UPLOAD_MIB} MiB: {path.name}")
    try:
        with path.open("r", encoding="utf-8-sig") as source:
            payload = json.load(source)
    except (OSError, UnicodeError, json.JSONDecodeError) as exc:
        raise SupplierUploadError(f"invalid UTF-8 JSON: {path.name}") from exc
    if not isinstance(payload, dict) or not isinstance(payload.get("accounts"), list):
        raise SupplierUploadError(f"JSON must contain an accounts array: {path.name}")
    accounts = payload["accounts"]
    account_count = len(accounts)
    if account_count < 1 or account_count > MAX_UPLOAD_ACCOUNTS:
        raise SupplierUploadError(
            f"accounts count must be between 1 and 10000: {path.name} ({account_count})"
        )
    try:
        body = b"".join(
            json.dumps(account, ensure_ascii=False, separators=(",", ":")).encode("utf-8") + b"\n"
            for account in accounts
        )
    except (TypeError, ValueError, UnicodeError) as exc:
        raise SupplierUploadError(f"accounts must contain valid JSON objects: {path.name}") from exc
    if len(body) > MAX_UPLOAD_BYTES:
        raise SupplierUploadError(f"NDJSON body exceeds {MAX_UPLOAD_MIB} MiB: {path.name}")
    return body, account_count, hashlib.sha256(body).hexdigest()


def safe_error_message(response: requests.Response, token: str) -> str:
    message = "request failed"
    try:
        payload = response.json()
        if isinstance(payload, dict):
            value = payload.get("error") or payload.get("message")
            if isinstance(value, str) and value.strip():
                message = value.strip()
    except (ValueError, requests.JSONDecodeError):
        pass
    if token:
        message = message.replace(token, "<redacted>")
    return " ".join(message.split())[:500]


def retry_delay(response: requests.Response | None, backoff: float, attempt: int) -> float:
    if response is not None:
        retry_after = response.headers.get("Retry-After", "").strip()
        if retry_after.isdigit():
            return min(float(retry_after), 60.0)
    return min(backoff * (2**attempt), 60.0)


def upload_file(
    session: requests.Session,
    upload_url: str,
    token: str,
    product_code: str,
    service_expires_at: str,
    path: Path,
    body: bytes,
    account_count: int,
    content_sha256: str,
    timeout: tuple[float, float],
    retries: int,
    backoff: float,
) -> dict[str, Any]:
    idempotency_material = "\0".join(
        (product_code, service_expires_at, content_sha256)
    ).encode("utf-8")
    idempotency_key = "supplier-upload-" + hashlib.sha256(idempotency_material).hexdigest()[:40]
    last_error = "request failed"
    for attempt in range(retries + 1):
        response: requests.Response | None = None
        try:
            response = session.post(
                upload_url,
                headers={
                    "X-Admin-Token": token,
                    "Content-Type": "application/x-ndjson",
                    "Idempotency-Key": idempotency_key,
                    "X-Declared-Count": str(account_count),
                    "X-Declared-Bytes": str(len(body)),
                    "X-Content-SHA256": content_sha256,
                },
                params={
                    "product_code": product_code,
                    "service_expires_at": service_expires_at,
                    "source_filename": path.name,
                },
                data=body,
                timeout=timeout,
            )
            if response.status_code == 202:
                payload = response.json()
                if not isinstance(payload, dict) or not isinstance(payload.get("batch"), dict):
                    raise SupplierUploadError("server returned an invalid success response")
                return payload["batch"]
            last_error = f"HTTP {response.status_code}: {safe_error_message(response, token)}"
            retryable = response.status_code in RETRYABLE_STATUS_CODES
        except SupplierUploadError:
            raise
        except (requests.Timeout, requests.ConnectionError) as exc:
            last_error = str(exc).replace(token, "<redacted>")[:500]
            retryable = True
        except (OSError, ValueError, requests.RequestException) as exc:
            raise SupplierUploadError(str(exc).replace(token, "<redacted>")[:500]) from exc
        if not retryable or attempt >= retries:
            break
        time.sleep(retry_delay(response, backoff, attempt))
    raise SupplierUploadError(last_error)


def wait_for_batch(
    session: requests.Session,
    upload_url: str,
    token: str,
    batch: dict[str, Any],
    timeout: tuple[float, float],
    wait_timeout: float,
) -> dict[str, Any]:
    batch_id = str(batch.get("batch_id") or "").strip()
    if not batch_id:
        raise SupplierUploadError("server success response omitted batch_id")
    deadline = time.monotonic() + wait_timeout
    detail_url = upload_url.rstrip("/") + "/" + batch_id
    while time.monotonic() < deadline:
        try:
            response = session.get(
                detail_url,
                headers={"X-Admin-Token": token},
                timeout=timeout,
            )
        except (requests.Timeout, requests.ConnectionError):
            time.sleep(1)
            continue
        if response.status_code != 200:
            raise SupplierUploadError(
                f"batch poll HTTP {response.status_code}: {safe_error_message(response, token)}"
            )
        payload = response.json()
        current = payload.get("batch") if isinstance(payload, dict) else None
        if not isinstance(current, dict):
            raise SupplierUploadError("server returned an invalid batch response")
        state = str(current.get("state") or "")
        if state in {"completed", "completed_with_rejections", "failed"}:
            return current
        time.sleep(0.5)
    raise SupplierUploadError(f"batch {batch_id} did not finish before timeout")


def print_success(path: Path, account_count: int, batch: dict[str, Any]) -> None:
    operator_username = batch.get("operator_username") or "-"
    fields = {
        "file": path.name,
        "accounts": account_count,
        "batch_id": batch.get("batch_id", "-"),
        "operator_username": operator_username,
        "total": batch.get("total", 0),
        "inserted": batch.get("inserted", 0),
        "updated": batch.get("updated", 0),
        "duplicates": batch.get("duplicates", 0),
        "rejected": batch.get("rejected", 0),
    }
    print("OK " + " ".join(f"{name}={value}" for name, value in fields.items()))


def main() -> int:
    args = parse_args()
    try:
        validate_args(args)
        paths = expand_paths(args.paths)
    except SupplierUploadError as exc:
        print(f"ERROR {exc}", file=sys.stderr)
        return 2

    upload_url = args.base_url.rstrip("/") + "/api/supplier/v1/uploads"
    timeout = (args.connect_timeout, args.read_timeout)
    failures = 0
    with requests.Session() as session:
        session.headers.update(
            {
                "Accept": "application/json",
                "User-Agent": "codexflow-supplier-bulk-upload/1.0",
            }
        )
        for path in paths:
            try:
                body, account_count, content_sha256 = prepare_upload_file(path)
                batch = upload_file(
                    session=session,
                    upload_url=upload_url,
                    token=args.token.strip(),
                    product_code=args.product_code.strip(),
                    service_expires_at=args.service_expires_at.strip(),
                    path=path,
                    body=body,
                    account_count=account_count,
                    content_sha256=content_sha256,
                    timeout=timeout,
                    retries=args.retries,
                    backoff=args.backoff,
                )
                batch = wait_for_batch(
                    session=session,
                    upload_url=upload_url,
                    token=args.token.strip(),
                    batch=batch,
                    timeout=timeout,
                    wait_timeout=args.wait_timeout,
                )
                print_success(path, account_count, batch)
            except SupplierUploadError as exc:
                failures += 1
                print(f"ERROR file={path.name} message={exc}", file=sys.stderr)
                if not args.continue_on_error:
                    break
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
