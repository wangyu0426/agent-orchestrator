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

## Reviewer prompt audit and subtractive qualification (#240)

**Assessment date:** 16 December 2026

**Status:** Deterministic prompt and routing checks only. No model-level quality,
token, delivery, owner-time, or cost result was collected. This audit does not
authorize reviewer activation, live provider calls, or rollout.

### Cumulative scope

The serial root delivered the following changes before this reviewer slice:

| Slice | Merged change | What this reviewer audit measures |
| --- | --- | --- |
| #237 / [PR #241](https://github.com/wangyu0426/agent-orchestrator/pull/241) | Pruned obsolete and duplicated agent guidance. | No reviewer prompt source changed. |
| #238 / [PR #259](https://github.com/wangyu0426/agent-orchestrator/pull/259) | Simplified worker and orchestrator standing prompts. | No reviewer prompt source changed. |
| #239 / [PR #266](https://github.com/wangyu0426/agent-orchestrator/pull/266) | Made the daemon own normal automatic review and retry decisions while retaining explicit human review requests. | No reviewer prompt source changed. |
| #240 | Consolidates common reviewer role, evidence, safety, and authority instructions. | The task and system files for each supported reviewer submission mode below. |

Legacy, strict-aware legacy, native, and mixed-queue compatibility paths remain
supported. This slice changes prompt composition and idle restoration guidance;
it does not change plan selection, reducer behavior, admission, or activation.

The reviewer source files were unchanged between the root-start commit
`a647f3366cca57a07e59bac161217be1d155d8f4` and the #240 base
`25cbda270029fcc923200ae5e36a89106673cfdd`. The byte comparison therefore
represents the cumulative reviewer-prompt change from the start of the serial
root through #240. It does not include the separately measured worker,
orchestrator, or `AGENTS.md` instructions from the earlier slices.

### Fixed-input byte audit

`backend/internal/review/prompt_audit_test.go` renders five protocol/queue modes
against full, delta, and full-fallback plans. Its inputs fix the worker/run IDs,
PR URLs, head SHAs, evidence IDs and paths, policy pin, acceptance snapshot, and
plan fields. The task-file count matches the launcher's newline handling. The
system-file count includes the immutable-task-file instruction appended by the
launcher. Counts are UTF-8 bytes; they are not model tokens.

These rows measure the generated task and system files. When `Notify` sends a
task to an existing or restored reviewer, it also includes the current
mode-specific system policy inline before the immutable task-file reference;
that delivery copy is covered by launcher tests but is excluded from the
stored-file byte totals. Neither measurement describes the full provider
conversation context or model token usage.

The delta rows render the existing AO impact plan text for measurement. They do
not enable incremental review or change full/fallback selection.

Reproduce the candidate rows from `backend/` with:

```sh
go test -run '^TestReviewPromptFixedInputSizeAudit$' -count=1 -v ./internal/review
```

The baseline test was run by archiving the root-start commit, copying the audit
test file into that archive, and running the same command there. This allows the
same fixed fixture to exercise the pre-change prompt builder. The unchanged
reviewer sources at #240 base produce the same baseline values.

