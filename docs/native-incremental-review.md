# Native Incremental Review (#273)

Full versus incremental decides **what the reviewer looks at**. It does not decide how a verdict is qualified. This runbook covers the ordinary native review path, which can use incremental scope with strict qualification turned off.

## Ownership

| Owner | Responsibility |
| --- | --- |
| AO | Deterministic scope selection, immutable evidence snapshots, exact-head and run identity binding, ancestry and impact planning, bounded fallback to full review. |
| Reviewer (LLM) | Semantic review and its conclusion. |
| GitHub | Required checks and merge protection. AO adds no check verifier and never merges. |
| Owner | The final merge decision. |

No CI receipt, acceptance clause, owner policy or qualification profile is needed. CI state is never a prerequisite for scope or verdict.

## Configuration

One independent switch, default off:

```sh
AO_NATIVE_REVIEW_INCREMENTAL_ENABLED=on   # off|on
```

It takes effect only when daemon-owned GitHub App native review submission is configured (`ghAuth.nativeReviewer`), because baselines are recorded through that authorized path. Without it the switch does nothing.

It is independent of `AO_STRICT_FULL_REVIEW_*`. Strict enrollment, `AO_STRICT_FULL_REVIEW_INCREMENTAL_ENABLED` and the qualification profile keep their existing meaning and are unchanged.

## What happens when it is on

1. **First review of a PR is full.** The run gets a server-selected `reviewPlan` with `native` provenance, mode `full`, and coverage outcome `pending`.
2. **The baseline is the verdict commit.** When the reviewer's `ao review submit` result passes the existing native checks (run, worker, repository, PR, exact head, evidence), the daemon commits the verdict and, in the same transaction, sets the plan's coverage outcome to `recorded`. That run is a valid native baseline.
3. **Provenance is `reviewer_declared`.** AO verified identity, head, and scope. It did not verify the review's conclusion or coverage. A provider comment or approval that AO did not record through its own submission is never a baseline.
4. **A later eligible head gets a bounded incremental plan** reusing the existing ancestry check, impact planner, and bounded snapshot. The plan is persisted with the run; the reviewer receives only the selected scope and the carried findings.
5. **The existing round limits still apply** (see `automatic-review-round-budgets.md`). The incremental chain is also capped at 5 consecutive incremental runs; the next run is full.

### Baseline is the newest recorded review of the PR

The baseline is the newest recorded run (complete or delivered, verdict set) for that PR. It is valid only if all of these hold. Otherwise the run is `full_fallback` with the reason in `reviewPlan.fallbackReason`:

- it is a native-plan run, not strict and not an older legacy run (`baseline_not_native`)
- it was committed through the authorized daemon submission (`baseline_submission_unauthorized`)
- its coverage outcome is `recorded` and its evidence matches its plan (`baseline_coverage_untrusted`)
- the scope contract label matches (`policy_changed`)
- same reviewer harness (`reviewer_harness_changed`)
- same canonical PR, source repository, base, merge base and gitlinks
- the baseline commit is an ancestor of the new head and its objects are present (`baseline_not_ancestor`, `missing_objects`, `impact_uncertain`)
- the impact planner can bound the scope (`cross_cutting_change`, `impact_plan_unavailable`, `active_finding_scope_unknown`, overflow reasons)
- the chain is under the cap (`incremental_chain_limit`)
- the operator did not request a full review (`operator_requested_full`)

### Invalidation

A baseline stops being usable when any condition above stops holding. This includes a force-push that removes the baseline from history, a base or merge-base move, a change to the repository or submodule pins, a different reviewer harness, a run that did not complete, and a bump of the scope contract label (`ao-native-review-scope/v1`). An intervening legacy or strict review also interrupts the chain because the newest recorded run is no longer a native run. Nothing is repaired in place; the next run is full and becomes a new baseline.

### Findings and obligations

Outstanding findings are tracked independently of whether a run may anchor incremental scope. A scope invalidation (policy label, harness, base, a legacy run in between) is not a resolution: the full fallback still carries every outstanding finding, with its ID and body, into the plan and the reviewer handoff.

- AO derives the obligations by walking the PR's recorded runs from newest to oldest. An approved run clears them: that verdict is the reviewer's explicit, recorded declaration. A changes-requested run keeps everything it inherited and adds its own inline comments. A native run already folds in its history; older legacy runs are walked until an approved or native run is reached.
- A changes-requested run with no inline comments adds its body as a body-level finding, even when other findings are already outstanding. Restating the same text does not duplicate it, because finding IDs are stable across runs.
- **Omission never resolves a finding.** A later changes-requested run that mentions fewer findings still carries all earlier ones. A closed GitHub thread, a missing comment, or the reviewer's silence changes nothing.
- A source-located finding forces its file into the incremental scope. A body-level finding cannot be scoped, so the run falls back to full (`active_finding_scope_unknown`).
- If stored findings are unreadable or exceed the bound of 50, the trigger is refused rather than dropping obligations.

### Strict boundaries (unchanged)

The native path runs only after the existing strict refusals have passed. Turning the switch on does not:

- affect a PR enrolled in strict full review: its runs stay strict (`StrictPlanDigest` set, no `native` plan)
- bypass an active hold: a held PR still refuses legacy and native triggers
- bypass strict continuity: a PR that has ever carried a strict run or ledger stays strict-only
- downgrade or relax any strict validator, qualifier or incremental gate

Strict qualification is not retired by this card. Decide that separately after evidence from native operation.

## Rollout

1. Confirm native GitHub App review submission works on the host (a normal native review posts and hands off).
2. Set `AO_NATIVE_REVIEW_INCREMENTAL_ENABLED=on` and restart the daemon.
3. Trigger a review on a test PR. Expect `mode: full`, then `coverageOutcome: recorded` after submission.
4. Push a follow-up commit and trigger again. Expect `mode: incremental`, a populated `baselineRunId`, and the carried findings listed in `reviewPlan.native.carried`.
5. Inspect any `full_fallback` reason in the review-run API (`reviewPlan.fallbackReason`); the reasons are listed above.

## Rollback

Set the switch to `off` and restart. New runs get no scope plan and use the unchanged legacy native flow. Existing runs and their recorded plans remain valid history. A run already launched with a native plan can still be submitted while native GitHub review is configured, and is refused otherwise. No data migration is needed, and re-enabling later starts a fresh full review unless the newest recorded run is still a valid native baseline.
