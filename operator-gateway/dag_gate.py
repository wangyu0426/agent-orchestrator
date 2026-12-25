"""Trusted, bearer-authenticated dependency-graph owner writes for the gateway.

Four routes beyond root registration (see register_gate): approve a manifest
revision, apply an approved plan, recover an operation, and remove a root. They
share the operator bearer token in ``merge.json``. Each has its own kill switch in
``dag.json``, default off.

This module adds validation, audit and serialization only. The AO daemon checks
the token again on its owner routes and keeps all manifest and plan semantics.
"""

from __future__ import annotations

import json
import os
import re
from pathlib import Path
from typing import Callable, NamedTuple

from register_gate import (
    MANIFEST_HASH,
    MAX_ISSUE_NUMBER,
    PROJECT_ID,
    RegisterGate,
    _reject_duplicate_keys,
    _reject_json_constant,
)


DEFAULT_CONFIG_PATH = "~/.config/ao-operator-gateway/dag.json"
AUDIT_FILE = "dag-audit.jsonl"

_GRAPH = rf"/api/v1/projects/(?P<project>{PROJECT_ID})/dependency-graph"
_ROOT = r"(?P<root>[1-9][0-9]{0,9})"
_OPERATION = r"(?P<operation>[A-Za-z0-9_-]{1,128})"

# The daemon allows a 512 KiB plan plus 4 KiB of approval fields.
MAX_APPLY_BODY_BYTES = 512 * 1024 + 4096
MAX_SMALL_BODY_BYTES = 8192


def _text(value: object, limit: int) -> bool:
    return isinstance(value, str) and 0 < len(value) <= limit


def _optional_token(body: dict) -> bool:
    token = body.get("approvalToken", "")
    return isinstance(token, str) and len(token) <= 4096


def _check_approve(body: dict, _project: str) -> str:
    root, previous = body["root"], body.get("previousHash", "")
    if type(root) is not int or not 0 < root < MAX_ISSUE_NUMBER:
        return "invalid_root"
    if not isinstance(body["manifestHash"], str) or not MANIFEST_HASH.fullmatch(body["manifestHash"]):
        return "invalid_manifest_hash"
    if not isinstance(previous, str) or (previous and not MANIFEST_HASH.fullmatch(previous)):
        return "invalid_previous_hash"
    if not _text(body["approvedIdentity"], 128):
        return "invalid_approved_identity"
    if not _text(body["approvalToken"], 4096):
        return "invalid_approval_token"
    return ""


def _check_apply(body: dict, project: str) -> str:
    if not isinstance(body["plan"], dict):
        return "invalid_plan"
    if body["approvedProjectId"] != project:
        return "project_mismatch"
    if not _text(body["approvedIdentity"], 128):
        return "invalid_approved_identity"
    if not _text(body["approvedPlanHash"], 128):
        return "invalid_plan_hash"
    if not _text(body["idempotencyKey"], 128):
        return "invalid_idempotency_key"
    # Resuming an operation needs no approval token.
    return "" if _optional_token(body) else "invalid_approval_token"


def _check_recover(body: dict, _project: str) -> str:
    if body["action"] not in ("confirm_no_writes", "quarantine"):
        return "invalid_action"
    if not isinstance(body.get("confirmNoWrites", False), bool):
        return "invalid_confirm_no_writes"
    if not _text(body["expectedPlanHash"], 128):
        return "invalid_plan_hash"
    if not _text(body["idempotencyKey"], 128):
        return "invalid_idempotency_key"
    return "" if _text(body["reason"], 1000) else "invalid_reason"


class DagRoute(NamedTuple):
    action: str  # key in dag.json and in the audit log
    method: str
    path: re.Pattern
    max_body: int  # 0: the request must have no body
    required: frozenset = frozenset()
    optional: frozenset = frozenset()
    check: Callable[[dict, str], str] | None = None
    audited: tuple = ()  # body fields safe to log; never approvalToken


ROUTES = (
    DagRoute(
        "approveManifest", "POST", re.compile(_GRAPH + "/manifest-approval"), MAX_SMALL_BODY_BYTES,
        frozenset({"root", "manifestHash", "approvedIdentity", "approvalToken"}),
        frozenset({"previousHash"}), _check_approve,
        ("root", "manifestHash", "previousHash", "approvedIdentity"),
    ),
    DagRoute(
        "apply", "POST", re.compile(_GRAPH + "/apply"), MAX_APPLY_BODY_BYTES,
        frozenset({"plan", "approvedProjectId", "approvedIdentity", "approvedPlanHash", "idempotencyKey"}),
        frozenset({"approvalToken"}), _check_apply,
        ("approvedIdentity", "approvedPlanHash", "idempotencyKey"),
    ),
    DagRoute(
        "recover", "POST", re.compile(_GRAPH + f"/operations/{_OPERATION}/recover"), MAX_SMALL_BODY_BYTES,
        frozenset({"action", "expectedPlanHash", "idempotencyKey", "reason"}),
        frozenset({"confirmNoWrites"}), _check_recover,
        ("action", "expectedPlanHash", "idempotencyKey"),
    ),
    DagRoute("removeRoot", "DELETE", re.compile(_GRAPH + f"/roots/{_ROOT}"), 0),
)


def match_route(method: str, path: str) -> tuple[DagRoute, re.Match] | None:
    for route in ROUTES:
        match = route.path.fullmatch(path) if route.method == method else None
        if match is None:
            continue
        root = match.groupdict().get("root")
        if root is None or int(root) < MAX_ISSUE_NUMBER:
            return route, match
    return None


def validate_body(route: DagRoute, raw: bytes, project: str) -> tuple[dict | None, str]:
    """Return (parsed body, "") or (None, reason). Strict, no unknown fields."""
    try:
        body = json.loads(
            raw.decode("utf-8"),
            object_pairs_hook=_reject_duplicate_keys,
            parse_constant=_reject_json_constant,
        )
    except (UnicodeDecodeError, ValueError, RecursionError):
        return None, "invalid_json"
    if not isinstance(body, dict):
        return None, "invalid_json"
    if not route.required <= set(body) <= route.required | route.optional:
        return None, "invalid_fields"
    reason = route.check(body, project)
    return (None, reason) if reason else (body, "")


class DagConfig:
    """Per-action kill switches, read from disk on every request.

    An action is on only when its key is exactly ``true``. A missing, unreadable
    or malformed file turns all four off and affects no other route.
    """

    def __init__(self, path: str | None = None) -> None:
        self.path = Path(
            os.path.expanduser(path or os.environ.get("AO_GATEWAY_DAG_CONFIG", DEFAULT_CONFIG_PATH))
        )

    def enabled(self, action: str) -> bool:
        try:
            data = json.loads(self.path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            return False
        return isinstance(data, dict) and data.get(action) is True


class DagGate(RegisterGate):
    """Audit log and serialization for the four dependency-graph writes."""

    audit_label = "dag"

    def __init__(self, config: DagConfig | None = None, state_dir: str | None = None) -> None:
        super().__init__(config or DagConfig(), state_dir)
        self.audit_path = self.audit_path.with_name(AUDIT_FILE)
