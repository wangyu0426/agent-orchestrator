"""Trusted, bearer-authenticated session send write path for the gateway.

Exactly one write route is supported beyond the #284 merge route and the #286
DAG root registration route:
``POST /api/v1/sessions/{sessionId}/send``.

This module shares the #284 merge route's bearer token (SHA-256 stored in
``merge.json``) with an independent per-route kill switch (``send.json``).
It adds strict request validation (only ``message`` and ``userAuthored`` are
allowed; ``attachment``, ``senderSessionId``, and any other keys are rejected)
and durable fail-closed audit logging that records message length and SHA-256
digest, never the full message body or token. The AO daemon delivers both
TUI-mode and chat-mode sessions internally on this single route.
"""

from __future__ import annotations

import hashlib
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


SESSION_ID = r"[A-Za-z0-9_-]{1,128}"
SEND_PATH = re.compile(rf"/api/v1/sessions/({SESSION_ID})/send")
BODY_FIELDS = frozenset({"message", "userAuthored"})
MAX_MESSAGE_LENGTH = 4096
# Room for JSON escaping of a 4096-byte UTF-8 message plus envelope keys.
MAX_BODY_BYTES = 32 * 1024

DEFAULT_CONFIG_PATH = "~/.config/ao-operator-gateway/send.json"
AUDIT_FILE = "send-audit.jsonl"

__all__ = [
    "AUDIT_FILE",
    "BODY_FIELDS",
    "DEFAULT_CONFIG_PATH",
    "MAX_BODY_BYTES",
    "MAX_MESSAGE_LENGTH",
    "SEND_PATH",
    "SendConfig",
    "SendGate",
    "bearer_matches",
    "fingerprint",
    "is_send_path",
    "message_digest",
    "validate_body",
]


def is_send_path(path: str) -> bool:
    return SEND_PATH.fullmatch(path) is not None


def message_digest(message: str) -> str:
    """Return the SHA-256 hex digest of a message without storing its text."""
    return hashlib.sha256(message.encode("utf-8")).hexdigest()


def _reject_duplicate_keys(pairs: list[tuple[str, object]]) -> dict:
    obj: dict = {}
    for key, value in pairs:
        if key in obj:
            raise ValueError("duplicate key")
        obj[key] = value
    return obj


def _reject_json_constant(_value: str) -> None:
    raise ValueError("invalid JSON constant")


class SendConfig:
    """Send-route kill switch read from disk on every request.

    Reading per request makes the kill switch effective immediately, with no
    gateway restart. Authentication reuses the shared operator token hash from
    ``merge.json`` (no second credential is stored here). A missing,
    unreadable, or malformed file disables the route without affecting reads,
    merge, or root registration.
    """

    def __init__(self, path: str | None = None) -> None:
        self.path = Path(
            os.path.expanduser(
                path or os.environ.get("AO_GATEWAY_SEND_CONFIG", DEFAULT_CONFIG_PATH)
            )
        )

    def enabled(self) -> bool:
        """Return True only when the send kill switch is explicitly enabled."""
        try:
            data = json.loads(self.path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            return False
        if not isinstance(data, dict):
            return False
        return data.get("enabled") is True


def validate_body(raw: bytes) -> tuple[dict | None, str]:
    """Return (parsed body, "") or (None, reason). Strict, exact keys only."""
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
    if set(body) != BODY_FIELDS:
        return None, "invalid_fields"

    message = body["message"]
    user_authored = body["userAuthored"]
    if not isinstance(message, str):
        return None, "invalid_message"
    if len(message) < 1:
        return None, "message_required"
    if len(message) > MAX_MESSAGE_LENGTH or len(message.encode("utf-8")) > MAX_MESSAGE_LENGTH:
        return None, "message_too_long"
    if not isinstance(user_authored, bool):
        return None, "invalid_user_authored"

    return body, ""


class SendGate:
    """Audit log and serialization for session send requests."""

    def __init__(
        self, config: SendConfig | None = None, state_dir: str | None = None
    ) -> None:
        self.config = config or SendConfig()
        directory = Path(
            os.path.expanduser(
                state_dir or os.environ.get("AO_GATEWAY_STATE_DIR", DEFAULT_STATE_DIR)
            )
        )
        self.audit_path = directory / AUDIT_FILE
        self.lock = threading.Lock()

    def audit(self, strict: bool = False, **fields) -> bool:
        """Append one durable audit record; never receives token or message body.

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
                f"send audit write failed: {type(exc).__name__}",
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
