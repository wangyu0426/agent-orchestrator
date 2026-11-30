# Project dependency graph API

`GET /api/v1/projects/{id}/dependency-graph` reads the last complete snapshot
produced by the configured GitHub dependency resolver. It is project-scoped and
read-only: it does not query GitHub, wait for a scan, assign an issue, or launch
a worker. The resolver continues to scan on its configured cadence.

The response comes from the resolver's actual classification pass. It includes
current configured roots, the roots used for the stored snapshot, child and
prerequisite issues, parent and native `blocked_by` edges, resolver states and
reasons, direct blocker states, linked AO session IDs, and minimal completion
evidence such as a linked PR number or verified merge commit SHA. Issue bodies,
assignee lists, credentials, and raw provider responses are omitted. No field
specifies a next issue or release order.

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

## Edges and states

An edge with `kind: "parent"` runs from `fromIssue` (parent) to `toIssue`
(child). An edge with `kind: "blocked_by"` runs from the dependent issue to its
blocker. Child issues are those in a configured sub-issue tree; prerequisite
issues can be present only because a blocker edge references them. `root`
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

The repository-managed read-only operator gateway includes exactly
`GET /api/v1/projects/{id}/dependency-graph` as one bounded GET path pattern.
It does not widen access to other project routes. See
[`operator-gateway/README.md`](../operator-gateway/README.md) for the complete
method/path contract, route approval process, deployment boundary, and smoke
commands. The request follows the daemon's existing access rules: the primary
loopback API remains local, and the opt-in LAN API remains bearer-authenticated.

The CLI offers the same read as `ao project dependency-graph <id>`;
`--json` prints the typed response. The route is also in the generated OpenAPI
contract and TypeScript client.
