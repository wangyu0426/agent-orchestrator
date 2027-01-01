# AO operator gateway (read-only plus merge, session-send, dependency-graph, work-intake, and auto-merge routes)

This is the repository-managed source for the small Python gateway used by the
operator-facing Muse integration. It stays a separate process and preserves
the deployed path:

```text
Muse client → operator-managed Tailscale HTTPS :8443
            → gateway on 127.0.0.1:3311
            → AO daemon on 127.0.0.1:3301
```

The gateway does not configure Tailscale, change its HTTPS exposure or
authentication, manage the AO daemon, or expose daemon write routes other than
the eleven routes below sharing one operator bearer token:

- `POST /api/v1/prs/{n}/merge`
- `POST /api/v1/sessions/{sessionId}/send`
- `POST /api/v1/projects/{id}/dependency-graph/roots/{root}/register`
- `DELETE /api/v1/projects/{id}/dependency-graph/roots/{root}`
- `POST /api/v1/projects/{id}/dependency-graph/manifest-approval`
- `POST /api/v1/projects/{id}/dependency-graph/apply`
- `POST /api/v1/projects/{id}/dependency-graph/operations/{operationId}/recover`
- `POST /api/v1/scheduled-intakes`
- `POST /api/v1/projects/{id}/issues`
- `POST /api/v1/owner/projects/{id}/auto-merge`
- `POST /api/v1/owner/projects/{id}/auto-merge/config`

The
operator owns production installation and the tailnet. The daemon owns API
semantics and project/session state. Muse is a client of the gateway; it does
not decide which AO routes the gateway forwards.

## Imported behavior and reviewed difference

