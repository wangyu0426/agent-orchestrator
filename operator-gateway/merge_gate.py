"""Trusted, bearer-authenticated merge write path for the operator gateway.

Exactly one write route is supported: ``POST /api/v1/prs/{n}/merge``. This
module adds authentication, strict request validation, audit, idempotency, and
a kill switch. It adds no merge policy: the AO daemon decides mergeability and
enforces the expected-head guard.
"""

from __future__ import annotations

import hashlib
import hmac
import json
import os
import re
import sys
import threading
import time
import uuid
from pathlib import Path


MERGE_PATH = re.compile(r"/api/v1/prs/([1-9][0-9]{0,9})/merge")
PR_URL = re.compile(
    r"https://github\.com/([A-Za-z0-9_][A-Za-z0-9_.-]*)/([A-Za-z0-9_][A-Za-z0-9_.-]*)"
    r"/pull/([1-9][0-9]{0,9})"
)
HEAD_SHA = re.compile(r"[0-9a-fA-F]{40}")
TOKEN_HASH = re.compile(r"[0-9a-f]{64}")
BODY_FIELDS = frozenset({"prUrl", "expectedHeadSha"})
MAX_BODY_BYTES = 4096

DEFAULT_CONFIG_PATH = "~/.config/ao-operator-gateway/merge.json"
DEFAULT_STATE_DIR = "~/.local/state/ao-operator-gateway"
AUDIT_FILE = "merge-audit.jsonl"


def is_merge_path(path: str) -> bool:
    return MERGE_PATH.fullmatch(path) is not None


def fingerprint(token_hash: str) -> str:
    """Short, non-reversible id of a token (prefix of its stored SHA-256)."""
    return token_hash[:12]


class MergeConfig:
    """Merge-route settings read from disk on every request.

    Reading per request makes the kill switch and token rotation effective
    immediately, with no gateway restart. Only the SHA-256 of the token is
    stored. A missing, unreadable, or malformed file disables the route.
    """

    def __init__(self, path: str | None = None) -> None:
        self.path = Path(
            os.path.expanduser(
                path or os.environ.get("AO_GATEWAY_MERGE_CONFIG", DEFAULT_CONFIG_PATH)
            )
        )

    def load(self) -> tuple[bool, str]:
        """Return (enabled, token_sha256_hex)."""
        try:
            data = json.loads(self.path.read_text(encoding="utf-8"))
            token_hash = data["tokenSha256"]
            enabled = data.get("enabled") is True
        except (OSError, ValueError, KeyError, TypeError, AttributeError):
            return False, ""
        if not isinstance(token_hash, str) or TOKEN_HASH.fullmatch(token_hash) is None:
            return False, ""
        return enabled, token_hash


def bearer_matches(header: str | None, token_hash: str) -> bool:
    if not header or not token_hash:
        return False
    scheme, _, token = header.partition(" ")
    if scheme.lower() != "bearer" or not token or token != token.strip():
        return False
    digest = hashlib.sha256(token.encode("utf-8")).hexdigest()
    return hmac.compare_digest(digest, token_hash)


def validate_body(raw: bytes, path_number: str) -> tuple[dict | None, str]:
    """Return (parsed body, "") or (None, reason). Strict, no unknown fields."""
    try:
        body = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        return None, "invalid_json"
    if not isinstance(body, dict) or set(body) != BODY_FIELDS:
        return None, "invalid_fields"
    url, sha = body["prUrl"], body["expectedHeadSha"]
    if not isinstance(url, str) or not isinstance(sha, str):
        return None, "invalid_fields"
    match = PR_URL.fullmatch(url)
    if match is None:
        return None, "invalid_pr_url"
    if HEAD_SHA.fullmatch(sha) is None:
        return None, "invalid_head_sha"
    if match.group(3) != path_number:
        return None, "pr_number_mismatch"
    return body, ""


