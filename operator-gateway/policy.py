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
_SESSIONS_LIST = "/api/v1/sessions"
_PR_FILE = re.compile(rf"/api/v1/sessions/{_ID}/pr/[0-9]+/file")

_ID_VALUE = re.compile(_ID)
_BOOL_VALUE = re.compile(r"true|false")
_KIND_VALUE = re.compile(r"worker|orchestrator")
_LIMIT_VALUE = re.compile(r"[1-9][0-9]{0,2}")
_CURSOR_VALUE = re.compile(r"[A-Za-z0-9_.~=-]{1,512}")
_SHA_VALUE = re.compile(r"[0-9a-fA-F]{7,64}")
# Repository-relative path, optionally percent-encoded (e.g. %2F, %20).
_REPO_PATH_VALUE = re.compile(r"(?:[A-Za-z0-9._~@+/-]|%[0-9A-Fa-f]{2})+")

# Query keys are approved per route; any other key (or any query on a route
# without an entry) is denied. Value: key -> full-match value regex.
_SESSIONS_QUERY = {
    "project": _ID_VALUE,
    "active": _BOOL_VALUE,
    "kind": _KIND_VALUE,
    "limit": _LIMIT_VALUE,
    "cursor": _CURSOR_VALUE,
}
_PR_FILE_QUERY = {
    "path": _REPO_PATH_VALUE,
    "previousPath": _REPO_PATH_VALUE,
    "commitSha": _SHA_VALUE,
}


def _repo_path_is_safe(value: str) -> bool:
    decoded = unquote(value)
    if not decoded or decoded.startswith("/") or "\\" in decoded:
        return False
    if any(unicodedata.category(ch) == "Cc" for ch in decoded):
        return False
    return all(seg not in ("", ".", "..") for seg in decoded.split("/"))


def _query_allowed(path: str, query: str) -> bool:
    if path == _SESSIONS_LIST:
        spec, required = _SESSIONS_QUERY, ()
    elif _PR_FILE.fullmatch(path):
        spec, required = _PR_FILE_QUERY, ("path",)
    else:
        return False
    seen: set[str] = set()
    for pair in query.split("&"):
        key, sep, value = pair.partition("=")
        if not sep or key in seen or key not in spec:
            return False
        if spec[key].fullmatch(value) is None:
            return False
        if spec is _PR_FILE_QUERY and key != "commitSha":
            if not _repo_path_is_safe(value):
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
    if not has_query:
        return not _PR_FILE.fullmatch(path)  # file requires ?path=
    return _query_allowed(path, query)
