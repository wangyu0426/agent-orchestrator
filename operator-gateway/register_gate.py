"""Trusted, bearer-authenticated DAG root registration path for the gateway.

Exactly one write route is supported beyond the #284 merge route:
``POST /api/v1/projects/{projectId}/dependency-graph/roots/{rootIssue}/register``.

This module shares the #284 merge route's bearer token (SHA-256 stored in
``merge.json``) with an independent per-route kill switch (``register.json``).
It adds strict request validation (the caller never supplies manifest content,
release assignee overrides, or dispatch control), durable fail-closed audit
logging, and serialization. The AO daemon fetches the root issue body from
GitHub, validates the manifest, and performs the atomic compare-and-swap
registration.
"""

from __future__ import annotations

import json
import os
import re
import sys
import threading
import time
import uuid
from pathlib import Path

from merge_gate import (
    DEFAULT_STATE_DIR,
    bearer_matches,
    fingerprint,
)


# The daemon's project ID contract (service/project validateProjectID): starts
# alphanumeric, then letters, digits, ".", "_" or "-", never "..".
PROJECT_ID = r"[A-Za-z0-9](?:\.?[A-Za-z0-9_-])*\.?"
REGISTER_PATH = re.compile(
    rf"/api/v1/projects/({PROJECT_ID})/dependency-graph/roots/([1-9][0-9]{{0,9}})/register"
)
MANIFEST_HASH = re.compile(r"[0-9a-f]{64}")
ALLOWED_FIELDS = frozenset(
    {"expectedManifestHash", "expectedPreviousApprovedManifestHash", "dryRun"}
)
MAX_BODY_BYTES = 4096
MAX_ISSUE_NUMBER = 1 << 31

DEFAULT_CONFIG_PATH = "~/.config/ao-operator-gateway/register.json"
AUDIT_FILE = "register-audit.jsonl"

__all__ = [
    "AUDIT_FILE",
    "DEFAULT_CONFIG_PATH",
    "MAX_BODY_BYTES",
    "REGISTER_PATH",
    "RegisterConfig",
    "RegisterGate",
    "bearer_matches",
    "fingerprint",
    "is_register_path",
    "validate_body",
]


def is_register_path(path: str) -> bool:
    match = REGISTER_PATH.fullmatch(path)
    if match is None:
        return False
    return int(match.group(2)) < MAX_ISSUE_NUMBER


def _reject_duplicate_keys(pairs: list[tuple[str, object]]) -> dict:
    obj: dict = {}
    for key, value in pairs:
        if key in obj:
            raise ValueError("duplicate key")
        obj[key] = value
    return obj


def _reject_json_constant(_value: str) -> None:
    raise ValueError("invalid JSON constant")


class RegisterConfig:
    """Register-route kill switch read from disk on every request.

    Reading per request makes the kill switch effective immediately, with no
    gateway restart. Authentication reuses the shared operator token hash from
    ``merge.json`` (no second credential is stored here). A missing,
    unreadable, or malformed file disables the route without affecting reads
    or the merge route.
    """

    def __init__(self, path: str | None = None) -> None:
        self.path = Path(
            os.path.expanduser(
                path or os.environ.get("AO_GATEWAY_REGISTER_CONFIG", DEFAULT_CONFIG_PATH)
            )
        )

    def enabled(self) -> bool:
        """Return True only when the register kill switch is explicitly enabled."""
        try:
            data = json.loads(self.path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            return False
        if not isinstance(data, dict):
            return False
        return data.get("enabled") is True


def validate_body(raw: bytes) -> tuple[dict | None, str]:
    """Return (parsed body, "") or (None, reason). Strict, no unknown fields."""
    try:
        body = json.loads(
            raw.decode("utf-8"),
            object_pairs_hook=_reject_duplicate_keys,
            parse_constant=_reject_json_constant,
        )
    except (UnicodeDecodeError, ValueError):
        return None, "invalid_json"
    if not isinstance(body, dict):
        return None, "invalid_json"
    keys = set(body)
    if not keys <= ALLOWED_FIELDS or "expectedManifestHash" not in keys:
        return None, "invalid_fields"

    expected = body["expectedManifestHash"]
    if not isinstance(expected, str) or MANIFEST_HASH.fullmatch(expected) is None:
        return None, "invalid_expected_manifest_hash"

    if "expectedPreviousApprovedManifestHash" in body:
        previous = body["expectedPreviousApprovedManifestHash"]
        if previous is not None and (
            not isinstance(previous, str) or MANIFEST_HASH.fullmatch(previous) is None
        ):
            return None, "invalid_expected_previous_hash"

    if "dryRun" in body and not isinstance(body["dryRun"], bool):
        return None, "invalid_dry_run"

    return body, ""


class RegisterGate:
    """Audit log and serialization for DAG root registration requests."""

    audit_label = "register"

    def __init__(
        self, config: RegisterConfig | None = None, state_dir: str | None = None
    ) -> None:
        self.config = config or RegisterConfig()
        directory = Path(
            os.path.expanduser(
                state_dir or os.environ.get("AO_GATEWAY_STATE_DIR", DEFAULT_STATE_DIR)
            )
        )
        self.audit_path = directory / AUDIT_FILE
        self.lock = threading.Lock()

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
            fd = os.open(
                self.audit_path, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600
            )
            with os.fdopen(fd, "a", encoding="utf-8") as handle:
                handle.write(line + "\n")
                handle.flush()
                os.fsync(handle.fileno())
        except OSError as exc:
            print(
                f"{self.audit_label} audit write failed: {type(exc).__name__}",
                file=sys.stderr,
                flush=True,
            )
            if strict:
                raise
            return False
        return True

    @staticmethod
    def new_request_id() -> str:
        return uuid.uuid4().hex
