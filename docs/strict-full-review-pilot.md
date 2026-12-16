# Strict Full Review Bounded Pilot Runbook (#246 / #248)

Operator guide for configuring, verifying, adjudicating holds on, stopping, and rolling back owner-controlled **Strict Full Review** on a self-hosted evaluation daemon without enabling global strict review. Incremental selection is a separate, default-off owner opt-in limited to the structural-only cohort described below.

## Release boundary and current limits

Ordinary native review can use incremental scope without any of this strict machinery; see [native-incremental-review.md](native-incremental-review.md). That switch is independent and does not alter strict behavior.

- **Default-off**: `AO_STRICT_FULL_REVIEW_ENABLED` and `AO_STRICT_FULL_REVIEW_INCREMENTAL_ENABLED` default to `off`; `AO_STRICT_FULL_REVIEW_COHORT` and `AO_STRICT_REVIEW_RECEIPT_*` default to empty. Incremental selection is effective only when the strict pilot is enabled, the profile is `structural_only`, the PR belongs to the bounded cohort, and the owner has not paused enrollment. CI receipts are not required.
- **No silent legacy fallback**: Enrolled PRs (and PRs with prior strict continuity or active holds) fail closed on missing/revoked owner authority, missing native GitHub App transport, unready configured receipt dependencies, unsupported reviewer harness/transport, stale head/policy, or manual/agent bypass triggers.
- **Authenticated trusted receipts (`#248`)**: When configured, the production daemon (`startSession`) wires `reviewreceipt.Service` (Ed25519 daemon signing key under `$AO_DATA_DIR/strict-receipt-key.json` + configured external Ed25519 public keys, `github_checks` via live SCM observation, and `snapshot_verifier` over an isolated temporary copy of the immutable snapshot). Missing, forged, stale, mismatched, or partial evidence withholds passing receipts and fails closed into a durable hold (`trusted_receipt_unavailable` / `trusted_receipt_unverified`). When unconfigured (`len(Producers) == 0`), `trustedReceiptReady` remains `false` and strict submissions hold with zero external side effects.
- **Owner-selected qualification profile (`#256`)**: `AO_STRICT_FULL_REVIEW_QUALIFICATION_PROFILE` defaults to `receipt_qualified`. The owner may explicitly set it to `structural_only` for a bounded cohort. That profile is pinned into each server-issued authority and review plan, and a PR with strict history cannot switch profiles. It pins **no** CI/check receipt requirement for new runs: `ci-ok` and other CI checks are a merge gate, not a review gate (see "Review and CI are separate signals" below). Checked coverage is reported as reviewer-declared and source-span-backed, not independently verified; only a receipt-requirement carried by a run pinned before this change (`requiredReceiptRequirements`) is still enforced for that run. Other checked coverage is reported as reviewer-declared and source-span-backed, not independently verified. A structurally valid semantic finding can enter the normal verdict and finding ledger without a second semantic receipt. This profile proves source-span identity, authority/policy/scope consistency, and the configured convergence rules; it does **not** prove that the reviewer’s semantic interpretation is correct or that declared coverage was independently inspected.
- **Incremental selection from structural baselines (`#258`)**: `AO_STRICT_FULL_REVIEW_INCREMENTAL_ENABLED` defaults to `off`. When the owner explicitly enables it for the existing bounded `structural_only` cohort, the first full review with complete required reviewer-declared coverage and valid structural assessment can seed a later delta review. An accepted changes-requested assessment can seed the baseline when it retains its findings and obligations. A valid later incremental result may advance that baseline. Declared coverage remains `declared`, and CI status neither gates nor seeds the baseline. Any baseline, ancestry, snapshot, policy/profile, identity, or impact uncertainty continues to force the existing full fallback or fail-closed hold. Independent semantic adjudication and the comparative cost/recall evaluation in [#244](review-qualification.md) remain deferred and are not runtime enablement gates.
- **Evaluation boundary (verified vs pending)**: Automated integration tests exercise the real production `startSession` daemon constructor, real `GitReviewEvidenceStore` snapshots, SQLite ledger/budget/audit triggers, Ed25519 signing/verification, GitHub checks/review HTTP flows, and owner hold adjudication/recovery using local deterministic test doubles for GitHub APIs and model reviewers. Comparative semantic recall and token/cost savings remain deferred under [#244](review-qualification.md) / `#217`, and live end-to-end eval smoke execution remains owner-gated after deployment.

## Prerequisites

1. **Daemon-owned native GitHub App transport**: Configure separate Reviewer and Worker GitHub Apps (`AO_GITHUB_APP_ENABLED=on`, `AO_GITHUB_APP_WORKER_APP_ENABLED=on`, `AO_GITHUB_APP_WORKER_BROKER_ENABLED=on`) so `NativeTransportReady=true`. See [github-review-identities.md](github-review-identities.md).
2. **Owner capability token**: Set the same shared secret (`AO_REVIEW_POLICY_OWNER_TOKEN`, >= 32 characters) in the daemon environment and local operator shell. Loopback-only (`127.0.0.1`), and managed worker/reviewer sessions (`AO_SESSION_ID`) are rejected by all owner authority, strict-pilot, receipt submission/listing, and hold adjudication/recovery routes and CLI commands.
3. **Owner-approved policy source**: Author a valid `reviewcontract.Policy` JSON document with `sourceKind: "owner_config"`, explicit `sourceId`, and `evidenceProducers` matching the configured receipt producers below. Do not modify repo files or edit completed #177 YAML manifests.
4. **Trusted receipt producer configuration** (required for qualifying coverage/findings beyond hold mode): Configure at least one concrete producer (no wildcards `*`) via:
   - `AO_STRICT_REVIEW_RECEIPT_CONFIG_PATH=/path/to/receipt-producers.json`
   - `AO_STRICT_REVIEW_RECEIPT_CONFIG='{"producers":[...]}'`
   - `AO_STRICT_REVIEW_RECEIPT_PRODUCERS='<id>:<kind>:<keyId>=ed25519:<base64-pubkey>,...'`

   Example `receipt-producers.json`:

   ```json
   {
     "producers": [
       {
         "id": "gh-checks",
         "kind": "github-checks",
         "mode": "github_checks",
         "requiredChecks": ["ci/test"],
         "coverageUnits": ["component:backend"]
       },
       {
         "id": "snap-verifier",
         "kind": "verifier",
         "mode": "snapshot_verifier",
         "command": ["/opt/ao/bin/verify-strict-snapshot.sh"],
         "coverageUnits": ["component:static-checks"]
       },
       {
         "id": "ext-attestor",
         "kind": "finding-attestor",
         "mode": "external_ed25519",
         "keyId": "ci-key-2026",
         "publicKey": "ed25519:<base64-public-key>"
       }
     ]
   }
   ```

   If a configured `github_checks` producer lacks SCM credentials or a `snapshot_verifier` executable is missing/non-executable, the daemon marks `trustedReceiptReady=false`, surfaces the exact cause in `receiptReadinessError` / `receiptProducers`, and **refuses** new strict launches (`blocked`) while leaving unrelated legacy PRs untouched.

## Eval-instance configuration (not applied to running hosts)

Set in the isolated evaluation daemon service environment (alongside an isolated `AO_DATA_DIR` / `AO_RUN_FILE`):

```bash
export AO_STRICT_FULL_REVIEW_ENABLED=on
# Optional owner opt-in for the bounded structural-only profile.
export AO_STRICT_FULL_REVIEW_QUALIFICATION_PROFILE=structural_only
# Separate opt-in; omit or set to off to force full review on later heads.
export AO_STRICT_FULL_REVIEW_INCREMENTAL_ENABLED=on
# Narrow cohort syntax (no wildcards): <project-id>[@<canonical-github-pr-url>]=<source-id>
export AO_STRICT_FULL_REVIEW_COHORT="eval-project@https://github.com/owner/repo/pull/123=pilot-policy-v1"
export AO_STRICT_REVIEW_RECEIPT_CONFIG='{"producers":[{"id":"gh-checks","kind":"github-checks","mode":"github_checks","requiredChecks":["ci/test"],"coverageUnits":["acceptance:AC-1"]}]}'
export AO_REVIEW_POLICY_OWNER_TOKEN="<32+-char-owner-secret>"
```

The structural-only example intentionally has no semantic attestor, and the `github_checks` producer is optional: with it absent or not ready, structural-only reviews still launch and record verdicts. The owner-approved policy must list `gh-checks` / `github-checks` as an evidence producer and its required-coverage IDs must include `acceptance:AC-1`. The daemon rejects enrollment if deterministic coverage is absent, unknown, or outside required coverage. If a producer is configured, any receipt it emits is still verified against the exact head; an assessment assertion cannot substitute for one.

Exact `(projectID, canonicalPRURL)` entries take precedence over project-level `<project-id>=<source-id>` entries. Unlisted projects and PRs stay on `legacy` review.

## Activation & bounded live-smoke workflow

1. **Confirm daemon defaults & receipt readiness before enabling**:

   ```bash
   ao review strict-pilot status --json
   ```

   Confirm `"enabled": false` (before enabling), `"incrementalConfigured": false`, `"incrementalEnabled": false`, `"nativeTransportReady": true`, and once receipt producers are configured, `"trustedReceiptReady": true` with each entry in `"receiptProducers"` reporting `"ready": true` and empty `"receiptReadinessError"`. With the incremental toggle on, the status reports `incrementalConfigured: true`; `incrementalEnabled: true` is the effective state and requires the enabled structural-only pilot and ready receipts.

2. **Register owner policy revision**:

   ```bash
   ao review authority register eval-project \
     --source pilot-policy-v1 \
     --policy /path/to/policy.json \
     --reason "Owner opt-in strict full pilot policy for PR #123"
   ```

   Verify active digest and acceptance snapshot:

   ```bash
   ao review authority inspect eval-project --source pilot-policy-v1
   ```

3. **Restart the isolated eval daemon with strict & receipt env vars enabled**, then inspect readiness and PR enrollment:

   ```bash
   ao review strict-pilot status
   ao review ls <worker-session-id>
   ```

   Confirm `StrictReview` on PR `#123` shows `enrollmentState=enrolled`, `effectiveMode=strict_full`, `trustedReceiptSourceReady=true`, `incrementalConfigured=true`, `incrementalEnabled=true`, and `authorityState=active`. Unrelated PRs in the same project show `effectiveMode=legacy`. Set `AO_STRICT_FULL_REVIEW_INCREMENTAL_ENABLED=off` to preserve strict continuity while forcing full review on each new run.

4. **Verify daemon receipts, verdict, native publication, and convergence diagnostics**:

   ```bash
   ao review ls <worker-session-id> --json
   ao review receipt ls <worker-session-id> --run <run-id>
   ao review convergence <worker-session-id> --pr https://github.com/owner/repo/pull/123
   ```

   Expected healthy smoke diagnostics:
   - `ao review receipt ls` lists daemon-signed (`github_checks` / `snapshot_verifier`) and/or external Ed25519 receipts matching `coverageUnitIds`, `runId`, `targetSha`, `planDigest`, and `policyDigest`.
   - `ao review convergence` shows `mode=strict_full`, `coverageOutcome=complete` (or `held` on missing/incomplete checks), `reviewHoldActive=false`, `verdict=approved|changes_requested`, non-empty `githubReviewId`, and clean #57 round budget increment.

   Under `structural_only`, `coverageOutcome=declared` means a verdict was produced from structurally accepted reviewer coverage declarations. Convergence diagnostics include `qualificationProfile`, `declaredCoverage`, `verifiedCoverage`, and `coverageEvidenceState`; the CI unit should appear in both lists, while non-deterministic units appear only in `declaredCoverage`. Review plans and run diagnostics report `baselineRunId`, `baselineSha`, `baselineQualificationProfile`, and `baselineCoverageOutcome` for the selected baseline. These fields preserve the `structural_only` / `declared` evidence label; they do not establish independently reviewed semantic coverage.

   For CI workflows submitting an external Ed25519 signed receipt before assessment submission:

   ```bash
   ao review receipt submit --run <run-id> --file /path/to/signed-receipt.json
   ```

## Owner Hold Inspection, Adjudication & Safe Recovery

When a strict run fails closed into `reviewHoldActive=true`, new strict launches for that PR are fenced until an owner adjudicates from the loopback operator shell:

1. **Inspect durable hold state, current ledger revision, held findings, and receipts**:

   ```bash
   ao review hold inspect <worker-session-id> --pr https://github.com/owner/repo/pull/123 --json
   ```

   Note `revision`, `targetSha`, `currentHeadSha`, `holdReason`, any findings in `state=held`, and the exact immutable commit/snapshot spans.

2. **Adjudicate held findings on the exact held commit** (required before recovering on the same commit; omitted for new-head pushes where prior `held` findings stay as mandatory `PriorFindings`):

   ```bash
   ao review hold dispose <worker-session-id> \
     --pr https://github.com/owner/repo/pull/123 \
     --disposition-id owner-disp-001 \
     --finding <finding-id> \
     --disposition confirmed \
     --expected-revision <ledger-revision> \
     --target-sha <held-target-sha> \
     --evidence /path/to/verified-evidence.json \
     --reason "Confirmed blocking issue; track resolution on next commit"
   ```

   Every `EvidenceReference` in `--evidence` is verified byte-for-byte against the immutable pinned snapshot / Git commit object or daemon trusted receipt store before mutating the ledger. Supported dispositions are `confirmed`, `rejected`, `resolved`, and `deferred` (only when allowed by the pinned policy with containment + accountable role + future expiry).

3. **Authorize fresh strict re-review clearance** (never clears unresolved `confirmed`/`open`/`deferred` obligations, round budgets, or publication receipts, and never forces a verdict):

   ```bash
   ao review hold recover <worker-session-id> \
     --pr https://github.com/owner/repo/pull/123 \
     --adjudication-id owner-recover-001 \
     --expected-revision <current-ledger-revision> \
     --expected-hold-reason "<exact-hold-reason>" \
     --target-sha <held-target-sha> \
     --current-head-sha <provider-current-head-sha> \
     --evidence /path/to/current-head-evidence.json \
     --reason "Author pushed fix commit and CI checks passed; permit fresh strict re-review"
   ```

   If `holdReason` is `verified active exposure`, `--acknowledge-exposure` is required explicitly. Stale revisions, head mismatches, unverified spans, revoked policies, unready receipt dependencies, and unpermitted bypasses are rejected (`409` / `422`).

## Stop gates

Immediately stop new enrollment if any of the following occur:

- Unexpected refusal/blocked state on a target cohort PR (`ao review strict-pilot status` reports non-empty `receiptReadinessError`, `ready=false`, or `authorityState=revoked|missing|invalid`).
- Round budget exhaustion (`Needs owner action` in `ao review ls`).
- Any unexpected duplicate review submission, handoff failure, or daemon crash during review recovery.

## Safe stop & rollback

### 1. Immediate pause without daemon restart (recommended first step)

```bash
ao review strict-pilot stop --reason "Pause strict full pilot enrollment for operator inspection"
```

Verify:

```bash
ao review strict-pilot status
```

What this guarantees:
- Durable SQLite state (`strict_review_pilot_control.enrollment_paused = 1`) takes effect immediately and persists across restarts.
- New/unrelated PRs stop enrolling in strict review and fall back to `legacy`.
- Active owner policy revisions, pinned in-flight runs, finding ledgers, holds, immutable adjudication audit records, trusted receipts, allowances, and round-budget receipts are **preserved**.
- Existing PRs with prior strict continuity or active holds show `enrollmentState=continuity_locked` / `blocked` and still refuse legacy manual/agent bypasses.

### 2. Full configuration rollback

Update the eval daemon env back to:

```bash
export AO_STRICT_FULL_REVIEW_ENABLED=off
unset AO_STRICT_FULL_REVIEW_COHORT
unset AO_STRICT_FULL_REVIEW_QUALIFICATION_PROFILE
unset AO_STRICT_FULL_REVIEW_INCREMENTAL_ENABLED
unset AO_STRICT_REVIEW_RECEIPT_PRODUCERS
unset AO_STRICT_REVIEW_RECEIPT_CONFIG
unset AO_STRICT_REVIEW_RECEIPT_CONFIG_PATH
```

Restart the eval daemon and verify `ao review strict-pilot status` shows `"enabled": false`, `"incrementalConfigured": false`, and `"incrementalEnabled": false`.

### 3. Policy revocation (only when intentionally invalidating in-flight authority)

```bash
ao review authority revoke eval-project \
  --source pilot-policy-v1 \
  --reason "Revoke pilot policy source"
```

Revocation intentionally invalidates future strict launches, hold recoveries, and revalidation against that source (`ErrRevoked`) while preserving historical snapshots and audit records.

### 4. Re-enabling after a pause

```bash
ao review strict-pilot resume --reason "Resume bounded pilot after owner check"
```

## Review and CI are separate signals

`ci-ok` (and any other required CI check) is a **merge gate, not a review gate**. Review and CI are independent signals on the same exact head:

- **Review** (LLM-owned semantics, AO-owned deterministic contract/identity checks) records an approved or changes-requested verdict whenever the structural assessment is valid, exact-head bound, authorized, complete and certain, regardless of CI being pending, failing, missing or unavailable. Invalid, stale, unauthorized or uncertain assessments still fail closed into a hold.
- **CI** gates merge eligibility only, through the existing PR merge-readiness path (`domain.MergeReadiness` / `readyToMerge`) and GitHub required checks. Eligibility needs passing CI observed on the exact current head; pending, missing, failing or wrong-head CI blocks it even for an approved review, and passing CI never overrides a blocking review. CI changes re-evaluate eligibility with no new LLM call and no duplicate provider effect. A new head invalidates head-bound eligibility.
- Approval is not merge authorization and AO does not auto-merge; the owner keeps the final merge decision.

Migration: already-pinned runs are not reinterpreted; a run issued with `requiredReceiptRequirements` keeps enforcing them. New structural-only runs pin none, so no coverage claim or receipt is faked for CI. The `receipt_qualified` profile is unchanged.

### Owner policy migration: remove a CI-only acceptance clause

Dropping receipt requirements does not remove a CI-only **acceptance clause** that an owner policy already carries (for example `structural-ci-v1`'s `ci-green`: "The configured ci-ok check must pass on the exact reviewed head."). Every pinned acceptance clause is mandatory review coverage (`acceptance:<id>`), and a complete review needs every required unit `checked` with real evidence. An honest reviewer cannot do that while CI is pending, and AO neither accepts fake source-span CI evidence nor relaxes that validator. The clause must leave the review policy through an explicit, owner-authorized revision. AO never rewrites a policy on its own, and runs already pinned are never reinterpreted.

Operator steps (local owner shell, owner capability required):

1. Inspect the current revision and note its digest: `ao review authority inspect <project-id> --source structural-ci-v1`.
2. Save the current policy JSON, delete the CI-only entry from `acceptance` (keep every semantic acceptance clause, rule, boundary and allowance), and bump `revision`. Do not edit the repo or a PR-authored file; the owner config is the source.
3. Register it as a compare-and-set revision of the same source: `ao review authority register <project-id> --source structural-ci-v1 --policy policy-v2.json --expected-digest <digest from step 1> --reason "remove CI-only acceptance clause from review scope (#270)"`. A stale digest is rejected (`409`), and the source's `sequence` increases by one.
4. Keep enforcing CI where it belongs: GitHub required checks and branch protection on the exact head. AO only observes and displays provider CI and merge readiness.

Behavior after migration:

- **In-flight and completed runs** keep the policy snapshot, coverage and (if any) receipt requirements they were pinned with. A run launched before the migration still lists `acceptance:ci-green` and is judged under it.
- **New runs** resolve the new revision, so their required coverage has no CI-only unit and they pin no receipt requirement. A valid approved or changes-requested assessment is recorded while CI is pending, failing or missing.
- **Active holds and continuity** are not cleared by the migration. A hold raised under the old revision (such as an incomplete assessment caused by CI-pending coverage) stays active until the owner recovers it with the existing `ao review hold recover` flow on the current head, with verified span evidence, as for any hold. Prior-finding obligations in the ledger carry over unchanged. Profile continuity (`structural_only`) is unaffected because the source id is unchanged.
- To roll back, register another revision restoring the clause; the same compare-and-set rules apply.

`TestDaemonProductionOwnerPolicyMigrationRemovesCIOnlyAcceptanceClause` demonstrates the before and after through the production daemon path.
