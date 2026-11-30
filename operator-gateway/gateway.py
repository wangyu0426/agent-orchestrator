"""Read-only loopback HTTP gateway for the operator's Tailscale front door."""

from __future__ import annotations

import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from policy import is_allowed


LISTEN_HOST = "127.0.0.1"
LISTEN_PORT = 3311
UPSTREAM_HOST = "127.0.0.1"
UPSTREAM_PORT = 3301
UPSTREAM_TIMEOUT_SECONDS = 10
MAX_RESPONSE_BYTES = 8 * 1024 * 1024


class GatewayHandler(BaseHTTPRequestHandler):
    """Forward only approved GET routes to the local AO daemon."""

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
            body = response.read(MAX_RESPONSE_BYTES + 1)
            if len(body) > MAX_RESPONSE_BYTES:
                self.send_error(502)
                return
            self.send_response(response.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except OSError:
            self.send_error(502)
        finally:
            conn.close()


class GatewayServer(ThreadingHTTPServer):
    """Threaded server with fixed production defaults and test injection points."""

    def __init__(
        self,
        server_address: tuple[str, int] = (LISTEN_HOST, LISTEN_PORT),
        *,
        upstream_host: str = UPSTREAM_HOST,
        upstream_port: int = UPSTREAM_PORT,
        upstream_timeout_seconds: float = UPSTREAM_TIMEOUT_SECONDS,
    ) -> None:
        self.upstream_host = upstream_host
        self.upstream_port = upstream_port
        self.upstream_timeout_seconds = upstream_timeout_seconds
        super().__init__(server_address, GatewayHandler)


def main() -> None:
    with GatewayServer() as server:
        server.serve_forever()


if __name__ == "__main__":
    main()
