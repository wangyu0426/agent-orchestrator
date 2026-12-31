import json
import re
import sys
import unittest
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))

from policy import is_allowed  # noqa: E402


class AllowlistContractTests(unittest.TestCase):
    EXACT = [
        "/healthz", "/readyz", "/api/v1/identity", "/api/v1/projects",
        "/api/v1/sessions", "/api/v1/orchestrators",
        "/api/v1/usage/report", "/api/v1/usage/limit-windows",
        "/api/v1/usage/sessions", "/api/v1/agents", "/api/v1/agents/readiness",
        "/api/v1/notifications", "/api/v1/scheduled-intakes",
    ]
    APPROVED = (
        "/api/v1/sessions/session_1/pr",
        "/api/v1/sessions/session-2/reviews",
        "/api/v1/projects/agent-orchestrator/dependency-graph",
        "/api/v1/projects/agent-orchestrator/order-book",
        "/api/v1/sessions/session-1",
        "/api/v1/sessions/session-1/pr/12/files",
        "/api/v1/projects/agent-orchestrator",
        "/api/v1/projects/agent-orchestrator/roadmap",
        "/api/v1/projects/agent-orchestrator/roadmap/issues/282",
        "/api/v1/projects/agent-orchestrator/scheduled-intakes",
        "/api/v1/orchestrators/orch-1",
        "/api/v1/projects/agent-orchestrator/auto-merge",
        "/api/v1/projects/my.project/auto-merge",
    )

    PR_URL = "https%3A%2F%2Fgithub.com%2Fowner%2Frepo.name%2Fpull%2F12"
    WITH_PR_URL = (
        "/api/v1/sessions/session-1/reviews/convergence?prUrl=" + PR_URL,
        "/api/v1/sessions/session-1/reviews/convergence?prUrl=" + PR_URL + "&limit=50&beforeRunId=run_1-a",
        "/api/v1/prs/12/stack?prUrl=" + PR_URL,
        "/api/v1/prs/12/stack?prUrl=https://github.com/o/r/pull/12",
        "/api/v1/sessions/s-1/pr/7/files?sourceUrl=" + PR_URL,
        "/api/v1/sessions/s-1/pr/7/file?path=a.go&sourceUrl=" + PR_URL,
    )

    def test_pr_url_routes_require_a_strict_github_pr_url(self):
        for path in self.WITH_PR_URL:
            with self.subTest(path=path):
                self.assertTrue(is_allowed("GET", path))
        for path in (
            "/api/v1/sessions/s-1/reviews/convergence",
            "/api/v1/sessions/s-1/reviews/convergence?",
            "/api/v1/prs/12/stack",
            "/api/v1/prs/12/stack?limit=1",
        ):
            with self.subTest(path=path):
                self.assertFalse(is_allowed("GET", path))
        bad_urls = (
            "http%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1",
            "https%3A%2F%2Fevil.com%2Fo%2Fr%2Fpull%2F1",
            "https%3A%2F%2Fgithub.com.evil.com%2Fo%2Fr%2Fpull%2F1",
            "https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1%2Ffiles",
            "https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1%3Fx%3D1",
            "https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1%23f",
            "https%3A%2F%2Fgithub.com%2F..%2Fr%2Fpull%2F1",
            "https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F0",
            "https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fissues%2F1",
            "https%253A%252F%252Fgithub.com%252Fo%252Fr%252Fpull%252F1",
            "https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1%0A",
            "",
        )
        for url in bad_urls:
            for route in ("/api/v1/prs/12/stack?prUrl=", "/api/v1/sessions/s-1/reviews/convergence?prUrl=",
                          "/api/v1/sessions/s-1/pr/7/files?sourceUrl="):
                with self.subTest(url=url, route=route):
                    self.assertFalse(is_allowed("GET", route + url))
        conv = "/api/v1/sessions/s-1/reviews/convergence?prUrl=" + self.PR_URL
        for extra in ("&limit=51", "&limit=0", "&beforeRunId=a%2Fb", "&foo=1", "&prUrl=" + self.PR_URL):
            with self.subTest(extra=extra):
                self.assertFalse(is_allowed("GET", conv + extra))

    def test_review_hold_is_not_forwarded(self):
        # The daemon requires an Authorization header for hold; the gateway
        # forwards no credentials, so the route stays closed.
        for q in ("", "?prUrl=" + self.PR_URL):
            self.assertFalse(is_allowed("GET", "/api/v1/sessions/s-1/reviews/hold" + q))

    def test_policy_exact_routes_match_the_approved_set(self):
        policy = json.loads((COMPONENT_DIR / "allowlist.json").read_text(encoding="utf-8"))
        self.assertEqual(policy["version"], 1)
        self.assertEqual(policy["exact"], {"GET": self.EXACT})
        self.assertTrue(all(e["method"] == "GET" for e in policy["patterns"]))

    def test_every_approved_route_matches_and_stays_read_only(self):
        for path in (*self.EXACT, *self.APPROVED, *self.WITH_PR_URL, "/api/v1/sessions/s-1/pr/3/file?path=a/b.go"):
            with self.subTest(path=path):
                self.assertTrue(is_allowed("GET", path))
                for method in ("HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"):
                    self.assertFalse(is_allowed(method, path))

    def test_sessions_query_subset(self):
        for q in ("project=agent-orchestrator", "active=true", "project=p_1&active=false",
                  "kind=worker&limit=50", "limit=200&cursor=abc_DEF-1.="):
            with self.subTest(q=q):
                self.assertTrue(is_allowed("GET", "/api/v1/sessions?" + q))
        for q in ("", "project=", "active=yes", "limit=0", "limit=1000", "project=a&project=b",
                  "project=a%2Fb", "project=a/b", "foo=bar", "project", "project=a&&active=true",
                  "project=a&foo=1", "fresh=true", "ACTIVE=true", "active=true#x"):
            with self.subTest(q=q):
                self.assertFalse(is_allowed("GET", "/api/v1/sessions?" + q))

    def test_pr_file_query_policy(self):
        base = "/api/v1/sessions/s-1/pr/7/file"
        self.assertFalse(is_allowed("GET", base))
        self.assertFalse(is_allowed("GET", base + "?"))
        for q in ("path=backend/main.go", "path=a%20b.go&previousPath=old/a.go",
                  "path=a.go&commitSha=0123abc"):
            with self.subTest(q=q):
                self.assertTrue(is_allowed("GET", base + "?" + q))
        for q in ("previousPath=a.go", "path=../etc/passwd", "path=a/../b", "path=%2e%2e/b",
                  "path=%2E%2E%2Fb", "path=/abs", "path=a//b", "path=a%5Cb", "path=a%00b",
                  "path=a%0Ab", "path=a%C2%85b", "path=a%C2%9Fb", "path=a%7Fb", "path=a\\b", "path=a.go&path=b.go", "path=a.go&sourceUrl=x",
                  "path=a.go&commitSha=zz", "path=a.go&commitSha=abc", "path=./a", "path=a b"):
            with self.subTest(q=q):
                self.assertFalse(is_allowed("GET", base + "?" + q))

    def test_queries_denied_on_every_other_route(self):
        for path in (*self.EXACT[:1], *self.EXACT[2:6], *self.EXACT[6:], *self.APPROVED):
            with self.subTest(path=path):
                self.assertFalse(is_allowed("GET", path + "?x=1"))
                self.assertFalse(is_allowed("GET", path + "?"))

    def test_unapproved_suffixes_and_variants_are_denied(self):
        for path in (
            "/api/v1/sessions/s-1/pr/7/file/revision",
            "/api/v1/sessions/s-1/pr/7/files/extra",
            "/api/v1/sessions/s-1/pr/abc/files",
            "/api/v1/sessions/s-1/pr/claim",
            "/api/v1/sessions/s-1/reviews/hold/dispose",
            "/api/v1/sessions/s-1/reviews/hold",
            "/api/v1/sessions/s-1/reviews/hold/recover",
            "/api/v1/sessions/s-1/reviews/other",
            "/api/v1/sessions/s-1/conversation",
            "/api/v1/sessions/s-1/workspace/tree",
            "/api/v1/sessions/s%2D1",
            "/api/v1/sessions/../projects",
            "/api/v1/sessions/./s-1",
            "/api/v1/sessions//s-1",
            "/api/v1/sessions/s-1/",
            "/api/v1/projects/p/roadmap/issues/abc",
            "/api/v1/projects/p/roadmap/issues/1/extra",
            "/api/v1/projects/p/scheduled-intakes/s1/cancel",
            "/api/v1/projects/p/config",
            "/api/v1/projects/../auto-merge",
            "/api/v1/projects/.p/auto-merge",
            "/api/v1/projects/a..b/auto-merge",
            "/api/v1/projects/p/auto-merge/",
            "/api/v1/projects/p/auto-merge/config",
            "/api/v1/owner/projects/p/auto-merge",
            "/api/v1/prs/p1/merge",
            "/api/v1/prs/p1/stack/merge",
            "/api/v1/usage/prices",
            "/api/v1/agents/accounts",
            "/api/v1/agents/provider-keys",
            "/api/v1/notifications/stream",
            "/api/v1/settings",
            "/api/v1/github/pat",
        ):
            with self.subTest(path=path):
                self.assertFalse(is_allowed("GET", path))

    def test_route_patterns_are_full_matches(self):
        for path in (
            "/api/v1/projects/agent-orchestrator/dependency-graph/extra",
            "/api/v1/projects/agent-orchestrator/order-book/extra",
            "/api/v1/projects/agent-orchestrator/config",
            "/api/v1/sessions/session-1/pr/merge",
        ):
            with self.subTest(path=path):
                self.assertFalse(is_allowed("GET", path))


if __name__ == "__main__":
    unittest.main()
