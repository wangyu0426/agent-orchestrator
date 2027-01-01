import hashlib
import http.client
import io
import json
import socket
import sys
import tempfile
import threading
import unittest
from contextlib import redirect_stderr
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))

from dag_gate import DagConfig, DagGate, MAX_APPLY_BODY_BYTES, ROUTES  # noqa: E402
from gateway import GatewayServer  # noqa: E402
from merge_gate import MergeConfig, MergeGate  # noqa: E402

TOKEN = "s" * 43
APPROVAL_TOKEN = "signed-approval-token"
HASH_A = "a" * 64
HASH_B = "b" * 64
PROJECT = "path-of-reasoning"
GRAPH = f"/api/v1/projects/{PROJECT}/dependency-graph"

APPROVE = {
    "root": 737,
    "manifestHash": HASH_B,
    "previousHash": HASH_A,
    "approvedIdentity": "alice",
    "approvalToken": APPROVAL_TOKEN,
}
APPLY = {
    "plan": {"rootKey": "root", "nodes": [{"key": "root", "issue": "#737"}]},
    "approvedProjectId": PROJECT,
    "approvedIdentity": "alice",
    "approvedPlanHash": HASH_A,
    "approvalToken": APPROVAL_TOKEN,
    "idempotencyKey": "dag-key-00000001",
}
RECOVER = {
    "action": "confirm_no_writes",
    "confirmNoWrites": True,
    "expectedPlanHash": HASH_A,
    "idempotencyKey": "dag-key-00000001",
    "reason": "checked GitHub",
}
# action -> (method, path, valid body)
WRITES = {
    "approveManifest": ("POST", f"{GRAPH}/manifest-approval", APPROVE),
    "apply": ("POST", f"{GRAPH}/apply", APPLY),
    "recover": ("POST", f"{GRAPH}/operations/op-1/recover", RECOVER),
    "removeRoot": ("DELETE", f"{GRAPH}/roots/737", None),
}


