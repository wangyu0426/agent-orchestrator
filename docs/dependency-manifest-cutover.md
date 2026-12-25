# Dependency manifest cutover runbook

Issue: [#168](https://github.com/wangyu0426/agent-orchestrator/issues/168).
This runbook moves each configured dependency root from GitHub's native
sub-issue and `blocked_by` relationships to the root issue's `ao-dag/v1`
manifest. The manifest format, trust boundary and failure behavior are in
[dependency-graph-api.md](dependency-graph-api.md#root-manifest-the-only-scheduling-graph).

Nothing in this runbook is performed by AO. Every root edit, deployment,
configuration change and assignment is made by the repository owner.

## What changes at cutover

- The scheduler, release, intake and plan-publication paths stop reading native
  relationships entirely. There is no dual-source mode and no silent fallback.
- A configured root with no valid manifest fails closed: it releases nothing
  and `manifest_invalid` is reported. Healthy roots are unaffected.
- **Valid YAML is not authority.** Anyone with write access can edit a root
  body, so a root schedules only the manifest revision its owner approved: the
  root's `approvedManifestHash` in AO configuration must equal the hash of the
  manifest in the body. A root with no approved revision, or whose body no
  longer hashes to the approved one (an added member, a removed prerequisite,
  any other edit), releases nothing, claims no issue and blocks ordinary intake
  of non-members until the owner reviews and approves the new revision (step 2).
  Independent roots keep progressing. There is no native or prose fallback.
- Native relationships are left in place for humans. AO never deletes them.

## Step 1: export and audit (read-only)

`ao-dag-migrate` performs GET requests only. It exports each root's native
membership and blocked-by edges, derives the manifest that reproduces them,
diffs it against any manifest already in the root body, and previews the new
root body. It then judges **release eligibility with the scheduler's own
classifier** (the same code the resolver runs, not a re-implementation) under
both graphs, using identical fresh evidence: each member and prerequisite is
observed once through the production evidence read (linked PR, merge commit,
base) and both graphs are evaluated against it with the project's explicit
policy, expected base, release assignee and live sessions.

```bash
export AO_GITHUB_TOKEN=...   # read access to the repository
cd backend
go run ./cmd/ao-dag-migrate --repo OWNER/REPO --root 213 --root 341 --root 363 --root 394 \
  --no-pr-policy never --release-assignee ASSIGNEE --base main \
  --sessions sessions.json --format json > /tmp/dag-audit.json
go run ./cmd/ao-dag-migrate --repo OWNER/REPO --root 213 --root 341 --root 363 --root 394 \
  --no-pr-policy never --release-assignee ASSIGNEE --format text
```

Use every configured root of the project (`ao project get <id>`); the Program of
Record roots are #213, #341, #363 and #394, and PoR runs `--no-pr-policy never`.
`--no-pr-policy` and `--release-assignee` are required (an audit without them
cannot judge eligibility and fails closed); `--base` defaults to the repository
default branch. `--sessions sessions.json` (`{"397": ["session-id"]}`) marks
issues with a live session RUNNING and checks that none changes owner at
cutover.

The result distinguishes two states:

- `previewReady`: a **pre-publication preview**. The audit is complete, no
  shape is unsupported, no conflict exists, every proposed manifest is valid and
  the scheduler's eligibility is identical under the native graph and the
  *proposed* manifests. It does not authorize cutover. This is the exit-`0`
  condition by default.
- `cutoverVerified`: additionally every root already **publishes** a valid
  manifest identical to the native graph (`matches`), and eligibility is
  identical for the manifests the scheduler would actually run
  (`manifestSource: published`). Pass `--verify-cutover` to make exit `0`
  require it, including that each root's published manifest is its `--approved` revision. Do not cut over until it exits `0` with `--verify-cutover`.

Exit status `1` means a read was incomplete (including any unreadable evidence),
a native shape cannot be represented, a conflict exists, a proposed manifest is
invalid, or eligibility differs between the graphs.

Review the report:

| Field | Check |
|---|---|
| `native.members`, `native.edges`, `native.externals` | Exactly the sub-issues and blocked-by edges you expect. |
| `native.unsupported` | Must be empty. Nested sub-issues, a member blocked by its own root, cross-repository references and cyclic graphs cannot be represented; fix them in GitHub or restructure first. |
| `native.unsupported` for an external | An external prerequisite that no audited root owns and that has native blockers of its own is unsupported: the old resolver followed those blockers, a manifest treats the external as completion evidence only, so cutover would release members early. Add the external to a root as a member (declaring its edges) or remove the dependency. |
| `conflicts` | Must be empty. A member under two roots, or a session whose issue would change owner, needs a human decision. |
| `diff` | The exact node, edge and external additions/removals against the manifest already in the root body. |
| `nativeStates` / `manifestStates` | The production classifier's state per member under each graph. Closed-as-completed without a linked PR is `ERROR` under `never`; merge evidence for the wrong base or otherwise invalid is `ERROR`; a completed prerequisite that is itself blocked (transitively, or across roots) is `BLOCKED`; an issue with a live session is `RUNNING`. |
| `nativeReleasable` / `manifestReleasable` | The members the scheduler would release now: `READY`, open and unassigned. An issue assigned to someone else is an ownership conflict and an issue already assigned to the release assignee is already released; neither is listed. |
| `eligibilityDiffs` | Must be empty: every member where the state or release disposition differs between the graphs. |
| `manifestSource` | `published` (the valid manifest in the root body) or `proposed` (preview only). |
| `proposedBody` | The full root body after embedding the manifest, human prose preserved. |

Flat membership is required. A prerequisite that is a member of another root
is declared under `external` here; AO resolves it using that root's own
manifest edges.

## Step 2: publish and approve the manifests (owner)

For each root, review `proposedBody` and apply it as a normal issue edit. AO
writes none of this. Then approve the exact revision, which is the only thing
that lets the scheduler run it:

```bash
ao project dependency-graph approve-manifest <project> --root 213     # read-only: shows hash, approved hash, token, the manifest
ao project dependency-graph approve-manifest <project> --root 213 \
  --manifest-hash <hash> --previous-hash <approved hash, empty first time> \
  --approved-identity <login> --approval-token <token>
```

The second command is an owner write: it goes through the operator gateway and
needs `AO_OPERATOR_TOKEN` in the owner's shell and `approveManifest` enabled in
the gateway's `dag.json` (see
[Owner writes](dependency-graph-api.md#owner-writes)). `apply`, `recover` and
`remove-root` work the same way.

The approval is a signed, short-lived token bound to the project, planner
identity, root, previous revision and new revision. It fails if the root body
changed since the preview (stale revision), if the approved revision changed
since the preview (stale transition), if the identity differs from the
authenticated planner, or if the planner lacks write access. It writes AO
configuration only, never GitHub. Every later edit to a root body is a new
revision with the same two steps; until then the root schedules nothing. A
plan applied through `preview`/`apply` pins the manifest revision the owner
approved in the plan, so it needs no separate approval.

Re-run step 1 with `--verify-cutover` and one `--approved ROOT=HASH` per root (the
hash you approved): every root must show `approved: true`, `currentState: valid`, `matches: true`, `manifestSource: published` and empty
`eligibilityDiffs`, and `cutoverVerified: true`.

New plans created through `ao project dependency-graph preview/apply` never
write native relationships. Apply returns a `manifestBlock` for the operator
to add to the root body, for existing and newly created roots alike (AO never
writes a root body: GitHub has no conditional edit); retry Apply to register
the root. Appending to a published manifest has no Apply workflow yet (#173):
edit the body, then run `approve-manifest`.

## Step 3: deploy and verify

1. Deploy the build containing this change.
2. `ao project dependency-graph <project>` and `ao status`: each root must show
   a `manifest root #N: ... revision <hash>` line and the scheduler must be
   `healthy`. `manifest_invalid` in `ao doctor` names the root and the safe
   parse error.
3. Run the live BVT checklist below.

## Rollback

Native relationships are untouched, so reverting is a redeploy of the previous
AO build, which reads them again. The manifest block in each root body is
inert prose to the old build.

Caveat: issues created through plan publication after cutover have manifest
edges but no native relationships (the new publisher does not write them). Before
rolling back, compare each root's manifest edges with its native blocked-by
edges (the audit's `native.edges` shows the native side): any member whose
prerequisite appears in the manifest but not natively must be linked by a
human, or it will release without that prerequisite under the old build.

To disable a single root without a deploy, remove its manifest block, make it
invalid, or edit it without approving the new revision: the root fails closed
and releases nothing.

## Request-cost evidence

Measured with the repository's deterministic production-shaped simulator
(`TestSimulatorReproducesProductionObservationCost`,
`TestObservationCostIsBoundedAsCompletedHistoryGrows`,
`TestColdStartConvergesWhenHistoryExceedsOneObservationBudget`,
`TestRequestCostAtLargerSyntheticScale`), identical on both builds, four roots
and the #394-style lanes, with the simulator's fixed per-request latency.
"Before" is the parent commit, "after" is this change.

| Scenario | Before | After |
|---|---|---|
| Production-shaped cold cycle (45 DONE) | 419 requests, 4m53s | 266 requests, 3m06s |
| Steady cycle, 45 DONE | 122 requests, 1m25s | 66 requests, 46s |
| Steady cycle, 400 DONE | 122 requests, 1m25s | 66 requests, 46s |
| Steady cycle, 1600 DONE | fails closed at the observation bound (9 requests) | 66 requests, 46s |
| Native topology requests (`sub_issues`, `parent`, `blocked_by`), 45 DONE cold | 70 + 6 + 89 | 0 |

Steady-state topology cost is one root GET per root per observation, asserted
by `TestSteadyStateTopologyRequestsScaleWithRootsNotChildren` (exactly one read
per root per warm observation, zero native request kinds at 45 and 400 history).
Release revalidation intentionally re-reads every configured root per candidate
(a safety recheck), which is counted in the release phase, not in observation.

## Live BVT checklist (owner-run, nothing automated)

1. [ ] `ao-dag-migrate` with the project's real `--no-pr-policy`, `--release-assignee`, `--base` and `--sessions` exits `0` for every configured root (`previewReady`); report archived.
2. [ ] Each root body edited to the reviewed `proposedBody` and its revision approved with `approve-manifest`; re-audit with `--verify-cutover` exits `0` (`cutoverVerified: true`, `matches: true`, empty `eligibilityDiffs`).
3. [ ] Build deployed; `ao status` shows every root's manifest revision equal to its approved revision and the scheduler `healthy`.
4. [ ] **Compare actual READY/release eligibility under equivalent conditions:** with the same policy, base, assignee and sessions, `ao project dependency-graph <project>` shows node and edge counts per root equal to the audit, and its READY/`releaseEligible` set equals the audit's `manifestReleasable` (and `nativeReleasable`) for every root. Any difference is a blocker, not a note.
5. [ ] Daemon log shows no `/sub_issues`, `/dependencies/blocked_by` or `/parent` requests in a full cycle (compare `observeRequests` to the table above).
6. [ ] Negative test on a throwaway root: break its manifest (duplicate block). `ao doctor` shows `manifest_invalid` for that root only; other roots still release; restore the block and confirm recovery on the next cycle.
7. [ ] Concurrent-edit check: edit a root body while a release is pending; the candidate is not released against the stale graph.
7a. [ ] Unauthorized-edit check on a throwaway root: add a member, then remove a prerequisite, without approving. `ao doctor` shows `manifest_invalid` naming the unapproved revision, that root releases nothing and ordinary intake of non-members is refused, other roots keep releasing; approve the revision and confirm the change takes effect on the next cycle.
8. [ ] Plan Preview on a throwaway root shows the semantic node/edge diff with zero writes; Apply returns a `manifestBlock`, adding it to the root body and retrying publishes, prose preserved, new issues unassigned, and AO makes no root-body write.
9. [ ] Rollback rehearsal on a non-production project per the section above.
10. [ ] No auto-merge, assignment or configuration change was made by AO during the run beyond normal release assignment.
