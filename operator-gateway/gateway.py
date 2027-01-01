"""Loopback HTTP gateway for the operator's Tailscale front door.

Read-only except for bearer-authenticated write routes sharing one operator token
with independent per-route kill switches: PR merge (see merge_gate), DAG root
registration (see register_gate), session send (see send_gate), the other four
DAG owner writes (see dag_gate), scheduled-intake and issue creation (see
intake_gate), and the auto-merge switch and config (see auto_merge_gate). DAG,
intake and auto-merge writes go to the daemon's owner routes, which check the
same token again.
"""

from __future__ import annotations

import http.client
import json
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from auto_merge_gate import (
    AutoMergeGate,
    AutoMergeRoute,
    match_route as match_auto_merge_route,
    validate_body as validate_auto_merge_body,
)
from dag_gate import DagGate, DagRoute, match_route, validate_body as validate_dag_body
from intake_gate import (
    IntakeGate,
    IntakeRoute,
    match_route as match_intake_route,
    validate_body as validate_intake_body,
)
from merge_gate import (
    MAX_BODY_BYTES,
    MergeGate,
    bearer_matches,
    fingerprint,
    is_merge_path,
    validate_body,
    MERGE_PATH,
)
from policy import is_allowed
from register_gate import (
    MAX_BODY_BYTES as REGISTER_MAX_BODY_BYTES,
    REGISTER_PATH,
    RegisterGate,
    is_register_path,
    validate_body as validate_register_body,
)
from send_gate import (
    MAX_BODY_BYTES as SEND_MAX_BODY_BYTES,
    SEND_PATH,
    SendGate,
    is_send_path,
    message_digest,
    validate_body as validate_send_body,
)


LISTEN_HOST = "127.0.0.1"
LISTEN_PORT = 3311
UPSTREAM_HOST = "127.0.0.1"
UPSTREAM_PORT = 3301
UPSTREAM_TIMEOUT_SECONDS = 10
MERGE_UPSTREAM_TIMEOUT_SECONDS = 60
# Longer than the daemon's 60-second request limit, so its answer arrives first.
DAG_UPSTREAM_TIMEOUT_SECONDS = 70
MAX_RESPONSE_BYTES = 8 * 1024 * 1024


def _read_complete(response: http.client.HTTPResponse) -> bytes:
    """Read a capped body; a short read of a declared length is an error.

    ``read(amt)`` returns what arrived without raising when the peer closes
    early, so compare against Content-Length and raise IncompleteRead.
    """
    data = response.read(MAX_RESPONSE_BYTES + 1)
    if len(data) > MAX_RESPONSE_BYTES:
        return data  # over the cap; callers reject it
    declared = response.getheader("Content-Length")
    if declared is not None and declared.isdigit():
        expected = int(declared)
        if len(data) < expected:
            raise http.client.IncompleteRead(data, expected - len(data))
    return data


def _owner_path(path: str) -> str:
    """Map a gateway DAG route to the daemon's owner route for the same write."""
    return "/api/v1/owner" + path.removeprefix("/api/v1")


def _owner_authorization(headers) -> str:
    """Return the already verified token with the exact scheme the daemon expects."""
    return "Bearer " + headers["Authorization"].partition(" ")[2]


