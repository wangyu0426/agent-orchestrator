"""Verify Cloudflare Access application tokens with the standard library.

Only public-key RS256 verification is implemented. The expected PKCS#1 v1.5
block is rebuilt and compared whole, so no padding is ever parsed.
"""

from __future__ import annotations

import base64
import hashlib
import json
import re
import threading
import time
import urllib.request
from typing import Callable

MAX_TOKEN_BYTES = 8192
MAX_CERTS_BYTES = 64 * 1024
CERTS_TIMEOUT_SECONDS = 5
CERTS_TTL_SECONDS = 3600
CERTS_MAX_STALE_SECONDS = 24 * 3600
CERTS_RETRY_SECONDS = 60
LEEWAY_SECONDS = 30
# DER DigestInfo header for SHA-256 (RFC 8017, section 9.2).
_SHA256_PREFIX = bytes.fromhex("3031300d060960864801650304020105000420")
_BASE64URL = re.compile(r"[A-Za-z0-9_-]+\Z")


class InvalidToken(Exception):
    """The presented token is not acceptable."""


class KeysUnavailable(Exception):
    """No usable signing keys, so no token can be judged."""


def _decode(part: str) -> bytes:
    if _BASE64URL.match(part) is None:
        raise InvalidToken("not base64url")
    try:
        return base64.urlsafe_b64decode(part + "=" * (-len(part) % 4))
    except ValueError as exc:
        raise InvalidToken("not base64url") from exc


def _json_object(data: bytes) -> dict:
    try:
        value = json.loads(data)
    except (ValueError, RecursionError) as exc:
        raise InvalidToken("not JSON") from exc
    if not isinstance(value, dict):
        raise InvalidToken("not a JSON object")
    return value


def parse_certs(body: bytes) -> dict[str, tuple[int, int]]:
    """Return kid -> (n, e) for every usable RSA key in a JWKS document."""
    keys = {}
    for entry in _json_object(body).get("keys", []):
        try:
            if entry["kty"] != "RSA" or not isinstance(entry["kid"], str):
                continue
            n = int.from_bytes(_decode(entry["n"]), "big")
            e = int.from_bytes(_decode(entry["e"]), "big")
        except (KeyError, TypeError, InvalidToken):
            continue
        if n.bit_length() >= 2048 and 3 <= e < 2**32 and e % 2:
            keys[entry["kid"]] = (n, e)
    return keys


def verify_rs256(signed: bytes, signature: bytes, n: int, e: int) -> bool:
    size = (n.bit_length() + 7) // 8
    value = int.from_bytes(signature, "big")
    if len(signature) != size or value >= n:
        return False
    digest_info = _SHA256_PREFIX + hashlib.sha256(signed).digest()
    expected = b"\x00\x01" + b"\xff" * (size - len(digest_info) - 3) + b"\x00" + digest_info
    return pow(value, e, n).to_bytes(size, "big") == expected


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_args, **_kwargs):
        return None


def fetch_certs(team_domain: str) -> bytes:
    opener = urllib.request.build_opener(_NoRedirect)
    request = urllib.request.Request(
        f"{team_domain}/cdn-cgi/access/certs", headers={"User-Agent": "ao-ingress"}
    )
    with opener.open(request, timeout=CERTS_TIMEOUT_SECONDS) as response:
        body = response.read(MAX_CERTS_BYTES + 1)
    if len(body) > MAX_CERTS_BYTES:
        raise ValueError("certificate document is too large")
    return body


class AccessVerifier:
    """Return the identity of a valid Access token for one application."""

    def __init__(
        self,
        team_domain: str,
        audience: str,
        *,
        fetch: Callable[[str], bytes] = fetch_certs,
        clock: Callable[[], float] = time.time,
    ) -> None:
        self.team_domain = team_domain
        self.audience = audience
        self._fetch = fetch
        self._clock = clock
        self._lock = threading.Lock()
        self._keys: dict[str, tuple[int, int]] = {}
        self._fetched_at = float("-inf")
        self._attempted_at = float("-inf")

    def _key(self, kid: str) -> tuple[int, int]:
        with self._lock:
            now = self._clock()
            expired = now - self._fetched_at >= CERTS_TTL_SECONDS
            # An unknown kid may be a rotation, but must not let callers drive
            # unbounded fetches.
            if (expired or kid not in self._keys) and now - self._attempted_at >= CERTS_RETRY_SECONDS:
                self._attempted_at = now
                try:
                    keys = parse_certs(self._fetch(self.team_domain))
                    if keys:
                        self._keys, self._fetched_at = keys, now
                except Exception:  # keep the last good keys, bounded below
                    pass
            if not self._keys or now - self._fetched_at >= CERTS_MAX_STALE_SECONDS:
                raise KeysUnavailable("no current Access signing keys")
            if kid not in self._keys:
                raise InvalidToken("unknown signing key")
            return self._keys[kid]

    def identity(self, token: str) -> str:
        if len(token) > MAX_TOKEN_BYTES or token.count(".") != 2:
            raise InvalidToken("malformed token")
        header_part, claims_part, signature_part = token.split(".")
        header = _json_object(_decode(header_part))
        if header.get("alg") != "RS256" or not isinstance(header.get("kid"), str):
            raise InvalidToken("unsupported token header")
        signature, payload = _decode(signature_part), _decode(claims_part)
        n, e = self._key(header["kid"])
        if not verify_rs256(f"{header_part}.{claims_part}".encode("ascii"), signature, n, e):
            raise InvalidToken("bad signature")

        claims = _json_object(payload)
        now = self._clock()
        audience = claims.get("aud")
        if isinstance(audience, str):
            audience = [audience]
        if claims.get("iss") != self.team_domain:
            raise InvalidToken("wrong issuer")
        if not isinstance(audience, list) or self.audience not in audience:
            raise InvalidToken("wrong audience")
        expires = claims.get("exp")
        if not isinstance(expires, (int, float)) or expires <= now - LEEWAY_SECONDS:
            raise InvalidToken("expired")
        for name in ("nbf", "iat"):
            value = claims.get(name, 0)
            if not isinstance(value, (int, float)) or value > now + LEEWAY_SECONDS:
                raise InvalidToken("not yet valid")
        # Users carry email; service tokens carry common_name (the client ID).
        identity = claims.get("email") or claims.get("common_name")
        if not isinstance(identity, str) or not identity:
            raise InvalidToken("no identity")
        return identity.lower()