| Mode | Plan | Task bytes before → after | System bytes before → after | Combined bytes before → after |
| --- | --- | ---: | ---: | ---: |
| Legacy | Full | 4,424 → 3,816 (−608) | 1,684 → 2,041 (+357) | 6,108 → 5,857 (−251; 4.1%) |
| Legacy | Delta | 5,065 → 4,457 (−608) | 1,684 → 2,041 (+357) | 6,749 → 6,498 (−251; 3.7%) |
| Legacy | Full fallback | 4,459 → 3,851 (−608) | 1,684 → 2,041 (+357) | 6,143 → 5,892 (−251; 4.1%) |
| Strict-aware legacy | Full | 6,109 → 4,727 (−1,382) | 1,999 → 2,823 (+824) | 8,108 → 7,550 (−558; 6.9%) |
| Strict-aware legacy | Delta | 6,750 → 5,368 (−1,382) | 1,999 → 2,823 (+824) | 8,749 → 8,191 (−558; 6.4%) |
| Strict-aware legacy | Full fallback | 6,144 → 4,762 (−1,382) | 1,999 → 2,823 (+824) | 8,143 → 7,585 (−558; 6.9%) |
| Native | Full | 5,568 → 3,186 (−2,382) | 1,539 → 2,944 (+1,405) | 7,107 → 6,130 (−977; 13.7%) |
| Native | Delta | 6,209 → 3,827 (−2,382) | 1,539 → 2,944 (+1,405) | 7,748 → 6,771 (−977; 12.6%) |
| Native | Full fallback | 5,603 → 3,221 (−2,382) | 1,539 → 2,944 (+1,405) | 7,142 → 6,165 (−977; 13.7%) |
| Mixed legacy | Full | 6,890 → 5,508 (−1,382) | 1,999 → 2,823 (+824) | 8,889 → 8,331 (−558; 6.3%) |
| Mixed legacy | Delta | 8,172 → 6,790 (−1,382) | 1,999 → 2,823 (+824) | 10,171 → 9,613 (−558; 5.5%) |
| Mixed legacy | Full fallback | 6,960 → 5,578 (−1,382) | 1,999 → 2,823 (+824) | 8,959 → 8,401 (−558; 6.2%) |
| Mixed native | Full | 7,476 → 5,094 (−2,382) | 1,539 → 2,944 (+1,405) | 9,015 → 8,038 (−977; 10.8%) |
| Mixed native | Delta | 8,758 → 6,376 (−2,382) | 1,539 → 2,944 (+1,405) | 10,297 → 9,320 (−977; 9.5%) |
| Mixed native | Full fallback | 7,546 → 5,164 (−2,382) | 1,539 → 2,944 (+1,405) | 9,085 → 8,108 (−977; 10.8%) |

System bytes increase because shared pinned-evidence and failure-hold rules,
plus mode-specific strict/native authority, now live in the system role. The
task file shrinks by more than that addition in every measured mode/plan pair,
so combined deterministic bytes decrease. This is a byte-count result only: no
token savings or change in model behavior is inferred from it.

### Bounded paired evaluation proposal

Use the existing `ao-eval-lab` replay/report structure if it has a suitable
review dataset. The available local `ao-eval-lab` checkout contains no replay
implementation, and this repository's existing qualification review records no
comparative review-policy benchmark. Do not add a second evaluator or use the
worker-task fixtures as review ground truth. If a suitable fixed dataset is not
available, report the paired evaluation as unavailable rather than creating a
new cohort or making live calls.

If separately authorized, bound the comparison to at most 12 already-existing,
sanitized review cases and one baseline/candidate pair per case. Freeze the task,
reviewed head, evidence, model, effort, prompt context, policy, and acceptance
rubric across each pair. Use independently adjudicated material findings and
non-defects where those labels already exist; preserve unknown labels and omit
unjoinable cases from quality denominators while reporting them. Do not retry,
add reviewer passes, activate a mode, or publish effects as part of the
comparison.

Report these outcomes separately:

| Measure | Required evidence | Current result |
| --- | --- | --- |
| Deterministic fixtures | Prompt routing, mandatory schema and identity fields, required/advisory finding routing, pinned plan text, and incomplete/untrusted evidence holds. | Covered by the prompt and launcher tests; see verification. |
| Input/output tokens or quota | Run-attributed counters from both arms, retaining missingness and provenance. | Unavailable; no model call or review-run usage was observed. |
| Safe delivery success | Correct run/head/policy/plan binding, authorized provider effects, no stale publication, and recoverable failure behavior. | Provider delivery was not exercised. Prompt tests prove rendered instructions only. |
| Material defect recall and false approvals | Independent head-specific material-defect and non-defect labels, including silent-miss controls. | Unavailable beyond deterministic fixtures' seeded expectations; no reviewer output was evaluated. |
| Owner interventions and review rounds | Joined review history with decision requests, interruptions, reopens, and all attempts. | Unavailable; no paired review runs were made. |
| Total cost and time | Worker, reviewer, validation, and owner activity plus elapsed time to verified safe acceptance. | Unavailable; no paired review runs were made. |

| Evidence class | Result |
| --- | --- |
| Deterministic fixture outcomes | The fixed prompt audit and mode/plan routing assertions pass; rendered task-plus-system byte totals decrease as shown above. |
| Actual observations | None. No model calls, provider delivery, paired review runs, owner activity, or cost/time observations were made. |
| Hypothesis | Fewer prompt bytes may reduce input usage, but tokenization and model behavior are unmeasured. |

Keep these evidence classes separate in any future report. The existing
CI/manual merge gates and strict admission policy remain authoritative; the byte
result does not qualify a model or authorize rollout.