class GatewayHandler(BaseHTTPRequestHandler):
    """Forward approved GET routes and the approved write routes to the AO daemon."""

    def log_message(self, format, *args):  # noqa: A002
        # Request line and status only; headers (Authorization) are never logged.
        super().log_message(format, *args)

    def _send_json(self, status: int, payload: dict) -> None:
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def send_error(self, code, message=None, explain=None) -> None:
        """Answer in the daemon's JSON error shape, never the stdlib HTML page.

        The stdlib calls this too, for malformed requests and unsupported
        methods. Those messages can echo request text, so they are only logged.
        """
        status = HTTPStatus(code)
        self.log_error("code %d, message %s", status, message or status.phrase)
        self._send_error_json(status, status.name, status.phrase)

    def _send_error_json(self, status: HTTPStatus, code: str, message: str) -> None:
        body = json.dumps(
            {"error": status.name.lower(), "code": code, "message": message}
        ).encode("utf-8")
        self.send_response(status)
        self.send_header("Connection", "close")
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_POST(self) -> None:
        # Every POST other than merge, session send, the DAG owner writes, the
        # two intake writes, and the two auto-merge writes is unsupported.
        if self.raw_target != self.path:
            self.send_error(501)
            return
        if is_merge_path(self.path):
            self._merge()
            return
        if is_register_path(self.path):
            self._register_root()
            return
        if is_send_path(self.path):
            self._send_session_message()
            return
        dag = match_route("POST", self.path)
        if dag is not None:
            self._dag_write(*dag)
            return
        intake = match_intake_route(self.path)
        if intake is not None:
            route, match = intake
            self._owner_write(
                self.server.intake_gate, route, match, _owner_path(self.path), validate_intake_body
            )
            return
        auto_merge = match_auto_merge_route(self.path)
        if auto_merge is not None:
            # This gateway path already is the daemon's owner route.
            route, match = auto_merge
            self._owner_write(
                self.server.auto_merge_gate, route, match, self.path, validate_auto_merge_body
            )
            return
        self.send_error(501)

    def do_DELETE(self) -> None:
        # Removing a dependency root is the only DELETE.
        dag = match_route("DELETE", self.path) if self.raw_target == self.path else None
        if dag is None:
            self.send_error(501)
            return
        self._dag_write(*dag)

    def _owner_write(
        self,
        gate: IntakeGate | AutoMergeGate,
        route: IntakeRoute | AutoMergeRoute,
        match,
        upstream_path: str,
        validate,
    ) -> None:
        """Forward one validated, audited write to a daemon owner route."""
        audit = {"requestId": gate.new_request_id(), "route": route.action}
        audit.update({"projectId": value for value in match.groupdict().values()})
        enabled = gate.enabled(route.action)
        _, token_hash = self.server.merge_gate.config.load()
        if not enabled or not token_hash:
            gate.audit(**audit, outcome="disabled", status=403, tokenId=None)
            self._send_json(403, {"error": "forbidden"})
            return
        if not bearer_matches(self.headers.get("Authorization"), token_hash):
            gate.audit(**audit, outcome="unauthorized", status=401, tokenId=None)
            self._send_json(401, {"error": "unauthorized"})
            return
        audit["tokenId"] = fingerprint(token_hash)

        raw, reason = self._read_bounded_body(route.max_body)
        body = None
        if not reason:
            audit.update(route.audited_raw(raw))
            body, reason = validate(route, raw)
        if reason:
            gate.audit(**audit, outcome="rejected", reason=reason, status=400)
            self._send_json(400, {"error": "invalid_request", "reason": reason})
            return
        audit.update(route.audited(body))

        with gate.lock:
            try:
                # Durable attempt record first: no write runs unaudited.
                gate.audit(strict=True, **audit, outcome="attempt", status=None)
            except OSError:
                self._send_json(503, {"error": "audit_unavailable"})
                return
            conn = http.client.HTTPConnection(
                self.server.upstream_host,
                self.server.upstream_port,
                timeout=self.server.dag_upstream_timeout_seconds,
            )
            try:
                try:
                    conn.connect()
                except OSError:
                    # Nothing was sent, so nothing was written.
                    gate.audit(**audit, outcome="upstream_unavailable", status=502)
                    self._send_json(502, {"error": "upstream_unavailable"})
                    return
                try:
                    conn.request(
                        "POST",
                        upstream_path,
                        body=raw,
                        headers={
                            "Authorization": _owner_authorization(self.headers),
                            "Content-Type": "application/json",
                        },
                    )
                    response = conn.getresponse()
                    data = _read_complete(response)
                except (OSError, http.client.HTTPException):
                    data = None
            finally:
                conn.close()
            # 501 and 503 are refusals made before any write. Any other 5xx, a
            # dropped connection or a timeout may follow a completed write.
            if (
                data is None
                or len(data) > MAX_RESPONSE_BYTES
                or (response.status >= 500 and response.status not in (501, 503))
            ):
                gate.audit(**audit, outcome="outcome_unknown", status=502)
                self._try_send_json(502, {"error": "outcome_unknown"})
                return
            result = {}
            if response.status == route.done_status and route.result_fields:
                try:
                    parsed = json.loads(data.decode("utf-8"))
                except (UnicodeDecodeError, ValueError):
                    parsed = None
                if isinstance(parsed, dict):
                    result = {f"result{name.title()}": parsed.get(name) for name in route.result_fields}
            outcome = {route.done_status: "done", 404: "not_found", 409: "conflict"}.get(response.status, "refused")
            gate.audit(**audit, **result, outcome=outcome, status=response.status)
            try:
                self.send_response(response.status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Cache-Control", "no-store")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)
            except OSError:
                # Already audited; the caller stopped waiting.
                pass

    def _try_send_json(self, status: int, payload: dict) -> None:
        try:
            self._send_json(status, payload)
        except OSError:
            pass

    def _dag_write(self, route: DagRoute, match) -> None:
        gate: DagGate = self.server.dag_gate
        found = match.groupdict()
        audit = {
            "requestId": gate.new_request_id(),
            "route": route.action,
            "projectId": found["project"],
        }
        if "root" in found:
            audit["root"] = int(found["root"])
        if "operation" in found:
            audit["operationId"] = found["operation"]
        enabled = gate.config.enabled(route.action)
        _, token_hash = self.server.merge_gate.config.load()
        if not enabled or not token_hash:
            gate.audit(**audit, outcome="disabled", status=403, tokenId=None)
            self._send_json(403, {"error": "forbidden"})
            return
        if not bearer_matches(self.headers.get("Authorization"), token_hash):
            gate.audit(**audit, outcome="unauthorized", status=401, tokenId=None)
            self._send_json(401, {"error": "unauthorized"})
            return
        audit["tokenId"] = fingerprint(token_hash)

        raw, reason = self._read_dag_body(route)
        body = None
        if not reason and route.max_body:
            body, reason = validate_dag_body(route, raw, found["project"])
        if reason:
            gate.audit(**audit, outcome="rejected", reason=reason, status=400)
            self._send_json(400, {"error": "invalid_request", "reason": reason})
            return
        audit.update({name: body.get(name) for name in route.audited})

        with gate.lock:
            try:
                # Durable attempt record first: no write runs unaudited.
                gate.audit(strict=True, **audit, outcome="attempt", status=None)
            except OSError:
                self._send_json(503, {"error": "audit_unavailable"})
                return
            conn = http.client.HTTPConnection(
                self.server.upstream_host,
                self.server.upstream_port,
                timeout=self.server.dag_upstream_timeout_seconds,
            )
            try:
                headers = {"Authorization": _owner_authorization(self.headers)}
                if route.max_body:
                    headers["Content-Type"] = "application/json"
                conn.request(route.method, _owner_path(self.path), body=raw or None, headers=headers)
                response = conn.getresponse()
                data = _read_complete(response)
            except (OSError, http.client.HTTPException):
                data = None
            finally:
                conn.close()
            if data is None or len(data) > MAX_RESPONSE_BYTES:
                # Ambiguous outcome: the client must read back the graph or the
                # operation before retrying.
                gate.audit(**audit, outcome="upstream_error", status=502)
                self._send_json(502, {"error": "bad_gateway"})
                return
            outcome = {200: "done", 202: "accepted", 404: "not_found", 409: "conflict"}.get(
                response.status, "refused"
            )
            result = {}
            if route.action == "removeRoot" and response.status == 200:
                try:
                    parsed = json.loads(data.decode("utf-8"))
                except (UnicodeDecodeError, ValueError):
                    parsed = None
                if isinstance(parsed, dict):
                    result = {
                        "removed": parsed.get("removed"),
                        "remainingRoots": parsed.get("remainingRoots"),
                    }
                    if parsed.get("removed") is False:
                        outcome = "not_configured"
            gate.audit(**audit, **result, outcome=outcome, status=response.status)
            self.send_response(response.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            try:
                self.wfile.write(data)
            except OSError:
                # Already audited; the caller stopped waiting.
                pass

    def _read_dag_body(self, route: DagRoute) -> tuple[bytes, str]:
        """Return (body, "") or (b"", reason)."""
        return self._read_bounded_body(route.max_body)

    def _read_bounded_body(self, max_body: int) -> tuple[bytes, str]:
        """Return (body, "") or (b"", reason). max_body 0 allows no body."""
        if self.headers.get("Transfer-Encoding") is not None:
            return b"", "invalid_length"
        try:
            length = int(self.headers.get("Content-Length", "" if max_body else "0"))
        except ValueError:
            return b"", "invalid_length"
        if not 0 <= length <= max_body:
            return b"", "invalid_length"
        raw = self.rfile.read(length)
        return (raw, "") if len(raw) == length else (b"", "truncated_body")

    def _send_session_message(self) -> None:
        gate: SendGate = self.server.send_gate
        request_id = gate.new_request_id()
        session_id = SEND_PATH.fullmatch(self.path).group(1)
        audit = {
            "requestId": request_id,
            "route": "send",
            "sessionId": session_id,
            "userAuthored": None,
            "messageLength": None,
            "messageSha256": None,
        }
        enabled = gate.config.enabled()
        _, token_hash = self.server.merge_gate.config.load()
        if not enabled or not token_hash:
            gate.audit(**audit, outcome="disabled", status=403, tokenId=None)
            self._send_json(403, {"error": "forbidden"})
            return
        if not bearer_matches(self.headers.get("Authorization"), token_hash):
            gate.audit(**audit, outcome="unauthorized", status=401, tokenId=None)
            self._send_json(401, {"error": "unauthorized"})
            return
        audit["tokenId"] = fingerprint(token_hash)

        try:
            length = int(self.headers.get("Content-Length", ""))
        except ValueError:
            length = -1
        if length < 0 or length > SEND_MAX_BODY_BYTES:
            gate.audit(**audit, outcome="rejected", reason="invalid_length", status=400)
            self._send_json(400, {"error": "invalid_request", "reason": "invalid_length"})
            return
        raw = self.rfile.read(length)
        if len(raw) != length:
            gate.audit(**audit, outcome="rejected", reason="truncated_body", status=400)
            self._send_json(400, {"error": "invalid_request", "reason": "truncated_body"})
            return
        body, reason = validate_send_body(raw)
        if body is None:
            gate.audit(**audit, outcome="rejected", reason=reason, status=400)
            self._send_json(400, {"error": "invalid_request", "reason": reason})
            return
        message = body["message"]
        audit.update(
            userAuthored=body["userAuthored"],
            messageLength=len(message),
            messageSha256=message_digest(message),
        )

        with gate.lock:
            try:
                # Durable attempt record first: fail closed if it cannot be
                # persisted, so a send attempt never runs unaudited.
                gate.audit(strict=True, **audit, outcome="attempt", status=None)
            except OSError:
                self._send_json(503, {"error": "audit_unavailable"})
                return
            conn = http.client.HTTPConnection(
                self.server.upstream_host,
                self.server.upstream_port,
                timeout=self.server.upstream_timeout_seconds,
            )
            try:
                conn.request(
                    "POST",
                    self.path,
                    body=raw,
                    headers={
                        "Content-Type": "application/json",
                        "Content-Length": str(len(raw)),
                    },
                )
                response = conn.getresponse()
                data = _read_complete(response)
            except (OSError, http.client.HTTPException):
                gate.audit(**audit, outcome="upstream_error", status=502)
                self._send_json(502, {"error": "bad_gateway"})
                return
            finally:
                conn.close()
            if len(data) > MAX_RESPONSE_BYTES:
                gate.audit(**audit, outcome="upstream_error", status=502)
                self._send_json(502, {"error": "bad_gateway"})
                return
            if response.status == 200:
                outcome = "sent"
            elif response.status == 404:
                outcome = "not_found"
            else:
                outcome = "refused"
            gate.audit(**audit, outcome=outcome, status=response.status)
            self.send_response(response.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    def _register_root(self) -> None:
        gate: RegisterGate = self.server.register_gate
        request_id = gate.new_request_id()
        match = REGISTER_PATH.fullmatch(self.path)
        project_id, root_issue = match.group(1), int(match.group(2))
        audit = {
            "requestId": request_id,
            "route": "register_root",
            "projectId": project_id,
            "rootIssue": root_issue,
            "expectedManifestHash": None,
            "expectedPreviousApprovedManifestHash": None,
            "resultingApprovedManifestHash": None,
            "changed": None,
            "dryRun": None,
        }
        enabled = gate.config.enabled()
        _, token_hash = self.server.merge_gate.config.load()
        if not enabled or not token_hash:
            gate.audit(**audit, outcome="disabled", status=403, tokenId=None)
            self._send_json(403, {"error": "forbidden"})
            return
        if not bearer_matches(self.headers.get("Authorization"), token_hash):
            gate.audit(**audit, outcome="unauthorized", status=401, tokenId=None)
            self._send_json(401, {"error": "unauthorized"})
            return
        audit["tokenId"] = fingerprint(token_hash)

        try:
            length = int(self.headers.get("Content-Length", ""))
        except ValueError:
            length = -1
        if length < 0 or length > REGISTER_MAX_BODY_BYTES:
            gate.audit(**audit, outcome="rejected", reason="invalid_length", status=400)
            self._send_json(400, {"error": "invalid_request", "reason": "invalid_length"})
            return
        raw = self.rfile.read(length)
        if len(raw) != length:
            gate.audit(**audit, outcome="rejected", reason="truncated_body", status=400)
            self._send_json(400, {"error": "invalid_request", "reason": "truncated_body"})
            return
        body, reason = validate_register_body(raw)
        if body is None:
            gate.audit(**audit, outcome="rejected", reason=reason, status=400)
            self._send_json(400, {"error": "invalid_request", "reason": reason})
            return
        audit.update(
            expectedManifestHash=body["expectedManifestHash"],
            expectedPreviousApprovedManifestHash=body.get(
                "expectedPreviousApprovedManifestHash"
            ),
            dryRun=body.get("dryRun", False),
        )

        with gate.lock:
            try:
                # Durable attempt record first: fail closed if it cannot be
                # persisted, so a registration attempt never runs unaudited.
                gate.audit(strict=True, **audit, outcome="attempt", status=None)
            except OSError:
                self._send_json(503, {"error": "audit_unavailable"})
                return
            conn = http.client.HTTPConnection(
                self.server.upstream_host,
                self.server.upstream_port,
                timeout=self.server.upstream_timeout_seconds,
            )
            try:
                # The daemon's owner route checks the same operator token.
                conn.request(
                    "POST",
                    _owner_path(self.path),
                    body=raw,
                    headers={
                        "Authorization": _owner_authorization(self.headers),
                        "Content-Type": "application/json",
                        "Content-Length": str(len(raw)),
                    },
                )
                response = conn.getresponse()
                data = _read_complete(response)
            except (OSError, http.client.HTTPException):
                # Ambiguous outcome: client must read back approvedManifestHash
                # via the dependency-graph read route before retrying.
                gate.audit(**audit, outcome="upstream_error", status=502)
                self._send_json(502, {"error": "bad_gateway"})
                return
            finally:
                conn.close()
            if len(data) > MAX_RESPONSE_BYTES:
                gate.audit(**audit, outcome="upstream_error", status=502)
                self._send_json(502, {"error": "bad_gateway"})
                return
            if response.status == 200:
                try:
                    parsed = json.loads(data.decode("utf-8"))
                except (UnicodeDecodeError, ValueError):
                    parsed = {}
                if isinstance(parsed, dict):
                    changed = parsed.get("changed")
                    audit["resultingApprovedManifestHash"] = parsed.get(
                        "approvedManifestHash"
                    )
                    audit["changed"] = changed if isinstance(changed, bool) else None
                if audit["dryRun"]:
                    outcome = "dry_run"
                elif audit["changed"] is False:
                    outcome = "unchanged"
                else:
                    outcome = "registered"
            elif response.status == 409:
                outcome = "conflict"
            else:
                outcome = "refused"
            gate.audit(**audit, outcome=outcome, status=response.status)
            self.send_response(response.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    def _merge(self) -> None:
        gate: MergeGate = self.server.merge_gate
        request_id = gate.new_request_id()
        number = MERGE_PATH.fullmatch(self.path).group(1)
        audit = {"requestId": request_id, "route": "merge", "prNumber": int(number)}
        enabled, token_hash = gate.config.load()
        if not enabled:
            gate.audit(**audit, outcome="disabled", status=403, tokenId=None)
            self._send_json(403, {"error": "forbidden"})
            return
        if not bearer_matches(self.headers.get("Authorization"), token_hash):
            gate.audit(**audit, outcome="unauthorized", status=401, tokenId=None)
            self._send_json(401, {"error": "unauthorized"})
            return
        audit["tokenId"] = fingerprint(token_hash)

        try:
            length = int(self.headers.get("Content-Length", ""))
        except ValueError:
            length = -1
        if length < 0 or length > MAX_BODY_BYTES:
            gate.audit(**audit, outcome="rejected", reason="invalid_length", status=400)
            self._send_json(400, {"error": "invalid_request"})
            return
        raw = self.rfile.read(length)
        body, reason = validate_body(raw, number)
        if body is None:
            gate.audit(**audit, outcome="rejected", reason=reason, status=400)
            self._send_json(400, {"error": "invalid_request", "reason": reason})
            return
        pr_url, head = body["prUrl"], body["expectedHeadSha"].lower()
        audit.update(prUrl=pr_url, expectedHeadSha=head)

        with gate.lock:
            merged_head = gate.merged_head(pr_url)
            if merged_head is not None:
                if merged_head == head:
                    gate.audit(**audit, actualHeadSha=head, outcome="already_merged", status=200)
                    self._send_json(
                        200,
                        {"ok": True, "alreadyMerged": True, "prNumber": int(number), "state": "merged"},
                    )
                else:
                    gate.audit(**audit, actualHeadSha=merged_head, outcome="head_mismatch", status=409)
                    self._send_json(409, {"error": "head_mismatch"})
                return
            if gate.in_doubt(pr_url):
                # A previous attempt has no recorded outcome (e.g. crash or
                # lost audit write): the PR may already be merged.
                gate.audit(**audit, actualHeadSha=None, outcome="outcome_unknown", status=409)
                self._send_json(409, {"error": "outcome_unknown"})
                return
            try:
                # Durable attempt record first: fail closed if it cannot be
                # persisted, so a merge never happens unaudited.
                gate.audit(strict=True, **audit, outcome="attempt", status=None)
            except OSError:
                self._send_json(503, {"error": "audit_unavailable"})
                return
            conn = http.client.HTTPConnection(
                self.server.upstream_host,
                self.server.upstream_port,
                timeout=self.server.merge_upstream_timeout_seconds,
            )
            try:
                conn.request(
                    "POST",
                    self.path,
                    body=raw,
                    headers={"Content-Type": "application/json", "Content-Length": str(len(raw))},
                )
                response = conn.getresponse()
                data = _read_complete(response)
            except (OSError, http.client.HTTPException):
                # Outcome unknown: the client must read back PR state before retrying.
                if not gate.audit(**audit, actualHeadSha=None, outcome="upstream_error", status=502):
                    gate.mark_in_doubt(pr_url)
                self._send_json(502, {"error": "bad_gateway"})
                return
            finally:
                conn.close()
            if len(data) > MAX_RESPONSE_BYTES:
                if not gate.audit(**audit, actualHeadSha=None, outcome="upstream_error", status=502):
                    gate.mark_in_doubt(pr_url)
                self._send_json(502, {"error": "bad_gateway"})
                return
            if response.status == 200:
                gate.record_merged(pr_url, head)
                outcome, actual = "merged", head
            else:
                outcome = "head_mismatch" if response.status == 409 and b"PR_HEAD_CHANGED" in data else "refused"
                actual = None
            gate.audit(**audit, actualHeadSha=actual, outcome=outcome, status=response.status)
            self.send_response(response.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            try:
                self.wfile.write(data)
            except OSError:
                # The daemon outcome is already audited. The caller may have
                # timed out while this slower route was still in flight.
                pass

    def parse_request(self) -> bool:
        # BaseHTTPRequestHandler rewrites a request target beginning with "//"
        # to a single leading slash. Retain the original so that normalization
        # cannot turn an ambiguous request into an allowlisted path.
        raw_line = self.raw_requestline.decode("iso-8859-1").rstrip("\r\n")
        request_parts = raw_line.split()
        self.raw_target = request_parts[1] if len(request_parts) >= 2 else None
        return super().parse_request()

    def do_GET(self) -> None:
        if self.raw_target != self.path or not is_allowed("GET", self.path):
            self.send_error(403)
            return

        conn = http.client.HTTPConnection(
            self.server.upstream_host,
            self.server.upstream_port,
            timeout=self.server.upstream_timeout_seconds,
        )
        try:
            conn.request("GET", self.path)
            response = conn.getresponse()
            body = _read_complete(response)
        except TimeoutError:
            self._send_error_json(
                HTTPStatus.BAD_GATEWAY, "UPSTREAM_TIMEOUT", "The AO daemon did not respond in time"
            )
            return
        except (OSError, http.client.HTTPException):
            self._send_error_json(
                HTTPStatus.BAD_GATEWAY,
                "UPSTREAM_UNAVAILABLE",
                "The AO daemon could not be reached or did not complete its response",
            )
            return
        finally:
            conn.close()
        if len(body) > MAX_RESPONSE_BYTES:
            self._send_error_json(
                HTTPStatus.BAD_GATEWAY,
                "UPSTREAM_RESPONSE_TOO_LARGE",
                "The AO daemon response exceeded the gateway size limit",
            )
            return
        # Outside the try: a client that hangs up mid-response is not an
        # upstream failure and must not get a second response.
        self.send_response(response.status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class GatewayServer(ThreadingHTTPServer):
    """Threaded server with fixed production defaults and test injection points."""

    def __init__(
        self,
        server_address: tuple[str, int] = (LISTEN_HOST, LISTEN_PORT),
        *,
        upstream_host: str = UPSTREAM_HOST,
        upstream_port: int = UPSTREAM_PORT,
        upstream_timeout_seconds: float = UPSTREAM_TIMEOUT_SECONDS,
        merge_upstream_timeout_seconds: float = MERGE_UPSTREAM_TIMEOUT_SECONDS,
        dag_upstream_timeout_seconds: float = DAG_UPSTREAM_TIMEOUT_SECONDS,
        merge_gate: MergeGate | None = None,
        register_gate: RegisterGate | None = None,
        send_gate: SendGate | None = None,
        dag_gate: DagGate | None = None,
        intake_gate: IntakeGate | None = None,
        auto_merge_gate: AutoMergeGate | None = None,
    ) -> None:
        self.merge_gate = merge_gate or MergeGate()
        self.register_gate = register_gate or RegisterGate()
        self.send_gate = send_gate or SendGate()
        self.dag_gate = dag_gate or DagGate()
        self.intake_gate = intake_gate or IntakeGate()
        self.auto_merge_gate = auto_merge_gate or AutoMergeGate()
        self.upstream_host = upstream_host
        self.upstream_port = upstream_port
        self.upstream_timeout_seconds = upstream_timeout_seconds
        self.merge_upstream_timeout_seconds = merge_upstream_timeout_seconds
        self.dag_upstream_timeout_seconds = dag_upstream_timeout_seconds
        super().__init__(server_address, GatewayHandler)


def main() -> None:
    with GatewayServer() as server:
        server.serve_forever()


if __name__ == "__main__":
    main()
