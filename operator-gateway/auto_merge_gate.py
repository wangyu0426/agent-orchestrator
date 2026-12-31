"""Trusted, bearer-authenticated auto-merge policy writes for the gateway.

Two routes: the switch (``POST /api/v1/owner/projects/{id}/auto-merge``) and the
config boot default (``.../auto-merge/config``). They share the operator bearer
token in ``merge.json`` and one kill switch, ``auto-merge.json``, default off.
The status read is an ordinary allowlisted GET and does not follow the switch.

This module adds validation, audit and serialization only. The AO daemon checks
the token again and keeps all policy semantics, including its own write switch.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
from typing import NamedTuple

from register_gate import (
    PROJECT_ID,
    RegisterConfig,
    RegisterGate,
    _reject_duplicate_keys,
    _reject_json_constant,
)


DEFAULT_CONFIG_PATH = "~/.config/ao-operator-gateway/auto-merge.json"
AUDIT_FILE = "auto-merge-audit.jsonl"
# The daemon's owner routes have the same cap.
MAX_BODY_BYTES = 32 * 1024

_BASE = rf"/api/v1/owner/projects/(?P<project>{PROJECT_ID})/auto-merge"


class AutoMergeRoute(NamedTuple):
    action: str  # audit route name
    path: re.Pattern
    fields: frozenset
    max_body: int = MAX_BODY_BYTES
    done_status: int = 200
    result_fields: tuple = ()

    def audited_raw(self, raw: bytes) -> dict:
        # The audit identifies the body by length and hash only, so a rejected
        # one is identified too.
        return {"bodyLength": len(raw), "bodySha256": hashlib.sha256(raw).hexdigest()}

    def audited(self, _body: dict) -> dict:
        return {}


ROUTES = (
    AutoMergeRoute("autoMergeSwitch", re.compile(_BASE), frozenset({"enabled", "paused"})),
    AutoMergeRoute(
        "autoMergeConfig",
        re.compile(_BASE + "/config"),
        frozenset({"enabled", "paused", "requiredChecks"}),
    ),
)


def match_route(path: str) -> tuple[AutoMergeRoute, re.Match] | None:
    for route in ROUTES:
        match = route.path.fullmatch(path)
        if match is not None:
            return route, match
    return None


def validate_body(route: AutoMergeRoute, raw: bytes) -> tuple[dict | None, str]:
    """Return (parsed body, "") or (None, reason). Strict, no unknown fields."""
    try:
        body = json.loads(
            raw.decode("utf-8"),
            object_pairs_hook=_reject_duplicate_keys,
            parse_constant=_reject_json_constant,
        )
        if not isinstance(body, dict):
            return None, "invalid_json"
        if not set(body) <= route.fields:
            return None, "invalid_fields"
        for name in ("enabled", "paused"):
            if name in body and not isinstance(body[name], bool):
                return None, f"invalid_{name}"
        checks = body.get("requiredChecks", [])
        if not isinstance(checks, list) or not all(isinstance(check, str) for check in checks):
            return None, "invalid_required_checks"
        # A lone surrogate is valid JSON but cannot be sent on as UTF-8.
        json.dumps(body, ensure_ascii=False).encode("utf-8")
    except (UnicodeError, ValueError, RecursionError):
        return None, "invalid_json"
    return body, ""


class AutoMergeGate(RegisterGate):
    """Kill switch, audit log and serialization for the two auto-merge writes."""

    audit_label = "auto-merge"

    def __init__(self, config: RegisterConfig | None = None, state_dir: str | None = None) -> None:
        config = config or RegisterConfig(
            os.environ.get("AO_GATEWAY_AUTO_MERGE_CONFIG", DEFAULT_CONFIG_PATH)
        )
        super().__init__(config, state_dir)
        self.audit_path = self.audit_path.with_name(AUDIT_FILE)

    def enabled(self, _action: str) -> bool:
        return self.config.enabled()  # one switch for both writes
