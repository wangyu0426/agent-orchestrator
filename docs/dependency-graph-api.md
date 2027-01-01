# Project dependency graph API

`GET /api/v1/projects/{id}/dependency-graph` reads the last complete snapshot
produced by the configured GitHub dependency resolver. It is project-scoped and
read-only: it does not query GitHub, wait for a scan, assign an issue, or launch
a worker. The resolver continues to scan on its configured cadence.

The response comes from the resolver's actual classification pass. It includes
current configured roots, the roots used for the stored snapshot, child and
prerequisite issues, membership and prerequisite edges derived from each root's
manifest, resolver states and
reasons, direct blocker states, linked AO session IDs, and minimal completion
evidence such as a linked PR number or verified merge commit SHA. Issue bodies,
assignee lists, credentials, and raw provider responses are omitted. No field
specifies a next issue or release order.

For a per-issue read model that joins this graph with PR, check, review, and
session evidence, see [roadmap-api.md](roadmap-api.md).

## Snapshot and freshness fields

- `snapshotId` and `observedAt` identify the last complete graph observation.
- `lastAttemptAt` and `lastScanError` describe the latest resolver attempt;
  failed scans do not replace the last complete snapshot.
- `complete` describes the included snapshot. A stale response can still have
  `complete: true`; it means that older graph was complete when observed, not
  that it is current now.
- `configuredRoots` comes from current project configuration. `snapshotRoots`
  identifies the roots observed for the returned graph. A root change marks an
  older graph stale.
- `freshness` is `fresh` while the latest attempt succeeded, roots and resolver
  inputs match, and the observation is within two configured resolver
  intervals. Resolver inputs include the effective GitHub repository, project
  default-branch setting, resolved scan base branch, and no-PR completion
  policy. A change in repository, branch setting, or policy makes the snapshot
  stale until the resolver records a new one. With `defaultBranch: "auto"`,
  the remote default branch is resolved during scans; GET does not query GitHub
  and uses the normal freshness window. It is also `stale` when the latest scan
  failed, roots changed, or the snapshot aged past that window. It is
  `unavailable` until a complete snapshot exists. The default interval is five
  minutes, so the default freshness window is ten minutes.
- `staleReason` gives a stable reason code: `latest_scan_failed`,
  `configured_roots_changed`, `resolver_inputs_changed`, or `snapshot_expired`.
  When no complete snapshot exists, `issues` and `edges` are empty and
  `complete` is false; `scan_failed_without_a_complete_snapshot` may explain
  the unavailable response. `lastScanError` may carry the safe scan error.

The API preserves the resolver's fail-closed bounds: at most 1,000 observed
issues, 10,000 issue edges, and 20 configured roots are stored for a project;
snapshots larger than 4 MiB are not persisted. If a scan exceeds a bound, the
last good snapshot remains available as stale data and the failed attempt is
reported separately.

## Root manifest: the only scheduling graph

Each configured root issue body carries one explicit, versioned YAML manifest.
It is AO's only scheduling graph source: the root is the pipeline definition,
child issues are task definitions, GitHub issue and PR evidence supplies
execution and completion facts, and AO is the deterministic scheduler.
GitHub's native sub-issue and `blocked_by` relationships may remain for humans
but are never read or written by the scheduler, release, intake or plan
publication paths, and there is no fallback to them.

```markdown
Free-form pipeline description (preserved byte for byte).

<!-- ao-dag:begin -->
```yaml
schema: ao-dag/v1
nodes:
  395: []
  396: [395]
  397: [395, 396]
external: [350]
```
<!-- ao-dag:end -->
```

- `nodes` maps every member issue to its prerequisites. Members are the only
  issues AO may release for this root. `external` lists prerequisite-only
  issues of the same repository: they are completion evidence, are never
  assigned by AO, and are not members.
- The parser is strict. It requires exactly one block (marker lines inside
  other code fences are prose), a supported `schema`, bare same-repository
  issue numbers, unique ids, no unknown fields, no YAML anchors, tags or
  nesting, no self or cyclic dependency, no dependency that is neither a member
  nor a declared external, and the root is neither a member nor a dependency.
  Bounds: 500 nodes, 5,000 edges, 100 externals, a 48 KiB block.
- The root body is untrusted text. Only the marker-delimited block is read;
  prose that mentions `Depends on #N` or similar is never metadata.
- Membership is flat. Nested sub-issue trees are not flattened, and a member
  listed by two valid roots is never released (state `ERROR`). A prerequisite
  owned by another valid root uses that root's edges; one owned by no root is
  evidence-only with no edges.
