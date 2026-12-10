import base64
import contextlib
import hashlib
import http.client
import io
import json
import os
import random
import socket
import sys
import threading
import time
import unittest
from unittest.mock import patch
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


COMPONENT_DIR = Path(__file__).resolve().parents[1] / "cloudflare-ingress"
sys.path.insert(0, str(COMPONENT_DIR))

import access_jwt  # noqa: E402
import bvt  # noqa: E402
import ingress  # noqa: E402


TEAM = "https://synthetic.cloudflareaccess.com"
AUD = "a" * 64
SNAPSHOT_PATH = "/api/v1/projects/demo/roadmap"
ISSUE_PATH = f"{SNAPSHOT_PATH}/issues/{bvt.SYNTHETIC_ISSUE}"


def _is_prime(n, rng):
    if any(n % p == 0 for p in (3, 5, 7, 11, 13, 17, 19, 23, 29, 31, 37)):
        return False
    d, r = n - 1, 0
    while d % 2 == 0:
        d, r = d // 2, r + 1
    for _ in range(8):
        x = pow(rng.randrange(2, n - 1), d, n)
        if x in (1, n - 1):
            continue
        for _ in range(r - 1):
            x = pow(x, 2, n)
            if x == n - 1:
                break
        else:
            return False
    return True


def generate_key():
    """A throwaway RSA key, so no private key is ever committed."""
    rng = random.SystemRandom()
    e = 65537
    primes = []
    while len(primes) < 2:
        candidate = rng.getrandbits(1024) | (3 << 1022) | 1
        if (candidate - 1) % e and _is_prime(candidate, rng):
            primes.append(candidate)
    p, q = primes
    return p * q, e, pow(e, -1, (p - 1) * (q - 1))


KEY = generate_key()
OTHER_KEY = generate_key()


