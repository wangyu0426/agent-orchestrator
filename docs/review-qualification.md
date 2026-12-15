# Comparative review qualification status (#244)

**Assessment date:** 15 December 2026

**Status:** Not qualified for policy selection or rollout.

**Scope:** Read-only review of the #243 diagnostics contract, existing AO and
GitHub review records, the sanitized PoR #721 trace, and the available
`ao-eval-lab` benchmark snapshot.

No live reviewer or shadow policy was run. Strict or incremental review was not
enabled. This report does not authorize a cohort, pilot, deployment, or change to
the existing CI and manual merge gates.

## Evidence reviewed

The #243 convergence API summarizes persisted runs, plan and policy state,
reviewed heads, finding transitions and states, round number, and durable
escalation. It records the reviewer harness, but reports model, effort, and task
context as missing. Its usage projection is explicitly `missing` with reason
`run_level_worker_and_reviewer_usage_not_attributed`. The projection does not
claim quality, safe acceptance, or cost.

The `GET /reviews` read surface retains AO run IDs, target SHAs, status, verdict,
trigger source, and provider review IDs. In the inspected local runtime it
allowed the following record-level reconciliation. The newer
`GET /reviews/convergence` route returned 404 because that daemon process
reported a 13 December 2026 start, before the #243 change; it was not restarted
or upgraded for this assessment.
The counts below therefore use the existing review list and GitHub's read-only
review records, not a live #243 diagnostic response.