The baseline was the operator-provided deployed source and runtime inspection
in [issue #89, comment 7270689317](https://github.com/wangyu0426/agent-orchestrator/issues/89#issuecomment-7270689317).
The inspected deployment had no persistent authored unit or deployment
scripts. `ao-operator-gateway.service` and the versioned deployment manager in
this directory are new repository-managed work; they are not presented as
migrated files.

The gateway forwards the following read-only routes (`{id}` matches
`[a-zA-Z0-9_-]+`; `{n}` is digits). The original nine are the deployed baseline
from issue #89; the rest were added for issue #282.

| Method | Approved path | Notes |
| --- | --- | --- |
| `GET` | `/healthz`, `/readyz`, `/api/v1/identity` | baseline |
| `GET` | `/api/v1/projects`, `/api/v1/orchestrators` | baseline |
| `GET` | `/api/v1/sessions` | baseline; optional query, see below |
| `GET` | `/api/v1/sessions/{id}/pr`, `/api/v1/sessions/{id}/reviews` | baseline |
| `GET` | `/api/v1/projects/{id}/dependency-graph` | baseline |
| `GET` | `/api/v1/projects/{id}/order-book` | every open tracker issue with derived `waitingOn` |
| `GET` | `/api/v1/sessions/{id}` | single session |
| `GET` | `/api/v1/sessions/{id}/pr/{n}/files` | PR changed-file list |
| `GET` | `/api/v1/sessions/{id}/pr/{n}/file?path=...` | one PR file diff; `path` required, see below |
| `GET` | `/api/v1/sessions/{id}/reviews/convergence?prUrl=...` | review convergence; `prUrl` required |
| `GET` | `/api/v1/projects/{id}` | single project |
| `GET` | `/api/v1/projects/{id}/roadmap`, `/api/v1/projects/{id}/roadmap/issues/{n}` | roadmap |
| `GET` | `/api/v1/projects/{id}/scheduled-intakes`, `/api/v1/scheduled-intakes` | intake schedules |
| `GET` | `/api/v1/prs/{id}/stack?prUrl=...` | stacked-PR position; `prUrl` required |
| `GET` | `/api/v1/orchestrators/{id}` | single orchestrator |
| `GET` | `/api/v1/usage/report`, `/api/v1/usage/limit-windows`, `/api/v1/usage/sessions` | usage and quota |
| `GET` | `/api/v1/agents`, `/api/v1/agents/readiness` | harness availability |
| `GET` | `/api/v1/notifications` | attention queue |
| `GET` | `/api/v1/projects/{id}/auto-merge` | [auto-merge](#auto-merge-policy-issue-387) policy, gates and audit records; `{id}` may contain dots |

Exact literal routes and full-match regexes are in
[`allowlist.json`](allowlist.json). Every other GET path returns 403. Methods
without a handler return 501 and are never forwarded. Encoded segments, dot segments, repeated separators, fragments, and
unapproved suffixes do not match. Deliberately not exposed: conversation,
history, workspace, events/streams, credential/account/settings/system routes,
and every non-GET route other than the eleven above.

### Query-string policy

A query string is denied on every route except those below, which accept only
the listed keys (full-match values; unknown keys, repeated keys, empty values, and
malformed pairs return 403):

- `/api/v1/sessions`: `project` (`[a-zA-Z0-9_-]+`), `active` (`true|false`),
  `kind` (`worker|orchestrator`), `limit` (1-999), `cursor`
  (`[A-Za-z0-9_.~=-]{1,512}`). Use `?project=<id>` or `?limit=<n>` to keep the
  list within the 10 s timeout / 8 MiB cap. The unfiltered list returned 502
  from the gateway on 2026-12-20; the cause is presumed to be those limits and
  is unconfirmed until verified against a deployed gateway.
- `/api/v1/sessions/{id}/pr/{n}/file`: `path` (required), `previousPath`
  (repository-relative, optionally percent-encoded; no empty, `.` or `..`
  segments after decoding, no leading `/`, backslash or control characters), and
  `commitSha` (7-64 hex characters), `sourceUrl` (PR URL, below).
- `/api/v1/sessions/{id}/pr/{n}/files`: `sourceUrl` only.
- `/api/v1/sessions/{id}/reviews/convergence`: `prUrl` (required), `limit`
  (1-50), `beforeRunId` (`[A-Za-z0-9_-]{1,128}`).
- `/api/v1/prs/{id}/stack`: `prUrl` (required).

`prUrl`/`sourceUrl` must decode (once) to exactly
`https://github.com/<owner>/<repo>/pull/<number>`; they may be percent-encoded.
Routes whose daemon contract requires `prUrl` are denied without it.

### Error bodies

Denied reads, unsupported methods, malformed requests and failed upstream reads
return JSON with the daemon's `error`, `code` and `message` fields, never HTML.
There is no `requestId`, because these requests are not audited. A 502 on a read
route has one of these codes:

| Code | Meaning |
| --- | --- |
| `UPSTREAM_TIMEOUT` | the daemon did not answer within the timeout |
| `UPSTREAM_UNAVAILABLE` | connection refused, dropped, or an incomplete response |
| `UPSTREAM_RESPONSE_TOO_LARGE` | the response was over 8 MiB |

Write routes keep the `{"error":...}` bodies documented in their own sections.

### Deferred: `sessions/{id}/reviews/hold`

The daemon requires an `Authorization` bearer header for this route, and the
gateway forwards no request headers on read routes. Forwarding a credential
there is a credential-surface change that needs an owner decision, so the route is not
allowlisted (403) and is deferred on issue #282.

Forwarding sends requests to `127.0.0.1:3301` with a 10-second timeout for read
routes and root registration. The merge route has a separate 60-second upstream
timeout because the daemon waits on GitHub's merge API, and the other four
dependency-graph writes have 70 seconds because the daemon calls GitHub. Responses larger than
8 MiB become 502; upstream status and body are preserved; response headers are
limited to JSON content type, `Cache-Control: no-store`, and content length;
socket errors become 502. A graph response with stale or unavailable snapshot
data remains a successful upstream response. An unknown project remains the
daemon's 404 API error.

One explicit hardening difference is intentional. Python's
`BaseHTTPRequestHandler` normalizes a request target beginning with `//` to a
single leading slash before calling `do_GET`. The deployed source therefore
could forward an ambiguous `//api/...` target as an allowlisted `/api/...`
path. This version compares the original request target with the parsed path
and returns 403 if normalization changed it. The regression is covered by the
gateway HTTP test. No write methods were added.

The authored persistent unit uses `Restart=on-failure`; the observed transient
unit used `Restart=no`. Restarting this gateway affects only gateway requests;
the AO daemon and running agents remain separate processes. The unit binds no
network socket itself, and the Python server still binds only loopback.

## Trusted merge write path (issue #284)

One write route is exposed here: `POST /api/v1/prs/{n}/merge`. It is an
execution path for an owner-approved merge, not auto-merge and not eligibility
policy. Every other PR POST (comments, dispatch, resolve-comments, state, stack
merge, session control) still returns 501 and is never forwarded, with or
without a valid token. Read routes and the allowlist are unchanged. The gateway
adds authentication, validation, audit, idempotency, and a kill switch; the
daemon keeps its merge semantics (squash, expected-head guard, readiness).

### Request contract

```http
POST /api/v1/prs/12/merge
Authorization: Bearer <token>
Content-Type: application/json

{"prUrl":"https://github.com/<owner>/<repo>/pull/12","expectedHeadSha":"<40-hex>"}
```

- The body must have exactly `prUrl` and `expectedHeadSha`; unknown fields
  (`method`, `allowNoChecks`, ...) are rejected with 400, as are non-JSON bodies,
  bodies over 4 KiB, a non-strict `prUrl`, a non-40-hex SHA, or a PR number in
  the URL that differs from the path. The validated bytes are forwarded as-is.
- Missing or wrong token: 401 `{"error":"unauthorized"}`, identical for every
  cause. Kill switch off or config missing/invalid: 403. The daemon is not called.
- Head mismatch: the daemon refuses with 409 `PR_HEAD_CHANGED`; the gateway
  passes it through and nothing is merged.
- The gateway waits up to 60 seconds for the daemon's merge response. Read
  routes and root registration keep their 10-second upstream timeout. If the
  caller's own timeout expires first and the daemon returns within that window,
  the gateway continues the call and writes the result to the audit log before
  attempting the response.
- Repeat of a merge the gateway already performed for the same PR and head:
  200 `{"ok":true,"alreadyMerged":true,"state":"merged",...}` with no daemon
  call; the same PR with a different head is 409. This journal is rebuilt from
  the audit log on start. A PR merged outside the gateway gets the daemon's own
  409 `PR_NOT_MERGEABLE`.
- A gateway upstream timeout, truncated or over-cap response, or dropped
  upstream connection leaves
  that PR in doubt, live and across restarts: retries return 409
  `outcome_unknown` and never reach the daemon. After reading back
  authoritative PR state and confirming it is not merged, the operator clears
  it with `python3 merge_gate.py resolve <prUrl>` (takes effect on the next
  request with no restart, clearing both persisted and in-memory in-doubt state).
- Audit is durable and fail-closed: an `attempt` record is fsynced before the
  daemon is called; if it cannot be written the route returns 503 and nothing
  is merged. If the result record is lost after a merge, the in-memory journal
  still answers repeats; after a restart the unfinished attempt makes that PR
  return 409 `outcome_unknown` instead of reaching the daemon, so the client
  must read back PR state.
- Merges are serialized by a single lock, so concurrent duplicates cannot both
  reach the daemon.
- **Ambiguous outcomes (timeout, 502, dropped connection): the client must read
  back authoritative PR state (e.g. `GET /api/v1/sessions/{id}/pr`) before any
  retry. Never blind-retry.**

### Token, hash-only storage, and config

Configuration is `~/.config/ao-operator-gateway/merge.json` (override with
`AO_GATEWAY_MERGE_CONFIG`), re-read on every request:

```json
{"enabled": true, "tokenSha256": "<64 lowercase hex>"}
```

Only the SHA-256 of the token is stored; comparison is constant time
(`hmac.compare_digest`). Generate the token on the gateway host so only the
hash is ever written; it is printed once and never stored:

```bash
umask 077; mkdir -p ~/.config/ao-operator-gateway
python3 - <<'PY'
import hashlib, json, secrets, os
t = secrets.token_urlsafe(32)          # 256 bits
print("TOKEN (shown once, give to owner):", t)
p = os.path.expanduser("~/.config/ao-operator-gateway/merge.json")
json.dump({"enabled": True, "tokenSha256": hashlib.sha256(t.encode()).hexdigest()}, open(p, "w"))
PY
```

The owner enters the token into Muse's Secure Vault as a custom connector with
`bearer_header` placement; the operator never sees it, and it must not appear
in chat, the repo, helper code, command arguments, or logs. A missing,
unreadable, or malformed config disables the route (fail closed).

### Rotation, revocation, kill switch

- **Rotate:** generate a new token and replace `tokenSha256` (as above); the old
  token is invalid on the next request, no restart. The owner re-enters the new
  token in Secure Vault; verify the old token now returns 401.
- **Revoke:** set `"enabled": false` or delete the file.
- **Kill switch:** `"enabled": false` returns 403 on the merge route only; read
  routes are unaffected. Takes effect immediately.

### Trusted HTTPS requirement

Muse only injects the credential over `https://` to the registered host with a
publicly trusted certificate. The self-signed certificate (read path uses
`curl -k`) is not sufficient. Serve the merge route over HTTPS on
`yuworker.tail339dd0.ts.net` (existing or dedicated port) with a publicly trusted
certificate, e.g. `tailscale serve` with a Tailscale-issued cert. Do not use
plain HTTP or a self-signed cert for this route. The operator owns this tailnet
configuration; the gateway does not change it.

### Audit

Each attempt appends one JSON line to
`~/.local/state/ao-operator-gateway/merge-audit.jsonl` (`AO_GATEWAY_STATE_DIR`;
the unit's `StateDirectory=` makes it writable) and to stderr/journald, with
`ts`, `requestId`, `tokenId` (first 12 hex of the token's SHA-256; null when
unauthenticated), `prNumber`, `prUrl`, `expectedHeadSha`, `actualHeadSha`,
`outcome`, `status`, and `reason` when rejected. `actualHeadSha` is the merged
head on success/already-merged and null otherwise, because the daemon does not
report the observed head on refusal. An `upstream_error` outcome means the
gateway did not receive a complete result and cannot tell whether the merge
landed; it is not evidence that the daemon refused the merge. The client must
read back PR state before retrying. The token and `Authorization` header are
never logged; the standard access log records only the request line.

### Post-deploy verification

```bash
export GATEWAY_HTTPS_URL='https://yuworker.tail339dd0.ts.net:<port>'
body='{"prUrl":"https://github.com/<owner>/<repo>/pull/<n>","expectedHeadSha":"<40-hex>"}'
# 1. No credential: expect 401 (403 if the kill switch is on).
curl -s -o /dev/null -w '%{http_code}\n' -X POST -d "$body" "$GATEWAY_HTTPS_URL/api/v1/prs/<n>/merge"
# 2. Trusted certificate (no -k) succeeds on a read route.
curl -s -o /dev/null -w '%{http_code}\n' "$GATEWAY_HTTPS_URL/healthz"
# 3. Other POST routes denied: expect 501.
curl -s -o /dev/null -w '%{http_code}\n' -X POST "$GATEWAY_HTTPS_URL/api/v1/prs/<n>/comments"
```

Then, via Muse (the token stays in Secure Vault): a request with a deliberately
wrong `expectedHeadSha` must return 409 without merging; finally execute one
owner-approved merge end to end and confirm AO shows the PR merged and the audit
log has the record. After rotation, confirm the old token returns 401.

## Trusted DAG root register/update write path (issue #286)

One additional write route is exposed, reusing the **same shared operator
bearer token** as #284 (`merge.json`), with its own **independent kill switch**
(`register.json`):

```http
POST /api/v1/projects/{projectId}/dependency-graph/roots/{rootIssue}/register
Authorization: Bearer <shared-operator-token>
Content-Type: application/json

{
  "expectedManifestHash": "<64 lowercase hex>",
  "expectedPreviousApprovedManifestHash": "<64 lowercase hex or null>",
  "dryRun": false
}
```

- It is an execution path only: the caller identifies the root and the exact
  hashes it read back; **the caller never supplies manifest content, release
  assignee overrides, or dispatch flags**. The AO daemon fetches the root issue
  body from GitHub itself, parses and validates the single `ao-dag/v1` manifest,
  and atomically registers or updates `approvedManifestHash` inside SQLite.
- `expectedManifestHash` is required (64 lowercase hex). If the body manifest
  hash differs at registration time, the daemon returns 409 and changes nothing.
- `expectedPreviousApprovedManifestHash` is required when updating an already-
  approved root (compare-and-swap against concurrent registration); mismatch or
  omission returns 409. For a first registration (or an unapproved root), it
  must be explicitly `null` or omitted (never `""`).
- `dryRun: true` validates everything and reports what would change without
  writing project config or triggering a rescan.
- Strict schema: unknown fields (such as `manifest`, `nodes`, `edges`,
  `releaseAssignee`, `dispatch`), duplicate JSON keys, trailing data, and
  bodies over 4 KiB are rejected with 400.
- Idempotency: registering the already-approved hash with matching
  `expectedPreviousApprovedManifestHash` returns 200 with `changed: false` and
  `rescanTriggered: false`.
- The daemon serves this on its owner route
  (`/api/v1/owner/projects/{projectId}/dependency-graph/roots/{rootIssue}/register`).
  The gateway forwards the verified token there and the daemon checks it again.
- Every other POST route that this document does not list (including `preview`,
  comments, dispatch, and other session mutation) returns 501. Read routes and
  the allowlist are unchanged.
- **Ambiguous timeouts / 502 / dropped connections**: read back
  `configuredRoots[].approvedManifestHash` from
  `GET /api/v1/projects/{projectId}/dependency-graph` before any retry. Never
  blind-retry.

### Shared operator token and independent kill switch

Per owner decision (2026-12-21 on #286), this route reuses the #284 merge
route's bearer token hash from `~/.config/ao-operator-gateway/merge.json`
(`AO_GATEWAY_MERGE_CONFIG`) as-is. No second token, scope, or role system is
created; the owner enters the single operator token into Muse's Secure Vault
once. The accepted blast radius is mitigated by per-route kill switches and the
CAS/hash guards on each route.

The register route's independent kill switch lives in
`~/.config/ao-operator-gateway/register.json` (override with
`AO_GATEWAY_REGISTER_CONFIG`), re-read on every request:

```json
{"enabled": true}
```

- Disabling register (`"enabled": false`, or removing/corrupting
  `register.json`) denies only the register route with 403; read routes and the
  merge route stay up.
- Disabling merge (`"enabled": false` in `merge.json`) denies only the merge
  route with 403; read routes and the register route stay up as long as
  `merge.json` still contains a valid `tokenSha256`.
- Only the SHA-256 digest of the shared token is stored on disk (in
  `merge.json`); comparison is constant-time (`hmac.compare_digest`). Enable the
  register kill switch after the #284 token is configured:

```bash
umask 077; mkdir -p ~/.config/ao-operator-gateway
printf '{"enabled": true}\n' > ~/.config/ao-operator-gateway/register.json
```

The same deployment prerequisite as #284 applies: credential-bearing calls
must use publicly trusted HTTPS on the MagicDNS name (no plain HTTP or
self-signed certificates).

- **Kill switch**: set `"enabled": false` in `register.json` (effective on the
  next request, no restart).
- **Rotation**: rotate the single token in `merge.json` using the #284
  generator and update Muse's Secure Vault; the old token immediately returns
  401 on both routes.
- **Revocation**: delete `merge.json` to revoke the shared token on both routes,
  or delete/disable `register.json` to disable only registration.
- **Audit**: every attempt is fsynced to
  `~/.local/state/ao-operator-gateway/register-audit.jsonl` (mode `0600`, or
  `AO_GATEWAY_STATE_DIR/register-audit.jsonl`) before the daemon is called.
  Records include `ts`, `requestId`, `route`, `tokenId` (first 12 hex of the
  hash only), `projectId`, `rootIssue`, `expectedManifestHash`,
  `expectedPreviousApprovedManifestHash`, `resultingApprovedManifestHash`,
  `changed`, `dryRun`, `outcome`, and `status`. Never contains the token or
  `Authorization` header. If the audit file cannot be written, the route fails
  closed with 503.

### CAS client flow

1. Read the root issue body from GitHub, extract its single `ao-dag/v1` block,
   and compute its canonical SHA-256 (`expectedManifestHash`).
2. Read current state via `GET /api/v1/projects/{projectId}/dependency-graph`
   and take `configuredRoots[].approvedManifestHash` (or `null` for a first
   registration) as `expectedPreviousApprovedManifestHash`.
3. Optionally call `POST .../roots/{rootIssue}/register` with `"dryRun": true`
   to verify parsing, counts, and transition without mutating config.
4. Call `POST .../roots/{rootIssue}/register` with `"dryRun": false`.
5. Read back `GET /api/v1/projects/{projectId}/dependency-graph` and confirm
   `configuredRoots[].approvedManifestHash` matches the expected hash. On any
   timeout or 502, perform this read-back before deciding whether to retry.

### Post-deploy verification (separate operator step)

After deploying version `1.4.0` on the tailnet host:

```bash
export GATEWAY_HTTPS_URL='https://<your-tailnet-host>:<port>'
body='{"expectedManifestHash":"'"$(printf '0%.0s' {1..64})"'","dryRun":true}'
# 1. No credential: expect 401 (403 if kill switch is on).
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H 'Content-Type: application/json' \
  -d "$body" "$GATEWAY_HTTPS_URL/api/v1/projects/<project>/dependency-graph/roots/<root>/register"
# 2. Trusted cert (no -k) succeeds on read route.
curl -s -o /dev/null -w '%{http_code}\n' "$GATEWAY_HTTPS_URL/healthz"
# 3. Other POST routes denied: expect 501.
curl -s -o /dev/null -w '%{http_code}\n' -X POST \
  "$GATEWAY_HTTPS_URL/api/v1/projects/<project>/dependency-graph/preview"
```

Then via Muse (with the token in Secure Vault): verify a wrong-hash call returns
409, run a `dryRun: true` check against a real root, execute one owner-approved
registration end to end, and read back `configuredRoots[].approvedManifestHash`.

## Trusted dependency-graph owner writes (issue #344)

Version `1.5.0` adds the other four dependency-graph writes. The daemon's
shared routes refuse all five, so this gateway is the only supported way to run
them. They reuse the #284 bearer token, and each has its own switch.

| Route (under `/api/v1/projects/{id}/dependency-graph`) | Switch in `dag.json` | Required body fields |
| --- | --- | --- |
| `POST /manifest-approval` | `approveManifest` | `root`, `manifestHash`, `approvedIdentity`, `approvalToken`; optional `previousHash` |
| `POST /apply` | `apply` | `plan`, `approvedProjectId`, `approvedIdentity`, `approvedPlanHash`, `idempotencyKey`; optional `approvalToken` |
| `POST /operations/{operationId}/recover` | `recover` | `action`, `expectedPlanHash`, `idempotencyKey`, `reason`; optional `confirmNoWrites` |
| `DELETE /roots/{root}` | `removeRoot` | none; a body is rejected |

`DELETE /roots/{root}` answers with the daemon's result: `removed`,
`remainingRoots` and `rescanTriggered` (plus `projectId`, `root` and, when there
was one, `previousApprovedManifestHash`). Removing a root that is not configured
is a 200 with `"removed": false`, so a retry is safe; its audit outcome is
`not_configured`. Read `configuredRoots` back from
`GET /api/v1/projects/{id}/dependency-graph`.

The owner normally runs these through the `ao` CLI (`approve-manifest`, `apply`,
`recover`, `remove-root`), with the token in `AO_OPERATOR_TOKEN`. See
[Owner writes](../docs/dependency-graph-api.md#owner-writes) for the request
semantics, which the daemon keeps. The previews are ordinary daemon reads and
are not exposed here.

- Unknown fields, duplicate keys, a query string, and bodies over 8 KiB (516 KiB
  for `apply`) are rejected before the daemon is called.
- Missing or wrong token: 401. Switch off, or `dag.json` or `merge.json`
  missing or invalid: 403.
- **Ambiguous outcomes (timeout, 502, dropped connection):** read back the graph
  or the operation before any retry. Retrying `apply` with the same body and
  idempotency key resumes the same operation.

### Switches

`~/.config/ao-operator-gateway/dag.json` (override with `AO_GATEWAY_DAG_CONFIG`)
is re-read on every request. Every switch is **off** unless it is exactly
`true`, so the four routes are refused after an upgrade until the operator
enables them:

```bash
umask 077; mkdir -p ~/.config/ao-operator-gateway
printf '{"approveManifest": true, "apply": true, "recover": true, "removeRoot": true}\n' \
  > ~/.config/ao-operator-gateway/dag.json
```

### The daemon checks the token too

For all five dependency-graph writes the gateway forwards the verified bearer
token to the daemon's `/api/v1/owner/...` route. The daemon reads `tokenSha256`
from the same `merge.json` on every request. It ignores `enabled`, which is only
the merge switch. Consequences:

- Rotating the token takes effect in both processes on the next request.
- Deleting `merge.json` revokes every owner write.
- The daemon must be able to find the file. If the gateway unit overrides
  `AO_GATEWAY_MERGE_CONFIG`, set the same value for the daemon.
- The daemon refuses the file if its group or other users can write it. The
  `umask 077` commands above create it correctly.
- **Deploy the daemon before the gateway** (`scripts/deploy.sh` does). Between
  the two steps, and if only the gateway is rolled back, an older gateway calls
  the retired shared route and registration returns 403. Nothing is written.

### Audit

Every attempt is fsynced to `~/.local/state/ao-operator-gateway/dag-audit.jsonl`
(mode `0600`, or `AO_GATEWAY_STATE_DIR/dag-audit.jsonl`) before the daemon is
called; if that fails the route returns 503. Records name the route, project,
target and hashes. They never contain the bearer token or the preview's
`approvalToken`.

### Post-deploy verification (separate operator step)

```bash
export GATEWAY_HTTPS_URL='https://<your-tailnet-host>:<port>'
base=/api/v1/projects/<project>/dependency-graph
# 1. No credential: expect 401 for an enabled route, 403 for a disabled one.
for path in manifest-approval apply operations/none/recover; do
  curl -s -o /dev/null -w "$path %{http_code}\n" -X POST -d '{' "$GATEWAY_HTTPS_URL$base/$path"
done
curl -s -o /dev/null -w 'remove %{http_code}\n' -X DELETE "$GATEWAY_HTTPS_URL$base/roots/2000000000"
# 2. On the daemon host, the shared routes refuse everyone: expect 403.
curl -s -o /dev/null -w '%{http_code}\n' -X POST -d '{}' "http://127.0.0.1:3301$base/apply"
```

Then, in the owner's shell with `AO_OPERATOR_TOKEN` set, run one real approval
and read back `configuredRoots[].approvedManifestHash`.

## Trusted work-intake writes (issue #368)

Version `1.6.0` adds two writes so an external operator can create a card and
release it to a specific route. Both reuse the #284 bearer token, and each has
its own switch. The gateway forwards them to the daemon's `/api/v1/owner/...`
routes, which check the same token again. Neither route edits, closes, comments
on, or assigns an issue by itself.

### Schedule an existing issue

`POST /api/v1/scheduled-intakes` is `ao intake schedule` with an explicit route.

```json
{
  "projectId": "morphesis",
  "issue": 217,
  "notBefore": "2026-12-27T07:00:00",
  "timeZone": "Australia/Sydney",
  "assign": true,
  "harness": "codex",
  "model": "gpt-5.4",
  "effort": "high",
  "noFallback": true
}
```

`projectId`, `issue` (a number), `notBefore` and `harness` are required. Without
`timeZone`, `notBefore` must be RFC3339 with an offset. `noFallback` defaults to
`true` (no spillover), also when `null`; `false` is `--allow-fallback`. The project needs tracker
intake enabled and a GitHub repository, and the number must be an issue there,
not a pull request. `model` and `effort` are passed on as scheduled intake
accepts them.

`201` returns the schedule as `GET /api/v1/scheduled-intakes` lists it:

```json
{"id":"sched_1a2b3c4d5e6f7a8b","projectId":"morphesis","issueId":"github:owner/repo#217",
 "notBefore":"2026-12-26T20:00:00Z","harness":"codex","model":"gpt-5.4","effort":"high",
 "allowFallback":false,"status":"scheduled","createdAt":"...","updatedAt":"..."}
```

With `assign`, also read `assignmentConfirmed` and `statusReason`.

An issue is never scheduled twice:

- An identical request returns the existing schedule, with the same `id`. This
  includes one already `dispatched` or `cancelled`, so read `status`. It also
  retries an unconfirmed assignment.
- A different request while a schedule is active returns `409`
  `SCHEDULED_INTAKE_CONFLICT`. So does reusing a past schedule's `notBefore`
  with a different route.
- A live worker session on the issue returns `409`
  `SCHEDULED_INTAKE_SESSION_EXISTS`.

Because of this, retrying an identical request after a timeout is safe.

### Create an issue

`POST /api/v1/projects/{id}/issues` creates one issue in the project's tracker
repository (GitHub only).

```json
{"title": "Short title", "body": "Markdown, may be empty", "labels": ["bug"]}
```

`title` (1-256 characters) and `body` (up to 65536) are required; `labels` is
optional (up to 20 of 50 characters). GitHub creates unknown labels, or drops
them, according to the daemon credential's repository permission. `201` returns:

```json
{"number": 123, "url": "https://github.com/owner/repo/issues/123"}
```

Each accepted request sends at most one create call to GitHub, and there is no
idempotency key: repeating a successful request creates a second issue.

### Errors and ambiguous outcomes

| Response | Meaning |
| --- | --- |
| `400` `{"error":"invalid_request","reason":...}` | rejected by the gateway |
| `401`, `403` `{"error":...}` | bad token, or the route's switch is off |
| `400`/`404`/`409`/`503` with a daemon `code` | refused; nothing was written |
| `503` `{"error":"audit_unavailable"}` | not attempted |
| `502` `{"error":"upstream_unavailable"}` | the daemon was not reached; nothing was written |
| `502` `{"error":"outcome_unknown"}` | **the write may have happened** |

After `outcome_unknown`, a dropped connection, or a client-side timeout, **check
GitHub for the issue before creating it again**. The gateway waits up to 70
seconds.

### Switches, audit and deploy

Each route is **off** until its file holds `{"enabled": true}`. Both are re-read
on every request. Override the paths with `AO_GATEWAY_SCHEDULE_CONFIG` and
`AO_GATEWAY_ISSUE_CONFIG`.

```bash
umask 077; mkdir -p ~/.config/ao-operator-gateway
printf '{"enabled": true}\n' > ~/.config/ao-operator-gateway/schedule.json
printf '{"enabled": true}\n' > ~/.config/ao-operator-gateway/issue.json
```

Deploy the daemon before the gateway (`scripts/deploy.sh` does); an older daemon
answers these routes with 404 and nothing is written. Attempts are fsynced to
`~/.local/state/ao-operator-gateway/intake-audit.jsonl` (mode `0600`, or under
`AO_GATEWAY_STATE_DIR`) before the daemon is called. Records never hold the
token, and hold only SHA-256 digests of an issue's title and body.

Post-deploy check, before enabling either switch: both routes return 403. After
enabling them, both return 401 without a token.

```bash
for path in /api/v1/scheduled-intakes /api/v1/projects/<project>/issues; do
  curl -s -o /dev/null -w "$path %{http_code}\n" -X POST -d '{}' "$GATEWAY_HTTPS_URL$path"
done
```

## Auto-merge policy (issue #387)

Version `1.7.0` exposes the daemon's [auto-merge](../docs/auto-merge.md) status
and its two owner writes.

| Route | Does | Body |
| --- | --- | --- |
| `GET /api/v1/projects/{id}/auto-merge` | policy, why each open PR has not merged, audit records | none |
| `POST /api/v1/owner/projects/{id}/auto-merge` | the switch | `enabled`, `paused` (booleans) |
| `POST /api/v1/owner/projects/{id}/auto-merge/config` | the config boot default | `enabled`, `paused` (booleans), `requiredChecks` (array of strings) |

Unlike the other write routes, the two POSTs keep the daemon's `/owner/` path.
The same paths without `/owner` return 501.

- The `GET` is an ordinary read: no token, and the kill switch does not affect it.
- The POSTs need the #284 bearer token. The gateway forwards it and the daemon
  checks it again.
- Unknown fields, duplicate keys, wrong types (including `null`), a query string
  and bodies over 32 KiB are rejected before the daemon is called. The daemon
  validates the values.
- **Kill switch:** both POSTs are off until
  `~/.config/ao-operator-gateway/auto-merge.json` (override with
  `AO_GATEWAY_AUTO_MERGE_CONFIG`) holds `{"enabled": true}`. It is read on every
  request. Off, the gateway refuses every write with 403, **including disable
  and pause**. To stop auto-merge then, call the daemon's owner route on
  loopback `:3301`, which always accepts a stop.
- This is an outer gate. The daemon still refuses enabling, unpausing and
  `requiredChecks` changes (403 `AUTO_MERGE_POLICY_WRITES_DISABLED`) unless
  `auto-merge-policy-write.json` in its data dir allows them.
- **Audit:** every attempt is fsynced to
  `~/.local/state/ao-operator-gateway/auto-merge-audit.jsonl` (mode `0600`, or
  under `AO_GATEWAY_STATE_DIR`) before the daemon is called; if that fails the
  route returns 503. Records hold the project, route, outcome, status and the
  body's length and SHA-256, never the token.
- After `502 {"error":"outcome_unknown"}` or a client timeout, read the status
  back before retrying. `502 {"error":"upstream_unavailable"}` means nothing was
  sent.

```bash
umask 077; mkdir -p ~/.config/ao-operator-gateway
printf '{"enabled": true}\n' > ~/.config/ao-operator-gateway/auto-merge.json
```

Post-deploy check: with the switch off both POSTs return 403; with it on they
return 401 without a token.

## Trusted session send write path (issue #295)

One additional narrow write route is exposed, reusing the **same shared
operator bearer token** as #284/#286 (`merge.json`), with its own **independent
kill switch** (`send.json`):

```http
POST /api/v1/sessions/{sessionId}/send
Authorization: Bearer <shared-operator-token>
Content-Type: application/json

{
  "message": "Please address the P2 review comment on PR #12.",
  "userAuthored": true
}
```

- It wakes an idle AO worker session by delivering a prompt as a user-authored
  message, avoiding manual "Send to agent" pokes after review comments are
  posted.
- **TUI-mode and chat-mode verification**: the daemon already handles both
  session modes internally on `POST /api/v1/sessions/{sessionId}/send` —
  `SessionManager.sendWithConfirmationStop` routes chat-mode sessions directly
  to `sendChat` (`RelaySessionChatTurn`, preserving `options.AuthoredByUser`)
  and TUI-mode sessions through the messenger. No second write route (such as
  `conversation/messages`) is needed or exposed.
- Strict schema:
  - `sessionId` must match `[A-Za-z0-9_-]{1,128}`.
  - Body keys must be **exact**: `{"message", "userAuthored"}`.
  - `message` must be a string of 1–4096 characters (and at most 4096 UTF-8
    bytes to match the daemon's `maxMessageLen`).
  - `userAuthored` must be a boolean.
  - `attachment`, `senderSessionId`, any extra keys, duplicate JSON keys,
    non-JSON constants, and bodies over 32 KiB are rejected with 400 before
    reaching the daemon.
- Missing/invalid token returns 401 `{"error":"unauthorized"}`. Kill switch off
  or config missing/invalid (or missing `merge.json`) returns 403
  `{"error":"forbidden"}`. The daemon is not called.
- Nonexistent session returns the daemon's 404 unchanged (audited as
  `not_found`), not a gateway 500.
- All other POST routes (including `conversation/messages`, kill, restore,
  comments, dispatch, and state mutation) continue to return 501. No
  conversation/history read routes are exposed.

### Shared operator token and independent kill switch

This route reuses the shared operator bearer token hash from
`~/.config/ao-operator-gateway/merge.json` (`AO_GATEWAY_MERGE_CONFIG`). Its
independent kill switch lives in `~/.config/ao-operator-gateway/send.json`
(override with `AO_GATEWAY_SEND_CONFIG`), re-read on every request and **default
off** until enabled by the operator:

```bash
umask 077; mkdir -p ~/.config/ao-operator-gateway
printf '{"enabled": true}\n' > ~/.config/ao-operator-gateway/send.json
```

- Disabling send (`"enabled": false`, or removing/corrupting `send.json`)
  denies only the send route with 403; read routes and the other write routes
  stay up.
- Rotating the token in `merge.json` immediately invalidates the old token on
  every write route.
- **Audit**: every attempt is fsynced to
  `~/.local/state/ao-operator-gateway/send-audit.jsonl` (mode `0600`, or
  `AO_GATEWAY_STATE_DIR/send-audit.jsonl`) before the daemon is called.
  Records include `ts`, `requestId`, `route` (`"send"`), `tokenId` (first 12
  hex of the token SHA-256; null when disabled/unauthorized), `sessionId`,
  `userAuthored`, `messageLength`, `messageSha256`, `outcome` (`attempt`,
  `sent`, `not_found`, `refused`, `upstream_error`, `rejected`, `disabled`,
  `unauthorized`), `status`, and `reason` when rejected. Never contains the
  token, `Authorization` header, or full message body. If the audit file
  cannot be written, the route fails closed with 503.

### Post-deploy verification (separate operator step)

After deploying version `1.4.0` on the tailnet host and enabling `send.json`:

```bash
export GATEWAY_HTTPS_URL='https://<your-tailnet-host>:<port>'
body='{"message":"ping","userAuthored":true}'
# 1. No credential: expect 401 (403 if kill switch is off).
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H 'Content-Type: application/json' \
  -d "$body" "$GATEWAY_HTTPS_URL/api/v1/sessions/<sessionId>/send"
# 2. Other POST routes denied: expect 501.
curl -s -o /dev/null -w '%{http_code}\n' -X POST \
  "$GATEWAY_HTTPS_URL/api/v1/sessions/<sessionId>/conversation/messages"
```

Then via Muse (with the token in Secure Vault): verify a nonexistent session
returns 404, verify an oversized message or extra key returns 400, and send one
approved prompt to an idle worker session to confirm it wakes and acts on it.

## Tests and route approval

Run the standalone contract and HTTP end-to-end tests with Python's standard
library:

```bash
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s operator-gateway/tests -v
```

Tests use local fixtures and a local fake upstream. They do not query the live
daemon, GitHub, Muse, or Tailscale. The project-ID smoke fixtures include
`agent-orchestrator`, `path-of-reasoning`, and lowercase `webpob`; fixture
payloads are synthetic, and tests do not encode live roots or snapshot
freshness.

To approve a new operator-facing endpoint, reviewers must:

1. Add only the exact method/path to `allowlist.json`; never derive permissions
   from the daemon's route registry or add a broad prefix/wildcard.
2. Update the expected route contract in `tests/test_policy.py`, so CI records
   the deliberate policy change and fails if an approved route is missing.
3. Add a positive forwarding case and negative method/path cases in
   `tests/test_gateway_e2e.py`, including encoded and ambiguous forms where
   relevant. Assert upstream status/body pass-through for API errors.
4. Explain the route's read-only purpose and any behavior difference here,
   bump `VERSION`, and obtain independent review of the manifest and tests.
5. After an operator-controlled deployment, run the external HTTPS smoke below.

The CI lane runs the allowlist contract and the gateway-level HTTP tests. It
does not require a live yuworker host or block a code change on future manual
acceptance.

## Versioned package and deployment

`VERSION` is the gateway component version, independent of the daemon's runtime
version. Bump it when the gateway, route policy, service unit, package format,
or install behavior changes. Build a deterministic archive and SHA-256 sidecar
from the reviewed source commit:

```bash
out="$(mktemp -d)"
python3 operator-gateway/package.py "$out"
version="$(cat operator-gateway/VERSION)"
(cd "$out" && sha256sum -c "ao-operator-gateway-$version.tar.gz.sha256")
```

The repository does not publish production releases. The authorized AO release
conductor may carry the archive and checksum from the selected source commit;
the operator installs only that reviewed versioned artifact.

Install or upgrade on the Linux operator host:

```bash
python3 operator-gateway/deploy.py install /path/to/ao-operator-gateway-VERSION.tar.gz
```

Before switching `current` or restarting the service, the deployment manager
checks the sidecar digest, exact archive contents, version, Python syntax,
allowlist structure and regexes, `systemd-analyze verify`, and availability of
the user systemd manager. It stages an immutable release under
`~/.local/lib/ao-operator-gateway/releases/VERSION`, atomically updates the
`current` symlink, then enables/restarts the user service. It checks that the
service is active and listening on loopback `:3311`. If activation fails, it
restores the prior symlink and unit and reactivates the prior managed release.
It keeps older release directories for rollback.

Rollback to an installed version:

```bash
python3 operator-gateway/deploy.py rollback VERSION
```

### One-time migration from the observed transient service

The currently inspected service was created by `systemd-run` and has no
persistent unit file. The installer intentionally refuses to take over while
that transient service is active. Before stopping it:

1. Build and verify the selected archive and checksum.
2. Save the current `ExecStart` value and retain the old gateway script as the
   one-time recovery copy. Do not put its absolute path in this repository.
3. Stop only `ao-operator-gateway.service`; do not stop or restart the AO
   daemon. Keep the existing Tailscale Serve configuration unchanged.
4. Run the versioned installer. It installs the persistent user unit and starts
   the reviewed release on the same loopback port.
5. Run the external HTTPS smoke below. If the first managed version fails,
   stop the new unit and use the saved legacy command/source to recreate the
   transient service on port 3311. Once a managed release is healthy, use the
   versioned rollback command for later upgrades.

This migration may briefly interrupt gateway requests while port 3311 changes
owners. It does not stop agents or change the Tailscale endpoint, port,
authentication, or routing.

## Operator-controlled HTTPS smoke

After deployment, set the existing Tailscale HTTPS origin (including port
8443) locally; do not commit it or place credentials in shell history:

```bash
export GATEWAY_HTTPS_URL='https://<your-tailnet-host>:8443'
for project in agent-orchestrator path-of-reasoning webpob; do
  curl --fail-with-body --silent --show-error \
    "$GATEWAY_HTTPS_URL/api/v1/projects/$project/dependency-graph" |
    python3 -c 'import json,sys; graph=json.load(sys.stdin); required={"projectId","freshness","complete","configuredRoots","issues","edges"}; assert required <= graph.keys(); assert graph["projectId"] == sys.argv[1]; assert sys.argv[1] != "webpob" or graph["configuredRoots"] == []; print(graph["projectId"], "freshness=", graph["freshness"], "configuredRoots=", graph["configuredRoots"])' "$project"
done
```

When `webpob` is unconfigured, its live response should have
`configuredRoots: []`; the command asserts this for the unconfigured case.
Record live roots and freshness as observations only; they are intentionally
not CI expectations. Also verify a denied route and
write method through the existing HTTPS endpoint:

```bash
curl --silent --show-error -o /dev/null -w '%{http_code}\n' \
  "$GATEWAY_HTTPS_URL/api/v1/projects/webpob/config"   # expect 403
curl --silent --show-error -o /dev/null -w '%{http_code}\n' \
  -X POST "$GATEWAY_HTTPS_URL/api/v1/projects/webpob/dependency-graph"  # expect 501
```

Do not use these commands to alter Tailscale configuration. Production
deployment and live acceptance remain operator-controlled.
