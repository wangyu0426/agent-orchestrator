"""Versioned, default-deny route policy for the operator gateway."""

from __future__ import annotations

import json
import re
import unicodedata
from pathlib import Path
from urllib.parse import unquote


_POLICY_PATH = Path(__file__).with_name("allowlist.json")
_POLICY = json.loads(_POLICY_PATH.read_text(encoding="utf-8"))
EXACT_ROUTES = {
    method: frozenset(paths) for method, paths in _POLICY["exact"].items()
}
PATTERN_ROUTES = tuple(
    (entry["method"], re.compile(entry["path"])) for entry in _POLICY["patterns"]
)


_ID = r"[a-zA-Z0-9_-]+"
_ID_VALUE = re.compile(_ID)
_BOOL_VALUE = re.compile(r"true|false")
_KIND_VALUE = re.compile(r"worker|orchestrator")
_LIMIT_VALUE = re.compile(r"[1-9][0-9]{0,2}")
_LIMIT_50_VALUE = re.compile(r"[1-9]|[1-4][0-9]|50")
_CURSOR_VALUE = re.compile(r"[A-Za-z0-9_.~=-]{1,512}")
_RUN_ID_VALUE = re.compile(r"[A-Za-z0-9_-]{1,128}")
_SHA_VALUE = re.compile(r"[0-9a-fA-F]{7,64}")
# Repository-relative path, optionally percent-encoded (e.g. %2F, %20).
_REPO_PATH_VALUE = re.compile(r"(?:[A-Za-z0-9._~@+/-]|%[0-9A-Fa-f]{2})+")
# Raw PR URL value: URL-safe characters, optionally percent-encoded.
_PR_URL_RAW = re.compile(r"(?:[A-Za-z0-9._~:/-]|%[0-9A-Fa-f]{2})+")
_PR_URL_DECODED = re.compile(
    r"https://github\.com/[A-Za-z0-9_][A-Za-z0-9_.-]*/[A-Za-z0-9_][A-Za-z0-9_.-]*"
    r"/pull/[1-9][0-9]*"
)


def _repo_path_is_safe(value: str) -> bool:
    decoded = unquote(value)
    if not decoded or decoded.startswith("/") or "\\" in decoded:
        return False
    if any(unicodedata.category(ch) == "Cc" for ch in decoded):
        return False
    return all(seg not in ("", ".", "..") for seg in decoded.split("/"))


def _pr_url_is_safe(value: str) -> bool:
    return _PR_URL_DECODED.fullmatch(unquote(value)) is not None


# Query keys are approved per route; a route without an entry takes no query.
# key -> (full-match value regex, extra validator or None).
_PATH_CHECK = _repo_path_is_safe
_PR_URL_CHECK = _pr_url_is_safe

_SESSIONS_QUERY = {
    "project": (_ID_VALUE, None),
    "active": (_BOOL_VALUE, None),
    "kind": (_KIND_VALUE, None),
    "limit": (_LIMIT_VALUE, None),
    "cursor": (_CURSOR_VALUE, None),
}
_SOURCE_URL = ("sourceUrl", (_PR_URL_RAW, _PR_URL_CHECK))

# (path regex, allowed keys, required keys). The daemon requires prUrl on
# convergence and stack, so those routes are only usable (and only allowed)
# with a strict GitHub pull-request URL.
_QUERY_ROUTES = (
    (re.compile("/api/v1/sessions"), _SESSIONS_QUERY, ()),
    (
        re.compile(rf"/api/v1/sessions/{_ID}/pr/[0-9]+/file"),
        {
            "path": (_REPO_PATH_VALUE, _PATH_CHECK),
            "previousPath": (_REPO_PATH_VALUE, _PATH_CHECK),
            "commitSha": (_SHA_VALUE, None),
            _SOURCE_URL[0]: _SOURCE_URL[1],
        },
        ("path",),
    ),
    (
        re.compile(rf"/api/v1/sessions/{_ID}/pr/[0-9]+/files"),
        dict([_SOURCE_URL]),
        (),
    ),
    (
        re.compile(rf"/api/v1/sessions/{_ID}/reviews/convergence"),
        {
            "prUrl": (_PR_URL_RAW, _PR_URL_CHECK),
            "limit": (_LIMIT_50_VALUE, None),
            "beforeRunId": (_RUN_ID_VALUE, None),
        },
        ("prUrl",),
    ),
    (
        re.compile(rf"/api/v1/prs/{_ID}/stack"),
        {"prUrl": (_PR_URL_RAW, _PR_URL_CHECK)},
        ("prUrl",),
    ),
)


def _query_rule(path: str):
    for pattern, spec, required in _QUERY_ROUTES:
        if pattern.fullmatch(path):
            return spec, required
    return {}, ()


def _query_allowed(path: str, query: str) -> bool:
    spec, required = _query_rule(path)
    seen: set[str] = set()
    for pair in query.split("&"):
        key, sep, value = pair.partition("=")
        if not sep or key in seen or key not in spec:
            return False
        regex, check = spec[key]
        if regex.fullmatch(value) is None or (check and not check(value)):
            return False
        seen.add(key)
    return all(key in seen for key in required)


def _route_allowed(method: str, path: str) -> bool:
    if path in EXACT_ROUTES.get(method, ()):
        return True
    return any(
        pattern_method == method and pattern.fullmatch(path) is not None
        for pattern_method, pattern in PATTERN_ROUTES
    )


def is_allowed(method: str, target: str) -> bool:
    """Return true only for an explicitly approved method, path, and query.

    ``target`` is the raw request target. A query string is accepted only for
    the routes and keys in the query policy above.
    """
    path, has_query, query = target.partition("?")
    if not _route_allowed(method, path):
        return False
    _, required = _query_rule(path)
    if not has_query:
        return not required
    return _query_allowed(path, query)
