# Roadmap read model (`roadmap.v1`)

A read-only, versioned view that joins the dependency resolver's last complete
graph with the pull request, check, review, and session facts AO has already
stored. Dashboards and planners can render one issue card per graph node without
stitching `dependency-graph`, sessions, and PR routes themselves.

It is a projection, not a scheduler. A GET never queries GitHub, scans,
dispatches, assigns, or writes; it reads stored rows only. It adds no table,
poller, or execution authority.

## Routes and authorization

| Route | Purpose |
| --- | --- |
| `GET /api/v1/projects/{id}/roadmap` | Bounded graph snapshot with a stage rollup per issue. Query: `root` (issue number), `limit` (1-200, default 100). |
| `GET /api/v1/projects/{id}/roadmap/issues/{number}` | One issue with every attempt, pull request, and review run. |

Project selection reuses the existing catalog: list projects with
`GET /api/v1/projects`, then pass the project ID. Root selection uses the roots
the response lists (`roots`) and the `root` query parameter, which returns that
issue plus everything reachable through `parent` (root membership) and `blocked_by` (manifest prerequisite) edges (a
shared prerequisite appears once). An unknown root or issue is `404` once a complete graph exists (with no complete graph, a root-filtered snapshot is the same empty `200`); a
malformed query is `400` (`INVALID_ROADMAP_QUERY`).

Authorization is the daemon's existing rule for project GETs: the primary
loopback listener is local and unauthenticated; the opt-in LAN listener
requires its bearer password. The repository-managed operator gateway
allowlist is **not** widened by these routes; exposing them there needs its
own route approval (see `operator-gateway/README.md`). A separate, disabled by
default listener serves only these two routes behind Cloudflare Access; see
[`operator-gateway/cloudflare-ingress`](../operator-gateway/cloudflare-ingress/README.md).

## Contract artifacts

- OpenAPI: `backend/internal/httpd/apispec/openapi.yaml` (`getProjectRoadmap`,
  `getProjectRoadmapIssue`, schemas `RoadmapSnapshot`, `RoadmapIssueDetail`).
  Source of truth is `backend/internal/domain/roadmap.go`.
- JSON Schema (2020-12): `contracts/roadmap/roadmap-v1.schema.json`, derived from
  the OpenAPI components.
- Synthetic examples: `contracts/roadmap/examples/*.json` (fan-in/fan-out,
  blocked undispatched issue, multiple attempts across providers, graph
  unavailable). All data is invented; no URLs, logs, or prompts.

`go test ./internal/service/roadmap` fails if the schema or examples drift from
the implementation. Regenerate with
`UPDATE_ROADMAP_CONTRACT=1 go test ./internal/service/roadmap -run Contract`
after `npm run api`.

Versioning: `version` is `roadmap.v1`. Fields may be added within a version;
renames, removals, or changed meanings need a new version. Consumers must
ignore unknown fields and unknown enum values they do not recognise.

## Graph and freshness

`graph` repeats the resolver's `freshness` (`fresh`, `stale`, `unavailable`),
`complete`, `staleReason`, `snapshotId`, `observedAt`, `lastAttemptAt`, and
`lastScanError` unchanged. When no complete graph exists the response is `200`
with no issues and no evidence is read. Issue states, scopes, blockers, and
edges are the resolver's, including blocked issues AO has not dispatched
(`dispatch: "undispatched"`).