| Evidence | Observed or recorded result | What it supports | What it does not support |
| --- | --- | --- | --- |
| AO [PR #92](https://github.com/wangyu0426/agent-orchestrator/pull/92) | 17 complete AO runs; each had a distinct provider review ID. All 17 IDs matched the 17 GitHub REST review IDs. All 17 submissions requested changes and covered 17 distinct heads. | An exact run-to-submission join is possible for this trace. | No model/effort/task match, run-attributed usage, independent adjudication, active owner time, or policy comparison. |
| AO [PR #117](https://github.com/wangyu0426/agent-orchestrator/pull/117) | GitHub has 10 submissions: 3 approvals and 7 changes requests on 10 heads. The inspected AO session has one cancelled run and no provider review ID, so none of the 10 submissions joins to that run. | The provider history and one local attempt are separately observable. | The local record does not explain the other submissions; do not infer their AO attempt identities or attribute their effects. |
| PoR [PR #721](https://github.com/wangyu0426/path-of-reasoning/pull/721) | The existing sanitized audit records five formal submissions and 11 root inline comments. Its retrospective classification marks 3 reported witnesses initial and 8 late (7 high-confidence late). The first-to-last submission interval is 56m59s. | A bounded, manually reconstructed event trace and candidate witness set. | Complete ground truth, exact AO attempt attribution, active compute time, owner minutes, safe-acceptance time, or a population rate. The interval is elapsed time, not work time. |
| Existing fixed synthetic replay | `review-drift.md` reports 3 false approvals / 3 missed material IDs for the baseline versus 1 / 1 for strict, with five strict holds, excluding #721. Both arms miss the silent negative control. The refined late-then-clean fixture changes from `CH` to `CCA`; the #721 counterfactual changes from `CH` to `CCH` and models one decision request in each arm. | Deterministic outcomes for the stated oracle and assumptions. | Measured reviewer behavior, recall outside those fixtures, actual interruptions, cost, or safe completion. These are the existing document's synthetic results, not newly collected observations. |
| `ao-eval-lab` | The checked `origin/main` snapshot (`9859e5a`) contains offline session-convergence and coding-task replay benchmarks. Its five coding-task fixtures are marked `owner_approved: false`. It has no comparative review-policy or owner-time benchmark. | A suitable existing offline lab and replay/report structure to extend after scope approval. | A reviewer-policy result or an approved historical cohort. The AO #92 coding-task fixture is not the AO #92 review trace. |

The local #117 difference is a missing join, not evidence that GitHub's 10
reviews were unrecorded or that AO made 10 attempts. The prior PoR and AO history
in [`review-drift.md`](review-drift.md) remains useful as event evidence, but
does not supply adjudicated labels for every eligible head.

## Joinability assessment

| Required evidence | Current state | Minimum needed before comparative scoring |
| --- | --- | --- |
| Authoritative run / submission | Partially joinable. AO #92 joins 17/17 by provider review ID; AO #117 joins 0/10 from the inspected local attempt. The diagnostic projection exposes `runId` but not `githubReviewId`; the existing review list supplies that crosswalk where persisted. | Preserve a stable run/attempt ID, provider review ID and receipt state, exact PR identity, reviewed head/base, retry/cancel state, and timestamps in one evaluation export. Keep unmatched records visible. |
| Model, effort, task context | Missing from the run record and diagnostic projection. Harness alone is not an equivalent model/context setting. | Capture provider/model ID, effort, frozen task and prompt/context digest, policy digest, reviewer harness, and full/incremental/fallback mode at launch. Do not retain raw prompts for this comparison. |
| Worker and reviewer usage | Missing per run. Existing usage facts are bound to native sessions and model events, not to an authoritative review attempt; the diagnostic marks run-level worker and reviewer usage missing. | Join usage events to worker and reviewer attempt IDs. Include failed, cancelled, retried, and validation attempts; retain token/cost provenance and unknown fields. Do not treat absent events as zero. |
| Adjudicated ground truth | Missing for the historical AO traces. PoR #721 has retrospective static classifications, not a complete independent label set. Synthetic fixtures have explicit oracles only for their seeded cases. | Blindly adjudicate material witnesses and non-defects per head, preserve disagreement as unknown, and record the earliest reproducible head and verified resolution. Include silent-miss and adversarial controls. |
| Owner burden | Active owner minutes, actual interruptions, and time waiting are not measured. Review timestamps and comment counts cannot separate reading, investigation, response, or waiting. | With owner approval, record distinct decision requests, actual interruptions/reopens, opt-in active reading/investigation/response minutes, and wait separately. Include zero-activity eligible cases. |
| Safe acceptance and total cost | No joined cohort measures time to safe acceptance or combined worker, reviewer, validation, and owner cost. A merged PR or an approval alone is not the acceptance endpoint. | Bind eligibility, all attempts, verified resolution of material obligations, required CI and manual gates, and the observation horizon to one cohort/task key. Include failed attempts and report the owner-minute rate sensitivity. |

## Minimal collection proposal for owner approval

Before collecting or scoring a pilot cohort, the owner should approve the exact
cohort, collection window, privacy boundary, rubric, comparison margins, and stop
gates. The following fields are a proposal for that decision, not authorization
to add telemetry or enable a policy:

1. **Attempt crosswalk:** one stable task/cohort key; AO run and attempt IDs;
   PR, base and reviewed head; policy/plan digest and mode; attempt lifecycle;
   provider review ID and verified submission receipt. Keep retries and failed
   attempts as separate rows.
2. **Comparable context:** provider/model ID, effort, reviewer harness, and
   immutable task/context digest. Record only digests and bounded metadata needed
   to check equivalence; omit raw prompts and source content.
3. **Usage:** link existing worker and reviewer usage events to their attempt
   IDs. Retain token counters, cost estimate and pricing version, source and
   measurement provenance, and per-field missingness. Include validation work
   and failed attempts in total cost.
4. **Independent truth:** blinded, head-specific labels for material witnesses,
   non-defects, severity, earliest reproducible appearance, and verified
   resolution. Keep uncertainty and adjudicator disagreement explicit. Track
   discovery recall separately from effective blocking recall.
5. **Owner activity and outcome:** distinct decision request, interruption,
   acknowledgement, reopen, active minutes by approved activity category, and
   passive wait. Bind these to eligible PRs and the verified safe-acceptance
   endpoint, including cases that do not complete within the horizon.

Until approved production owner-time telemetry exists, a blinded timed exercise
on sampled decision packets may estimate active decision effort. Report it
separately from observed interruptions, production waiting, and cohort owner
minutes; it cannot fill those missing values.

Use the existing `ao-eval-lab` for an offline paired review-policy evaluator;
do not add a second supervisor or introduce shadow effects. The lab's current
benchmarks measure session convergence or worker task replay and need a
separately approved review-policy dataset and scoring rubric.

## Qualification protocol after approval

1. Freeze the incumbent full-review behavior, independent adjudication rubric,
   eligible cohort, equivalence rules, follow-up horizon, owner-minute rate,
   uncertainty method, margins, and stop gates before viewing candidate
   results. Treat the #217 sample floors (100 eligible PRs and 50 adjudicated
   material witnesses per class) and 14-day windows as calibration proposals,
   not universal requirements.
2. Run offline fixed fixtures and sanitized historical traces first. Compare
   incumbent full review, hold-first, batching-only, a configurable late
   exception on full input, and only then qualified impact selection. Keep task,
   model, effort, evidence, and budget equivalent across arms. Separate observed
   history, synthetic classifications, and counterfactual decisions in every
   output. Do not launch additional live reviewers.
3. Cover reviewer-invented rules, advisory churn, omitted unresolved findings,
   A/B recurrence, unchanged callers, late severe findings, base/policy changes,
   model/context switches, restart, round-three changes requested, publication
   and retry, and clean convergence. Include the silent-miss negative control,
   severity/alias/overflow attacks, invalid or omitted evidence, static-only
   witnesses, hold/expiry/rollback, stale/duplicate/crash/receipt cases, and the
   #57 exhaustion oracle. Check ordered recovery compatibility and ensure
   rollback cannot downgrade pending obligations to permissive legacy behavior.
4. Report discovery and effective blocking recall separately; false approvals;
   late discovery; severity inflation; new, omitted, repeated, resolved and
   reopened findings; unnecessary IDs, packets and non-actionable rework; review
   rounds; distinct decision requests and actual interruptions; active owner
   minutes per eligible PR (including zeroes), p90 active minutes per decision,
   and wait; autonomous safe acceptance; time to safe acceptance; and combined
   worker, reviewer, validation, and owner cost. Show denominators, missingness,
   failed attempts, censored cases, and uncertainty intervals. Do not optimize
   approval rate or infer savings from fewer sends.
5. Stay offline or shadow if evidence is sparse or inconclusive. Qualification
   fixtures require zero known protected bypasses, stale/incomplete approvals,
   lost obligations, duplicate effects, or unsupported-label authority. Any
   live pilot needs a separate owner-approved release, no material recall loss
   beyond approved margins, and no worsening owner burden, safe completion, or
   total time/cost. Preserve existing CI and manual merge gates.

For the earlier policy rationale, synthetic replay details, candidate thresholds,
and rollback constraints, see [`review-drift.md`](review-drift.md). The typed
diagnostic contract and its missingness semantics are documented in
[`review-assessments.md`](review-assessments.md).
