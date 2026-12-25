import hashlib
import http.client
import io
import json
import sys
import tempfile
import threading
import unittest
from contextlib import redirect_stderr
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))

from gateway import GatewayServer, MAX_RESPONSE_BYTES  # noqa: E402
from merge_gate import MergeConfig, MergeGate  # noqa: E402
from register_gate import RegisterConfig, RegisterGate  # noqa: E402

SHARED_TOKEN = "s" * 43
HASH_A = "a" * 64
HASH_B = "b" * 64
SHA = "c" * 40
PROJECT = "path-of-reasoning"
ROOT = 737
PATH = f"/api/v1/projects/{PROJECT}/dependency-graph/roots/{ROOT}/register"
OWNER_PATH = PATH.replace("/api/v1/", "/api/v1/owner/", 1)
MERGE_PATH = "/api/v1/prs/12/merge"
MERGE_URL = "https://github.com/owner/repo/pull/12"


class Upstream(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        self.calls = []
        self.status = 200
        self.truncate = False
        self.truncate_declared = 0
        self.reply = json.dumps(
            {
                "projectId": PROJECT,
                "repository": "yuworker/path-of-reasoning",
                "root": ROOT,
                "previousApprovedManifestHash": HASH_A,
                "approvedManifestHash": HASH_B,
                "changed": True,
                "dryRun": False,
                "nodes": 5,
                "edges": 4,
                "rescanTriggered": True,
            }
        ).encode()
        super().__init__(("127.0.0.1", 0), UpstreamHandler)


class UpstreamHandler(BaseHTTPRequestHandler):
    def _reply(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length)
        self.server.calls.append((self.command, self.path, body, dict(self.headers)))
        if self.command == "GET":
            data, status = b"{}", 200
        elif self.path == MERGE_PATH:
            data, status = b'{"ok":true,"prNumber":12,"state":"merged"}', 200
        else:
            data, status = self.server.reply, self.server.status
        if self.server.truncate and self.command == "POST":
            self.send_response(200)
            self.send_header(
                "Content-Length", str(self.server.truncate_declared or len(data) + 50)
            )
            self.end_headers()
            self.wfile.write(data)
            self.close_connection = True
            return
        self.send_response(status)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_POST = _reply

    def log_message(self, *_):
        return


class RegisterGateTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        self.merge_config_path = self.dir / "merge.json"
        self.register_config_path = self.dir / "register.json"
        self.write_merge_config(enabled=True, token=SHARED_TOKEN)
        self.write_register_config(enabled=True)
        self.upstream = Upstream()
        threading.Thread(target=self.upstream.serve_forever, daemon=True).start()
        self.new_gateway()

    def new_gateway(self):
        merge_gate = MergeGate(
            MergeConfig(str(self.merge_config_path)), str(self.dir / "state")
        )
        register_gate = RegisterGate(
            RegisterConfig(str(self.register_config_path)), str(self.dir / "state")
        )
        self.gateway = GatewayServer(
            ("127.0.0.1", 0),
            upstream_host="127.0.0.1",
            upstream_port=self.upstream.server_address[1],
            upstream_timeout_seconds=1,
            merge_gate=merge_gate,
            register_gate=register_gate,
        )
        threading.Thread(target=self.gateway.serve_forever, daemon=True).start()

    def tearDown(self):
        for server in (self.gateway, self.upstream):
            server.shutdown()
            server.server_close()
        self.tmp.cleanup()

    def write_merge_config(self, enabled=True, token=SHARED_TOKEN):
        self.merge_config_path.write_text(
            json.dumps(
                {
                    "enabled": enabled,
                    "tokenSha256": hashlib.sha256(token.encode()).hexdigest(),
                }
            )
        )

    def write_register_config(self, enabled=True):
        self.register_config_path.write_text(json.dumps({"enabled": enabled}))

    def post(self, path=PATH, body=None, token=SHARED_TOKEN, raw=None):
        if raw is None:
            payload = (
                body
                if body is not None
                else {
                    "expectedManifestHash": HASH_B,
                    "expectedPreviousApprovedManifestHash": HASH_A,
                }
            )
            raw = json.dumps(payload).encode()
        headers = {"Content-Type": "application/json"}
        if token is not None:
            headers["Authorization"] = f"Bearer {token}"
        conn = http.client.HTTPConnection(
            "127.0.0.1", self.gateway.server_address[1], timeout=3
        )
        try:
            with redirect_stderr(io.StringIO()) as err:
                conn.request("POST", path, body=raw, headers=headers)
                response = conn.getresponse()
                data = response.read()
            self.stderr = err.getvalue()
            return response.status, data
        finally:
            conn.close()

    def register_calls(self):
        return [c for c in self.upstream.calls if c[1] == OWNER_PATH]

    def audit_records(self):
        path = self.dir / "state" / "register-audit.jsonl"
        return [json.loads(line) for line in path.read_text().splitlines()]

    def test_valid_request_reaches_the_owner_route_with_the_operator_token(self):
        payload = {
            "expectedManifestHash": HASH_B,
            "expectedPreviousApprovedManifestHash": HASH_A,
        }
        status, data = self.post(body=payload)
        self.assertEqual(status, 200)
        parsed = json.loads(data)
        self.assertTrue(parsed["changed"])
        self.assertEqual(parsed["approvedManifestHash"], HASH_B)
        self.assertEqual(len(self.register_calls()), 1)
        _, _, forwarded_body, forwarded_headers = self.register_calls()[0]
        self.assertEqual(json.loads(forwarded_body), payload)
        self.assertEqual(forwarded_headers["Authorization"], f"Bearer {SHARED_TOKEN}")
        self.assertEqual(len(self.upstream.calls), 1)
        self.assertEqual(self.audit_records()[-1]["outcome"], "registered")

    def test_idempotent_noop_and_dry_run_outcomes_are_audited(self):
        self.upstream.reply = json.dumps(
            {
                "projectId": PROJECT,
                "root": ROOT,
                "previousApprovedManifestHash": HASH_B,
                "approvedManifestHash": HASH_B,
                "changed": False,
                "dryRun": False,
                "nodes": 5,
                "edges": 4,
                "rescanTriggered": False,
            }
        ).encode()
        status, _ = self.post(
            body={
                "expectedManifestHash": HASH_B,
                "expectedPreviousApprovedManifestHash": HASH_B,
            }
        )
        self.assertEqual(status, 200)
        self.assertEqual(self.audit_records()[-1]["outcome"], "unchanged")

        self.upstream.reply = json.dumps(
            {
                "projectId": PROJECT,
                "root": ROOT,
                "previousApprovedManifestHash": HASH_A,
                "approvedManifestHash": HASH_B,
                "changed": True,
                "dryRun": True,
                "nodes": 5,
                "edges": 4,
                "rescanTriggered": False,
            }
        ).encode()
        status, _ = self.post(
            body={
                "expectedManifestHash": HASH_B,
                "expectedPreviousApprovedManifestHash": HASH_A,
                "dryRun": True,
            }
        )
        self.assertEqual(status, 200)
        self.assertEqual(self.audit_records()[-1]["outcome"], "dry_run")
        self.assertTrue(self.audit_records()[-1]["dryRun"])

    def test_first_registration_accepts_null_or_absent_previous_hash(self):
        for body in (
            {"expectedManifestHash": HASH_A},
            {
                "expectedManifestHash": HASH_A,
                "expectedPreviousApprovedManifestHash": None,
            },
        ):
            with self.subTest(body=body):
                status, _ = self.post(body=body)
                self.assertEqual(status, 200)

    def test_shared_operator_token_works_on_both_routes_and_rejects_bad_tokens(self):
        # Missing/wrong token rejected on register route.
        self.assertEqual(self.post(token=None)[0], 401)
        self.assertEqual(self.post(token="wrong" * 9)[0], 401)
        self.assertEqual(self.register_calls(), [])

        # Shared token accepted on both register and merge routes.
        self.assertEqual(self.post(token=SHARED_TOKEN)[0], 200)
        merge_body = {"prUrl": MERGE_URL, "expectedHeadSha": SHA}
        status, _ = self.post(path=MERGE_PATH, body=merge_body, token=SHARED_TOKEN)
        self.assertEqual(status, 200)

        # Missing merge.json (no shared token hash) fails closed on register.
        self.merge_config_path.unlink()
        self.assertEqual(self.post(token=SHARED_TOKEN)[0], 403)
        self.assertEqual(len(self.register_calls()), 1)

    def test_project_id_matches_daemon_contract(self):
        for project_id in ("foo.bar", "a.b.c", "foo.", "p", "agent-orchestrator_1.2"):
            path = f"/api/v1/projects/{project_id}/dependency-graph/roots/{ROOT}/register"
            with self.subTest(valid_project=project_id):
                status, _ = self.post(path=path)
                self.assertEqual(status, 200)
                self.assertEqual(
                    self.upstream.calls[-1][1], path.replace("/api/v1/", "/api/v1/owner/", 1)
                )

        calls_before = len(self.upstream.calls)
        for project_id in (".", "..", ".foo", "foo..bar", "foo..", "_foo", "-foo", "foo%2ebar"):
            path = f"/api/v1/projects/{project_id}/dependency-graph/roots/{ROOT}/register"
            with self.subTest(invalid_project=project_id):
                status, _ = self.post(path=path)
                self.assertEqual(status, 501)
        self.assertEqual(len(self.upstream.calls), calls_before)

    def test_other_post_routes_and_ambiguous_paths_are_denied(self):
        for bad_path in (
            f"/api/v1/projects/{PROJECT}/dependency-graph/preview",
            f"/api/v1/projects/{PROJECT}/dependency-graph/manifest-approval/preview",
            OWNER_PATH,
            f"/api/v1/projects/{PROJECT}/config",
            "/api/v1/prs/12/comments",
            "/api/v1/sessions/s-1/conversation/messages",
            f"//api/v1/projects/{PROJECT}/dependency-graph/roots/{ROOT}/register",
            f"{PATH}?dryRun=true",
            f"/api/v1/projects/{PROJECT}/dependency-graph/roots/0{ROOT}/register",
            f"/api/v1/projects/{PROJECT}/dependency-graph/roots/0/register",
        ):
            with self.subTest(path=bad_path):
                self.assertEqual(self.post(path=bad_path)[0], 501)
        self.assertEqual(self.register_calls(), [])

    def test_strict_schema_rejects_manifest_assignee_dispatch_and_malformed_bodies(self):
        bad_raws = [
            b"not json",
            b"[]",
            b"{}",
            json.dumps(
                {"expectedManifestHash": HASH_B, "manifest": "schema: ao-dag/v1"}
            ).encode(),
            json.dumps(
                {"expectedManifestHash": HASH_B, "releaseAssignee": "bob"}
            ).encode(),
            json.dumps({"expectedManifestHash": HASH_B, "nodes": {}}).encode(),
            json.dumps({"expectedManifestHash": HASH_B, "dispatch": True}).encode(),
            json.dumps({"expectedManifestHash": "short"}).encode(),
            json.dumps({"expectedManifestHash": HASH_B.upper()}).encode(),
            json.dumps(
                {
                    "expectedManifestHash": HASH_B,
                    "expectedPreviousApprovedManifestHash": "",
                }
            ).encode(),
            json.dumps({"expectedManifestHash": HASH_B, "dryRun": "true"}).encode(),
            json.dumps({"expectedManifestHash": HASH_B, "dryRun": 1}).encode(),
            (
                '{"expectedManifestHash":"'
                + HASH_A
                + '","expectedManifestHash":"'
                + HASH_B
                + '"}'
            ).encode(),
            json.dumps(
                {"expectedManifestHash": HASH_B, "padding": "x" * 5000}
            ).encode(),
        ]
        for raw in bad_raws:
            with self.subTest(raw=raw[:80]):
                self.assertEqual(self.post(raw=raw)[0], 400)
        self.assertEqual(self.register_calls(), [])

    def test_upstream_409_conflict_is_passed_through_and_audited(self):
        self.upstream.status = 409
        self.upstream.reply = (
            b'{"error":{"code":"DEPENDENCY_MANIFEST_STALE","message":"hash mismatch"}}'
        )
        status, data = self.post()
        self.assertEqual(status, 409)
        self.assertEqual(data, self.upstream.reply)
        self.assertEqual(self.audit_records()[-1]["outcome"], "conflict")

    def test_kill_switches_are_independent_for_register_merge_and_reads(self):
        # Disabling register denies only register; reads and merge still work.
        self.write_register_config(enabled=False)
        self.assertEqual(self.post()[0], 403)
        self.assertEqual(self.register_calls(), [])

        conn = http.client.HTTPConnection(
            "127.0.0.1", self.gateway.server_address[1], timeout=3
        )
        conn.request("GET", "/healthz")
        self.assertEqual(conn.getresponse().status, 200)
        conn.close()

        merge_body = {"prUrl": MERGE_URL, "expectedHeadSha": SHA}
        self.assertEqual(
            self.post(path=MERGE_PATH, body=merge_body, token=SHARED_TOKEN)[0], 200
        )

        # Disabling merge denies only merge; register still works with shared token.
        self.write_register_config(enabled=True)
        self.write_merge_config(enabled=False, token=SHARED_TOKEN)
        self.assertEqual(
            self.post(path=MERGE_PATH, body=merge_body, token=SHARED_TOKEN)[0], 403
        )
        self.assertEqual(self.post(token=SHARED_TOKEN)[0], 200)

    def test_missing_config_fails_closed(self):
        self.register_config_path.unlink()
        self.assertEqual(self.post()[0], 403)
        self.assertEqual(self.register_calls(), [])

    def test_rotation_invalidates_old_token_immediately(self):
        new_token = "n" * 43
        self.write_merge_config(enabled=True, token=new_token)
        self.assertEqual(self.post(token=SHARED_TOKEN)[0], 401)
        self.assertEqual(self.post(token=new_token)[0], 200)

    def test_unwritable_audit_fails_closed_before_upstream_call(self):
        blocker = self.dir / "blocker"
        blocker.write_text("x")
        self.gateway.register_gate.audit_path = blocker / "state" / "register-audit.jsonl"
        self.assertEqual(self.post()[0], 503)
        self.assertEqual(self.register_calls(), [])

    def test_truncated_and_oversized_upstream_responses_are_audited_502(self):
        self.upstream.truncate = True
        self.assertEqual(self.post()[0], 502)
        self.assertEqual(self.audit_records()[-1]["outcome"], "upstream_error")

        self.upstream.truncate = False
        self.upstream.reply = b"x" * (MAX_RESPONSE_BYTES + 1)
        self.assertEqual(self.post()[0], 502)
        self.assertEqual(self.audit_records()[-1]["outcome"], "upstream_error")

    def test_audit_contains_required_fields_and_never_the_token(self):
        self.post()
        self.post(token="wrong-secret-value")
        record = next(r for r in self.audit_records() if r["outcome"] == "registered")
        for field in (
            "ts",
            "tokenId",
            "projectId",
            "rootIssue",
            "expectedManifestHash",
            "expectedPreviousApprovedManifestHash",
            "resultingApprovedManifestHash",
            "changed",
            "dryRun",
            "outcome",
            "status",
            "requestId",
        ):
            self.assertIn(field, record)
        self.assertEqual(
            record["tokenId"], hashlib.sha256(SHARED_TOKEN.encode()).hexdigest()[:12]
        )
        text = (self.dir / "state" / "register-audit.jsonl").read_text() + self.stderr
        for secret in (SHARED_TOKEN, "wrong-secret-value", "Bearer", "Authorization"):
            self.assertNotIn(secret, text)


if __name__ == "__main__":
    unittest.main()