`bounds` reports `limit`, `totalIssues`, `returnedIssues`, and `truncated`.
Truncation keeps the lowest issue numbers (a requested `root` is always kept); `edges` only joins returned issues.
Per issue, detail caps pull requests per attempt at 10 (unfinished first, then merged, then closed, newest first within each, so the rollup's current PR is never the one cut) and review runs per PR at
20, newest first, flagging `pullRequestsTruncated` / `reviewRunsTruncated`; the
resolver already caps linked sessions at 20 (`attemptsTruncated`).

## Stages are evidence, not a lifecycle

`intake`, `implementation`, `build_test`, `review`, `comments_rework`, `ci`,
`human_gate`, and `merge` are presentation groupings. They are not ordered, and
a stage can be satisfied while another is not. Each carries:

- `status`: `not_applicable`, `unknown`, `pending`, `active`, `passed`,
  `attention` (waiting on the worker or a person), `failed`, `error`.
- `evidenceState`: `current`, `stale`, `partial`, `unknown`, `error`.
- `reason`: a stable machine code (for example `checks_for_older_head`).
- `headSha`: the exact PR head the evidence was judged against.
- `observedAt`: when AO stored the evidence (absent when unknown): the PR
  observation for PR-evidenced stages; for `review`, the completion time (start
  time while running) of the runs that decided the stage, never runs for other
  heads; the session row's update time only for `implementation` when no PR
  exists.
- `facts`: small named counters only.

| Stage | Evidence |
| --- | --- |
| `intake` | Resolver state and linked sessions (`awaiting_dispatch`, `blocked_by_prerequisites`, `dispatched`, `completed`). Stale when the graph is not fresh. |
| `implementation` | Per attempt: PR opened, artifact delivered, running, paused on the user (`waiting_for_input`, `blocked_on_decision`; `attention`), or ended without a PR (terminated, or an explicit agent exit). |
| `build_test` | Individual check runs recorded for the exact head. Checks for another head are counted separately (`checks_other_head`) and never satisfy the current head. A check with an unknown status keeps the stage `unknown` (`checks_unknown_status`); skipped checks are non-blocking (a head whose checks are all skipped reports `passed` / `checks_skipped`). An unattributed check beside current-head evidence keeps the stage `unknown` (`checks_partly_unattributed`) unless an attributed check failed or is still running. Checks stored without a commit hash are counted as `checks_unattributed` and are not head evidence (`checks_not_attributed_to_head`). |
| `ci` | The provider's aggregate CI state and its observation time; `stale` when every stored check is for another head. |
| `review` | AO review passes (`reviewRuns`). The newest pass per reviewer harness on the current head decides; the stage is computed from every stored run (only the listed `reviewRuns` are capped); passes with no recorded target are unattributed (`reviews_not_attributed_to_head`), not stale; passes on older heads alone yield `stale`/`reviewed_older_head`. |
| `comments_rework` | Unresolved actionable review threads and active `/ao review-feedback` items; only each reviewer's latest approve/request-changes decision counts, and a changes-requested review on the current head keeps the stage at `attention` (`changes_requested_on_head`) even with no open thread; those on older heads are only counted. `partial` when the provider thread window was capped. |
| `human_gate` | Latest non-bot approve/request-changes decision per author (comment-only reviews are ignored) on the current head; an approval on an older head is `stale`. Approvals do not pass the gate while the provider's aggregate review state is still `required` (`approval_insufficient`) or `changes_requested` (`provider_changes_requested`). A review stored without a head SHA is never current evidence (`reviews_not_attributed_to_head`); the same holds for `comments_rework`. |
| `merge` | Merged, closed, draft, or the stored mergeability. |

A cancelled check on the current head keeps `build_test` at `unknown`
(`checks_cancelled`) even beside passing checks, because AO cannot tell whether
a later run superseded it.

Evidence that cannot be read yields `error` for the affected stages only; the
response still succeeds. If the project's session list cannot be read, the graph
is still returned and issues with linked sessions report `evidence_read_failed`
(their detail `attempts` is empty); undispatched issues are unaffected.

A linked session whose row no longer exists (for example deleted after the last
graph scan) is not dropped silently: the issue stays `dispatched`,
`attemptsUnavailable` counts such sessions, and when no readable attempt remains
its stages report `linked_session_missing`.

When some linked attempt could not be read, or the resolver capped the linked
sessions (`attemptsTruncated`), the summary rollup marks every rolled-up stage
`evidenceState: partial`, including `no_pull_request_among_readable_attempts`, since the unreadable attempt may own a newer PR. The
detail's per-attempt evidence is unchanged.

On the issue summary, `attemptCount` and `pullRequestCount` are lower bounds when
`attemptsTruncated` or `pullRequestsTruncated` is true.

When a stored PR has no head SHA there is nothing to compare evidence against:
`build_test` and `review` report `unknown` (`pr_head_unknown`) and review verdicts
are treated as unattributed, rather than being called stale.

## Attempts, pull requests, and providers

`attempts` lists every session linked to the issue, oldest first, each with its
`harness`, termination and activity state, and its pull requests. Each pull
request has its own `headSha`, six stage records, and `reviewRuns` (reviewer
harness, target SHA, `headCurrent`, status, verdict, trigger source).
`stages` on the issue summary roll up the *current* PR: an unfinished PR
beats a closed one, then the most recently observed.

A provider switch inside one session changes that session's harness in place
and AO keeps no history of the previous one, so only the current harness is
reported. Switches that start a new session appear as separate attempts.

## Not exposed

Raw logs and check log tails, prompts, review/comment bodies, issue bodies,
credentials, provider payloads, and provider or arbitrary URLs. Pull requests
are identified by repository and number. Do not infer a release order from the
response; the resolver and intake policy stay authoritative.
