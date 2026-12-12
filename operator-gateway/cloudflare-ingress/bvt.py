"""Health BVT for the Cloudflare ingress, and a synthetic daemon to run it against.

  bvt.py synthetic-upstream [--port 3399]
  bvt.py check URL [--project demo] [--issue N]

Credentials for the authenticated checks come only from the environment:
AO_BVT_ACCESS_TOKEN, or CF_ACCESS_CLIENT_ID with CF_ACCESS_CLIENT_SECRET.
They are sent only to http://127.0.0.1 or to the https hostname named in
AO_BVT_ACCESS_HOST.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

EXAMPLES = Path(__file__).resolve().parents[2] / "contracts/roadmap/examples"
SYNTHETIC_ISSUE = 102  # the issue in issue-multiple-attempts.json


def synthetic_responses() -> dict[str, bytes]:
    snapshot = (EXAMPLES / "snapshot-fan-in-out.json").read_bytes()
    detail = (EXAMPLES / "issue-multiple-attempts.json").read_bytes()
    number = json.loads(detail)["issue"]["number"]
    return {
        "/api/v1/projects/demo/roadmap": snapshot,
        f"/api/v1/projects/demo/roadmap/issues/{number}": detail,
    }


class SyntheticUpstream(BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        body = synthetic_responses().get(self.path.partition("?")[0])
        self.send_response(200 if body else 404)
        self.send_header("Content-Length", str(len(body or b"")))
        self.end_headers()
        self.wfile.write(body or b"")


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        return None


def request(url: str, headers: dict[str, str], method: str = "GET"):
    handlers = [_NoRedirect]
    if url.startswith("http:"):  # loopback only; a proxy would see the token
        handlers.append(urllib.request.ProxyHandler({}))
    opener = urllib.request.build_opener(*handlers)
    try:
        headers = {"User-Agent": "ao-ingress-bvt", **headers}
        with opener.open(urllib.request.Request(url, headers=headers, method=method), timeout=15) as r:
            return r.status, r.headers, r.read()
    except urllib.error.HTTPError as err:
        with err:
            return err.code, err.headers, err.read()


def credentials(env: dict[str, str]) -> dict[str, str]:
    if token := env.get("AO_BVT_ACCESS_TOKEN"):
        # The edge reads cf-access-token; the loopback listener reads the assertion.
        return {"cf-access-token": token, "Cf-Access-Jwt-Assertion": token}
    client, secret = env.get("CF_ACCESS_CLIENT_ID"), env.get("CF_ACCESS_CLIENT_SECRET")
    if client and secret:
        return {"CF-Access-Client-Id": client, "CF-Access-Client-Secret": secret}
    return {}


def target_error(target: str, auth: dict[str, str], trusted_host: str) -> str | None:
    """Explain why this target must not be checked, if it must not."""
    url = urllib.parse.urlsplit(target)
    # Reject forms that URL parsers can disagree about.
    if "@" in url.netloc or "\\" in url.netloc:
        return "the URL must not contain user information or backslashes"
    if url.scheme == "http" and url.hostname == "127.0.0.1":
        return None
    if url.scheme != "https" or not url.hostname:
        return "use https (or http://127.0.0.1)"
    if auth and url.hostname != trusted_host.strip().lower():
        return (
            "refusing to send credentials: set AO_BVT_ACCESS_HOST to your Access "
            "hostname, or unset the credentials for anonymous checks"
        )
    return None


def run_checks(base: str, project: str, issue: int, auth: dict[str, str]) -> list[tuple[str, bool, int]]:
    roadmap = f"{base}/api/v1/projects/{project}/roadmap"
    results = []

    # Anonymous: Access answers 302/401/403 at the edge, the listener 401.
    for name, url, method, expected in (
        ("anonymous roadmap is refused", roadmap, "GET", (302, 401, 403)),
        ("anonymous issue detail is refused", f"{roadmap}/issues/{issue}", "GET", (302, 401, 403)),
        ("anonymous write is refused", roadmap, "POST", (302, 401, 403, 405)),
    ):
        status, _, body = request(url, {}, method)
        results.append((name, status in expected and b"roadmap.v1" not in body, status))

    if not auth:
        return results
    status, _, _ = request(f"{base}/healthz", auth)
    results.append(("authenticated health", status == 200, status))
    for name, url in (("snapshot", roadmap), ("issue detail", f"{roadmap}/issues/{issue}")):
        status, headers, body = request(url, auth)
        ok = status == 200 and "no-store" in headers.get("Cache-Control", "")
        results.append((f"authenticated {name}", ok and b'"roadmap.v1"' in body, status))
    for name, url, method, expected in (
        ("write method is refused", roadmap, "POST", (403, 405)),
        ("unlisted route is refused", f"{base}/api/v1/projects", "GET", (404,)),
        ("unlisted query is refused", f"{roadmap}?debug=1", "GET", (404,)),
        ("ungranted project is refused", f"{base}/api/v1/projects/bvt-ungranted/roadmap", "GET", (403,)),
    ):
        status, _, _ = request(url, auth, method)
        results.append((name, status in expected, status))
    return results


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    upstream = commands.add_parser("synthetic-upstream")
    upstream.add_argument("--port", type=int, default=3399)
    check = commands.add_parser("check")
    check.add_argument("url")
    check.add_argument("--project", default="demo")
    check.add_argument("--issue", type=int, default=SYNTHETIC_ISSUE)
    args = parser.parse_args(argv)

    if args.command == "synthetic-upstream":
        with ThreadingHTTPServer(("127.0.0.1", args.port), SyntheticUpstream) as server:
            server.serve_forever()
        return 0

    auth = credentials(dict(os.environ))
    if error := target_error(args.url, auth, os.environ.get("AO_BVT_ACCESS_HOST", "")):
        print(error, file=sys.stderr)
        return 2
    results = run_checks(args.url.rstrip("/"), args.project, args.issue, auth)
    for name, ok, status in results:
        print(f"{'PASS' if ok else 'FAIL'} {status} {name}")
    if not auth:
        print("SKIP authenticated checks: no credentials in the environment")
    return 0 if all(ok for _, ok, _ in results) else 1


if __name__ == "__main__":
    raise SystemExit(main())
