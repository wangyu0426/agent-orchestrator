import http.client
import json
import sys
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))

from gateway import GatewayServer, MAX_RESPONSE_BYTES  # noqa: E402


FIXTURE_DIR = Path(__file__).with_name("fixtures")
GRAPH_FIXTURE = (FIXTURE_DIR / "dependency-graph.json").read_bytes()
SNAPSHOT_FIXTURE = (FIXTURE_DIR / "dependency-graph-snapshot.json").read_bytes()
NOT_FOUND_FIXTURE = (FIXTURE_DIR / "project-not-found.json").read_bytes()


def graph_for_project(fixture, project_id):
    return fixture.replace(
        b'"fixture-project"', json.dumps(project_id).encode("utf-8")
    )


class FixtureUpstreamHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.requests.append((self.command, self.path))
        if self.path in self.server.delays:
            time.sleep(self.server.delays[self.path])
        status, body, headers = self.server.responses.get(
            self.path, (200, b"{}", {})
        )
        self.send_response(status)
        for name, value in headers.items():
            self.send_header(name, value)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        try:
            self.wfile.write(body)
        except BrokenPipeError:
            pass

    def log_message(self, _format, *_args):
        return


class FixtureUpstream(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        self.responses = {}
        self.delays = {}
        self.requests = []
        super().__init__(("127.0.0.1", 0), FixtureUpstreamHandler)


class GatewayEndToEndTests(unittest.TestCase):
    def setUp(self):
        self.upstream = FixtureUpstream()
        self.upstream_thread = threading.Thread(
            target=self.upstream.serve_forever, daemon=True
        )
        self.upstream_thread.start()
        self.gateway = GatewayServer(
            ("127.0.0.1", 0),
            upstream_host="127.0.0.1",
            upstream_port=self.upstream.server_address[1],
            upstream_timeout_seconds=0.1,
        )
        self.gateway_thread = threading.Thread(
            target=self.gateway.serve_forever, daemon=True
        )
        self.gateway_thread.start()

    def tearDown(self):
        self.gateway.shutdown()
        self.gateway.server_close()
        self.upstream.shutdown()
        self.upstream.server_close()

    def request(self, method, path):
        connection = http.client.HTTPConnection(
            "127.0.0.1", self.gateway.server_address[1], timeout=3
        )
        try:
            connection.request(method, path)
            response = connection.getresponse()
            return response.status, dict(response.getheaders()), response.read()
        finally:
            connection.close()

    def test_gateway_forwards_fixture_graphs_for_accepted_project_ids(self):
        project_ids = ("agent-orchestrator", "path-of-reasoning", "webpob")
        for project_id in project_ids:
            path = f"/api/v1/projects/{project_id}/dependency-graph"
            fixture = GRAPH_FIXTURE if project_id == "webpob" else SNAPSHOT_FIXTURE
            body = graph_for_project(fixture, project_id)
            self.upstream.responses[path] = (200, body, {})

        for project_id in project_ids:
            path = f"/api/v1/projects/{project_id}/dependency-graph"
            fixture = GRAPH_FIXTURE if project_id == "webpob" else SNAPSHOT_FIXTURE
            expected_body = graph_for_project(fixture, project_id)
            with self.subTest(project_id=project_id):
                status, headers, body = self.request("GET", path)
                self.assertEqual(status, 200)
                self.assertEqual(body, expected_body)
                graph = json.loads(body)
                self.assertEqual(graph["projectId"], project_id)
                self.assertIsInstance(graph["freshness"], str)
                self.assertIsInstance(graph["complete"], bool)
                self.assertIsInstance(graph["configuredRoots"], list)
                self.assertIsInstance(graph["issues"], list)
                self.assertIsInstance(graph["edges"], list)
                self.assertEqual(headers["Content-Type"], "application/json")
                self.assertEqual(headers["Cache-Control"], "no-store")
                self.assertIn(("GET", path), self.upstream.requests)

        # This fixture represents an unconfigured project. Do not encode live
        # roots or snapshot freshness in the contract test.
        webpob = json.loads(
            self.upstream.responses[
                "/api/v1/projects/webpob/dependency-graph"
            ][1]
        )
        self.assertEqual(webpob["configuredRoots"], [])

    def test_every_approved_get_route_is_forwarded(self):
        exact_paths = (
            "/healthz",
            "/readyz",
            "/api/v1/identity",
            "/api/v1/projects",
            "/api/v1/sessions",
            "/api/v1/orchestrators",
            "/api/v1/usage/report",
            "/api/v1/usage/limit-windows",
            "/api/v1/usage/sessions",
            "/api/v1/agents",
            "/api/v1/agents/readiness",
            "/api/v1/notifications",
            "/api/v1/scheduled-intakes",
            "/api/v1/sessions?project=agent-orchestrator&active=true",
            "/api/v1/sessions/session-1/reviews/convergence?prUrl=https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F12&limit=5",
            "/api/v1/prs/12/stack?prUrl=https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F12",
            "/api/v1/sessions/session-1/pr/12/files?sourceUrl=https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F12",
            "/api/v1/sessions/session-1/pr/12/file?path=backend/main.go&commitSha=abc1234",
        )
        pattern_paths = (
            "/api/v1/sessions/session-1",
            "/api/v1/sessions/session-1/pr/12/files",
            "/api/v1/projects/agent-orchestrator",
            "/api/v1/projects/agent-orchestrator/roadmap",
            "/api/v1/projects/agent-orchestrator/roadmap/issues/282",
            "/api/v1/projects/agent-orchestrator/scheduled-intakes",
            "/api/v1/orchestrators/orch-1",
            "/api/v1/sessions/session_1/pr",
            "/api/v1/sessions/session-2/reviews",
            "/api/v1/projects/agent-orchestrator/dependency-graph",
        )
        for path in (*exact_paths, *pattern_paths):
            self.upstream.responses[path] = (202, b'{"forwarded":true}', {})

        for path in (*exact_paths, *pattern_paths):
            with self.subTest(path=path):
                status, _, body = self.request("GET", path)
                self.assertEqual(status, 202)
                self.assertEqual(body, b'{"forwarded":true}')
                self.assertIn(("GET", path), self.upstream.requests)

    def test_upstream_http_errors_remain_distinct_from_graph_responses(self):
        unavailable_path = "/api/v1/projects/webpob/dependency-graph"
        snapshot_path = "/api/v1/projects/path-of-reasoning/dependency-graph"
        path = "/api/v1/projects/not-registered/dependency-graph"
        unavailable_body = graph_for_project(GRAPH_FIXTURE, "webpob")
        snapshot_body = graph_for_project(SNAPSHOT_FIXTURE, "path-of-reasoning")
        self.upstream.responses[unavailable_path] = (200, unavailable_body, {})
        self.upstream.responses[snapshot_path] = (200, snapshot_body, {})
        self.upstream.responses[path] = (404, NOT_FOUND_FIXTURE, {})

        unavailable_status, _, unavailable_response = self.request(
            "GET", unavailable_path
        )
        snapshot_status, _, snapshot_response = self.request("GET", snapshot_path)
        error_status, _, error_body = self.request("GET", path)

        self.assertEqual(unavailable_status, 200)
        self.assertEqual(unavailable_response, unavailable_body)
        self.assertEqual(snapshot_status, 200)
        self.assertEqual(snapshot_response, snapshot_body)
        self.assertEqual(error_status, 404)
        self.assertEqual(error_body, NOT_FOUND_FIXTURE)

    def test_upstream_status_body_and_gateway_headers_are_preserved(self):
        path = "/api/v1/sessions/session-1/pr"
        body = b'{"error":{"code":"fixture","message":"upstream unavailable"}}'
        self.upstream.responses[path] = (
            503,
            body,
            {"Content-Type": "text/plain", "X-Upstream": "not-forwarded"},
        )

        status, headers, response_body = self.request("GET", path)

        self.assertEqual(status, 503)
        self.assertEqual(response_body, body)
        self.assertEqual(headers["Content-Type"], "application/json")
        self.assertEqual(headers["Cache-Control"], "no-store")
        self.assertEqual(headers["Content-Length"], str(len(body)))
        self.assertNotIn("X-Upstream", headers)

    def test_denied_get_paths_return_403_without_upstream_forwarding(self):
        paths = (
            "/api/v1/projects/agent-orchestrator/config",
            "/api/v1/sessions?foo=bar",
            "/api/v1/sessions?project=a%2F..",
            "/api/v1/sessions/session-1/pr/12/file",
            "/api/v1/sessions/session-1/pr/12/file?path=../x",
            "/api/v1/sessions/session-1/pr/12/files?x=1",
            "/api/v1/sessions/session-1/reviews/hold/recover",
            "/api/v1/sessions/session-1/reviews/hold",
            "/api/v1/sessions/session-1/reviews/convergence",
            "/api/v1/prs/12/stack",
            "/api/v1/prs/12/stack?prUrl=https%3A%2F%2Fevil.com%2Fo%2Fr%2Fpull%2F1",
            "/api/v1/projects/agent-orchestrator/dependency-graph/extra",
            "/api/v1/projects/agent-orchestrator/dependency-graph?format=json",
            "/api/v1/projects/%61gent-orchestrator/dependency-graph",
            "/api/v1/projects/agent-orchestrator%2F..%2Fother/dependency-graph",
            "/api/v1/projects/%2e%2e/dependency-graph",
            "/api/v1/projects/%252e%252e/dependency-graph",
            "/%2fapi/v1/projects/agent-orchestrator/dependency-graph",
            "/api/v1/projects/../dependency-graph",
            "/api/v1//projects/agent-orchestrator/dependency-graph",
            "/api/v1/projects//agent-orchestrator/dependency-graph",
            "/api/v1/projects/agent-orchestrator\\dependency-graph",
            "/api/v1/projects/agent-orchestrator/dependency-graph#fragment",
            "http://127.0.0.1/api/v1/projects/agent-orchestrator/dependency-graph",
        )
        for path in paths:
            with self.subTest(path=path):
                status, _, _ = self.request("GET", path)
                self.assertEqual(status, 403)
        self.assertEqual(self.upstream.requests, [])

    def test_leading_double_slash_is_rejected_before_stdlib_normalization(self):
        for path in (
            "//api/v1/projects/agent-orchestrator/dependency-graph",
            "///api/v1/projects/agent-orchestrator/dependency-graph",
        ):
            with self.subTest(path=path):
                status, _, _ = self.request("GET", path)
                self.assertEqual(status, 403)
        self.assertEqual(self.upstream.requests, [])

    def test_unsupported_methods_are_not_forwarded(self):
        path = "/api/v1/projects/agent-orchestrator/dependency-graph"
        for method in ("HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"):
            with self.subTest(method=method):
                status, _, _ = self.request(method, path)
                self.assertEqual(status, 501)
        self.assertEqual(self.upstream.requests, [])

    def test_scheduled_intake_mutations_are_not_forwarded(self):
        path = "/api/v1/projects/agent-orchestrator/scheduled-intakes"
        for target in (path, path + "/sched_example/cancel"):
            with self.subTest(target=target):
                status, _, _ = self.request("POST", target)
                self.assertEqual(status, 501)
        self.assertEqual(self.upstream.requests, [])

    def test_upstream_timeout_maps_to_502(self):
        path = "/api/v1/projects/agent-orchestrator/dependency-graph"
        self.upstream.delays[path] = 0.3

        status, _, _ = self.request("GET", path)

        self.assertEqual(status, 502)

    def test_response_size_limit_returns_502_only_above_eight_mib(self):
        path = "/api/v1/projects/agent-orchestrator/dependency-graph"
        self.upstream.responses[path] = (200, b"x" * MAX_RESPONSE_BYTES, {})
        status, _, body = self.request("GET", path)
        self.assertEqual(status, 200)
        self.assertEqual(len(body), MAX_RESPONSE_BYTES)

        self.upstream.responses[path] = (200, b"x" * (MAX_RESPONSE_BYTES + 1), {})
        status, _, _ = self.request("GET", path)
        self.assertEqual(status, 502)


if __name__ == "__main__":
    unittest.main()