class MergeGate:
    """Audit log, idempotency journal, and serialization for merges."""

    def __init__(self, config: MergeConfig | None = None, state_dir: str | None = None) -> None:
        self.config = config or MergeConfig()
        directory = Path(
            os.path.expanduser(
                state_dir or os.environ.get("AO_GATEWAY_STATE_DIR", DEFAULT_STATE_DIR)
            )
        )
        self.audit_path = directory / AUDIT_FILE
        self.lock = threading.Lock()
        self._merged: dict[str, str] = {}
        self._in_doubt: set[str] = set()
        self._mem_doubt: dict[str, int] = {}
        self._resolved_counts: dict[str, int] = {}
        self._load_journal()

    def _load_journal(self) -> None:
        """Rebuild merged and in-doubt state from the audit log.

        An ``attempt`` stays in doubt unless a later record for the same
        request proves it did not merge. ``upstream_error`` is ambiguous, so it
        stays in doubt until an explicit ``resolved`` record for the PR, which
        also clears any prior in-memory doubt for that PR.
        """
        try:
            lines = self.audit_path.read_text(encoding="utf-8").splitlines()
        except OSError:
            return
        pending: dict[str, str] = {}  # requestId -> prUrl still in doubt
        resolved_counts: dict[str, int] = {}
        for line in lines:
            try:
                record = json.loads(line)
            except ValueError:
                continue
            if not isinstance(record, dict):
                continue
            request_id, outcome = record.get("requestId"), record.get("outcome")
            url = record.get("prUrl", "")
            if not isinstance(outcome, str) or not isinstance(url, str):
                continue
            if outcome == "attempt":
                if isinstance(request_id, str) and request_id:
                    pending[request_id] = url
            elif outcome == "resolved":
                if url:
                    pending = {k: v for k, v in pending.items() if v != url}
                    resolved_counts[url] = resolved_counts.get(url, 0) + 1
            elif outcome != "upstream_error":
                if isinstance(request_id, str):
                    pending.pop(request_id, None)
            if outcome == "merged" and url:
                sha = record.get("expectedHeadSha", "")
                if isinstance(sha, str):
                    self._merged[url] = sha
        self._in_doubt = {url for url in pending.values() if url}
        self._resolved_counts = resolved_counts
        for url in list(self._mem_doubt):
            if resolved_counts.get(url, 0) > self._mem_doubt[url]:
                self._mem_doubt.pop(url, None)

    def in_doubt(self, pr_url: str) -> bool:
        """True while a prior attempt's outcome is unknown (re-read each call)."""
        self._load_journal()
        return (pr_url in self._in_doubt or pr_url in self._mem_doubt) and (
            pr_url not in self._merged
        )

    def mark_in_doubt(self, pr_url: str) -> None:
        """Remember an ambiguous outcome even if its audit record was lost."""
        self._load_journal()
        self._mem_doubt[pr_url] = self._resolved_counts.get(pr_url, 0)

    def merged_head(self, pr_url: str) -> str | None:
        return self._merged.get(pr_url)

    def record_merged(self, pr_url: str, head: str) -> None:
        self._merged[pr_url] = head

    def audit(self, strict: bool = False, **fields) -> bool:
        """Append one durable audit record; never receives token/Authorization.

        Returns False when the record could not be persisted. With ``strict``
        the failure is raised so the caller can fail closed.
        """
        record = {"ts": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), **fields}
        line = json.dumps(record, sort_keys=True)
        print(line, file=sys.stderr, flush=True)
        try:
            self.audit_path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            fd = os.open(self.audit_path, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600)
            with os.fdopen(fd, "a", encoding="utf-8") as handle:
                handle.write(line + "\n")
                handle.flush()
                os.fsync(handle.fileno())
        except OSError as exc:
            print(f"audit write failed: {type(exc).__name__}", file=sys.stderr, flush=True)
            if strict:
                raise
            return False
        return True

    @staticmethod
    def new_request_id() -> str:
        return uuid.uuid4().hex


def main(argv: list[str]) -> int:
    """``resolve <prUrl>``: clear an in-doubt PR after reading back its state."""
    if len(argv) != 3 or argv[1] != "resolve" or PR_URL.fullmatch(argv[2]) is None:
        print("usage: merge_gate.py resolve <https://github.com/o/r/pull/N>", file=sys.stderr)
        return 2
    gate = MergeGate()
    gate.audit(strict=True, requestId=gate.new_request_id(), route="merge",
               prUrl=argv[2], outcome="resolved", status=None)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
