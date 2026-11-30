"""Versioned, default-deny route policy for the operator gateway."""

from __future__ import annotations

import json
import re
from pathlib import Path


_POLICY_PATH = Path(__file__).with_name("allowlist.json")
_POLICY = json.loads(_POLICY_PATH.read_text(encoding="utf-8"))
EXACT_ROUTES = {
    method: frozenset(paths) for method, paths in _POLICY["exact"].items()
}
PATTERN_ROUTES = tuple(
    (entry["method"], re.compile(entry["path"])) for entry in _POLICY["patterns"]
)


def is_allowed(method: str, path: str) -> bool:
    """Return true only for an explicitly approved method and exact path."""
    if path in EXACT_ROUTES.get(method, ()):
        return True
    return any(
        pattern_method == method and pattern.fullmatch(path) is not None
        for pattern_method, pattern in PATTERN_ROUTES
    )
