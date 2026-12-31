import hashlib
import json
import sys
import tempfile
import threading
import unittest
from http.server import ThreadingHTTPServer
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))
sys.path.insert(0, str(Path(__file__).resolve().parent))

from auto_merge_gate import MAX_BODY_BYTES, AutoMergeGate  # noqa: E402
from gateway import GatewayServer  # noqa: E402
from merge_gate import MergeConfig, MergeGate  # noqa: E402
from register_gate import RegisterConfig  # noqa: E402
from test_dag_gate import TOKEN, DagGateTests, UpstreamHandler  # noqa: E402

STATUS_PATH = "/api/v1/projects/demo/auto-merge"
SWITCH_PATH = "/api/v1/owner/projects/demo/auto-merge"
CONFIG_PATH = SWITCH_PATH + "/config"
SWITCH = {"enabled": True, "paused": False}
CONFIG = {"enabled": True, "paused": False, "requiredChecks": ["go test"]}
ROUTES = ((SWITCH_PATH, SWITCH), (CONFIG_PATH, CONFIG))


class Daemon(ThreadingHTTPServer):
    """Fake daemon that keeps a policy, so writes can be read back."""

    daemon_threads = True

    def __init__(self):
        self.calls = []
        self.policy = {}
        self.status = 200
        self.reply = None
        self.drop = False
        super().__init__(("127.0.0.1", 0), DaemonHandler)


class DaemonHandler(UpstreamHandler):
    def do_GET(self):
        self.server.reply = json.dumps({"policy": self.server.policy}).encode()
        self._reply()

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length)
        self.server.calls.append((self.command, self.path, body, dict(self.headers)))
        if self.server.drop:
            self.close_connection = True
            return
        if self.server.status == 200:
            self.server.policy.update(json.loads(body))
        reply = json.dumps(self.server.policy).encode()
        self.send_response(self.server.status)
        self.send_header("Content-Length", str(len(reply)))
        self.end_headers()
        self.wfile.write(reply)


