import json
import sys
import tempfile
import threading
import unittest
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))
sys.path.insert(0, str(Path(__file__).resolve().parent))

from gateway import GatewayServer  # noqa: E402
from intake_gate import IntakeGate  # noqa: E402
from merge_gate import MergeConfig, MergeGate  # noqa: E402
from register_gate import RegisterConfig  # noqa: E402
from test_dag_gate import TOKEN, DagGateTests, Upstream  # noqa: E402

SCHEDULE_PATH = "/api/v1/scheduled-intakes"
ISSUE_PATH = "/api/v1/projects/demo/issues"
SCHEDULE = {
    "projectId": "demo",
    "issue": 217,
    "notBefore": "2026-12-27T07:00:00",
    "timeZone": "Australia/Sydney",
    "assign": True,
    "harness": "codex",
    "model": "gpt-5.4",
    "effort": "high",
    "noFallback": True,
}
ISSUE = {"title": "Secret title", "body": "Secret body", "labels": ["bug"]}
ROUTES = {"schedule": (SCHEDULE_PATH, SCHEDULE), "issue": (ISSUE_PATH, ISSUE)}
AUTO_MERGE_PATH = "/api/v1/projects/demo/auto-merge"
SCHEDULE_REPLY = b'{"id":"sched_1","status":"scheduled"}'


