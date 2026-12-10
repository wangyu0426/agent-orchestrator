"""Default-closed, read-only roadmap listener for a Cloudflare Tunnel.

Separate from the Tailscale operator gateway: see README.md in this directory.
"""

from __future__ import annotations

import argparse
import http.client
import json
import re
import sys
import threading
import time
from dataclasses import dataclass
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from access_jwt import AccessVerifier, InvalidToken, KeysUnavailable

LOOPBACK = "127.0.0.1"
DEFAULT_PORT = 3312
DEFAULT_UPSTREAM_PORT = 3301
UPSTREAM_TIMEOUT_SECONDS = 10
CLIENT_TIMEOUT_SECONDS = 10
MAX_RESPONSE_BYTES = 4 * 1024 * 1024
MAX_TARGET_BYTES = 512  # fits a project ID as long as a directory name
MAX_CONNECTIONS = 16
# All callers arrive from the tunnel on loopback, so the pre-auth bucket is
# global and sized well above any one principal's allowance.
GLOBAL_RATE_FACTOR = 5
ROADMAP_VERSION = "roadmap.v1"
TOKEN_HEADER = "Cf-Access-Jwt-Assertion"

# The daemon's project ID contract (service/project validateProjectID): starts
# alphanumeric, then letters, digits, ".", "_" or "-", never "..".
_PROJECT_ID = r"[A-Za-z0-9](?:\.?[A-Za-z0-9_-])*\.?"
_ROUTE = re.compile(rf"/api/v1/projects/({_PROJECT_ID})/roadmap(/issues/[1-9][0-9]{{0,8}})?\Z")
_QUERY_PARAM = re.compile(r"(root|limit)=([1-9][0-9]{0,8})\Z")
_ORIGIN = re.compile(r"https://[a-z0-9.-]+(:[0-9]{1,5})?\Z")
_TEAM_DOMAIN = re.compile(r"https://[a-z0-9-]+\.cloudflareaccess\.com\Z")


class ConfigError(ValueError):
    pass


@dataclass(frozen=True)
class Config:
    team_domain: str
    audience: str
    principals: dict[str, frozenset[str]]
    allowed_origins: frozenset[str] = frozenset()
    listen_port: int = DEFAULT_PORT
    upstream_port: int = DEFAULT_UPSTREAM_PORT
    requests_per_minute: int = 60


def parse_config(raw: object) -> Config:
    """Validate a config document; anything unexpected keeps the listener closed."""
    allowed = {
        "enabled", "access", "principals", "allowedOrigins",
        "listenPort", "upstreamPort", "requestsPerMinute",
    }
    if not isinstance(raw, dict) or not set(raw) <= allowed:
        raise ConfigError("config must be an object with only documented fields")
    if raw.get("enabled") is not True:
        raise ConfigError('ingress is disabled; set "enabled": true to opt in')

    access = raw.get("access")
    if not isinstance(access, dict) or set(access) != {"teamDomain", "audience"}:
        raise ConfigError("access needs exactly teamDomain and audience")
    team, audience = access["teamDomain"], access["audience"]
    if not isinstance(team, str) or _TEAM_DOMAIN.match(team) is None:
        raise ConfigError("teamDomain must be https://<team>.cloudflareaccess.com")
    if not isinstance(audience, str) or re.fullmatch(r"[0-9a-f]{64}", audience) is None:
        raise ConfigError("audience must be the application's 64-character AUD tag")

    principals = raw.get("principals")
    if not isinstance(principals, dict) or not principals:
        raise ConfigError("principals must map at least one identity to project IDs")
    grants = {}
    for identity, projects in principals.items():
        if not isinstance(projects, list) or not all(
            isinstance(p, str) and re.fullmatch(_PROJECT_ID, p) for p in projects
        ):
            raise ConfigError("each principal needs a list of explicit project IDs")
        grants[identity.lower()] = frozenset(projects)

    origins = raw.get("allowedOrigins", [])
    if not isinstance(origins, list) or not all(
        isinstance(o, str) and _ORIGIN.match(o) for o in origins
    ):
        raise ConfigError("allowedOrigins must list exact https origins")

    numbers = {}
    for key, field, default, low, high in (
        ("listenPort", "listen_port", DEFAULT_PORT, 1024, 65535),
        ("upstreamPort", "upstream_port", DEFAULT_UPSTREAM_PORT, 1024, 65535),
        ("requestsPerMinute", "requests_per_minute", 60, 1, 600),
    ):
        value = raw.get(key, default)
        if type(value) is not int or not low <= value <= high:
            raise ConfigError(f"{key} must be an integer from {low} to {high}")
        numbers[field] = value
    # 3311 is the tailnet gateway, which has no per-request authentication.
    if numbers["listen_port"] in (3311, numbers["upstream_port"]):
        raise ConfigError("listenPort collides with the operator gateway or upstream")
    return Config(team, audience, grants, frozenset(origins), **numbers)


