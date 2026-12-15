# Proposed spec: Self-hosted AO Control Plane V0

Date: 2026-12-15. Status: **Draft for owner review**, not approved for implementation.
Baseline: [fork main at c5b88a2e9aefe59b4ab419f9bbd82a011bfedea1](https://github.com/wangyu0426/agent-orchestrator/tree/c5b88a2e9aefe59b4ab419f9bbd82a011bfedea1).
Scope: replace dependence on the upstream AO account and SaaS control plane with an independently operated, minimal identity and node-discovery service. Retain local execution and support the forthcoming UI redesign. Owner requested this specification directly on fork main; no issue creation, DAG registration, worker dispatch, migration or deployment is authorized.

## 1. Motivation and decision

AO currently combines a capable local execution daemon with a separate upstream SaaS product. Our fork has its own DAG scheduling, quota policy, review evidence, credential broker and Execution OS V2 roadmap. Recreating upstream hosted compute, billing and organizational features would add an unnecessary second product. Removing all remote coordination would also discard useful machine discovery and cross-device access.

Proposed direction: replace upstream identity and host-directory services, remove unused SaaS product branches from our redesigned UI, and keep the local daemon as the authoritative execution controller. The new service is called the **Fleet Control Plane** (FCP) in this document to distinguish it from the local execution control daemon in V2. Naming is provisional.

**Core invariant: the FCP is optional for local execution.** Stopping it, losing network access to it, or expiring an FCP login must not stop already authorized local work, revoke local agent credentials, or prevent local operation through the existing supported local interfaces. Remote access must still enforce its own authentication and authorization; offline operation is not a reason to fail open.

## 2. Current dependency evidence

| Current surface | Evidence | Proposed disposition |
| --- | --- | --- |
| AO account OAuth / refresh / callback | [cloud-auth.ts](../../frontend/src/main/cloud-auth.ts): WorkOS PKCE, rotating token, packaged callback via upstream domains | Replace with independently configured identity; remove upstream defaults and callbacks from our distribution |
| Upstream Cloud API | [config.go](../../backend/internal/config/config.go): default api.aoagents.dev; [cloud-client](../../packages/cloud-client/README.md) and [contract](../../contracts/cloud/openapi.yaml) | New narrow, versioned FCP contract; do not clone private server |
| Cloud feature gates | [useCloudGate.ts](../../frontend/src/renderer/hooks/useCloudGate.ts), AO_CLOUD_OFFERING / AO_LOCAL_OFFERING | Useful temporary migration seam, not proof of zero upstream traffic |
| Machine directory and fixed tunnel | [account-remote-hosts.ts](../../frontend/src/renderer/lib/account-remote-hosts.ts), [named_tunnel.go](../../backend/internal/mobilebridge/named_tunnel.go), [self-hosted remote guide](../self-hosted-remote.md) | Replace directory; retain direct pairing and operator-owned network endpoint |
| Headless account linking | Existing remote-host link/device-code workflow described in self-hosted remote guide | Replace account enrollment flow, preserve manual pairing fallback |
| Remote authentication | Existing opt-in authenticated mobile listener and per-device pairing; [remote guide](../self-hosted-remote.md), [identity ADR](../adr/0003-unauthenticated-identity-probe.md) | Reuse and harden as needed; never expose primary loopback API |
| Product telemetry and updater/distribution | [telemetry](../telemetry.md), desktop startup, release and bootstrap paths | Preserve local metrics; inventory and eliminate upstream service traffic and unintended updater fallback |
| Agent/provider logins and GitHub authorization | Local agent accounts, [GitHub App broker](../github-app-credential-broker.md) | Separate trust domains; retain native provider authentication |

Existing remote guide explicitly says desktop remote host discovery requires AO sign-in, while direct host pairing does not. Removing the OAuth screen alone therefore does not establish a working local-only desktop remote flow. The upstream account directory may distribute a shared scoped host credential across devices. The new directory should not inherit that trust arrangement by default.

This is a source-based design, not an exhaustive network or API call inventory. Existing cloud-server internals are not available in the fork. No live authentication, offline tests, packet capture, or mobile build was run.

## 3. V0 product scope

- A single operator, with multiple independently registered AO installations and multiple operator devices.
- Own identity issuer (or explicitly configured trusted issuer), client sign-in/sign-out, session expiration and revocation; reuse established authentication libraries/protocols rather than invent cryptography.
- Enrollment and discovery of nodes: human-readable name, stable installation identity, verified network endpoint, coarse capability and last-seen status.
- Direct, individually authenticated Desktop/Web/Mobile access to a registered node using its existing local API and supported REST/SSE/WebSocket transports. Web client is a candidate for the UI redesign, not a V0 requirement to ship three new clients.
- Local pairing and direct connection remain supported without FCP login, including recovery when the directory is unavailable.
- Explicit device and node revocation; owner-visible audit of enrollment and access changes.
- Local-only distribution remains valid when no FCP is configured. Remove upstream defaults and no silent fallback.

Out of scope: billing, organizations/tenants, hosted sandboxes, cloud filesystem or chat history replication, central provider credential store, proxying every prompt or terminal stream, fleet scheduling, remote worktree migration, cross-node failover, shared quota reservations, automatic merge/deploy, HA, Kubernetes and a general-purpose identity platform. Resource inventory and dev-rag-service links are future optional read-side integrations, not V0 execution prerequisites.

## 4. Topology and authority

```mermaid
flowchart TB
  U[Operator desktop/mobile/future web]
  I[Configured identity issuer]
  F[Fleet Control Plane: directory and enrollment]
  N1[AO Node A: local execution authority]
  N2[AO Node B: local execution authority]
  U -->|sign in| I
  U -->|authenticated discovery| F
  N1 -->|scoped registration and heartbeat| F
  N2 -->|scoped registration and heartbeat| F
  U -->|direct authenticated API and streams| N1
  U -->|direct authenticated API and streams| N2
```

Each AO node is one installation/data directory with its own stable identity, execution daemon, SQLite store, registered projects, worktrees, scheduler, quota, evidence and agent credentials. FCP does not own or duplicate task, attempt, controller, PR, review or merge state. A directory entry is a location hint, never evidence that a runtime is alive or authorized to execute. No automatic rescheduling or takeover on missed heartbeat.

| Fact / decision | Authority |
| --- | --- |
| Operator authentication | Configured issuer; FCP validates issuer, audience, expiry and subject |
| Node enrollment / directory membership | FCP, based on explicit owner-approved enrollment |
| Endpoint ownership / peer verification | Node proves its enrolled identity; client verifies expected host and authenticated transport |
| Device access to node | Node-local grant and revocation; FCP membership alone is not a node credential |
| Task admission / manifest / quota / review | Existing node daemon and approved local policy |
| Agent and SCM credentials | Existing provider-native and node-local credential broker boundaries |
| Local durable facts and recovery | Existing local SQLite and V2 execution contracts |

FCP is not a reverse proxy by default. A node may register a reachable private address or operator-managed TLS endpoint. A node behind NAT without a reachable endpoint is listed but not magically connected. Do not turn the primary unauthenticated 127.0.0.1 listener into a public or VPN API. Preserve the separate authenticated listener, route restrictions and current exact identity exception. Prefer trusted VPN with secure transport or operator-controlled TLS ingress to that authenticated surface. See [tunnel ADR](../adr/0004-cloudflare-tunnel-for-remote-mobile-access.md) for TLS termination and buffering tradeoffs; own domain does not imply end-to-end encryption.

## 5. Proposed contracts (semantic sketch, not approved route names)

| Record | Minimum semantics |
| --- | --- |
| Operator | Stable issuer + subject; local display label optional; email is not authority |
| Client device | Opaque device ID, owner, public key or equivalent protected credential binding, status, created/revoked timestamps |
| Node | Opaque stable ID, enrolled identity/key, owner, label, enrollment generation, reported version/capabilities, verified endpoint references, last-seen timestamp |
| Enrollment | Single-use, short-lived challenge bound to operator, intended node and generation; explicit confirmation; no credential in URLs/logs |
| Node access grant | Node ID, device identity, allowed scope, expiry/revocation and proof; never interchangeable with FCP or provider tokens |
| Audit | Actor, operation, subject, timestamp, outcome, correlation ID; no secrets or raw source/conversation content |

Candidate API: current identity; create/confirm enrollment; list/rename/remove nodes; node-authenticated heartbeat/endpoint update; device list/revoke. Use explicit idempotency for enrollment and administrative mutations, generation checks for replacement, versioned schemas and bounded payloads. Node identity is not its hostname, IP, OS PID, or transient daemon boot ID. Detect copied installation identity or conflicting enrollment and require owner repair; do not silently replace a live host.

Choose a simple persistent FCP store (SQLite is a candidate for single-instance V0) and single service deployment. Go is a plausible fit but not an approved language/framework selection. Reuse mature OIDC authorization-code/PKCE and device enrollment primitives where appropriate. Client applications must not contain issuer secrets. Store refresh/device secrets in protected local storage; no plaintext fallback, no tokens in renderer, logs or URLs. FCP tokens, node registration credentials and node access credentials have separate audiences and cannot be substituted.

## 6. Access lifecycle and failure semantics

1. Operator configures their issuer/service and signs in; an unconfigured installation stays local-only.
2. Node generates its own enrollment identity; operator confirms enrollment through a bounded one-time flow. FCP stores node public identity and directory record, not provider credentials or SQLite data.
3. Node reports a permitted endpoint and heartbeat with node-scoped authentication. Directory marks stale/unknown explicitly.
4. Client discovers node, independently verifies node identity and establishes a node-specific device grant through approved pairing. V0 may require one manual pairing per device/node; seamless automated scoped grant issuance is deferred unless separately designed and verified.
5. Client accesses node directly. Node enforces permissions and revocation. Discovery does not grant control.
6. Operator removes/revokes a device or node. Removing a directory record and revoking live node access are different effects: report pending/unconfirmed revocation when the node is unreachable, and do not claim access is revoked until node enforcement is observed. Bound remote grants by expiry; no offline extension of expired grants.
7. FCP loss: cached verified endpoint plus still-valid node grant may allow direct access; stale entries are clearly labeled, no new unverified enrollment or grant. Existing local and already-authorized execution continues. Local operator can always recover/revoke node access through trusted local control.

Use per-device credentials instead of sharing the upstream account-wide host bearer across all devices. This is a proposed improvement, not an assertion that the existing per-device code covers every desktop and mobile path.

## 7. Migration and deletion strategy

- Inventory all upstream calls across backend, desktop main/renderer, mobile, bootstrap/update, telemetry, push notifications, OAuth callbacks and build/runtime configuration. Classify required local functionality, replace, delete or explicit optional third-party dependency. Record actual egress, not just grep matches.
- Exercise a clean local-only baseline with Cloud offering disabled and upstream SaaS endpoints blocked. This is a temporary characterization profile, not the target dual-product UI.
- Add the narrow FCP contract and fixture service, then one client + one real node enrollment/direct pairing flow. Expand to multiple nodes and devices only after that works.
- Migrate remote connections through fresh enrollment and per-device pairing. Preserve existing AO node data, session IDs, worktrees and local provider logins. Never import upstream OAuth tokens, send them to the new issuer, or silently reuse shared host credentials. Revoke/retire old account linking only through explicit owner-authorized migration and truthful outcome reporting.
- Remove upstream SaaS-specific UI, Cloud project/session branches, billing, organization, hosted provider connections, proxy IPC, WorkOS dependency, old API routes/clients and related code when actual consumers have been removed. Some shared models/tests may remain useful; retain only justified local functionality. Do not delete historical applied SQLite migrations or rework unrelated runtime behavior. Check installer, app scheme, signing/update provenance and upstream contract CI; any replacement of release channels is separate from this document.
- No published binary should send upstream account/host data or use upstream OAuth, hosted API, product telemetry or release service implicitly. Optional external GitHub/model provider/VPN access is explicitly separate. Preserve local usage, quota and delivery metrics. A user-selected tunnel/identity provider is not an upstream AO dependency.

Rollback uses a compatible prior client/node artifact and backup, with explicit endpoint configuration. Do not automatically re-enable upstream auth or traffic; do not restore revoked credentials or roll back an incompatible database. Qualify mixed versions or provide clear unsupported-version errors. Existing local clients must continue working during migration.

## 8. Relationship with existing roadmap

- [Execution OS V2](../execution-os-v2/README.md), [design](../execution-os-v2/design.md), #186/#188: V2 owns one local daemon writer, task/attempt identity, durable effects, host lifetime and recovery. This proposal adds optional discovery across independent installations only; it does not supersede V2 or activate deferred distributed execution.
- #141: existing deployment authority remains local and owner-approved. FCP cannot restart or deploy nodes.
- #177/#236: review convergence and harness reduction remain independent.
- [Structural complexity spike](../research/structural-complexity-spike-2026-12-15.md): avoid introducing a duplicate provider capability or identity authority. Reuse existing ports and explicit identity semantics.
- UI redesign: replace Local/Cloud product split with Node + Project + Task/Session views. A node being remote from the client does not make it a hosted Cloud worker. Selectively port upstream provider/runtime improvements rather than obligating full SaaS parity. Keep documentation of removed features and upstream sync cost.

## 9. Qualification / proposed acceptance

| Scenario | Required outcome |
| --- | --- |
| Fresh install without FCP or upstream credentials | Local project, spawn, chat/terminal, DAG intake, quota and review flows work subject to their independent provider/GitHub prerequisites |
| Upstream SaaS DNS/HTTP blocked | Same local behavior; zero attempted upstream AO OAuth/API/product telemetry/update requests in exercised paths, with capture evidence |
| FCP stopped during active tasks | No interruption of local worker execution, authorized release, review or persistence caused by FCP loss |
| Two nodes with overlapping project/session labels | Correct identity and routing; no cross-node state or credential confusion |
| Two devices, revoke one | Revoked device denied by node, other retains valid access; unreachable revocation visibly pending until enforcement |
| Replay, wrong audience, expired challenge/token, cloned node ID | Fail closed; no duplicate enrollment, grant or unintended node replacement |
| Endpoint changes, stale directory, network interruption | Reverify identity; no secret forwarding to wrong host; bounded retries; existing local operation unaffected |
| Remote client REST/SSE/WS | Authentication, streaming, reconnect and revocation verified on selected transports; no unauthorized primary listener access |
| Upgrade / migration / rollback | Existing data and native provider bindings preserved; explicit version support and no fallback to upstream endpoints |
| Local telemetry / logging | Metrics remain available; no secrets, raw prompts or credentials in directory/audit; remote exporter disabled unless separately authorized |

Use fake issuer/node fixtures for deterministic tests, isolated scratch data, a disposable Linux headless pilot, and actual client/transport tests before any live rollout. Test sign-in/out, account expiry, app cold start, bootstrap and update paths, not just a running daemon. Report platform gaps and distinguish repository inspection, test results and live evidence. No production changes or live model expenditure authorized here.

## 10. Owner review decisions

1. Is identity V0 single-operator only? Is an existing independently controlled OIDC issuer available, or do we need a separate identity service?
2. Select direct VPN/TLS endpoint policy, permitted external providers, and whether named tunnel support is needed at all.
3. Approve manual per-device pairing for V0 versus designing centrally brokered short-lived grants; choose revocation/expiry expectations and recovery procedure.
4. Select initial client (desktop or new web UI) and required mobile compatibility; decide whether push notifications are explicitly deferred.
5. Choose repository/deployment placement, service storage, backup, release provenance and distribution/update ownership.
6. Approve actual upstream feature deletion list, compatibility/sync approach and sequence relative to UI redesign and #188. Assess size after call-site inventory, not from file count alone.

Suggested delivery order after review: dependency and egress inventory + baseline; minimal identity/directory contracts; first enrollment and direct access; multi-node/device and outage qualification; UI/SaaS removal; migration/distribution verification. These are proposed slices, not issued cards or an approved dependency graph. FCP remains optional even if no remote feature is configured.
