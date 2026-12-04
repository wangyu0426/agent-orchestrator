# External PR Review Intake

AO supports reviewing explicitly owner-admitted external pull requests using the
existing configured reviewer (for example, Codex Luna Max) without spawning a
native implementation Worker, creating a fake Worker session, or fabricating a
Worker runtime/PID/worktree.

## Security & Scope Boundaries

- **Opt-in only**: External PRs are never globally discovered by the SCM
  observer. Each PR head must be explicitly admitted by the repository owner.
- **Live provider validation**: Admission, triggering, and verdict publication
  validate repository ownership, PR state (open/draft/closed/merged), exact
  `head` SHA, exact `base` SHA, and live GitHub actor identity directly against
  GitHub provider facts. PR body text and labels are correlation only, never
  authority.
- **Reviewer credential separation**: Native Worker App matching is unchanged.
  The reviewer App identity cannot review its own PRs (`ErrSameActor`). If an
  external PR shares a human GitHub account, admission authorizes only that
  specific `(PR, head SHA)` rather than trusting the author globally.
- **No fabricated Worker runtime**: Reviews run in an isolated, review-only
  checkout under `~/.ao/external-reviews/<admission-id>/checkout`. Findings are
  never routed to a nonexistent local worker; operator-facing handoff state is
  exposed via CLI/API.
- **Human merge gate preserved**: Automated approvals never merge PRs or
  substitute for human merge authorization.

## Read-Only Dry-Run Verification

Before admitting or triggering a review, validate live GitHub facts, project
ownership, linked issue scope, and quota-aware reviewer routing in read-only
mode (writes nothing to SQLite, creates no checkout, and posts nothing to
GitHub):

```bash
ao review external admit \
  --project eval-lab \
  --repo wangyu0426/ao-eval-lab \
  --pr 10 \
  --base-sha <40-char-base-sha> \
  --head-sha <40-char-head-sha> \
  --issue "#10" \
  --actor wangyu0426 \
  --dry-run
```

## Explicit Owner Admission & Review

1. **Admit an external PR** (draft PRs may be admitted and observed, but will
   not trigger review until marked ready):

   ```bash
   ao review external admit \
     --project eval-lab \
     --repo wangyu0426/ao-eval-lab \
     --pr 10 \
     --base-sha <40-char-base-sha> \
     --head-sha <40-char-head-sha> \
     --issue "#10" \
     --actor wangyu0426
   ```

2. **Trigger review once ready** (deduped on `(pr_url, head_sha, review_intent)`
   across daemon restarts; defers durably if reviewer quota is unavailable):

   ```bash
   ao review external trigger <admission-id>
   ```

3. **Inspect live status, staleness, findings, publication, and handoff**:

   ```bash
   ao review external ls
   ao review external status <admission-id> --refresh
   ```

   Existing approvals are derived as stale (`approvalStale: true`,
   `headStale: true`) whenever the live PR head advances. Stale, closed, merged,
   or draft PRs never receive GitHub review writes.

4. **Replay degraded publication without rerunning the LLM**:

   Verdicts and inline findings are persisted independently from GitHub
   publication. If a transient GitHub outage marks publication `DEGRADED`,
   replay publication directly from durable storage:

   ```bash
   ao review external replay <run-id>
   ```

5. **Explicit, bounded, auditable manual re-review** (capped at 3 per head):

   ```bash
   ao review external trigger <admission-id> \
     --rereview \
     --reason "Operator verified fixture update and requested second pass"
   ```

6. **Acknowledge operator-pending findings**:

   ```bash
   ao review external ack <run-id>
   ```