class RateLimiter:
    """Token bucket per key. Keys are configured principals or one fixed label."""

    def __init__(self, per_minute: int, clock=time.monotonic) -> None:
        self.capacity = float(per_minute)
        self.clock = clock
        self.lock = threading.Lock()
        self.buckets: dict[str, tuple[float, float]] = {}

    def allow(self, key: str) -> bool:
        with self.lock:
            now = self.clock()
            tokens, since = self.buckets.get(key, (self.capacity, now))
            tokens = min(self.capacity, tokens + (now - since) * self.capacity / 60)
            allowed = tokens >= 1
            self.buckets[key] = (tokens - 1 if allowed else tokens, now)
            return allowed


class UpstreamError(Exception):
    def __init__(self, status: int, code: str) -> None:
        super().__init__(code)
        self.status, self.code = status, code


class IngressHandler(BaseHTTPRequestHandler):
    server_version = "ao-ingress"
    sys_version = ""
    timeout = CLIENT_TIMEOUT_SECONDS

    def parse_request(self) -> bool:
        # The stdlib collapses a leading "//"; keep the original to reject it.
        parts = self.raw_requestline.decode("iso-8859-1").split()
        self.raw_target = parts[1] if len(parts) >= 2 else None
        self.cors_origin = None
        return super().parse_request()

    def reply(self, status: int, payload: dict | None, headers: dict[str, str] | None = None) -> None:
        body = b"" if payload is None else json.dumps(payload, separators=(",", ":")).encode("utf-8")
        self.send_response(status)
        if payload is not None:
            self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "private, no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Content-Security-Policy", "default-src 'none'")
        self.send_header("Vary", "Origin")
        if getattr(self, "cors_origin", None):
            self.send_header("Access-Control-Allow-Origin", self.cors_origin)
            self.send_header("Access-Control-Allow-Credentials", "true")
        for name, value in (headers or {}).items():
            self.send_header(name, value)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def fail(self, status: int, code: str, headers: dict[str, str] | None = None) -> None:
        self.reply(status, {"error": {"code": code}}, headers)

    def send_error(self, code, message=None, explain=None) -> None:
        # Stdlib-generated errors must not echo request text or send HTML.
        self.close_connection = True
        self.fail(int(code), "bad_request")

    def log_message(self, _format, *_args) -> None:
        return

    def log_request(self, code="-", size="-") -> None:
        # Status only: no targets, identities, or headers.
        if not self.server.quiet:
            print(f"ingress status={int(code)}", file=sys.stderr, flush=True)

    def _admit(self) -> bool:
        """Checks shared by GET and OPTIONS, before any authentication."""
        if not self.server.global_limiter.allow("*"):
            self.fail(429, "rate_limited", {"Retry-After": "60"})
            return False
        if self.raw_target != self.path or len(self.path) > MAX_TARGET_BYTES:
            self.fail(404, "not_found")
            return False
        if self.headers.get("Transfer-Encoding") or self.headers.get("Content-Length", "0") != "0":
            self.fail(400, "bad_request")
            return False
        origins = self.headers.get_all("Origin") or []
        if origins:
            # Same-origin GETs carry no Origin, so any Origin must be listed.
            if len(origins) != 1 or origins[0] not in self.server.config.allowed_origins:
                self.fail(403, "forbidden_origin")
                return False
            self.cors_origin = origins[0]
        return True

    def _route(self) -> tuple[str, str] | None:
        """Return (project, upstream target) for an approved path and query."""
        path, separator, query = self.path.partition("?")
        match = _ROUTE.match(path)
        if match is None:
            return None
        if separator:
            if match.group(2):  # issue detail takes no query
                return None
            seen = {}
            for part in query.split("&"):
                param = _QUERY_PARAM.match(part)
                if param is None or param.group(1) in seen:
                    return None
                seen[param.group(1)] = int(param.group(2))
            if seen.get("limit", 1) > 200:
                return None
        return match.group(1), self.path

    def do_OPTIONS(self) -> None:
        if not self._admit():
            return
        if (
            self.cors_origin is None
            or self._route() is None
            or self.headers.get("Access-Control-Request-Method") != "GET"
            or self.headers.get("Access-Control-Request-Headers")
        ):
            self.fail(403, "forbidden")
            return
        self.reply(204, None, {"Access-Control-Allow-Methods": "GET", "Access-Control-Max-Age": "600"})

    def _method_not_allowed(self) -> None:
        self.close_connection = True
        self.fail(405, "method_not_allowed", {"Allow": "GET, OPTIONS"})

    do_HEAD = do_POST = do_PUT = do_PATCH = do_DELETE = do_TRACE = _method_not_allowed

    def do_GET(self) -> None:
        if not self._admit():
            return
        if self.path == "/healthz":  # process liveness only; no daemon contact
            self.reply(200, {"status": "ok"})
            return

        tokens = self.headers.get_all(TOKEN_HEADER) or []
        try:
            if len(tokens) != 1:
                raise InvalidToken("one token required")
            identity = self.server.verifier.identity(tokens[0])
        except InvalidToken:
            self.fail(401, "unauthenticated")
            return
        except KeysUnavailable:
            self.fail(503, "auth_unavailable")
            return

        route = self._route()
        if route is None:
            self.fail(404, "not_found")
            return
        project, target = route
        # Same answer for ungranted and nonexistent projects.
        if project not in self.server.config.principals.get(identity, ()):
            self.fail(403, "forbidden")
            return
        if not self.server.limiter.allow(identity):
            self.fail(429, "rate_limited", {"Retry-After": "60"})
            return
        try:
            self.reply(200, self._read_upstream(project, target))
        except UpstreamError as exc:
            self.fail(exc.status, exc.code)

    def _read_upstream(self, project: str, target: str) -> dict:
        # No client header (token, cookie, forwarding hint) reaches the daemon.
        conn = http.client.HTTPConnection(
            LOOPBACK, self.server.config.upstream_port, timeout=self.server.upstream_timeout
        )
        try:
            conn.request("GET", target)
            response = conn.getresponse()
            status = response.status
            body = response.read(MAX_RESPONSE_BYTES + 1) if status == 200 else b""
        except (OSError, http.client.HTTPException) as exc:
            raise UpstreamError(502, "upstream_unavailable") from exc
        finally:
            conn.close()
        if status == 404:
            raise UpstreamError(404, "not_found")
        if status != 200 or len(body) > MAX_RESPONSE_BYTES:
            raise UpstreamError(502, "upstream_unavailable")
        try:
            payload = json.loads(body)
            if payload["version"] != ROADMAP_VERSION or payload["projectId"] != project:
                raise UpstreamError(502, "upstream_unavailable")
            # Free-form daemon error text; staleReason already gives a stable code.
            payload["graph"].pop("lastScanError", None)
        except (ValueError, KeyError, TypeError, AttributeError, RecursionError) as exc:
            raise UpstreamError(502, "upstream_unavailable") from exc
        return payload