def b64(data):
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def int_b64(value):
    return b64(value.to_bytes((value.bit_length() + 7) // 8, "big"))


def certs(key=KEY, kid="k1"):
    return json.dumps(
        {"keys": [{"kty": "RSA", "kid": kid, "n": int_b64(key[0]), "e": int_b64(key[1])}]}
    ).encode()


def token(key=KEY, header=None, **overrides):
    claims = {
        "iss": TEAM,
        "aud": [AUD],
        "exp": time.time() + 300,
        "iat": time.time(),
        "email": "Operator@example.com",
    }
    claims.update(overrides)
    claims = {name: value for name, value in claims.items() if value is not None}
    head = header or {"alg": "RS256", "kid": "k1"}
    signed = f"{b64(json.dumps(head).encode())}.{b64(json.dumps(claims).encode())}"
    size = (key[0].bit_length() + 7) // 8
    info = access_jwt._SHA256_PREFIX + hashlib.sha256(signed.encode()).digest()
    block = b"\x00\x01" + b"\xff" * (size - len(info) - 3) + b"\x00" + info
    signature = pow(int.from_bytes(block, "big"), key[2], key[0]).to_bytes(size, "big")
    return f"{signed}.{b64(signature)}"


def config_document(**overrides):
    document = {
        "enabled": True,
        "access": {"teamDomain": TEAM, "audience": AUD},
        "principals": {
            "operator@example.com": ["demo", "other"],
            "bvt-client.access": ["demo"],
        },
        "allowedOrigins": ["https://dash.example.com"],
        "requestsPerMinute": 600,
    }
    document.update(overrides)
    return document


class Upstream(BaseHTTPRequestHandler):
    def do_GET(self):
        self.server.requests.append((self.command, self.path, dict(self.headers)))
        time.sleep(self.server.delay)
        status, body = self.server.responses.get(
            self.path, (200, bvt.synthetic_responses().get(self.path.partition("?")[0], b"{}"))
        )
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Set-Cookie", "upstream=secret")
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass

    def do_POST(self):
        self.server.requests.append((self.command, self.path, {}))

    def log_message(self, _format, *_args):
        return


def serve(server):
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return thread


class IngressTestCase(unittest.TestCase):
    config_overrides = {}

    def setUp(self):
        self.upstream = ThreadingHTTPServer(("127.0.0.1", 0), Upstream)
        self.upstream.requests, self.upstream.responses, self.upstream.delay = [], {}, 0
        serve(self.upstream)
        self.addCleanup(self.upstream.server_close)
        self.addCleanup(self.upstream.shutdown)

        config = ingress.parse_config(
            config_document(upstreamPort=self.upstream.server_address[1], **self.config_overrides)
        )
        self.certs = certs()
        verifier = access_jwt.AccessVerifier(TEAM, AUD, fetch=lambda _team: self.certs)
        self.server = ingress.IngressServer(
            config, port=0, verifier=verifier, upstream_timeout=0.2, quiet=True
        )
        serve(self.server)
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def request(self, path, method="GET", jwt=True, headers=None, body=None):
        headers = dict(headers or {})
        if jwt:
            headers["Cf-Access-Jwt-Assertion"] = token() if jwt is True else jwt
        connection = http.client.HTTPConnection("127.0.0.1", self.server.server_address[1], timeout=3)
        try:
            connection.request(method, path, body=body, headers=headers)
            response = connection.getresponse()
            return response.status, response.headers, response.read()
        finally:
            connection.close()

    def assert_private(self, headers):
        self.assertEqual(headers["Cache-Control"], "private, no-store")
        self.assertEqual(headers["X-Content-Type-Options"], "nosniff")
        self.assertIsNone(headers["Set-Cookie"])


class RouteTests(IngressTestCase):
    def test_approved_routes_return_the_roadmap_contract(self):
        for path in (
            SNAPSHOT_PATH,
            f"{SNAPSHOT_PATH}?root=100",
            f"{SNAPSHOT_PATH}?limit=200",
            f"{SNAPSHOT_PATH}?limit=1&root=100",
            ISSUE_PATH,
        ):
            with self.subTest(path=path):
                status, headers, body = self.request(path)
                self.assertEqual(status, 200)
                self.assertEqual(json.loads(body)["version"], "roadmap.v1")
                self.assert_private(headers)
                self.assertEqual(self.upstream.requests[-1][:2], ("GET", path))

    def test_no_client_headers_reach_the_daemon(self):
        self.request(SNAPSHOT_PATH, headers={"Cookie": "CF_Authorization=x", "X-Forwarded-For": "a"})
        forwarded = {name.lower() for name in self.upstream.requests[0][2]}
        self.assertLessEqual(forwarded, {"host", "accept-encoding"})

    def test_unlisted_paths_and_queries_are_not_forwarded(self):
        for path in (
            "/",
            "/readyz",
            "/api/v1/projects",
            "/api/v1/sessions",
            "/api/v1/projects/demo",
            "/api/v1/projects/demo/dependency-graph",
            f"{SNAPSHOT_PATH}/",
            f"{SNAPSHOT_PATH}/issues",
            f"{SNAPSHOT_PATH}/issues/0",
            f"{SNAPSHOT_PATH}/issues/102/extra",
            f"{ISSUE_PATH}?limit=1",
            f"{SNAPSHOT_PATH}?",
            f"{SNAPSHOT_PATH}?debug=1",
            f"{SNAPSHOT_PATH}?limit=201",
            f"{SNAPSHOT_PATH}?limit=0",
            f"{SNAPSHOT_PATH}?root=01",
            f"{SNAPSHOT_PATH}?root=1&root=2",
            f"{SNAPSHOT_PATH}?root=1&",
            f"{SNAPSHOT_PATH}?root=%31",
            "/api/v1/projects/%64emo/roadmap",
            "/api/v1/projects/../roadmap",
            "/api/v1//projects/demo/roadmap",
            f"/{SNAPSHOT_PATH}",
            f"http://127.0.0.1{SNAPSHOT_PATH}",
            f"{SNAPSHOT_PATH}?root=" + "1" * 600,
        ):
            with self.subTest(path=path):
                status, headers, body = self.request(path)
                self.assertEqual(status, 404)
                self.assertEqual(json.loads(body), {"error": {"code": "not_found"}})
                self.assert_private(headers)
        self.assertEqual(self.upstream.requests, [])

    def test_no_method_can_mutate_execution(self):
        for method in ("HEAD", "POST", "PUT", "PATCH", "DELETE", "TRACE", "CONNECT", "PROPFIND"):
            with self.subTest(method=method):
                status, headers, body = self.request(SNAPSHOT_PATH, method=method)
                self.assertIn(status, (405, 501))
                self.assert_private(headers)
                self.assertNotIn(method.encode(), body)
        self.assertEqual(self.upstream.requests, [])

    def test_get_with_a_body_is_rejected(self):
        status, _, _ = self.request(SNAPSHOT_PATH, body=b"x")
        self.assertEqual(status, 400)
        self.assertEqual(self.upstream.requests, [])

    def test_health_needs_no_token_and_never_contacts_the_daemon(self):
        status, headers, body = self.request("/healthz", jwt=False)
        self.assertEqual((status, json.loads(body)), (200, {"status": "ok"}))
        self.assert_private(headers)
        self.assertEqual(self.upstream.requests, [])


class ProjectIdTests(IngressTestCase):
    # Mirrors validateProjectID in backend/internal/service/project.
    VALID = ("my.repo", "a", "9lives", "App_v2.1-final", "repo.", "x" * 255)
    INVALID = (".", "..", ".hidden", "-lead", "_lead", "a..b", "a...", "a%2eb", "a~b")
    config_overrides = {"principals": {"operator@example.com": list(VALID)}}

    def test_every_daemon_project_id_can_be_granted_and_served(self):
        for project in self.VALID:
            path = f"/api/v1/projects/{project}/roadmap"
            body = json.dumps({"version": "roadmap.v1", "projectId": project, "graph": {}})
            self.upstream.responses[path] = (200, body.encode())
            with self.subTest(project=project):
                self.assertEqual(self.request(path)[0], 200)
                self.assertEqual(self.upstream.requests[-1][1], path)

    def test_unsafe_ids_are_neither_configurable_nor_routable(self):
        for project in self.INVALID:
            with self.subTest(project=project):
                with self.assertRaises(ingress.ConfigError):
                    ingress.parse_config(config_document(principals={"a@example.com": [project]}))
                self.assertEqual(self.request(f"/api/v1/projects/{project}/roadmap")[0], 404)
        self.assertEqual(self.upstream.requests, [])


class AuthTests(IngressTestCase):
    def test_missing_or_invalid_tokens_are_unauthenticated(self):
        good = token()
        head, claims, signature = good.split(".")
        cases = {
            "missing": False,
            "garbage": "not-a-token",
            "non-ascii claims": f"{head}.\u00e9.{signature}",
            "wrong key": token(key=OTHER_KEY),
            "tampered claims": f"{head}.{token(email='intruder@example.com').split('.')[1]}.{signature}",
            "alg none": f"{b64(json.dumps({'alg': 'none', 'kid': 'k1'}).encode())}.{claims}.",
            "alg hs256": token(header={"alg": "HS256", "kid": "k1"}),
            "unknown kid": token(header={"alg": "RS256", "kid": "k2"}),
            "expired": token(exp=time.time() - 120),
            "no expiry": token(exp=None),
            "not yet valid": token(nbf=time.time() + 600),
            "wrong audience": token(aud=["b" * 64]),
            "wrong issuer": token(iss="https://other.cloudflareaccess.com"),
            "no identity": token(email=None),
            "oversized": good + "A" * 9000,
        }
        for name, value in cases.items():
            for path in (SNAPSHOT_PATH, "/api/v1/projects"):  # no route probing
                with self.subTest(case=name, path=path):
                    status, headers, body = self.request(path, jwt=value)
                    self.assertEqual(status, 401)
                    self.assertEqual(json.loads(body), {"error": {"code": "unauthenticated"}})
                    self.assert_private(headers)
        self.assertEqual(self.upstream.requests, [])

    def test_service_token_identity_is_its_common_name(self):
        service = token(email=None, common_name="bvt-client.access", sub="")
        self.assertEqual(self.request(SNAPSHOT_PATH, jwt=service)[0], 200)

    def test_projects_must_be_granted_to_the_identity(self):
        for path, jwt in (
            ("/api/v1/projects/secret/roadmap", token()),
            ("/api/v1/projects/other/roadmap", token(email=None, common_name="bvt-client.access")),
            (SNAPSHOT_PATH, token(email="stranger@example.com")),
        ):
            with self.subTest(path=path):
                status, _, body = self.request(path, jwt=jwt)
                self.assertEqual(status, 403)
                self.assertEqual(json.loads(body), {"error": {"code": "forbidden"}})
        self.assertEqual(self.upstream.requests, [])

    def test_unreachable_key_endpoint_fails_closed(self):
        def broken(_team):
            raise OSError("synthetic outage")

        self.server.verifier = access_jwt.AccessVerifier(TEAM, AUD, fetch=broken)
        status, _, body = self.request(SNAPSHOT_PATH)
        self.assertEqual(status, 503)
        self.assertEqual(json.loads(body), {"error": {"code": "auth_unavailable"}})
        self.assertEqual(self.upstream.requests, [])


class KeyCacheTests(unittest.TestCase):
    def setUp(self):
        self.now = time.time()
        self.fetches = 0
        self.document = certs()
        self.verifier = access_jwt.AccessVerifier(TEAM, AUD, fetch=self.fetch, clock=lambda: self.now)

    def fetch(self, _team):
        self.fetches += 1
        if self.document is None:
            raise OSError("synthetic outage")
        return self.document

    def valid(self, **kwargs):
        return self.verifier.identity(token(exp=self.now + 300, iat=self.now, **kwargs))

    def test_unknown_key_ids_cannot_drive_unbounded_fetches(self):
        self.assertEqual(self.valid(), "operator@example.com")
        for _ in range(5):
            with self.assertRaises(access_jwt.InvalidToken):
                self.valid(header={"alg": "RS256", "kid": "forged"})
        self.assertEqual(self.fetches, 1)

    def test_rotation_is_picked_up_after_the_retry_interval(self):
        self.valid()
        self.document = certs(OTHER_KEY, "k2")
        self.now += access_jwt.CERTS_RETRY_SECONDS
        self.assertTrue(self.valid(key=OTHER_KEY, header={"alg": "RS256", "kid": "k2"}))

    def test_last_good_keys_expire_during_a_long_outage(self):
        self.valid()
        self.document = None
        self.now += access_jwt.CERTS_TTL_SECONDS
        self.assertTrue(self.valid())
        self.now += access_jwt.CERTS_MAX_STALE_SECONDS
        with self.assertRaises(access_jwt.KeysUnavailable):
            self.valid()


class CorsTests(IngressTestCase):
    ORIGIN = "https://dash.example.com"

    def preflight(self, path=SNAPSHOT_PATH, **headers):
        sent = {"Origin": self.ORIGIN, "Access-Control-Request-Method": "GET", **headers}
        return self.request(path, method="OPTIONS", jwt=False, headers=sent)

    def test_listed_origin_gets_cors_headers(self):
        status, headers, _ = self.request(SNAPSHOT_PATH, headers={"Origin": self.ORIGIN})
        self.assertEqual(status, 200)
        self.assertEqual(headers["Access-Control-Allow-Origin"], self.ORIGIN)
        self.assertEqual(headers["Access-Control-Allow-Credentials"], "true")
        self.assertEqual(headers["Vary"], "Origin")

        status, headers, body = self.preflight()
        self.assertEqual((status, body), (204, b""))
        self.assertEqual(headers["Access-Control-Allow-Methods"], "GET")
        self.assert_private(headers)

    def test_same_origin_requests_carry_no_cors_headers(self):
        status, headers, _ = self.request(SNAPSHOT_PATH)
        self.assertEqual(status, 200)
        self.assertIsNone(headers["Access-Control-Allow-Origin"])

    def test_other_origins_and_preflights_are_refused(self):
        for origin in ("https://evil.example.com", "null", f"{self.ORIGIN}.evil.test", "*"):
            with self.subTest(origin=origin):
                status, headers, _ = self.request(SNAPSHOT_PATH, headers={"Origin": origin})
                self.assertEqual(status, 403)
                self.assertIsNone(headers["Access-Control-Allow-Origin"])
        for result in (
            self.preflight(**{"Access-Control-Request-Method": "POST"}),
            self.preflight(**{"Access-Control-Request-Headers": "authorization"}),
            self.preflight(path="/api/v1/projects"),
            self.request(SNAPSHOT_PATH, method="OPTIONS", jwt=False),
        ):
            self.assertEqual(result[0], 403)
        self.assertEqual(self.upstream.requests, [])


class UpstreamTests(IngressTestCase):
    def test_stale_and_unavailable_graphs_stay_visible_without_error_text(self):
        unavailable = (bvt.EXAMPLES / "snapshot-graph-unavailable.json").read_bytes()
        stale = json.loads((bvt.EXAMPLES / "snapshot-fan-in-out.json").read_bytes())
        stale["graph"].update(
            freshness="stale", staleReason="latest_scan_failed", lastScanError="open /home/x/secret"
        )
        for body, freshness in ((unavailable, "unavailable"), (json.dumps(stale).encode(), "stale")):
            with self.subTest(freshness=freshness):
                self.upstream.responses[SNAPSHOT_PATH] = (200, body)
                status, _, response = self.request(SNAPSHOT_PATH)
                self.assertEqual(status, 200)
                graph = json.loads(response)["graph"]
                self.assertEqual(graph["freshness"], freshness)
                self.assertNotIn(b"lastScanError", response)
                self.assertNotIn(b"/home/x", response)

    def test_upstream_failures_are_sanitized(self):
        secret = b'{"error":{"message":"token=secret at /home/x"}}'
        wrong_project = json.dumps({"version": "roadmap.v1", "projectId": "secret", "graph": {}})
        for upstream, expected in (
            ((404, secret), (404, "not_found")),
            ((500, secret), (502, "upstream_unavailable")),
            ((302, b""), (502, "upstream_unavailable")),
            ((200, b"<html>secret</html>"), (502, "upstream_unavailable")),
            ((200, secret), (502, "upstream_unavailable")),
            ((200, wrong_project.encode()), (502, "upstream_unavailable")),
            ((200, b" " * (ingress.MAX_RESPONSE_BYTES + 1)), (502, "upstream_unavailable")),
        ):
            with self.subTest(status=upstream[0], size=len(upstream[1])):
                self.upstream.responses[SNAPSHOT_PATH] = upstream
                status, headers, body = self.request(SNAPSHOT_PATH)
                self.assertEqual((status, json.loads(body)["error"]), (expected[0], {"code": expected[1]}))
                self.assertNotIn(b"secret", body)
                self.assert_private(headers)

    def test_upstream_timeout_is_bounded(self):
        self.upstream.delay = 0.5
        self.assertEqual(self.request(SNAPSHOT_PATH)[0], 502)


class RateLimitTests(IngressTestCase):
    config_overrides = {"requestsPerMinute": 2}

    def test_each_principal_is_limited(self):
        self.assertEqual([self.request(SNAPSHOT_PATH)[0] for _ in range(3)], [200, 200, 429])
        service = token(email=None, common_name="bvt-client.access")
        self.assertEqual(self.request(SNAPSHOT_PATH, jwt=service)[0], 200)

    def test_all_traffic_is_limited_before_authentication(self):
        statuses = [self.request("/healthz", jwt=False)[0] for _ in range(11)]
        self.assertEqual(statuses, [200] * 10 + [429])

    def test_connections_beyond_the_cap_are_dropped(self):
        idle = []
        self.addCleanup(lambda: [s.close() for s in idle])
        for _ in range(ingress.MAX_CONNECTIONS):
            idle.append(socket.create_connection(self.server.server_address, timeout=3))
        extra = socket.create_connection(self.server.server_address, timeout=3)
        idle.append(extra)
        self.assertEqual(extra.recv(1), b"")


class ConfigTests(unittest.TestCase):
    def test_default_is_closed(self):
        example = json.loads((COMPONENT_DIR / "ingress.example.json").read_text(encoding="utf-8"))
        self.assertIs(example["enabled"], False)
        with self.assertRaises(ingress.ConfigError):
            ingress.parse_config(example)
        self.assertEqual(ingress.main(["--config", str(COMPONENT_DIR / "missing.json")]), 1)

    def test_unsafe_documents_are_rejected(self):
        ingress.parse_config(config_document())
        for override in (
            {"enabled": "true"},
            {"host": "0.0.0.0"},
            {"principals": {}},
            {"principals": {"a@example.com": ["*"]}},
            {"principals": {"a@example.com": "demo"}},
            {"allowedOrigins": ["*"]},
            {"allowedOrigins": ["http://dash.example.com"]},
            {"access": {"teamDomain": "http://synthetic.cloudflareaccess.com", "audience": AUD}},
            {"access": {"teamDomain": TEAM, "audience": ""}},
            {"listenPort": 3311},
            {"listenPort": 3301},
            {"requestsPerMinute": 0},
        ):
            with self.subTest(override=override), self.assertRaises(ingress.ConfigError):
                ingress.parse_config(config_document(**override))


class BvtCredentialTests(unittest.TestCase):
    TRUSTED = "roadmap.example.com"

    def check(self, url, env):
        sent = []

        def fake_request(target, headers, method="GET"):
            sent.append(headers)
            return 401, {}, b""

        with patch.dict(os.environ, env, clear=True), patch.object(bvt, "request", fake_request):
            with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                code = bvt.main(["check", url])
        return code, sent

    def test_credentials_are_never_sent_to_an_unnamed_host(self):
        for secrets in (
            {"AO_BVT_ACCESS_TOKEN": "synthetic"},
            {"CF_ACCESS_CLIENT_ID": "synthetic", "CF_ACCESS_CLIENT_SECRET": "synthetic"},
        ):
            for url, named in (
                (f"https://{self.TRUSTED}", None),
                ("https://roadmap.example.co", self.TRUSTED),
                (f"https://{self.TRUSTED}.evil.test", self.TRUSTED),
                (f"https://{self.TRUSTED}@evil.test", self.TRUSTED),
                (f"https://evil.test\\@{self.TRUSTED}", self.TRUSTED),
                (f"http://{self.TRUSTED}", self.TRUSTED),
                ("http://127.0.0.1@evil.test", self.TRUSTED),
            ):
                env = dict(secrets, **({"AO_BVT_ACCESS_HOST": named} if named else {}))
                with self.subTest(url=url, named=named, kind=list(secrets)[0]):
                    self.assertEqual(self.check(url, env), (2, []))

    def test_named_host_and_loopback_receive_credentials(self):
        env = {"AO_BVT_ACCESS_TOKEN": "synthetic", "AO_BVT_ACCESS_HOST": self.TRUSTED}
        for url in (f"https://{self.TRUSTED}", "http://127.0.0.1:3312"):
            with self.subTest(url=url):
                _, sent = self.check(url, env)
                self.assertTrue(any("cf-access-token" in headers for headers in sent))

    def test_anonymous_checks_need_no_trusted_host(self):
        code, sent = self.check("https://anything.example.net", {})
        self.assertEqual((code, sent), (0, [{}, {}, {}]))

    def test_loopback_requests_ignore_proxy_settings(self):
        proxied = []

        class Proxy(BaseHTTPRequestHandler):
            def do_GET(self):
                proxied.append(self.path)
                self.send_error(502)

            def log_message(self, _format, *_args):
                return

        with ThreadingHTTPServer(("127.0.0.1", 0), Proxy) as server:
            serve(server)
            proxy = f"http://127.0.0.1:{server.server_address[1]}"
            with patch.dict(os.environ, {"http_proxy": proxy}, clear=True):
                bvt.request(f"{proxy}/direct", {})
            server.shutdown()
        # Reached directly (origin-form target), not as a proxy request.
        self.assertEqual(proxied, ["/direct"])


class BvtTests(IngressTestCase):
    def test_health_bvt_passes_against_synthetic_data(self):
        base = f"http://127.0.0.1:{self.server.server_address[1]}"
        auth = bvt.credentials({"AO_BVT_ACCESS_TOKEN": token()})
        results = bvt.run_checks(base, "demo", bvt.SYNTHETIC_ISSUE, auth)
        self.assertEqual([r for r in results if not r[1]], [])
        self.assertEqual(len(results), 10)
        self.assertEqual(len(bvt.run_checks(base, "demo", bvt.SYNTHETIC_ISSUE, {})), 3)


if __name__ == "__main__":
    unittest.main()
