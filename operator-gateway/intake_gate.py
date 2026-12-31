"""Trusted, bearer-authenticated work-intake writes for the gateway.

Two routes: schedule an existing issue with an explicit worker route
(``POST /api/v1/scheduled-intakes``) and create a tracker issue
(``POST /api/v1/projects/{id}/issues``). They share the operator bearer token in
``merge.json``. Each has its own kill switch file, default off.

This module adds validation, audit and serialization only. The AO daemon checks
the token again on its owner routes and keeps the scheduling and GitHub
semantics. The audit log records hashes of titles and bodies, never their text.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
from typing import Callable, NamedTuple

from register_gate import (
    MAX_ISSUE_NUMBER,
    PROJECT_ID,
    RegisterConfig,
    RegisterGate,
    _reject_duplicate_keys,
    _reject_json_constant,
)


SCHEDULE_CONFIG_PATH = "~/.config/ao-operator-gateway/schedule.json"
ISSUE_CONFIG_PATH = "~/.config/ao-operator-gateway/issue.json"
AUDIT_FILE = "intake-audit.jsonl"

MAX_TITLE_LENGTH = 256
MAX_BODY_LENGTH = 65536
MAX_LABELS = 20
MAX_LABEL_LENGTH = 50
# Holds a maximum-length issue with every character escaped as a surrogate pair
# (12 bytes each, about 800 KB). The daemon's owner route has the same cap.
MAX_ISSUE_BODY_BYTES = 1024 * 1024


def _text(value: object, limit: int) -> bool:
    return isinstance(value, str) and 0 < len(value.strip()) and len(value) <= limit


def _sha256(value: str) -> str:
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


def _check_schedule(body: dict) -> str:
    if not isinstance(body["projectId"], str) or not re.fullmatch(PROJECT_ID, body["projectId"]):
        return "invalid_project_id"
    if type(body["issue"]) is not int or not 0 < body["issue"] < MAX_ISSUE_NUMBER:
        return "invalid_issue"
    if not _text(body["notBefore"], 64):
        return "invalid_not_before"
    if not _text(body["harness"], 64):
        return "invalid_harness"
    for name, reason in (("timeZone", "invalid_time_zone"), ("model", "invalid_model"), ("effort", "invalid_effort")):
        if name in body and not _text(body[name], 128):
            return reason
    if "assign" in body and not isinstance(body["assign"], bool):
        return "invalid_assign"
    # Nullable in the API schema: null means omitted, so the default applies.
    if body.get("noFallback") is not None and not isinstance(body["noFallback"], bool):
        return "invalid_no_fallback"
    return ""


def _check_issue(body: dict) -> str:
    if not _text(body["title"], MAX_TITLE_LENGTH):
        return "invalid_title"
    if not isinstance(body["body"], str) or len(body["body"]) > MAX_BODY_LENGTH:
        return "invalid_body"
    labels = body.get("labels", [])
    if (
        not isinstance(labels, list)
        or len(labels) > MAX_LABELS
        or not all(_text(label, MAX_LABEL_LENGTH) for label in labels)
    ):
        return "invalid_labels"
    return ""


def _audit_schedule(body: dict) -> dict:
    names = ("projectId", "issue", "notBefore", "timeZone", "assign", "harness", "model", "effort", "noFallback")
    return {name: body.get(name) for name in names}


def _audit_issue(body: dict) -> dict:
    return {
        "titleSha256": _sha256(body["title"]),
        "bodySha256": _sha256(body["body"]),
        "labels": body.get("labels", []),
    }


class IntakeRoute(NamedTuple):
    action: str  # "schedule" or "issue"
    path: re.Pattern
    max_body: int
    required: frozenset
    optional: frozenset
    check: Callable[[dict], str]
    audited: Callable[[dict], dict]
    result_fields: tuple  # response fields recorded on success
    done_status: int = 201

    def audited_raw(self, _raw: bytes) -> dict:
        return {}


ROUTES = (
    IntakeRoute(
        "schedule", re.compile(r"/api/v1/scheduled-intakes"), 4096,
        frozenset({"projectId", "issue", "notBefore", "harness"}),
        frozenset({"timeZone", "assign", "model", "effort", "noFallback"}),
        _check_schedule, _audit_schedule, ("id", "status"),
    ),
    IntakeRoute(
        "issue", re.compile(rf"/api/v1/projects/(?P<project>{PROJECT_ID})/issues"), MAX_ISSUE_BODY_BYTES,
        frozenset({"title", "body"}), frozenset({"labels"}),
        _check_issue, _audit_issue, ("number", "url"),
    ),
)


def match_route(path: str) -> tuple[IntakeRoute, re.Match] | None:
    for route in ROUTES:
        match = route.path.fullmatch(path)
        if match is not None:
            return route, match
    return None


def validate_body(route: IntakeRoute, raw: bytes) -> tuple[dict | None, str]:
    """Return (parsed body, "") or (None, reason). Strict, no unknown fields."""
    try:
        body = json.loads(
            raw.decode("utf-8"),
            object_pairs_hook=_reject_duplicate_keys,
            parse_constant=_reject_json_constant,
        )
        if not isinstance(body, dict):
            return None, "invalid_json"
        if not route.required <= set(body) <= route.required | route.optional:
            return None, "invalid_fields"
        reason = route.check(body)
        if reason:
            return None, reason
        # A lone surrogate is valid JSON but cannot be sent on as UTF-8.
        json.dumps(body, ensure_ascii=False).encode("utf-8")
    except (UnicodeError, ValueError, RecursionError):
        return None, "invalid_json"
    return body, ""


class IntakeGate(RegisterGate):
    """Kill switches, audit log and serialization for the two intake writes.

    A switch is on only when its file holds ``{"enabled": true}``.
    """

    audit_label = "intake"

    def __init__(
        self,
        schedule_config: RegisterConfig | None = None,
        issue_config: RegisterConfig | None = None,
        state_dir: str | None = None,
    ) -> None:
        schedule_config = schedule_config or RegisterConfig(
            os.environ.get("AO_GATEWAY_SCHEDULE_CONFIG", SCHEDULE_CONFIG_PATH)
        )
        super().__init__(schedule_config, state_dir)
        self.configs = {
            "schedule": schedule_config,
            "issue": issue_config
            or RegisterConfig(os.environ.get("AO_GATEWAY_ISSUE_CONFIG", ISSUE_CONFIG_PATH)),
        }
        self.audit_path = self.audit_path.with_name(AUDIT_FILE)

    def enabled(self, action: str) -> bool:
        return self.configs[action].enabled()