class IngressServer(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(
        self,
        config: Config,
        *,
        port: int | None = None,
        verifier: AccessVerifier | None = None,
        upstream_timeout: float = UPSTREAM_TIMEOUT_SECONDS,
        quiet: bool = False,
    ) -> None:
        self.config = config
        self.verifier = verifier or AccessVerifier(config.team_domain, config.audience)
        self.limiter = RateLimiter(config.requests_per_minute)
        self.global_limiter = RateLimiter(config.requests_per_minute * GLOBAL_RATE_FACTOR)
        self.upstream_timeout = upstream_timeout
        self.quiet = quiet
        self.slots = threading.BoundedSemaphore(MAX_CONNECTIONS)
        super().__init__((LOOPBACK, config.listen_port if port is None else port), IngressHandler)

    def process_request(self, request, client_address) -> None:
        if not self.slots.acquire(blocking=False):
            self.shutdown_request(request)
            return
        try:
            super().process_request(request, client_address)
        except Exception:
            self.slots.release()
            raise

    def process_request_thread(self, request, client_address) -> None:
        try:
            super().process_request_thread(request, client_address)
        finally:
            self.slots.release()


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        config = parse_config(json.loads(args.config.read_text(encoding="utf-8")))
    except (OSError, ValueError) as exc:
        print(f"ao-ingress: not starting: {exc}", file=sys.stderr)
        return 1
    with IngressServer(config) as server:
        server.serve_forever()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