class AutoMergeGateTests(unittest.TestCase):
    write_token = DagGateTests.write_token
    send = DagGateTests.send

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.merge_config = self.dir / "merge.json"
        self.switch_file = self.dir / "auto-merge.json"
        self.write_token(TOKEN)
        self.switch(True)
        self.upstream = Daemon()
        self.state = self.dir / "state"
        self.gateway = GatewayServer(
            ("127.0.0.1", 0),
            upstream_port=self.upstream.server_address[1],
            dag_upstream_timeout_seconds=2,
            merge_gate=MergeGate(MergeConfig(str(self.merge_config)), str(self.state)),
            auto_merge_gate=AutoMergeGate(RegisterConfig(str(self.switch_file)), str(self.state)),
        )
        for server in (self.upstream, self.gateway):
            threading.Thread(
                target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True
            ).start()
            self.addCleanup(server.server_close)
            self.addCleanup(server.shutdown)

    def switch(self, on):
        self.switch_file.write_text(json.dumps({"enabled": on}))

    def audit(self):
        return [json.loads(line) for line in (self.state / "auto-merge-audit.jsonl").read_text().splitlines()]

    def read_policy(self):
        status, data = self.send("GET", STATUS_PATH, authorization=None)
        self.assertEqual(status, 200)
        return json.loads(data)["policy"]

    def test_writes_round_trip_and_are_audited_without_the_token(self):
        for path, body in ((CONFIG_PATH, CONFIG), (SWITCH_PATH, {"paused": True})):
            with self.subTest(path):
                self.upstream.calls.clear()
                raw = json.dumps(body).encode()
                status, _ = self.send("POST", path, raw)
                self.assertEqual(status, 200)
                [(method, upstream_path, forwarded, headers)] = self.upstream.calls
                self.assertEqual((method, upstream_path, forwarded), ("POST", path, raw))
                self.assertEqual(headers["Authorization"], f"Bearer {TOKEN}")
                record = self.audit()[-1]
                self.assertEqual((record["outcome"], record["projectId"]), ("done", "demo"))
                self.assertEqual(record["bodyLength"], len(raw))
                self.assertEqual(record["bodySha256"], hashlib.sha256(raw).hexdigest())
        self.assertEqual(self.read_policy(), {**CONFIG, "paused": True})
        self.assertNotIn(TOKEN, (self.state / "auto-merge-audit.jsonl").read_text())
        self.assertNotIn(TOKEN, self.stderr)
        self.assertEqual([r["route"] for r in self.audit()][::2], ["autoMergeConfig", "autoMergeSwitch"])

    def test_auth_rejection(self):
        for path, body in ROUTES:
            for authorization in (None, "Bearer wrong", f"Basic {TOKEN}"):
                with self.subTest(path, authorization=authorization):
                    self.assertEqual(self.send("POST", path, body, authorization=authorization)[0], 401)
        self.assertEqual(self.upstream.calls, [])

    def test_kill_switch_refuses_writes_but_not_the_read(self):
        for state in ("disabled", "missing", "corrupt"):
            with self.subTest(state):
                if state == "disabled":
                    self.switch(False)
                elif state == "missing":
                    self.switch_file.unlink()
                else:
                    self.switch_file.write_text("{")
                for path, body in (*ROUTES, (SWITCH_PATH, {"paused": True})):
                    self.assertEqual(self.send("POST", path, body)[0], 403)
                self.assertNotIn("POST", [call[0] for call in self.upstream.calls])
                self.assertEqual(self.read_policy(), {})

    def test_validation_failures_never_reach_the_daemon(self):
        cases = [
            (SWITCH_PATH, {"requiredChecks": ["go test"]}),
            (SWITCH_PATH, {"Enabled": True}),
            (SWITCH_PATH, {"enabled": 1}),
            (SWITCH_PATH, {"paused": None}),
            (SWITCH_PATH, b'{"paused":true,"paused":false}'),
            (SWITCH_PATH, b"[]"),
            (SWITCH_PATH, b"not json"),
            (SWITCH_PATH, b'{"paused":true} {}'),
            (CONFIG_PATH, {**CONFIG, "extra": 1}),
            (CONFIG_PATH, {"requiredChecks": "go test"}),
            (CONFIG_PATH, {"requiredChecks": [1]}),
            (CONFIG_PATH, {"requiredChecks": None}),
            (CONFIG_PATH, b'{"requiredChecks":["\\ud800"]}'),
            (CONFIG_PATH, {"requiredChecks": ["x" * MAX_BODY_BYTES]}),
        ]
        for path, body in cases:
            with self.subTest(body=str(body)[:80]):
                self.assertEqual(self.send("POST", path, body)[0], 400)
                self.assertEqual(self.audit()[-1]["outcome"], "rejected")
        self.assertEqual(self.upstream.calls, [])

    def test_daemon_refusals_pass_through(self):
        for status in (400, 403, 404, 409):
            with self.subTest(status):
                self.upstream.status = status
                self.assertEqual(self.send("POST", SWITCH_PATH, SWITCH)[0], status)

    def test_lost_response_is_an_unknown_outcome(self):
        self.upstream.drop = True
        status, data = self.send("POST", SWITCH_PATH, SWITCH)
        self.assertEqual((status, json.loads(data)), (502, {"error": "outcome_unknown"}))

    def test_no_wider_routes(self):
        for method, path in (
            ("POST", STATUS_PATH),
            ("POST", STATUS_PATH + "/config"),
            ("POST", SWITCH_PATH + "/"),
            ("POST", CONFIG_PATH + "/x"),
            ("POST", SWITCH_PATH + "?x=1"),
            ("POST", "/" + SWITCH_PATH),
            ("POST", "/api/v1/owner/projects/demo"),
            ("POST", "/api/v1/owner/projects/demo/config"),
            ("POST", "/api/v1/owner/projects/../auto-merge"),
            ("DELETE", SWITCH_PATH),
            ("PUT", CONFIG_PATH),
        ):
            with self.subTest(method=method, path=path):
                self.assertEqual(self.send(method, path, {})[0], 501)
        self.assertEqual(self.upstream.calls, [])

    def test_audit_failure_fails_closed(self):
        blocker = self.dir / "blocker"
        blocker.write_text("")
        self.gateway.auto_merge_gate.audit_path = blocker / "auto-merge-audit.jsonl"
        self.assertEqual(self.send("POST", SWITCH_PATH, SWITCH)[0], 503)
        self.assertEqual(self.upstream.calls, [])


if __name__ == "__main__":
    unittest.main()
