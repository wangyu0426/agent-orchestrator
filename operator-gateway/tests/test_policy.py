import json
import re
import sys
import unittest
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))

from policy import is_allowed  # noqa: E402


class AllowlistContractTests(unittest.TestCase):
    def test_policy_matches_the_operator_provided_route_set(self):
        policy = json.loads((COMPONENT_DIR / "allowlist.json").read_text(encoding="utf-8"))
        self.assertEqual(policy["version"], 1)
        self.assertEqual(
            policy["exact"],
            {
                "GET": [
                    "/healthz",
                    "/readyz",
                    "/api/v1/identity",
                    "/api/v1/projects",
                    "/api/v1/sessions",
                    "/api/v1/orchestrators",
                ]
            },
        )
        self.assertEqual(
            policy["patterns"],
            [
                {
                    "method": "GET",
                    "path": "(?:/api/v1/sessions/[a-zA-Z0-9_-]+/(pr|reviews)|/api/v1/projects/[a-zA-Z0-9_-]+/dependency-graph)",
                }
            ],
        )

    def test_every_approved_route_family_matches_and_stays_read_only(self):
        policy = json.loads((COMPONENT_DIR / "allowlist.json").read_text(encoding="utf-8"))
        for path in policy["exact"]["GET"]:
            with self.subTest(path=path):
                self.assertTrue(is_allowed("GET", path))

        regex = re.compile(policy["patterns"][0]["path"])
        approved_paths = (
            "/api/v1/sessions/session_1/pr",
            "/api/v1/sessions/session-2/reviews",
            "/api/v1/projects/agent-orchestrator/dependency-graph",
        )
        for path in approved_paths:
            with self.subTest(path=path):
                self.assertIsNotNone(regex.fullmatch(path))
                self.assertTrue(is_allowed("GET", path))
                for method in ("HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"):
                    self.assertFalse(is_allowed(method, path))

    def test_route_patterns_are_full_matches(self):
        for path in (
            "/api/v1/projects/agent-orchestrator/dependency-graph/extra",
            "/api/v1/projects/agent-orchestrator/config",
            "/api/v1/sessions/session-1/pr/merge",
        ):
            with self.subTest(path=path):
                self.assertFalse(is_allowed("GET", path))


if __name__ == "__main__":
    unittest.main()
