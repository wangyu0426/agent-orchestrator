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
- Native relationships are left in place for humans. AO never deletes them.

## Step 1: export and audit (read-only)

`ao-dag-migrate` performs GET requests only. It exports each root's native
membership and blocked-by edges, derives the manifest that reproduces them,
diffs it against any manifest already in the root body, compares release
eligibility under both graphs, and previews the new root body.

```bash
export AO_GITHUB_TOKEN=...   # read access to the repository
cd backend
go run ./cmd/ao-dag-migrate --repo OWNER/REPO --root 213 --root 341 --root 363 --root 394 \
  --format json > /tmp/dag-audit.json
go run ./cmd/ao-dag-migrate --repo OWNER/REPO --root 213 --root 341 --root 363 --root 394 --format text
```

Use every configured root of the project (`ao project get <id>`); the Program of
Record roots are #213, #341, #363 and #394. Optionally pass
`--sessions sessions.json` (`{"397": ["session-id"]}`) to check that no issue
with a live session changes owner at cutover.

Exit status: `0` only when the audit is complete and ready. `1` means a read
was incomplete, a native shape cannot be represented, a conflict exists, or a
proposed manifest is invalid. Do not cut over until it exits `0`.

Review the report:

| Field | Check |
|---|---|
| `native.members`, `native.edges`, `native.externals` | Exactly the sub-issues and blocked-by edges you expect. |
| `native.unsupported` | Must be empty. Nested sub-issues, a member blocked by its own root, cross-repository references and cyclic graphs cannot be represented; fix them in GitHub or restructure first. |
| `native.unsupported` for an external | An external prerequisite that no audited root owns and that has native blockers of its own is unsupported: the old resolver followed those blockers, a manifest treats the external as completion evidence only, so cutover would release members early. Add the external to a root as a member (declaring its edges) or remove the dependency. |
| `conflicts` | Must be empty. A member under two roots, or a session whose issue would change owner, needs a human decision. |
| `diff` | The exact node, edge and external additions/removals against the manifest already in the root body. |
| `nativeStructurallyReleasable` vs `manifestStructurallyReleasable` | A structural comparison, **not** runtime release eligibility: open members whose prerequisites are complete transitively, where complete means closed as completed with all of its own prerequisites complete. It ignores the project's no-PR completion policy, merge evidence into the expected base and assignee/ownership state, so use it to spot graph differences. For a root without a manifest yet, review the native set against what you expect. |
| `proposedBody` | The full root body after embedding the manifest, human prose preserved. |

Flat membership is required. A prerequisite that is a member of another root
is declared under `external` here; AO resolves it using that root's own
manifest edges.

## Step 2: publish the manifests (owner)

For each root, review `proposedBody` and apply it as a normal issue edit. AO
writes none of this. Re-run step 1: every root must show `currentState: valid`
and `matches: true`, with equal `nativeStructurallyReleasable` and `manifestStructurallyReleasable`.

New plans created through `ao project dependency-graph preview/apply` never
write native relationships. Apply returns a `manifestBlock` for the operator
to add to the root body, for existing and newly created roots alike (AO never
writes a root body: GitHub has no conditional edit); retry Apply to register
the root.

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

To disable a single root without a deploy, remove its manifest block or make it
invalid: the root fails closed and releases nothing.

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

1. [ ] `ao-dag-migrate` exits `0` for every configured root; report archived.
2. [ ] Each root body edited to the reviewed `proposedBody`; re-audit shows `matches: true` for every root.
3. [ ] Build deployed; `ao status` shows every root's manifest revision and the scheduler `healthy`.
4. [ ] `ao project dependency-graph <project>`: node and edge counts per root equal the audit; the graph's `releaseEligible` set (the authoritative runtime result) is consistent with `manifestStructurallyReleasable`; investigate any member that is structurally releasable but not `releaseEligible`.
5. [ ] Daemon log shows no `/sub_issues`, `/dependencies/blocked_by` or `/parent` requests in a full cycle (compare `observeRequests` to the table above).
6. [ ] Negative test on a throwaway root: break its manifest (duplicate block). `ao doctor` shows `manifest_invalid` for that root only; other roots still release; restore the block and confirm recovery on the next cycle.
7. [ ] Concurrent-edit check: edit a root body while a release is pending; the candidate is not released against the stale graph.
8. [ ] Plan Preview on a throwaway root shows the semantic node/edge diff with zero writes; Apply returns a `manifestBlock`, adding it to the root body and retrying publishes, prose preserved, new issues unassigned, and AO makes no root-body write.
9. [ ] Rollback rehearsal on a non-production project per the section above.
10. [ ] No auto-merge, assignment or configuration change was made by AO during the run beyond normal release assignment.