class IntakeGateTests(unittest.TestCase):
    write_token = DagGateTests.write_token
    send = DagGateTests.send

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.merge_config = self.dir / "merge.json"
        self.switches = {name: self.dir / f"{name}.json" for name in ROUTES}
        self.write_token(TOKEN)
        for name in ROUTES:
            self.switch(name, True)
        self.upstream = Upstream()
        self.upstream.status = 201
        self.upstream.reply = SCHEDULE_REPLY
        self.state = self.dir / "state"
        self.gateway = GatewayServer(
            ("127.0.0.1", 0),
            upstream_port=self.upstream.server_address[1],
            dag_upstream_timeout_seconds=2,
            merge_gate=MergeGate(MergeConfig(str(self.merge_config)), str(self.state)),
            intake_gate=IntakeGate(
                RegisterConfig(str(self.switches["schedule"])),
                RegisterConfig(str(self.switches["issue"])),
                str(self.state),
                RegisterConfig(str(self.dir / "autoMerge.json")),
            ),
        )
        for server in (self.upstream, self.gateway):
            threading.Thread(
                target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True
            ).start()
            self.addCleanup(server.server_close)
            self.addCleanup(server.shutdown)

    def switch(self, name, on):
        self.switches[name].write_text(json.dumps({"enabled": on}))

    def audit(self):
        return (self.state / "intake-audit.jsonl").read_text()

    def test_forwards_to_owner_route_and_audits_without_secrets(self):
        for name, (path, body) in ROUTES.items():
            with self.subTest(name):
                self.upstream.calls.clear()
                status, data = self.send("POST", path, body)
                self.assertEqual((status, data), (201, SCHEDULE_REPLY))
                [(method, upstream_path, raw, headers)] = self.upstream.calls
                self.assertEqual((method, upstream_path), ("POST", "/api/v1/owner" + path[len("/api/v1"):]))
                self.assertEqual(json.loads(raw), body)
                self.assertEqual(headers["Authorization"], f"Bearer {TOKEN}")
        log = self.audit()
        for secret in (TOKEN, ISSUE["title"], ISSUE["body"]):
            self.assertNotIn(secret, log)
        self.assertIn('"resultId": "sched_1"', log)

    def test_auto_merge_policy_write(self):
        body = {"enabled": True, "paused": False, "requiredChecks": ["go test"]}
        self.assertEqual(self.send("POST", AUTO_MERGE_PATH, body)[0], 403)  # default off
        self.switch_path(self.dir / "autoMerge.json", True)
        for bad in ({}, {"enabled": "yes"}, {"paused": 1}, {"requiredChecks": [""]}, {"other": True}):
            with self.subTest(bad=bad):
                self.assertEqual(self.send("POST", AUTO_MERGE_PATH, bad)[0], 400)
        self.assertEqual(self.send("POST", AUTO_MERGE_PATH, body, authorization="Bearer wrong")[0], 401)
        self.assertEqual(self.upstream.calls, [])
        self.assertEqual(self.send("POST", AUTO_MERGE_PATH, body)[0], 201)
        [(_, upstream_path, raw, _)] = self.upstream.calls
        self.assertEqual(upstream_path, "/api/v1/owner/projects/demo/auto-merge")
        self.assertEqual(json.loads(raw), body)

    def switch_path(self, path, on):
        path.write_text(json.dumps({"enabled": on}))

    def test_auth_rejection(self):
        for name, (path, body) in ROUTES.items():
            for authorization in (None, "Bearer wrong", f"Basic {TOKEN}"):
                with self.subTest(name, authorization=authorization):
                    status, _ = self.send("POST", path, body, authorization=authorization)
                    self.assertEqual(status, 401)
        self.assertEqual(self.upstream.calls, [])

    def test_each_kill_switch_is_independent_and_default_off(self):
        for off, other in (("schedule", "issue"), ("issue", "schedule")):
            for state in ("disabled", "missing", "corrupt"):
                with self.subTest(off=off, state=state):
                    self.switch(other, True)
                    if state == "disabled":
                        self.switch(off, False)
                    elif state == "missing":
                        self.switches[off].unlink(missing_ok=True)
                    else:
                        self.switches[off].write_text("{")
                    self.assertEqual(self.send("POST", *ROUTES[off])[0], 403)
                    self.assertEqual(self.send("POST", *ROUTES[other])[0], 201)
            self.switch(off, True)

    def test_validation_failures_never_reach_the_daemon(self):
        cases = [
            (SCHEDULE_PATH, {**SCHEDULE, "extra": 1}),
            (SCHEDULE_PATH, {k: v for k, v in SCHEDULE.items() if k != "harness"}),
            (SCHEDULE_PATH, {**SCHEDULE, "issue": "217"}),
            (SCHEDULE_PATH, {**SCHEDULE, "issue": True}),
            (SCHEDULE_PATH, {**SCHEDULE, "projectId": "../x"}),
            (SCHEDULE_PATH, {**SCHEDULE, "assign": "yes"}),
            (SCHEDULE_PATH, b'{"issue":1,"issue":2}'),
            (ISSUE_PATH, {**ISSUE, "assignees": ["alice"]}),
            (ISSUE_PATH, {**ISSUE, "title": " "}),
            (ISSUE_PATH, {**ISSUE, "title": "t" * 257}),
            (ISSUE_PATH, {**ISSUE, "labels": "bug"}),
            (ISSUE_PATH, {**ISSUE, "labels": [""]}),
            (ISSUE_PATH, b'{"title":"t","body":"\\ud800"}'),
            (ISSUE_PATH, b"not json"),
        ]
        for path, body in cases:
            with self.subTest(body=body):
                self.assertEqual(self.send("POST", path, body)[0], 400)
        self.assertEqual(self.upstream.calls, [])

    def test_maximum_issue_fits_when_fully_escaped(self):
        wide = "\U0001F600"
        issue = {"title": wide * 256, "body": wide * 65536, "labels": [wide * 50] * 20}
        raw = json.dumps(issue).encode("ascii")
        self.assertEqual(self.send("POST", ISSUE_PATH, raw)[0], 201)
        [(_, _, forwarded, _)] = self.upstream.calls
        self.assertEqual(forwarded, raw)

    def test_null_no_fallback_is_forwarded(self):
        body = {**SCHEDULE, "noFallback": None}
        self.assertEqual(self.send("POST", SCHEDULE_PATH, body)[0], 201)
        [(_, _, forwarded, _)] = self.upstream.calls
        self.assertEqual(json.loads(forwarded), body)
        self.assertEqual(self.send("POST", SCHEDULE_PATH, {**SCHEDULE, "noFallback": "no"})[0], 400)

    def test_daemon_refusals_pass_through(self):
        for status in (400, 404, 409, 501, 503):
            with self.subTest(status):
                self.upstream.status, self.upstream.reply = status, b'{"code":"X"}'
                self.assertEqual(self.send("POST", SCHEDULE_PATH, SCHEDULE), (status, b'{"code":"X"}'))

    def test_ambiguous_outcomes_are_distinguishable_and_not_retried(self):
        for name in ("server_error", "dropped"):
            with self.subTest(name):
                self.upstream.calls.clear()
                self.upstream.status = 500 if name == "server_error" else 201
                self.upstream.drop = name == "dropped"
                status, data = self.send("POST", ISSUE_PATH, ISSUE)
                self.assertEqual((status, json.loads(data)), (502, {"error": "outcome_unknown"}))
                self.assertEqual(len(self.upstream.calls), 1)

    def test_unreachable_daemon_is_not_an_unknown_outcome(self):
        self.upstream.shutdown()
        self.upstream.server_close()
        status, data = self.send("POST", ISSUE_PATH, ISSUE)
        self.assertEqual((status, json.loads(data)), (502, {"error": "upstream_unavailable"}))

    def test_no_wider_routes(self):
        for method, path in (
            ("DELETE", ISSUE_PATH),
            ("POST", ISSUE_PATH + "/1"),
            ("POST", ISSUE_PATH + "/1/comments"),
            ("POST", SCHEDULE_PATH + "?x=1"),
            ("POST", "/api/v1/projects/demo/scheduled-intakes"),
        ):
            with self.subTest(method=method, path=path):
                self.assertEqual(self.send(method, path, {})[0], 501)
        self.assertEqual(self.upstream.calls, [])

    def test_audit_failure_fails_closed(self):
        blocker = self.dir / "blocker"
        blocker.write_text("")
        self.gateway.intake_gate.audit_path = blocker / "intake-audit.jsonl"
        self.assertEqual(self.send("POST", ISSUE_PATH, ISSUE)[0], 503)
        self.assertEqual(self.upstream.calls, [])


if __name__ == "__main__":
    unittest.main()
