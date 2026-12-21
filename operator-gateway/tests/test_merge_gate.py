import hashlib
import http.client
import io
import json
import sys
import tempfile
import threading
import time
import unittest
from contextlib import redirect_stderr
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(COMPONENT_DIR))

from gateway import GatewayServer  # noqa: E402
from merge_gate import MergeConfig, MergeGate  # noqa: E402

TOKEN = "t" * 43  # stand-in for a 256-bit urlsafe token
SHA = "a" * 40
URL = "https://github.com/owner/repo/pull/12"
PATH = "/api/v1/prs/12/merge"


class Upstream(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        self.calls = []
        self.status = 200
        self.truncate = False
        self.truncate_declared = 0
        self.post_delay = 0
        self.reply = b'{"ok":true,"prNumber":12,"method":"squash","state":"merged"}'
        super().__init__(("127.0.0.1", 0), UpstreamHandler)


class UpstreamHandler(BaseHTTPRequestHandler):
    def _reply(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length)
        self.server.calls.append((self.command, self.path, body, dict(self.headers)))
        if self.command == "POST" and self.server.post_delay:
            time.sleep(self.server.post_delay)
        data = self.server.reply if self.command == "POST" else b"{}"
        if self.server.truncate and self.command == "POST":
            self.send_response(200)
            self.send_header("Content-Length", str(self.server.truncate_declared or len(data) + 50))
            self.end_headers()
            self.wfile.write(data)
            self.close_connection = True
            return
        status = self.server.status if self.command == "POST" else 200
        self.send_response(status)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        try:
            self.wfile.write(data)
        except OSError:
            pass

    do_GET = do_POST = _reply

    def log_message(self, *_):
        return


class MergeGateTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        self.config_path = self.dir / "merge.json"
        self.write_config(enabled=True)
        self.upstream = Upstream()
        threading.Thread(target=self.upstream.serve_forever, daemon=True).start()
        self.new_gateway(
            upstream_timeout_seconds=0.1,
            merge_upstream_timeout_seconds=0.5,
        )

    def new_gateway(
        self, upstream_timeout_seconds=1, merge_upstream_timeout_seconds=60
    ):
        gate = MergeGate(MergeConfig(str(self.config_path)), str(self.dir / "state"))
        self.gateway = GatewayServer(
            ("127.0.0.1", 0),
            upstream_host="127.0.0.1",
            upstream_port=self.upstream.server_address[1],
            upstream_timeout_seconds=upstream_timeout_seconds,
            merge_upstream_timeout_seconds=merge_upstream_timeout_seconds,
            merge_gate=gate,
        )
        threading.Thread(target=self.gateway.serve_forever, daemon=True).start()

    def tearDown(self):
        for server in (self.gateway, self.upstream):
            server.shutdown()
            server.server_close()
        self.tmp.cleanup()

    def write_config(self, enabled=True, token=TOKEN):
        self.config_path.write_text(
            json.dumps(
                {"enabled": enabled, "tokenSha256": hashlib.sha256(token.encode()).hexdigest()}
            )
        )

    def post(self, path=PATH, body=None, token=TOKEN, raw=None):
        if raw is None:
            raw = json.dumps(body if body is not None else {"prUrl": URL, "expectedHeadSha": SHA}).encode()
        headers = {"Content-Type": "application/json"}
        if token is not None:
            headers["Authorization"] = f"Bearer {token}"
        conn = http.client.HTTPConnection("127.0.0.1", self.gateway.server_address[1], timeout=3)
        try:
            with redirect_stderr(io.StringIO()) as err:
                conn.request("POST", path, body=raw, headers=headers)
                response = conn.getresponse()
                data = response.read()
            self.stderr = err.getvalue()
            return response.status, data
        finally:
            conn.close()

    def merge_calls(self):
        return [c for c in self.upstream.calls if c[0] == "POST"]

    def audit_records(self):
        path = self.dir / "state" / "merge-audit.jsonl"
        return [json.loads(line) for line in path.read_text().splitlines()]

    def test_valid_request_forwards_one_merge_with_body_intact(self):
        raw = json.dumps({"prUrl": URL, "expectedHeadSha": SHA}).encode()
        status, _ = self.post(raw=raw)
        self.assertEqual(status, 200)
        calls = self.merge_calls()
        self.assertEqual(len(calls), 1)
        self.assertEqual((calls[0][1], calls[0][2]), (PATH, raw))
        self.assertNotIn("Authorization", calls[0][3])

    def test_merge_uses_longer_timeout_than_shared_upstream_timeout(self):
        self.upstream.post_delay = 0.3

        status, _ = self.post()

        self.assertEqual(status, 200)
        self.assertEqual(self.audit_records()[-1]["outcome"], "merged")

    def test_caller_timeout_still_audits_completed_merge(self):
        self.upstream.post_delay = 0.2
        raw = json.dumps({"prUrl": URL, "expectedHeadSha": SHA}).encode()
        connection = http.client.HTTPConnection(
            "127.0.0.1", self.gateway.server_address[1], timeout=0.05
        )
        try:
            with self.assertRaises(TimeoutError):
                connection.request(
                    "POST",
                    PATH,
                    body=raw,
                    headers={
                        "Content-Type": "application/json",
                        "Authorization": f"Bearer {TOKEN}",
                    },
                )
                connection.getresponse()
        finally:
            connection.close()

        deadline = time.monotonic() + 2
        records = self.audit_records()
        while not any(record.get("outcome") == "merged" for record in records):
            if time.monotonic() >= deadline:
                self.fail("gateway did not audit the completed merge after caller timeout")
            time.sleep(0.01)
            records = self.audit_records()
        merged = next(record for record in records if record.get("outcome") == "merged")
        self.assertEqual(merged["actualHeadSha"], SHA)

    def test_missing_or_wrong_token_is_rejected_without_upstream_call(self):
        for token in (None, "wrong", TOKEN + "x", ""):
            with self.subTest(token=token):
                status, body = self.post(token=token)
                self.assertEqual(status, 401)
                self.assertEqual(body, b'{"error": "unauthorized"}')
        self.assertEqual(self.merge_calls(), [])

    def test_other_post_routes_are_denied_even_with_valid_token(self):
        for path in (
            "/api/v1/prs/12/comments", "/api/v1/prs/12/resolve-comments",
            "/api/v1/prs/12/state", "/api/v1/prs/12/stack/merge",
            "/api/v1/sessions/s-1/dispatch", "/api/v1/prs/12/merge/", "/api/v1/prs/x/merge",
            "/api/v1/prs/012/merge",
        ):
            with self.subTest(path=path):
                self.assertEqual(self.post(path=path)[0], 501)
        self.assertEqual(self.upstream.calls, [])

    def test_malformed_bodies_are_rejected(self):
        bad = [
            {"prUrl": "http://github.com/owner/repo/pull/12", "expectedHeadSha": SHA},
            {"prUrl": "https://github.com/owner/repo/pull/12/files", "expectedHeadSha": SHA},
            {"prUrl": "https://github.com/owner/repo/pull/13", "expectedHeadSha": SHA},
            {"prUrl": URL},
            {"prUrl": URL, "expectedHeadSha": "abc123"},
            {"prUrl": URL, "expectedHeadSha": "g" * 40},
            {"prUrl": URL, "expectedHeadSha": SHA + "a"},
            {"prUrl": URL, "expectedHeadSha": SHA, "method": "rebase"},
            {"prUrl": URL, "expectedHeadSha": SHA, "allowNoChecks": True},
            {"prUrl": 1, "expectedHeadSha": SHA},
        ]
        for body in bad:
            with self.subTest(body=body):
                self.assertEqual(self.post(body=body)[0], 400)
        for raw in (b"not json", b"[]", b""):
            with self.subTest(raw=raw):
                self.assertEqual(self.post(raw=raw)[0], 400)
        self.assertEqual(self.merge_calls(), [])

    def test_head_mismatch_returns_409_and_is_not_recorded_as_merged(self):
        self.upstream.status = 409
        self.upstream.reply = b'{"error":{"code":"PR_HEAD_CHANGED"}}'
        status, body = self.post()
        self.assertEqual(status, 409)
        self.assertIn(b"PR_HEAD_CHANGED", body)
        self.assertEqual(self.audit_records()[-1]["outcome"], "head_mismatch")
        self.upstream.status = 200
        self.assertEqual(self.post()[0], 200)
        self.assertEqual(len(self.merge_calls()), 2)

    def test_truncated_upstream_response_is_audited_502_and_not_journaled(self):
        self.upstream.truncate = True
        status, _ = self.post()
        self.assertEqual(status, 502)
        record = self.audit_records()[-1]
        self.assertEqual((record["outcome"], record["status"]), ("upstream_error", 502))
        self.upstream.truncate = False
        self.assertEqual(self.post()[0], 409)  # in doubt: no second daemon call
        self.assertEqual(len(self.merge_calls()), 1)

    def test_unwritable_audit_fails_closed_before_any_merge(self):
        blocker = self.dir / "blocker"
        blocker.write_text("x")
        self.gateway.merge_gate.audit_path = blocker / "state" / "merge-audit.jsonl"
        self.assertEqual(self.post()[0], 503)
        self.assertEqual(self.merge_calls(), [])

    def test_lost_final_audit_write_is_not_re_merged_after_restart(self):
        gate = self.gateway.merge_gate
        real_audit = gate.audit

        def flaky(strict=False, **fields):
            if fields.get("outcome") == "merged":
                return False  # simulate failed persistence of the result
            return real_audit(strict=strict, **fields)

        gate.audit = flaky
        self.assertEqual(self.post()[0], 200)
        self.assertEqual(self.post()[0], 200)  # in-memory journal
        self.assertEqual(len(self.merge_calls()), 1)
        self.gateway.shutdown()
        self.gateway.server_close()
        self.new_gateway()
        status, body = self.post()
        self.assertEqual((status, json.loads(body)["error"]), (409, "outcome_unknown"))
        self.assertEqual(len(self.merge_calls()), 1)

    def test_truncated_response_declaring_more_than_the_cap_is_502(self):
        self.upstream.truncate = True
        self.upstream.truncate_declared = 9 * 1024 * 1024
        self.assertEqual(self.post()[0], 502)
        self.assertEqual(self.audit_records()[-1]["outcome"], "upstream_error")

    def test_retry_after_502_is_blocked_across_restart_until_resolved(self):
        self.upstream.truncate = True
        self.assertEqual(self.post()[0], 502)
        self.upstream.truncate = False
        for _ in range(2):
            status, body = self.post()
            self.assertEqual((status, json.loads(body)["error"]), (409, "outcome_unknown"))
            self.gateway.shutdown()
            self.gateway.server_close()
            self.new_gateway()
        self.assertEqual(len(self.merge_calls()), 1)
        gate = self.gateway.merge_gate
        gate.audit(strict=True, requestId="r", route="merge", prUrl=URL, outcome="resolved", status=None)
        self.assertEqual(self.post()[0], 200)  # live gate sees the resolution
        self.assertEqual(len(self.merge_calls()), 2)

    def test_resolve_clears_in_memory_in_doubt_without_restart(self):
        gate = self.gateway.merge_gate
        real_audit = gate.audit

        def flaky(strict=False, **fields):
            if fields.get("outcome") == "upstream_error":
                return False  # simulate failed persistence of the ambiguous outcome
            return real_audit(strict=strict, **fields)

        gate.audit = flaky
        self.upstream.truncate = True
        self.assertEqual(self.post()[0], 502)
        self.assertTrue(gate.in_doubt(URL))
        self.upstream.truncate = False
        status, body = self.post()
        self.assertEqual((status, json.loads(body)["error"]), (409, "outcome_unknown"))
        self.assertEqual(len(self.merge_calls()), 1)
        real_audit(strict=True, requestId="r", route="merge", prUrl=URL, outcome="resolved", status=None)
        self.assertFalse(gate.in_doubt(URL))
        self.assertEqual(self.post()[0], 200)
        self.assertEqual(len(self.merge_calls()), 2)

    def test_resolve_does_not_clear_subsequent_in_memory_doubt(self):
        gate = self.gateway.merge_gate
        gate.audit(strict=True, requestId="r1", route="merge", prUrl=URL, outcome="resolved", status=None)
        gate.mark_in_doubt(URL)
        self.assertTrue(gate.in_doubt(URL))
        gate.audit(strict=True, requestId="r2", route="merge", prUrl=URL, outcome="resolved", status=None)
        self.assertFalse(gate.in_doubt(URL))

    def test_load_journal_skips_non_object_json_records(self):
        gate = self.gateway.merge_gate
        gate.audit_path.parent.mkdir(parents=True, exist_ok=True)
        lines = [
            "[]",
            '"text"',
            "42",
            "null",
            "true",
            json.dumps({"outcome": "attempt", "requestId": [], "prUrl": URL}),
            json.dumps({"outcome": "attempt", "requestId": None, "prUrl": URL}),
            json.dumps({"outcome": "attempt", "requestId": "bad-url", "prUrl": []}),
            json.dumps({"outcome": "resolved", "prUrl": []}),
            json.dumps({"outcome": "refused", "requestId": {}, "prUrl": URL}),
            json.dumps({"outcome": [], "requestId": "a1", "prUrl": URL}),
            json.dumps({"outcome": "merged", "requestId": "bad-sha", "prUrl": URL, "expectedHeadSha": []}),
            json.dumps({"requestId": "a1", "route": "merge", "prUrl": URL, "outcome": "attempt", "status": None}),
        ]
        gate.audit_path.write_text("\n".join(lines) + "\n", encoding="utf-8")
        self.assertTrue(gate.in_doubt(URL))
        self.assertIsNone(gate.merged_head(URL))
        gate.audit(strict=True, requestId="r1", route="merge", prUrl=URL, outcome="resolved", status=None)
        self.assertFalse(gate.in_doubt(URL))

    def test_repeat_merge_returns_already_merged_without_second_effect(self):
        self.assertEqual(self.post()[0], 200)
        status, body = self.post()
        self.assertEqual(status, 200)
        self.assertTrue(json.loads(body)["alreadyMerged"])
        self.assertEqual(len(self.merge_calls()), 1)
        self.assertEqual(self.post(body={"prUrl": URL, "expectedHeadSha": "b" * 40})[0], 409)
        self.assertEqual(len(self.merge_calls()), 1)

    def test_already_merged_survives_gateway_restart(self):
        self.assertEqual(self.post()[0], 200)
        self.gateway.shutdown()
        self.gateway.server_close()
        self.new_gateway()
        self.assertTrue(json.loads(self.post()[1])["alreadyMerged"])
        self.assertEqual(len(self.merge_calls()), 1)

    def test_kill_switch_denies_merge_but_reads_still_work(self):
        self.write_config(enabled=False)
        self.assertEqual(self.post()[0], 403)
        self.assertEqual(self.merge_calls(), [])
        conn = http.client.HTTPConnection("127.0.0.1", self.gateway.server_address[1], timeout=3)
        conn.request("GET", "/healthz")
        self.assertEqual(conn.getresponse().status, 200)
        conn.close()
        self.write_config(enabled=True)
        self.assertEqual(self.post()[0], 200)

    def test_missing_config_fails_closed(self):
        self.config_path.unlink()
        self.assertEqual(self.post()[0], 403)
        self.assertEqual(self.merge_calls(), [])

    def test_rotation_invalidates_old_token_immediately(self):
        self.write_config(token="n" * 43)
        self.assertEqual(self.post()[0], 401)
        self.assertEqual(self.post(token="n" * 43)[0], 200)

    def test_audit_has_required_fields_and_never_the_token(self):
        self.post()
        self.post(token="wrong-secret-value")
        record = next(r for r in self.audit_records() if r["outcome"] == "merged")
        for field in ("ts", "tokenId", "prUrl", "expectedHeadSha", "actualHeadSha", "outcome", "status", "requestId"):
            self.assertIn(field, record)
        attempt = next(r for r in self.audit_records() if r["outcome"] == "attempt")
        self.assertIn("status", attempt)
        self.assertIsNone(attempt["status"])
        self.assertEqual(record["tokenId"], hashlib.sha256(TOKEN.encode()).hexdigest()[:12])
        text = (self.dir / "state" / "merge-audit.jsonl").read_text() + self.stderr
        for secret in (TOKEN, "wrong-secret-value", "Bearer", "Authorization"):
            self.assertNotIn(secret, text)


if __name__ == "__main__":
    unittest.main()
