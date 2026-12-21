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
from send_gate import SendConfig, SendGate  # noqa: E402

SHARED_TOKEN = "s" * 43
SHA = "c" * 40
HASH_A = "a" * 64
SESSION_ID = "agent-orchestrator-110"
PATH = f"/api/v1/sessions/{SESSION_ID}/send"
MERGE_PATH = "/api/v1/prs/12/merge"
MERGE_URL = "https://github.com/owner/repo/pull/12"
REGISTER_PATH = "/api/v1/projects/path-of-reasoning/dependency-graph/roots/737/register"


class Upstream(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        self.calls = []
        self.status = 200
        self.truncate = False
        self.reply = json.dumps(
            {
                "ok": True,
                "sessionId": SESSION_ID,
                "message": "Please address the P2 review comment.",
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
        elif self.path == REGISTER_PATH:
            data, status = b'{"changed":true,"approvedManifestHash":"' + HASH_A.encode() + b'"}', 200
        else:
            data, status = self.server.reply, self.server.status
        if self.server.truncate and self.command == "POST":
            self.send_response(200)
            self.send_header("Content-Length", str(len(data) + 50))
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


class SendGateTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        self.merge_config_path = self.dir / "merge.json"
        self.register_config_path = self.dir / "register.json"
        self.send_config_path = self.dir / "send.json"
        self.write_merge_config(enabled=True, token=SHARED_TOKEN)
        self.write_register_config(enabled=True)
        self.write_send_config(enabled=True)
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
        send_gate = SendGate(
            SendConfig(str(self.send_config_path)), str(self.dir / "state")
        )
        self.gateway = GatewayServer(
            ("127.0.0.1", 0),
            upstream_host="127.0.0.1",
            upstream_port=self.upstream.server_address[1],
            upstream_timeout_seconds=1,
            merge_gate=merge_gate,
            register_gate=register_gate,
            send_gate=send_gate,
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

    def write_send_config(self, enabled=True):
        self.send_config_path.write_text(json.dumps({"enabled": enabled}))

    def post(self, path=PATH, body=None, token=SHARED_TOKEN, raw=None):
        if raw is None:
            payload = (
                body
                if body is not None
                else {
                    "message": "Please address the P2 review comment.",
                    "userAuthored": True,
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

    def send_calls(self):
        return [c for c in self.upstream.calls if c[1] == PATH]

    def audit_records(self):
        path = self.dir / "state" / "send-audit.jsonl"
        return [json.loads(line) for line in path.read_text().splitlines()]

    def test_happy_path_forwards_exact_path_and_body_without_auth_header(self):
        payload = {
            "message": "Please address the P2 review comment.",
            "userAuthored": True,
        }
        status, data = self.post(body=payload)
        self.assertEqual(status, 200)
        parsed = json.loads(data)
        self.assertTrue(parsed["ok"])
        self.assertEqual(parsed["sessionId"], SESSION_ID)
        self.assertEqual(len(self.send_calls()), 1)
        method, forwarded_path, forwarded_body, forwarded_headers = self.send_calls()[0]
        self.assertEqual(method, "POST")
        self.assertEqual(forwarded_path, PATH)
        self.assertEqual(json.loads(forwarded_body), payload)
        self.assertNotIn("Authorization", forwarded_headers)
        self.assertNotIn("authorization", forwarded_headers)
        self.assertEqual(self.audit_records()[-1]["outcome"], "sent")

    def test_user_authored_false_is_accepted(self):
        payload = {"message": "wake up", "userAuthored": False}
        status, _ = self.post(body=payload)
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(self.send_calls()[0][2]), payload)
        self.assertFalse(self.audit_records()[-1]["userAuthored"])

    def test_auth_rejects_missing_and_wrong_tokens(self):
        self.assertEqual(self.post(token=None)[0], 401)
        self.assertEqual(self.post(token="wrong" * 9)[0], 401)
        self.assertEqual(self.send_calls(), [])

    def test_kill_switch_off_missing_or_malformed_returns_403(self):
        self.write_send_config(enabled=False)
        self.assertEqual(self.post()[0], 403)
        self.send_config_path.unlink()
        self.assertEqual(self.post()[0], 403)
        self.send_config_path.write_text("{bad json")
        self.assertEqual(self.post()[0], 403)
        self.assertEqual(self.send_calls(), [])

        # Missing merge.json (shared token hash unavailable) also fails closed.
        self.write_send_config(enabled=True)
        self.merge_config_path.unlink()
        self.assertEqual(self.post()[0], 403)
        self.assertEqual(self.send_calls(), [])

    def test_kill_switches_are_independent_across_all_three_write_routes(self):
        self.write_send_config(enabled=False)
        self.assertEqual(self.post()[0], 403)
        self.assertEqual(
            self.post(
                path=MERGE_PATH,
                body={"prUrl": MERGE_URL, "expectedHeadSha": SHA},
            )[0],
            200,
        )
        self.assertEqual(
            self.post(
                path=REGISTER_PATH,
                body={"expectedManifestHash": HASH_A},
            )[0],
            200,
        )

        # Disabling merge and register still allows send as long as merge.json has tokenSha256.
        self.write_send_config(enabled=True)
        self.write_register_config(enabled=False)
        self.write_merge_config(enabled=False, token=SHARED_TOKEN)
        self.assertEqual(self.post()[0], 200)

    def test_rotation_invalidates_old_token_immediately(self):
        new_token = "n" * 43
        self.write_merge_config(enabled=True, token=new_token)
        self.assertEqual(self.post(token=SHARED_TOKEN)[0], 401)
        self.assertEqual(self.post(token=new_token)[0], 200)

    def test_strict_validation_rejects_invalid_bodies(self):
        bad_raws = [
            b"not json",
            b"[]",
            b"{}",
            json.dumps({"message": "hi"}).encode(),
            json.dumps({"userAuthored": True}).encode(),
            json.dumps({"message": "", "userAuthored": True}).encode(),
            json.dumps({"message": "x" * 4097, "userAuthored": True}).encode(),
            json.dumps({"message": "\u00e9" * 2049, "userAuthored": True}).encode(),
            json.dumps({"message": 123, "userAuthored": True}).encode(),
            json.dumps({"message": "hi", "userAuthored": "true"}).encode(),
            json.dumps({"message": "hi", "userAuthored": 1}).encode(),
            json.dumps(
                {
                    "message": "hi",
                    "userAuthored": True,
                    "attachment": {"name": "a.png", "data": "AAAA"},
                }
            ).encode(),
            json.dumps(
                {
                    "message": "hi",
                    "userAuthored": True,
                    "senderSessionId": "other-session",
                }
            ).encode(),
            json.dumps(
                {"message": "hi", "userAuthored": True, "extra": "nope"}
            ).encode(),
            b'{"message":"a","message":"b","userAuthored":true}',
            b'{"message":"hi","userAuthored":true,"padding":"' + b"x" * (33 * 1024) + b'"}',
        ]
        for raw in bad_raws:
            with self.subTest(raw=raw[:80]):
                self.assertEqual(self.post(raw=raw)[0], 400)
        self.assertEqual(self.send_calls(), [])

    def test_max_length_message_is_accepted(self):
        payload = {"message": "x" * 4096, "userAuthored": True}
        status, _ = self.post(body=payload)
        self.assertEqual(status, 200)
        self.assertEqual(self.audit_records()[-1]["messageLength"], 4096)

    def test_invalid_session_ids_and_other_post_routes_return_501(self):
        for bad_path in (
            "/api/v1/sessions//send",
            "/api/v1/sessions/bad.id/send",
            "/api/v1/sessions/bad%2Fid/send",
            "/api/v1/sessions/../send",
            f"/api/v1/sessions/{'a' * 129}/send",
            f"//{PATH.lstrip('/')}",
            f"{PATH}?userAuthored=true",
            f"/api/v1/sessions/{SESSION_ID}/conversation/messages",
            f"/api/v1/sessions/{SESSION_ID}/kill",
            f"/api/v1/sessions/{SESSION_ID}/restore",
            "/api/v1/prs/12/comments",
        ):
            with self.subTest(path=bad_path):
                self.assertEqual(self.post(path=bad_path)[0], 501)
        self.assertEqual(self.send_calls(), [])

    def test_nonexistent_session_404_is_passed_through_and_audited(self):
        self.upstream.status = 404
        self.upstream.reply = (
            b'{"error":{"code":"SESSION_NOT_FOUND","message":"Unknown session"}}'
        )
        status, data = self.post()
        self.assertEqual(status, 404)
        self.assertEqual(data, self.upstream.reply)
        self.assertEqual(self.audit_records()[-1]["outcome"], "not_found")
        self.assertEqual(self.audit_records()[-1]["status"], 404)

    def test_audit_records_hash_and_length_never_token_or_message_body(self):
        secret_msg = "SUPER_SECRET_REVIEW_BODY_DO_NOT_LOG"
        self.post(body={"message": secret_msg, "userAuthored": True})
        self.post(token="wrong-secret-value")
        record = next(r for r in self.audit_records() if r["outcome"] == "sent")
        for field in (
            "ts",
            "requestId",
            "route",
            "tokenId",
            "sessionId",
            "userAuthored",
            "messageLength",
            "messageSha256",
            "outcome",
            "status",
        ):
            self.assertIn(field, record)
        self.assertEqual(record["route"], "send")
        self.assertEqual(record["sessionId"], SESSION_ID)
        self.assertEqual(record["messageLength"], len(secret_msg))
        self.assertEqual(
            record["messageSha256"], hashlib.sha256(secret_msg.encode()).hexdigest()
        )
        self.assertEqual(
            record["tokenId"], hashlib.sha256(SHARED_TOKEN.encode()).hexdigest()[:12]
        )
        text = (self.dir / "state" / "send-audit.jsonl").read_text() + self.stderr
        for secret in (
            SHARED_TOKEN,
            "wrong-secret-value",
            secret_msg,
            "Bearer",
            "Authorization",
        ):
            self.assertNotIn(secret, text)

    def test_unwritable_audit_fails_closed_before_upstream_call(self):
        blocker = self.dir / "blocker"
        blocker.write_text("x")
        self.gateway.send_gate.audit_path = blocker / "state" / "send-audit.jsonl"
        self.assertEqual(self.post()[0], 503)
        self.assertEqual(self.send_calls(), [])

    def test_truncated_and_oversized_upstream_responses_are_audited_502(self):
        self.upstream.truncate = True
        self.assertEqual(self.post()[0], 502)
        self.assertEqual(self.audit_records()[-1]["outcome"], "upstream_error")

        self.upstream.truncate = False
        self.upstream.reply = b"x" * (MAX_RESPONSE_BYTES + 1)
        self.assertEqual(self.post()[0], 502)
        self.assertEqual(self.audit_records()[-1]["outcome"], "upstream_error")


if __name__ == "__main__":
    unittest.main()