class Upstream(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        self.calls = []
        self.status = 200
        self.reply = b'{"ok":true}'
        self.drop = False
        super().__init__(("127.0.0.1", 0), UpstreamHandler)


class UpstreamHandler(BaseHTTPRequestHandler):
    def _reply(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        self.server.calls.append((self.command, self.path, body, dict(self.headers)))
        if self.server.drop:
            self.connection.shutdown(socket.SHUT_RDWR)
            self.close_connection = True
            return
        self.send_response(self.server.status)
        self.send_header("Content-Length", str(len(self.server.reply)))
        self.end_headers()
        self.wfile.write(self.server.reply)

    do_POST = do_DELETE = _reply

    def log_message(self, *_):
        return


class DagGateTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = Path(tmp.name)
        self.merge_config = self.dir / "merge.json"
        self.dag_config = self.dir / "dag.json"
        self.write_token(TOKEN)
        self.write_switches(**{action: True for action in WRITES})
        self.upstream = Upstream()
        state = str(self.dir / "state")
        self.gateway = GatewayServer(
            ("127.0.0.1", 0),
            upstream_port=self.upstream.server_address[1],
            dag_upstream_timeout_seconds=2,
            merge_gate=MergeGate(MergeConfig(str(self.merge_config)), state),
            dag_gate=DagGate(DagConfig(str(self.dag_config)), state),
        )
        for server in (self.upstream, self.gateway):
            threading.Thread(
                target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True
            ).start()
            self.addCleanup(server.server_close)
            self.addCleanup(server.shutdown)

    def write_token(self, token, enabled=True):
        digest = hashlib.sha256(token.encode()).hexdigest()
        self.merge_config.write_text(json.dumps({"enabled": enabled, "tokenSha256": digest}))

    def write_switches(self, **switches):
        self.dag_config.write_text(json.dumps(switches))

    def send(self, method, path, body=None, authorization=f"Bearer {TOKEN}", headers=None):
        raw = body if isinstance(body, bytes) or body is None else json.dumps(body).encode()
        sent = dict(headers or {})
        if authorization is not None:
            sent["Authorization"] = authorization
        conn = http.client.HTTPConnection("127.0.0.1", self.gateway.server_address[1], timeout=5)
        try:
            with redirect_stderr(io.StringIO()) as err:
                conn.request(method, path, body=raw, headers=sent)
                response = conn.getresponse()
                data = response.read()
            self.stderr = err.getvalue()
            return response.status, data
        finally:
            conn.close()

    def audit_text(self):
        path = self.dir / "state" / "dag-audit.jsonl"
        return path.read_text() if path.exists() else ""

    def last_audit(self):
        return json.loads(self.audit_text().splitlines()[-1])

    def test_every_route_is_covered(self):
        self.assertEqual({route.action for route in ROUTES}, set(WRITES))

    def test_each_write_reaches_only_its_owner_route_with_the_token(self):
        for action, (method, path, body) in WRITES.items():
            with self.subTest(action=action):
                self.upstream.calls.clear()
                # The scheme is case-insensitive here; the daemon expects "Bearer".
                status, data = self.send(method, path, body, authorization=f"bearer {TOKEN}")
                self.assertEqual((status, data), (200, b'{"ok":true}'))
                ((got_method, got_path, got_body, headers),) = self.upstream.calls
                self.assertEqual(got_method, method)
                self.assertEqual(got_path, path.replace("/api/v1/", "/api/v1/owner/", 1))
                self.assertEqual(got_body, json.dumps(body).encode() if body else b"")
                self.assertEqual(headers["Authorization"], f"Bearer {TOKEN}")
                record = self.last_audit()
                self.assertEqual((record["route"], record["outcome"]), (action, "done"))
                self.assertEqual(record["projectId"], PROJECT)

    def test_missing_or_wrong_token_is_401_and_session_headers_do_not_matter(self):
        for action, (method, path, body) in WRITES.items():
            for authorization in (None, "Bearer wrong-secret-value", f"Basic {TOKEN}", TOKEN):
                for headers in ({}, {"X-AO-Caller-Session": "agent-orchestrator-1"}):
                    with self.subTest(action=action, authorization=authorization, headers=headers):
                        status, data = self.send(method, path, body, authorization, headers)
                        self.assertEqual((status, data), (401, b'{"error": "unauthorized"}'))
            status, _ = self.send(method, path, body, headers={"X-AO-Caller-Session": "worker-1"})
            self.assertEqual(status, 200)
            self.assertNotIn("X-AO-Caller-Session", self.upstream.calls[-1][3])
        self.assertEqual(len(self.upstream.calls), len(WRITES))

    def test_kill_switches_are_independent_and_default_off(self):
        for enabled in WRITES:
            self.write_switches(**{enabled: True})
            for action, (method, path, body) in WRITES.items():
                with self.subTest(enabled=enabled, action=action):
                    want = 200 if action == enabled else 403
                    self.assertEqual(self.send(method, path, body)[0], want)
        calls = len(self.upstream.calls)
        for content in ("", "[]", "{}", '{"apply": 1, "recover": "true"}'):
            self.dag_config.write_text(content)
            for method, path, body in WRITES.values():
                self.assertEqual(self.send(method, path, body)[0], 403)
        self.dag_config.unlink()
        for method, path, body in WRITES.values():
            self.assertEqual(self.send(method, path, body)[0], 403)
        self.assertEqual(len(self.upstream.calls), calls)

    def test_remove_root_audits_the_result(self):
        method, path, body = WRITES["removeRoot"]
        for removed, outcome in ((True, "done"), (False, "not_configured")):
            with self.subTest(removed=removed):
                self.upstream.reply = json.dumps(
                    {"removed": removed, "remainingRoots": 2, "rescanTriggered": removed}
                ).encode()
                status, data = self.send(method, path, body)
                self.assertEqual((status, data), (200, self.upstream.reply))
                record = self.last_audit()
                self.assertEqual(
                    (record["root"], record["outcome"], record["removed"], record["remainingRoots"]),
                    (737, outcome, removed, 2),
                )

    def test_token_revocation_rotation_and_merge_switch(self):
        method, path, body = WRITES["removeRoot"]
        self.write_token(TOKEN, enabled=False)  # merge kill switch only
        self.assertEqual(self.send(method, path, body)[0], 200)
        self.write_token("n" * 43)
        self.assertEqual(self.send(method, path, body)[0], 401)
        self.merge_config.unlink()
        self.assertEqual(self.send(method, path, body)[0], 403)
        self.assertEqual(len(self.upstream.calls), 1)

    def test_malformed_bodies_are_rejected(self):
        def without(body, key):
            return {k: v for k, v in body.items() if k != key}

        bad = {
            "approveManifest": [
                b"", b"not json", b"[]", b"[" * 5000,
                {**APPROVE, "extra": 1}, without(APPROVE, "approvalToken"),
                {**APPROVE, "root": 0}, {**APPROVE, "root": True}, {**APPROVE, "root": "737"},
                {**APPROVE, "manifestHash": HASH_B.upper()}, {**APPROVE, "previousHash": "short"},
                {**APPROVE, "approvedIdentity": ""}, {**APPROVE, "approvalToken": ""},
                b'{"root":1,' + json.dumps(APPROVE).encode()[1:],
                json.dumps(APPROVE).encode() + b" " * 9000,
            ],
            "apply": [
                {**APPLY, "plan": "x"}, {**APPLY, "approvedProjectId": "other"},
                {**APPLY, "dispatch": True}, without(APPLY, "idempotencyKey"),
                {**APPLY, "approvalToken": None}, {**APPLY, "approvedPlanHash": ""},
                json.dumps(APPLY).encode() + b" " * MAX_APPLY_BODY_BYTES,
            ],
            "recover": [
                {**RECOVER, "action": "retry"}, {**RECOVER, "action": ["quarantine"]},
                {**RECOVER, "confirmNoWrites": "yes"}, {**RECOVER, "reason": ""},
                {**RECOVER, "reason": "x" * 1001}, {**RECOVER, "operator": "alice"},
            ],
            "removeRoot": [b"{}"],
        }
        for action, bodies in bad.items():
            method, path, _ = WRITES[action]
            for body in bodies:
                with self.subTest(action=action, body=str(body)[:80]):
                    try:
                        status, _ = self.send(method, path, body)
                    except (BrokenPipeError, ConnectionResetError):
                        continue  # refused by length before the body was read
                    self.assertEqual(status, 400)
        self.assertEqual(self.upstream.calls, [])

    def test_optional_fields_and_large_plans_are_accepted(self):
        resume = {k: v for k, v in APPLY.items() if k != "approvalToken"}
        first = {k: v for k, v in APPROVE.items() if k != "previousHash"}
        large = {**APPLY, "plan": {"padding": "x" * (500 * 1024)}}
        for action, body in (("apply", resume), ("apply", large), ("approveManifest", first)):
            method, path, _ = WRITES[action]
            self.assertEqual(self.send(method, path, body)[0], 200)

    def test_other_methods_and_ambiguous_paths_are_501(self):
        for method, path in (
            ("POST", f"{GRAPH}/preview"),
            ("POST", f"{GRAPH}/manifest-approval/preview"),
            ("POST", f"{GRAPH}/roots/737"),
            ("POST", f"{GRAPH}/operations/op-1"),
            ("POST", f"{GRAPH}/operations/by-key/k/recover"),
            ("POST", f"{GRAPH}/operations/op%2D1/recover"),
            ("POST", f"{GRAPH}/apply?dryRun=true"),
            ("POST", f"/{GRAPH}/apply"),
            ("POST", f"/api/v1/owner/projects/{PROJECT}/dependency-graph/apply"),
            ("DELETE", f"/{GRAPH}/roots/737"),
            ("DELETE", f"{GRAPH}/roots/0737"),
            ("DELETE", f"{GRAPH}/roots/2147483648"),
            ("DELETE", f"{GRAPH}/roots/737/register"),
            ("DELETE", f"{GRAPH}/apply"),
            ("DELETE", f"/api/v1/projects/{PROJECT}"),
            ("PUT", f"{GRAPH}/roots/737"),
        ):
            with self.subTest(method=method, path=path):
                self.assertEqual(self.send(method, path)[0], 501)
        self.assertEqual(self.upstream.calls, [])

    def test_daemon_answers_pass_through_and_are_audited(self):
        method, path, body = WRITES["apply"]
        for status, outcome in ((202, "accepted"), (403, "refused"), (404, "not_found"), (409, "conflict")):
            with self.subTest(status=status):
                self.upstream.status, self.upstream.reply = status, b'{"code":"X"}'
                self.assertEqual(self.send(method, path, body), (status, b'{"code":"X"}'))
                self.assertEqual(self.last_audit()["outcome"], outcome)

    def test_lost_answer_is_502_and_unwritable_audit_sends_nothing(self):
        self.upstream.drop = True
        for method, path, body in WRITES.values():
            self.assertEqual(self.send(method, path, body)[0], 502)
            self.assertEqual(self.last_audit()["outcome"], "upstream_error")
        self.upstream.calls.clear()
        blocker = self.dir / "blocker"
        blocker.write_text("x")
        self.gateway.dag_gate.audit_path = blocker / "dag-audit.jsonl"
        for method, path, body in WRITES.values():
            self.assertEqual(self.send(method, path, body)[0], 503)
        self.assertEqual(self.upstream.calls, [])

    def test_no_credential_reaches_the_audit_log_or_stderr(self):
        output = ""
        for method, path, body in WRITES.values():
            for authorization in (f"Bearer {TOKEN}", "Bearer wrong-secret-value"):
                output += self.send(method, path, body, authorization)[1].decode() + self.stderr
        output += self.audit_text()
        for secret in (TOKEN, "wrong-secret-value", APPROVAL_TOKEN, "Bearer", "Authorization"):
            self.assertNotIn(secret, output)


if __name__ == "__main__":
    unittest.main()
