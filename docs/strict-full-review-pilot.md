# Strict Full Review Bounded Pilot Runbook (#246)

Operator guide for wiring, verifying, stopping, and rolling back owner-controlled **Strict Full Review** on a self-hosted evaluation daemon without enabling global strict review or incremental selection.

## Release boundary and current limits

- **Default-off**: `AO_STRICT_FULL_REVIEW_ENABLED` defaults to `off`, `AO_STRICT_FULL_REVIEW_COHORT` defaults to empty, and incremental selection (`AllowIncrementalReviewSelection`) remains hardcoded `false` in daemon wiring.
- **No silent legacy fallback**: Enrolled PRs (and PRs with prior strict continuity or active holds) fail closed on missing/revoked owner authority, missing native GitHub App transport, unsupported reviewer harness/transport, stale head/policy, or manual/agent bypass triggers.
- **Current production qualification blocker (`TrustedReceiptProvider`)**: Production daemon wiring passes `trustedReceipts = nil` into the review engine because no authenticated external receipt producer is wired yet. In live production runs with `strict_full` enabled, submitted assessments fail closed into a durable hold (`coverageOutcome=held`, `holdReason` / qualification note `trusted_receipt_unavailable`), emitting **no** verdict, **no** GitHub review, **no** round-budget debit, and **no** worker handoff until an authenticated receipt producer and hold-adjudication workflow are added.
- **Evaluation boundary**: Deterministic daemon integration tests use synthetic fixtures and fake transports to prove admission, pinning, fail-closed qualification, idempotent replay, round budgets, and rollback invariants. They do **not** prove semantic recall or cost savings; broad rollout and incremental review remain owner-gated on [#244](review-qualification.md).

## Prerequisites

1. **Daemon-owned native GitHub App transport**: Configure separate Reviewer and Worker GitHub Apps (`AO_GITHUB_APP_ENABLED=on`, `AO_GITHUB_APP_WORKER_APP_ENABLED=on`, `AO_GITHUB_APP_WORKER_BROKER_ENABLED=on`) so `NativeTransportReady=true`. See [github-review-identities.md](github-review-identities.md).
2. **Owner capability token**: Set the same shared secret (`AO_REVIEW_POLICY_OWNER_TOKEN`, >= 32 characters) in the daemon environment and local operator shell. Managed worker/reviewer sessions (`AO_SESSION_ID`) are rejected by all owner authority and pilot control endpoints and CLI commands.
3. **Owner-approved policy source**: Author a valid `reviewcontract.Policy` JSON document with `sourceKind: "owner_config"` and a specific `sourceId`. Do not modify repo files or edit completed #177 YAML manifests.

## Eval-instance configuration (not applied to running hosts)

Set in the isolated evaluation daemon service environment (alongside an isolated `AO_DATA_DIR` / `AO_RUN_FILE`):

```bash
export AO_STRICT_FULL_REVIEW_ENABLED=on
# Narrow cohort syntax (no wildcards): <project-id>[@<canonical-github-pr-url>]=<source-id>
export AO_STRICT_FULL_REVIEW_COHORT="eval-project@https://github.com/owner/repo/pull/123=pilot-policy-v1"
export AO_REVIEW_POLICY_OWNER_TOKEN="<32+-char-owner-secret>"
```

Exact `(projectID, canonicalPRURL)` entries take precedence over project-level `<project-id>=<source-id>` entries. Unlisted projects and PRs stay on `legacy` review.

## Activation & smoke workflow

1. **Confirm daemon defaults before registering cohort/enabling** (from local operator shell with `AO_REVIEW_POLICY_OWNER_TOKEN` set):

   ```bash
   ao review strict-pilot status --json
   ```

   Confirm `"enabled": false` (before enabling), `"incrementalEnabled": false`, and check `"nativeTransportReady"`.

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

3. **Start/restart eval daemon with `AO_STRICT_FULL_REVIEW_ENABLED=on` and `AO_STRICT_FULL_REVIEW_COHORT=...`**, then inspect readiness:

   ```bash
   ao review strict-pilot status
   ao review ls <worker-session-id>
   ```

   Confirm `StrictReview` shows `enrollmentState=enrolled`, `effectiveMode=strict_full`, `incrementalEnabled=false`, and `authorityState=active`. Unrelated PRs in the same project show `effectiveMode=legacy`.

4. **Inspect strict run behavior & convergence diagnostics**:

   ```bash
   ao review convergence <worker-session-id> --pr https://github.com/owner/repo/pull/123
   ```

   Inspect `mode`, `coverageOutcome`, `reviewHoldActive`, `holdReason`, `outstandingFindings`, and round numbers. Without a wired `TrustedReceiptProvider`, `ao review ls` reports `trustedReceiptSourceReady=false` and submitted strict assessments enter `coverageOutcome=held` with zero external side effects.

## Stop gates

Immediately stop new enrollment if any of the following occur:

- Unexpected refusal/blocked state on a target cohort PR (`ao review ls` shows `effectiveMode=blocked` for a reason other than the expected `trustedReceiptSourceReady=false` hold boundary).
- Policy drift or stale-authority error (`ao review strict-pilot status` reports `authorityState=revoked|missing|invalid`).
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
- Active owner policy revisions, pinned in-flight runs, finding ledgers, holds, allowances, and round-budget receipts are **preserved**.
- Existing PRs with prior strict continuity or active holds show `enrollmentState=continuity_locked` / `blocked` and still refuse legacy manual/agent bypasses.

### 2. Full configuration rollback

Update the eval daemon env back to:

```bash
export AO_STRICT_FULL_REVIEW_ENABLED=off
unset AO_STRICT_FULL_REVIEW_COHORT
```

Restart the eval daemon and verify `ao review strict-pilot status` shows `"enabled": false` and `"incrementalEnabled": false`.

### 3. Policy revocation (only when intentionally invalidating in-flight authority)

```bash
ao review authority revoke eval-project \
  --source pilot-policy-v1 \
  --reason "Revoke pilot policy source"
```

Revocation intentionally invalidates future strict launches and revalidation against that source (`ErrRevoked`) while preserving historical snapshots for audit.

### 4. Re-enabling after a pause

```bash
ao review strict-pilot resume --reason "Resume bounded pilot after owner check"
```