- The semantic revision is the SHA-256 of the canonical manifest text. It is
  reported as `manifestHash` on each graph root and per root in the scheduler's
  `lastCycle.manifests`.

A prerequisite listed as a member by more than one valid root has ambiguous
edges: AO does not choose one manifest. That issue is `ERROR` and so is every
dependent in every root, until the manifests are reconciled.

Steady-state topology cost is one root GET per root per observation; the
graph is built and validated locally, with no per-child or per-edge topology
request. Completion and merge verification (expected base, `noPRCompletionPolicy`)
and the scheduler budgets, backoff, fairness and publication fences are
unchanged.

### Trust boundary and revision approval

Valid YAML is syntax, not authority. A root issue body can be edited by anyone
with write access to the repository, so the manifest hash only *identifies* a
revision. The authority is the owner's configuration: each configured root
carries `approvedManifestHash` (`trackerIntake.dependencyRoots[].approvedManifestHash`),
and the scheduler runs a root only while the manifest in its body hashes to
exactly that value, checked on every observation, every release revalidation
(fresh root read) and every ordinary intake admission, including a retired
root's frozen manifest.

- A root with no approved hash, or whose body no longer matches it (a member
  added, a prerequisite removed, a changed external, any edit), is
  *unapproved*: it fails closed exactly like an invalid root. It releases
  nothing, claims no issue, publishes no project snapshot, and ordinary intake
  of its members is refused (see [Failure modes](#failure-modes)); scheduler
  status reports
  `manifest_invalid` and `lastCycle.manifests[]` shows the observed `hash`
  next to the `approvedHash`. Independent approved roots keep progressing.
- The owner approves a revision with `POST .../dependency-graph/manifest-approval/preview`
  and then the owner route `POST /api/v1/owner/projects/{id}/dependency-graph/manifest-approval`
  (`ao project dependency-graph approve-manifest`; see [Owner writes](#owner-writes)).
  The preview is read-only and returns the exact manifest, its hash, the
  currently approved hash and a short-lived token signed over (project, planner
  identity, root, previous hash, new hash). The approval re-reads the root body
  and fails (`409 DEPENDENCY_MANIFEST_STALE`) if it no longer hashes to the
  approved value or if the stored approved hash is no longer the previous one
  (compare-and-set), and fails (`403`) for another identity, a token for a
  different transition, an expired token, or an identity without repository
  write access. It writes AO configuration only: never a GitHub issue, never
  a native relationship.
- Initial migration is the same operation: the owner publishes the reviewed
  manifest in the root body, then approves its hash. A plan published through
  `preview`/`apply` pins the manifest revision the owner-approved plan derived,
  so it needs no separate approval. Applying a plan never replaces a different
  approved revision of an existing root. Generic project writes (create,
  `PUT /projects/{id}`, `PUT /projects/{id}/config`) cannot set or change
  `approvedManifestHash`: each root keeps its stored value and a root new to the
  config starts unapproved. They cannot remove a registered root either: an
  omitted, partial or empty `dependencyRoots` keeps every stored root. Use
  `ao project dependency-graph remove-root`. Removing the last root publishes
  an empty snapshot, which the resolver keeps current on each cycle. Removing a
  root that is not configured succeeds with `removed: false`.
- Appending to a published manifest has no plan workflow yet (#173); it is a
  human edit of the body followed by `approve-manifest`.

### Failure modes

A missing, duplicate, malformed, conflicting or unapproved manifest fails closed for the
affected root only: that root releases nothing, no new project snapshot is
published while it is invalid (the last complete graph stays readable as stale),
the scheduler reports `manifest_invalid` with the safe parse error, and every
healthy root keeps progressing. An invalid root claims no issue, so its
members cannot be released through another root. While a root is invalid,
tracker intake (plain assigns and scheduled intakes) still gates its members:
those its body lists, and those the last complete snapshot recorded for the
currently approved revision, even if a healthy root also lists them. Other
issues are admitted as ordinary issues. If no
snapshot records an approved root's current revision, its membership is unknown
and intake of every issue no valid root owns fails closed. A root that was never
approved has no members beyond those its body lists. An untrusted root also cannot unblock
another root: while any configured root is invalid or unapproved, a prerequisite
that no trusted (approved) manifest owns is not treated as an edge-less
evidence-only external, because the untrusted root might own it and its edges
cannot be trusted. Such a prerequisite is `ERROR` (reason `prerequisite ownership
cannot be verified`), so dependents in healthy roots are held in observation,
fresh pre-assignment revalidation and ordinary intake alike, from the live root
reads and independent of any cache. Roots with no such prerequisite keep
progressing, and everything recovers once the approved graph is restored or the
owner approves the new revision. Every release attempt re-reads all root
bodies fresh and releases only if the candidate is still a member of exactly
one valid root and its closure is unchanged. The last good graph stays
readable as stale data (`freshness: stale`).

## Scheduler status

When tracker intake is enabled and the project has dependency roots, the
response includes a `scheduler` block with the dependency release scheduler's
live, in-memory state. It is read from the running daemon without calling
GitHub and resets when the daemon restarts. It is absent when tracker intake is
gated off or the project has no dependency roots. Scheduler health is separate
from HTTP liveness: `/healthz` and `/readyz` do not change when the scheduler
is degraded or failing.

Each project cycle has two budgeted phases:

- **Observation** (`budgets.observationTimeoutMillis`, default 4m) reads the
  configured roots, parses each root's manifest, validates release assignees and
  observes every manifest node. A failed or expired observation fails the project
  closed: no snapshot is published and nothing is released.
- **Release** starts only after observation succeeds and is never charged to the
  observation budget. At most `budgets.maxReleasesPerCycle` (default 3) pending
  READY issues are attempted. Each gets its own
  `budgets.candidateTimeoutMillis` (default 60s) for a strict, fresh
  revalidation of its prerequisite closure and root membership before the
  assignment write. Candidates run least-recently-attempted first, then by
  issue number. A failed candidate backs off exponentially from
  `candidateBackoffMinMillis` (1m) to `candidateBackoffMaxMillis` (15m) without
  blocking other candidates. An assignment write failure or an unassignable
  release assignee pauses only that root. A GitHub rate limit pauses the
  scheduler until GitHub's reset.

Cycles never overlap. The worst-case project cycle is the observation budget
plus `maxReleasesPerCycle` candidate budgets (7m with defaults).

Observation serves verified DONE history from a per-project cache. Only closed,
completed issues with merged evidence into the expected base, or closed,
completed issues under the `closed_completed` no-PR policy, are cached. Every
cycle fully re-observes the `rollingRechecks` (default 5) oldest entries, evicts
entries reported by GitHub's issue change feed, and replaces entries with the
release phase's fresh reads. GitHub `updated_at` values are hints only. Cached
evidence never authorizes an assignment: every release attempt re-reads its
candidate, its whole prerequisite closure and every configured root's manifest
from GitHub during that attempt. Nothing read for one candidate is reused for the
next, so a change between two candidates' attempts is always seen.

`scheduler` fields:

- `health` is `healthy`, `degraded`, or `failing`. `reasons` lists stable
  `code` values with a message and, when relevant, an `issue`. Failing reasons
  come first.
  - Failing: `observation_failed` (the last observation failed closed),
    `cycle_overdue` (no cycle completed within two ticks beyond a worst-case
    cycle), `release_stalled` (READY issues exist and every release attempt
    failed for two consecutive cycles).
  - Degraded: `release_failures` (every attempt failed in the last cycle),
    `candidate_backoff` (an issue's last attempt failed), `root_suppressed`,
    `provider_rate_limited`, `ready_waiting` (READY and unreleased for more
    than three ticks), `observation_near_budget` (observation used over 75% of
    its budget), `snapshot_incomplete` (the last cycle published no snapshot
    because a root overlaps a fenced graph publication, or the snapshot could
    not be stored; graph `freshness` is `stale` with `latest_scan_failed`),
    `manifest_invalid` (a configured root's manifest is missing or invalid; only
    that root is held), `change_feed_failed`.
- `running` is true while a cycle for this project is in progress.
- `lastCycle` reports the last completed cycle: `outcome` (`ok`,
  `observation_failed`, `release_failed`, or `partial` when observation and
  releases completed but no snapshot was published), phase durations, GitHub requests per
  phase, `ready`/`attempted`/`released`/`failed`/`deferred` counts,
  `stalledCycles`, `manifests` (each root's manifest `hash`, `nodes`, `edges` and
  safe `error`, all sourced from the root issue body), and `observationCache` statistics (`feedStatus` is always one of `ok`,
  `unavailable`, `failed`, `overflow`, `skipped`; it is `skipped` when the cycle
  failed before the cache was consulted).
- `candidates` lists pending (unassigned) READY issues with `readySince`,
  consecutive `failures`, `lastAttemptAt`, `nextAttemptAt`, `lastOutcome` and
  a safe `lastError`.
- `suppressedRoots` lists roots whose releases are paused and until when.
- `providerBackoffUntil` is set while GitHub rate-limits the scheduler.
- `budgets` reports the effective scheduler bounds.

`ao status` prints one line per project with scheduler status, and `ao doctor`
adds a "Tracker scheduler" section: `PASS` when healthy, `WARN` when degraded,
and `FAIL` when failing, each reason with a suggested next step.
`ao project dependency-graph <id>` prints the full block. The daemon also logs a
`tracker dependency resolver: cycle summary` line per project cycle with the
same measurements.

### Dependency frontier and root lifecycle

`lastCycle.frontier` separates the total historical graph from the active
scheduling working set. It is a derived count and projection, not an
incremental scheduler: every cycle still classifies and publishes the full
graph, including retired roots' frozen history. Retirement only removes the
per-cycle root reads; it does not eliminate historical work (see the measured
~11% request reduction below). It is held in memory only.

| Field | Meaning |
| --- | --- |
| `totalNodes` | Every observed child across configured roots, including completed history. |
| `frontierNodes` | Unresolved (not DONE) children of roots that are **not** retired. |
| `ready`/`running`/`blocked`/`done`/`error` | State counts over all `totalNodes`. |
| `rootsActive`/`rootsQuiescent`/`rootsRetired` | Roots by lifecycle. |
| `retainedRoots`, `reactivated`, `refreshed` | This cycle: retired roots served without root reads, roots returned to full observation, retained history nodes re-verified live. |
| `roots[]` | Per root: `lifecycle`, state counts, `lastVerifiedAt`, `nextAuditAt` (retired only), `reactivationReason`, `reactivatedAt`. |

**Membership.** A node is on the frontier when it is READY, RUNNING, BLOCKED or
ERROR in a root that is not retired. BLOCKED and ERROR nodes are unresolved, so
they never leave. A node leaves only when its root retires, which requires every
child to classify DONE from valid completion evidence (merged PR into the
expected base with a merge commit, or a policy-permitted no-PR completion).

**Lifecycle.** `active` (unresolved work or unverified completion) →
`quiescent` (all children verified DONE, fully observed every cycle) →
`retired` after `rootRetireAfterMillis` (default 15m) of continuous completion
with the whole closure in the verified-DONE cache. A retired root keeps its
frozen snapshot, so published graphs, overlap checks and dependency
classification still include its history and cross-root prerequisites; only the
per-cycle root issue read (and manifest parse) and release-assignee validation
stop; the frozen snapshot carries the root's last valid manifest. Nothing is deleted, closed, unassigned or reconfigured.

**Reactivation** (`reactivationReason`): `audit_due` (every
`rootAuditIntervalMillis`, default 30m, which also bounds detection of changes
the feed does not report, such as a member added to a retired root's manifest),
`change_feed` / `change_feed_overflow` (root or closure node reported changed),
`evidence_invalidated` / `refresh_failed` (a rolling re-verification found a
history node no longer verified DONE, or could not read it), `publication_fence`,
and `child_not_done` (full observation found a child no longer DONE), and
`ownership_overlap` (a child of a retained root is also claimed by another root,
for example after a silent move; the retained root is rebuilt live before the
graph is classified, other roots keep releasing).

**Audit contract.** Every reactivation re-reads and re-parses the root's
manifest live, so membership and edges come from the current root body;
completion evidence stays cached. The audit is complete only when a cycle
finishes that live observation: `lastVerifiedAt` advances then, and the root can
re-retire only after another full retire window. An audit that fails or runs out
of observation budget leaves the root active with `reactivationReason` set and
`lastVerifiedAt` unchanged, and the root is re-read in the next cycle. An
invalidated node reappears as ERROR/BLOCKED/RUNNING in the graph, so already
running work stays visible; AO never kills or undoes it, and dependents of the
invalidated node are re-blocked before any further release.

**Authority.** The frontier is a scheduling hint, never release authorization.
Every release still performs the #167 strict fresh revalidation of the
candidate's closure, expected base, no-PR policy, publication fences and
idempotent assignment. Retired roots can release nothing (every child is DONE),
and external prerequisites of other roots are verified on demand by that
strict revalidation.

**Restart.** Nothing is persisted: a restarted daemon sees every root active
and rebuilds the lifecycle from authoritative state, bounded by the normal
observation budget.

**Measured tradeoffs** (simulator, PoR baseline of four roots / 66 children
with three READY lanes held, 0.7 s/request): a steady cycle costs 111 requests
with retirement versus 125 without, because the active root and the constant
rolling refresh dominate. With 100, 300 and 480 completed nodes (the supported
limit is 500 per root and 1000 per project) the steady cycle stays at 110
requests and the frontier at 21 nodes. Cold start, change-feed overflow and each
audit still read the full history once, and strict release validation still
grows with the closure of a released candidate. Total cost is therefore not
constant; the steady-state cost scales with active work, actual changes and the
rolling refresh.

**Owner BVT checklist (read-only).** After deploying, over several cycles:
1. `ao status` / `ao project dependency-graph <id>` show `frontier.totalNodes`
   unchanged and `frontierNodes` equal to the unresolved nodes you expect.
2. Fully completed roots reach `retired` after about 15 minutes; `nextAuditAt`
   is within 30 minutes.
3. Steady-cycle `observeRequests` is below the pre-upgrade value and does not
   grow as completed history grows.
4. Reopen a completed issue on a scratch repository: the root shows a
   `reactivationReason` within one cycle (feed) or the audit interval.
5. Compare with the deployed #167 baseline before enabling anything further.
   Set `RootRetireAfter` negative in `Config` to disable retirement.

## Edges and states

An edge with `kind: "parent"` runs from `fromIssue` (the root) to `toIssue` (a
member listed in its manifest). An edge with `kind: "blocked_by"` runs from the
dependent issue to its prerequisite as declared in the manifest. Child issues
are the manifest's members; prerequisite issues can be present only because a
manifest edge or `external` entry references them. `root`
scope identifies a configured discovery root when it also appears in the
observed dependency graph.

`resolverState` is one of `READY`, `BLOCKED`, `RUNNING`, `DONE`, or `ERROR`,
using the same classifier as #77. `releaseEligible` is true only when a `READY`
issue is a child of exactly one configured root and is not itself a configured
root. A discovery root or prerequisite-only issue can therefore have
`resolverState: "READY"` while `releaseEligible` is false; clients must use
`releaseEligible` to determine whether the resolver can attempt assignment.
`blockers` contains the resolver's classification of prerequisites that are
not `DONE`. `requiredMergeCommits` contains verified prerequisite commits the
resolver carried forward.
`sessionIds` lists sessions linked to the exact GitHub issue; it does not
derive issue completion from session exit or expose a session lifecycle state.

## Dashboard and Muse gateway integration

Dashboard clients, including Muse, should request the endpoint for a selected
registered project and render `freshness`, `complete`, `observedAt`, and
`lastScanError` alongside the graph. On `stale`, present the returned graph as
the last known complete observation and show its age/error. On
`unavailable`, show that no complete graph is available and do not infer one
from sessions. Do not treat `READY` as a unique next-release choice; multiple
issues may be ready and AO's existing resolver/intake policy remains
authoritative.

The repository-managed operator gateway includes exactly
`GET /api/v1/projects/{id}/dependency-graph` as one bounded GET path pattern,
plus the token-protected [owner writes](#owner-writes).
It does not widen access to other project routes. See
[`operator-gateway/README.md`](../operator-gateway/README.md) for the complete
method/path contract, route approval process, deployment boundary, and smoke
commands. The request follows the daemon's existing access rules: the primary
loopback API remains local, and the opt-in LAN API remains bearer-authenticated.

The CLI offers the same read as `ao project dependency-graph <id>`;
`--json` prints the typed response. The route is also in the generated OpenAPI
contract and TypeScript client.

## Owner writes

Five operations change what AO may release. Each one runs only on an owner route:

| Operation | Daemon route | Gateway route |
| --- | --- | --- |
| Register or update a root | `POST /api/v1/owner/projects/{id}/dependency-graph/roots/{root}/register` | `POST /api/v1/projects/{id}/dependency-graph/roots/{root}/register` |
| Remove a root | `DELETE /api/v1/owner/projects/{id}/dependency-graph/roots/{root}` | `DELETE /api/v1/projects/{id}/dependency-graph/roots/{root}` |
| Approve a manifest revision | `POST /api/v1/owner/projects/{id}/dependency-graph/manifest-approval` | `POST /api/v1/projects/{id}/dependency-graph/manifest-approval` |
| Apply a plan | `POST /api/v1/owner/projects/{id}/dependency-graph/apply` | `POST /api/v1/projects/{id}/dependency-graph/apply` |
| Recover an operation | `POST /api/v1/owner/projects/{id}/dependency-graph/operations/{operationID}/recover` | `POST /api/v1/projects/{id}/dependency-graph/operations/{operationID}/recover` |

People and tools call the gateway. It checks the operator bearer token, the
route's kill switch and the body, writes an audit record, and forwards the token
to the daemon's owner route, which checks it again against the hash in the
gateway's `merge.json`. The daemon reads that file on every request, so rotation
needs no restart. All refusals are `403`:

- `OWNER_ROUTE_REQUIRED`: the same path without `/owner` on the daemon. It
  refuses every caller, the token holder included.
- `OWNER_CREDENTIAL_UNCONFIGURED`: no valid token hash is configured.
- `OWNER_CREDENTIAL_REQUIRED`: the token is missing or wrong.
- `LOOPBACK_ONLY`: the request came through the LAN listener, which never
  serves owner routes (its own block list normally answers `404` first).

`X-AO-Caller-Session` plays no part: sending, omitting or forging it changes
nothing. The graph read, operation reads, plan preview and manifest approval
preview stay on the shared routes for agents. The approval token a preview
returns binds one exact change; it does not authorize the caller.

This separates owners from the routes that agents are given. It is not a sandbox:
a process running as the same OS user can edit the gateway's config file or read
the daemon's database directly.

The CLI commands `approve-manifest` (with approval arguments), `apply`, `recover`
and `remove-root` call the gateway at `AO_OPERATOR_GATEWAY_URL` (default
`http://127.0.0.1:3311`; any other host must be HTTPS) with the token from
`AO_OPERATOR_TOKEN`. They refuse to run inside an agent session. For example,
in a shell that does not record the token:

```bash
read -rs AO_OPERATOR_TOKEN && export AO_OPERATOR_TOKEN
ao project dependency-graph remove-root <project-id> --root 100
unset AO_OPERATOR_TOKEN
```

## Declarative preview and publication

Planner clients can submit a bounded project-scoped graph to
`POST /api/v1/projects/{id}/dependency-graph/preview`. This endpoint performs
provider reads only. It checks that tracker intake is explicitly enabled for
the project, the target repository is the project's configured GitHub
repository, every existing issue belongs to that repository and is an open
issue, the release assignee is valid, the plan is connected to one root and
acyclic, and the projected root body fits its size limit.

Publication makes the manifest block part of the root body: AO creates the new
child issues (unassigned), and the manifest is added after the existing prose,
which is preserved (the operator makes the edit). The preview's `manifest` block
shows the semantic node and edge counts, and `rootBodySha256` binds the approval
to the exact root body that was read. The mutations are `create_issue`,
`publish_manifest` (a human edit of the root body) and `register_root`.
Nothing is written by preview.

The managed publication contract supports a new tree, or one existing root that
has no manifest yet (published by a human edit, see below; a root created by the plan is published the same way), with new flat descendants (every non-root node's
`parentKey` is the root). It rejects an existing manifest on the root (editing a
published manifest is a human edit followed by the normal scheduler read),
nested plans, a root listed as its own prerequisite, existing non-root plan
nodes, and invalid configured roots. External prerequisites are deferred.

Preview and apply fail closed if any configured root's manifest cannot be
read and validated, because capacity is measured from the manifests. Other
limits are 200 nodes, 1,000 explicit edges, 512 KiB per plan, and 64 KiB for
each final new issue body, including AO's recovery marker. The caller-provided
body must leave room for the marker and its separating newlines; Preview
rejects plans whose marked body would exceed the limit.

Each node has a stable `key` and exactly one of `issue` or `newIssue`. Existing
references may use `#123`, `owner/repo#123`, or a GitHub issue URL; they must
resolve to the project's repository. `parentKey` declares membership in the
root's manifest and `prerequisiteKeys` declares prerequisite edges from the node
to each prerequisite. The root node must not have a planned parent. The
completion policy must match the project's existing intake policy. New issue
specifications contain only title and body; AO creates them open and
unassigned.

Example preview request:

```json
{
  "rootKey": "release",
  "releaseAssignee": "alice",
  "completionPolicy": "closed_completed",
  "nodes": [
    {"key": "release", "issue": "#213"},
    {"key": "schema", "newIssue": {"title": "Add schema support"}, "parentKey": "release"},
    {"key": "api", "newIssue": {"title": "Add API support"}, "parentKey": "release", "prerequisiteKeys": ["schema"]}
  ]
}
```

The response includes canonical repository and planner identity, a `planHash`,
provider `snapshotDigest`, expected base, `creationOrder`, proposed additive
mutations, a random `idempotencyKey`, and a short-lived `approvalToken`. The
token binds the project, identity, plan hash, expiry, and exact idempotency key.
Use that same key for the initial apply and every retry; previewing again
creates a new key.
The hash covers the normalized plan, project,
repository, identity, completion policy, base, configured roots, and existing
issue facts used by preview. Any changed fact requires a new preview.

`POST /api/v1/owner/projects/{id}/dependency-graph/apply` accepts that same plan and
requires `approvedProjectId`, `approvedIdentity`, `approvedPlanHash`,
`approvalToken`, and the exact 16-128 character `idempotencyKey` returned by
preview. Apply verifies the token and the fresh preview hash before creating a durable operation. A
retry must use the same project, identity, plan hash, plan, and idempotency key.
After a daemon restart, an already-recorded operation can resume with those
same approval fields and key; the short-lived preview token is not needed once
the durable operation has been created.

AO creates new issues without assignees. GitHub offers no conditional issue
edit, so any AO read-modify-write of an issue body could silently discard a
concurrent human edit. AO therefore never writes a root issue body, whether the
root already existed or this operation created it: after the child issues
exist, Apply returns `state: "applying"` with a `manifestBlock` (the exact
block, with the new issue numbers). The operator adds that block to the root
issue body and retries Apply with the same idempotency key; AO verifies that the
body carries exactly the approved manifest, then registers the root. Prose-only
edits keep the operation waiting; a different manifest in the body is
`needs_repair`. AO does not change assignees, close issues, enable auto-merge,
or write arbitrary repository data.

Apply is not a GitHub transaction. A response with `state: "applying"` means
the operation is durably incomplete and can be retried with its original key.
AO persists each issue-create attempt and the manifest-write attempt before
calling GitHub. Until an attempted create is reconciled to an issue number,
intake and resolver fences also match the unique AO marker in issue bodies. An
issue created before a lost or ambiguous response therefore remains fenced even
if an external rule assigns it; unrelated issues remain eligible for normal
intake. The create is
reconciled by its unique AO marker; if GitHub cannot prove exactly one matching
issue, AO returns
`state: "needs_repair"` and leaves the operation fenced for operator repair.
Neither partial state releases work. Keep the operation ID, response, and
GitHub issue/edge facts when requesting repair. After an operator repairs the
reported GitHub facts, retry the same approved apply request with its original
idempotency key. This moves the operation back to `applying`; AO rechecks the
stored preview preconditions and the root's manifest, and keeps the operation
fenced unless it can publish the verified graph. If the facts still conflict,
the operation returns to `needs_repair`.

### Operator recovery for a stranded operation

An operator with repository write access can inspect a durable operation by its
exact operation ID, or recover that ID by the preview idempotency key if the
apply response was lost:

```text
GET /api/v1/projects/{id}/dependency-graph/operations/{operationID}
GET /api/v1/projects/{id}/dependency-graph/operations/by-key/{idempotencyKey}
```

The operation record shows attempted issue creates, attempted edges, known
issue numbers, the last error, and any prior recovery audit. A terminal
operation is never resumed by another `apply` with its old key.

`POST /api/v1/owner/projects/{id}/dependency-graph/operations/{operationID}/recover`
requires the operation's exact `expectedPlanHash` and `idempotencyKey`, plus a
nonempty audit `reason`. Choose one explicit action:

- `action: "confirm_no_writes"` requires `confirmNoWrites: true`. The operator
  attests that GitHub has no issue or edge writes from this operation. This is
  still required when AO had durably recorded a call attempt but crashed before
  the call; a zero-result marker search is not proof that no issue was created.
  AO records the attestation and changes the operation to `cancelled`, releasing
  the project active-operation slot.
- `action: "quarantine"` is for ambiguous or partial writes. AO searches for
  attempted-create markers and durably quarantines every known attempted-create
  issue and each endpoint of an attempted edge. Any unresolved create marker
  remains a fence in case the issue becomes visible later. AO records the
  operator, reason, attempted writes, affected issue numbers, and unresolved
  create keys; it changes the operation to `quarantined` and releases the
  project active-operation slot. Existing GitHub issues and edges are left as
  they are.

Only affected issue numbers and operation-specific create markers remain
fenced after quarantine; unrelated intake can continue and the project can
accept a new operation with a new preview key. Quarantine does not delete
issues or edges and does not claim the partial graph was reconciled. The
operation audit and quarantines remain durable. AO never chooses either action
automatically.

The CLI equivalents are:

```bash
ao project dependency-graph operation <project-id> --operation-id <operation-id>
ao project dependency-graph operation <project-id> --idempotency-key <key>
ao project dependency-graph recover <project-id> --operation-id <operation-id> \
  --plan-hash <hash> --idempotency-key <key> --reason "verified no provider writes" \
  --confirm-no-writes
ao project dependency-graph recover <project-id> --operation-id <operation-id> \
  --plan-hash <hash> --idempotency-key <key> --reason "partial edge retained" \
  --quarantine
```

## Planner gateway contract

This contract lets Muse or another authorized planner use AO without receiving
GitHub credentials or becoming a second scheduler. It is a contract for such a
planner gateway, not a description of the operator gateway in this repository,
which exposes no preview route and has one operator token rather than scopes. A
planner gateway must enforce three separate, project-scoped scopes:

| Scope | Permitted method and path | Gateway behavior |
| --- | --- | --- |
| `dependency-graph:read` | `GET /api/v1/projects/{id}/dependency-graph` | Read-only dashboard data; never infer a release from sessions. |
| `dependency-graph:preview` | `POST /api/v1/projects/{id}/dependency-graph/preview` | Submit a bounded declarative plan; record the returned project, identity, hash, snapshot digest, and expiry. |
| `dependency-graph:apply` | `POST /api/v1/owner/projects/{id}/dependency-graph/apply` | Present the operator token. Require a separate explicit approval for the exact preview hash and project, bind it to the authenticated planner identity, and supply one idempotency key. |

It must not widen the operator gateway's read-only route allowlist. Preview and
apply must be separately enabled for each authorized planner and project. The
gateway authenticates and authorizes its caller itself, binds that principal
to the preview identity, and forwards only these two exact POST paths to the
local daemon. It must not forward arbitrary URLs, accept a repository or
credential selector outside the plan contract, expose a GitHub token, or turn
the approval token into a reusable general-purpose credential. Do not deploy
or mutate a production gateway as part of this API contract.

Example approval sequence:

1. The planner calls `POST .../preview` with the request above. The gateway
   stores `projectId`, `identity`, `planHash`, `snapshotDigest`,
   `idempotencyKey`, `expiresAt`, and the returned token with its own audit
   record.
2. An authorized human or policy explicitly approves that exact project and
   hash before expiry. The gateway records approver, planner identity, time,
   and the decision. A changed plan or expired preview requires a new approval.
3. The gateway calls the owner `apply` route with the same plan and the exact returned
   token/hash/identity/project/idempotency key.
4. The gateway returns AO's operation ID and state. If state is `applying`, it
   retries only the same body and key. If state is `needs_repair`, it stops
   automatic retries and reports the repair requirement. After an operator
   repairs the reported GitHub facts, an authorized caller may retry the same
   body and key to request reconciliation. A published operation is complete;
   no model or gateway worker schedules follow-up issues.

Example apply body:

```json
{
  "plan": {"rootKey": "release", "releaseAssignee": "alice", "completionPolicy": "closed_completed", "nodes": [
    {"key": "release", "issue": "#213"},
    {"key": "schema", "newIssue": {"title": "Add schema support"}, "parentKey": "release"},
    {"key": "api", "newIssue": {"title": "Add API support"}, "parentKey": "release", "prerequisiteKeys": ["schema"]}
  ]},
  "approvedProjectId": "my-project",
  "approvedIdentity": "alice",
  "approvedPlanHash": "<planHash returned by preview>",
  "approvalToken": "<approvalToken returned by preview>",
  "idempotencyKey": "<idempotencyKey returned by preview>"
}
```

The CLI equivalents are `ao project dependency-graph preview <id> --plan-file
plan.json` and `ao project dependency-graph apply <id> --plan-file plan.json
--approved-identity <login> --approved-plan-hash <hash> [--approval-token
<token>] --idempotency-key <key returned by preview>`. On a retry after the
operation is durable, the CLI may omit `--approval-token`; the same plan,
identity, plan hash, and idempotency key remain required. Preview and apply
print JSON by default so a planner can retain the approval fields without
parsing human-formatted output.
