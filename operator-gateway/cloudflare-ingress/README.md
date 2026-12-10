# Cloudflare ingress for the roadmap read model

A default-closed listener that serves the [`roadmap.v1`](../../docs/roadmap-api.md)
routes, and nothing else, to a Cloudflare Tunnel protected by Cloudflare Access.

```text
client → Cloudflare Access → cloudflared → 127.0.0.1:3312 → AO daemon 127.0.0.1:3301
```

Nothing here creates a tunnel, DNS record or Access application, deploys a
service, or changes the existing gateway, Tailscale, intake or Space snapshots.
**Live exposure needs separate owner approval** (tracked with issue #158).

## Why not reuse the gateway on 3311

The [operator gateway](../README.md) trusts the tailnet: it has no per-request
authentication, serves project, session and orchestrator listings, and forwards
upstream bodies unchanged. Pointing a public hostname at it would expose all of
that behind edge configuration alone, and making it require Access tokens would
break its current Tailscale client. Its allowlist and release bundle are
unchanged. **Never point a tunnel at 3311 or 3301.**

## What it serves

| Request | Token | Behaviour |
| --- | --- | --- |
| `GET /healthz` | no | `{"status":"ok"}`; does not contact the daemon |
| `GET /api/v1/projects/{id}/roadmap` | yes | Optional `root` and `limit` (1-200), each once |
| `GET /api/v1/projects/{id}/roadmap/issues/{number}` | yes | No query |
| `OPTIONS` on the two roadmap routes | no | Preflight for a listed origin only |

Everything else is refused without reaching the daemon: other methods (405, or
501 for unknown verbs), request bodies (400), other paths, queries or encodings
(404), and unlisted `Origin` values (403). There are no write routes, and the
daemon's roadmap GET neither scans nor dispatches.

- **Bounds:** 512-byte request target, 16 concurrent connections, 10 s client and
  upstream socket timeouts, 4 MiB upstream response.
- **Rate limits:** `requestsPerMinute` per identity, and five times that across
  all requests before authentication. State is in memory.
- **Responses:** `Cache-Control: private, no-store`. Errors are only
  `{"error":{"code":"..."}}`; daemon error bodies are never forwarded.
- **Redaction:** `graph.lastScanError` (free-form text) is removed. `freshness`
  and `staleReason` are preserved, so stale or unavailable data stays visible.
- **Daemon requests** carry none of the client's headers.
- **Logs:** one status code per request; no targets, identities or tokens.

## Trust boundary

Two independent checks are required:

1. **Cloudflare Access** authenticates at the edge. With `access.required` in the
   tunnel config, `cloudflared` also rejects requests without a valid token.
2. **The listener** verifies `Cf-Access-Jwt-Assertion` itself: RS256 signature
   against `<teamDomain>/cdn-cgi/access/certs`, issuer, application AUD, expiry
   and not-before. It ignores the cookie and any identity header.

Loopback alone is not trusted, because any local process can connect. Signing
keys are cached for an hour, refetched at most once a minute for an unknown key,
and kept at most 24 hours through an outage; without keys the answer is 503.

Project authorization is explicit. `principals` maps an Access identity (user
email, or a service token's client ID) to project IDs, using the daemon's ID
rules (for example `my.repo`). There are no wildcards,
and an ungranted project gets the same 403 as a nonexistent one. Project names
are not listed by any route.

## Origins and credentials

Prefer **same origin**: serve the consumer on the same hostname as the API (for
example by a tunnel path rule to the consumer's own server) and leave
`allowedOrigins` empty. The browser then relies on the `HttpOnly`
`CF_Authorization` cookie that Access manages.

For a consumer on another origin, list its exact `https` origin in
`allowedOrigins`, call with `credentials: "include"`, and configure the Access
application's CORS settings (or let it pass `OPTIONS` to the origin) so
preflights are not blocked at the edge.

**Never put a service token, access token or any other credential in browser
code.** Service tokens are for server-side callers and this BVT only.

## Configuration

Copy [`ingress.example.json`](ingress.example.json) to a private file outside the
repository (for example `~/.ao/ingress.json`, mode 600) and fill it in. The
listener exits unless `enabled` is `true` and every field validates. The bind and
upstream hosts are fixed to loopback. The example's `upstreamPort` is the
synthetic daemon, not the real one.

```bash
python3 operator-gateway/cloudflare-ingress/ingress.py --config ~/.ao/ingress.json
```

It runs from a reviewed checkout and is not part of the versioned gateway
package; there is deliberately no service unit until exposure is approved.
Restart it after editing the config.

## Health BVT

Run each stage in order. The first two use only synthetic data from
[`contracts/roadmap/examples`](../../contracts/roadmap/examples) (project `demo`).

**Offline** (no Cloudflare, network or daemon; synthetic signing keys):

```bash
python3 -m unittest discover -s operator-gateway/tests -v
```

**Local, then through the tunnel, still synthetic.** The tunnel stage is the
first exposure and needs approval. Create the Access application and policy
before routing the hostname, using
[`cloudflared.example.yml`](cloudflared.example.yml).

```bash
python3 operator-gateway/cloudflare-ingress/bvt.py synthetic-upstream &  # :3399
python3 operator-gateway/cloudflare-ingress/ingress.py --config ~/.ao/ingress.json &

# Unauthenticated path: needs no credentials.
python3 operator-gateway/cloudflare-ingress/bvt.py check http://127.0.0.1:3312
python3 operator-gateway/cloudflare-ingress/bvt.py check https://<hostname>
```

Through the tunnel, `302` or `403` means Access refused the request at the edge.
A `401` means it reached the listener, so **Access is not enforcing the
hostname**: remove the route and fix the application first.

For the authenticated path, export credentials in your own shell (never in
arguments or files in the repository) and run the same `check https://<hostname>`.
Credentials are sent only to `http://127.0.0.1` or to the exact hostname in
`AO_BVT_ACCESS_HOST`; any other target is refused before a request is made.

```bash
export AO_BVT_ACCESS_HOST=<hostname>
export AO_BVT_ACCESS_TOKEN="$(cloudflared access token -app=https://<hostname>)"
# or a service token (add a Service Auth policy and list its client ID in principals):
#   CF_ACCESS_CLIENT_ID and CF_ACCESS_CLIENT_SECRET
```

**Real data** is a separate approval: set `upstreamPort` to `3301`, list the real
project IDs in `principals`, restart, and run
`bvt.py check https://<hostname> --project <id> --issue <number in its graph>`.

To withdraw access, stop the listener or the tunnel; neither affects the daemon,
the 3311 gateway or running agents.
