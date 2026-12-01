# One-Shot Scheduled Tracker Intake

One-shot scheduled tracker intake lets the project owner pre-authorize a specific tracker issue with an explicit `notBefore` admission instant (RFC3339 with timezone offset, stored as a UTC instant) and optional worker route constraints (harness, model, effort, and fallback policy).

## Admission semantics

- **Hard `notBefore` gate**: Before `notBefore`, neither scheduled intake nor ordinary tracker intake will spawn a session for the issue.
- **Time alone is not permission or quota**: At or after `notBefore`, the intake observer rechecks that the issue is still open and authorized (matches the project's configured `trackerIntake.assignee`), passes dependency and concurrency gates, and has fresh, non-exhausted quota for an allowed route.
- **Codex-only / no spillover**: By default (`--allow-fallback=false`), specifying `--harness codex` restricts admission strictly to Codex and never spills over to AGY or other configured fallbacks.
- **Strict quota coverage**: All returned applicable windows must be fresh and available. Quotum must include both session and weekly windows for Codex/Claude; AGY's model-group binding must enumerate applicable quota buckets. Missing coverage defers rather than guessing. Scheduled fallback is an admission-time choice; no unchecked later runtime fallback budget is persisted.
- **Quota deferral (#110)**: If quota is exhausted or stale at `notBefore`, the schedule transitions to `pending_quota` and reuses the durable `#110` quota deferral recovery loop.
- **Persistence**: Schedules are persisted in SQLite (`tracker_scheduled_intakes`) and survive daemon restarts. A terminal cancelled/dispatched schedule remains a durable hold against ordinary intake, even if the issue stays assigned. An explicit new schedule supersedes that hold; use a new not-before time to reauthorize.
- **Operator workflow**: Create the schedule before assigning the issue; then assign it to the configured intake assignee immediately, not at the deadline. Schedule creation alone does not change tracker assignment. Unassignment still prevents dispatch. Do not assign first because ordinary intake may already have admitted the issue.

## Operator authorization

Schedule creation, cancellation and reconciliation require an explicit operator capability. Configure a high-entropy secret (at least 32 characters) in `AO_SCHEDULED_INTAKE_OWNER_TOKEN` for the daemon at startup and supply the same value only in the trusted operator CLI shell. Use a protected secret configuration or environment file; never put the value in an issue, a prompt, a project environment, logs, or command arguments. The daemon removes it from the environment before launching workers and retains a SHA-256 digest. Mutations fail closed when the capability is unset or wrong. List remains read-only. This is an application capability, not an OS security sandbox: same-UID untrusted workers may inspect daemon state or operator credentials unless isolated externally. Do not expose the mutation endpoints through a remote gateway.

## CLI commands

### Schedule a one-shot intake

Example for `07:00 Australia/Sydney` (`+11:00` AEDT, stored as `2026-12-01T20:00:00Z`) on Codex only:

```bash
ao intake schedule \
  --project agent-orchestrator \
  --issue 115 \
  --not-before 2026-12-02T07:00:00+11:00 \
  --harness codex \
  --model gpt-5.4 \
  --effort high
```

Flags:
- `--project <id>`: Project ID (defaults to `AO_PROJECT_ID` or current registered repo).
- `--issue <ref>`: Issue number (`115`), `owner/repo#115`, or canonical `github:owner/repo#115`.
- `--not-before <RFC3339>`: Required. Must include an explicit timezone offset (`Z` or `±HH:MM`).
- `--harness`, `--model`, `--effort`: Optional route overrides.
- `--allow-fallback`: Optional (default `false`). Omit to prevent spillover to other providers.
- `--json`: Output JSON.

### List scheduled intakes

```bash
ao intake list --project agent-orchestrator
ao intake list --project agent-orchestrator --all   # include dispatched and cancelled
ao intake list --json
```

### Cancel a scheduled intake

```bash
ao intake cancel <schedule-id> --project agent-orchestrator --reason "postponed"
```

### Reconcile an ambiguous launch

A matching uncommitted session holds the schedule across daemon restarts, session termination, issue closure and unassignment. Ordinary cancellation returns a conflict with the session ID. Inspect the session and any work it produced, then acknowledge that session to close the schedule:

```bash
ao intake cancel <schedule-id> --project agent-orchestrator --reconcile-session <session-id>
```

Reconciliation records the session ID on the cancelled schedule and leaves the session untouched. The cancelled schedule continues to block ordinary tracker intake. Only create a new schedule after verifying that running the issue again would be safe.

## Local smoke test (mocked worker, future timestamp)

The mocked-worker smoke is `TestScheduledIntakeNotBeforeGateAndSingleDispatch`: it holds the tracker issue open and assigned, polls at 19:00 UTC and 19:59:59 UTC with zero worker calls, restarts the observer, then polls at the 20:00 UTC deadline and records exactly one worker call. The deadline is `2026-12-02T07:00:00+11:00` in Australia/Sydney, stored and compared as `2026-12-01T20:00:00Z`. The service lifecycle test verifies that conversion; the CLI lifecycle test verifies schedule, list status, and cancellation.

Run the fake-clock and CLI tests for the `notBefore` gate, timezone conversion, single dispatch, restart persistence, `#110` quota deferral/recovery, Codex-only no-AGY spillover, stale quota safety, status, and cancellation:

```bash
cd backend
go test -v ./internal/observe/trackerintake -run '^TestScheduledIntakeNotBeforeGateAndSingleDispatch$'
go test -v ./internal/service/scheduledintake -run '^TestScheduledIntakeServiceLifecycleAndValidation$'
go test -v ./internal/observe/trackerintake -run '^TestScheduledIntake'
go test -v ./internal/session_manager -run '^TestScheduledQuota'
go test -v ./internal/cli -run '^TestIntakeCLI'
```

For a live local daemon smoke test against an isolated data directory (without touching `~/.ao`):

```bash
export AO_DATA_DIR=/tmp/ao-sched-smoke
# 1. Start the daemon with tracker intake enabled in a separate terminal:
AO_TRACKER_INTAKE=on go run ./cmd/ao start

# 2. Schedule an issue 5 minutes in the future in Australia/Sydney (+11:00):
TARGET=$(TZ=Australia/Sydney date -d '+5 minutes' +%Y-%m-%dT%H:%M:%S%:z)
ao intake schedule --project <project-id> --issue <number> --not-before "$TARGET" --harness codex

# 3. Assign the issue to the configured intake assignee now (if not already assigned).
# 4. Verify status shows "scheduled" and UTC notBefore instant:
ao intake list --project <project-id>

# 5. Cancel before the deadline and confirm it moves to "cancelled":
ao intake cancel <schedule-id> --project <project-id> --reason "smoke test cleanup"
ao intake list --project <project-id> --all
```

## Deployment and rollback

- **Deploy**: Build and deploy the daemon binary as usual; the `20261201072728670_tracker_scheduled_intakes.sql` migration runs automatically on daemon startup.
- **Rollback**: Cancel active schedules and remove intake assignment from held issues (or disable tracker intake) before reverting. Older binaries ignore schedule holds. Stop the daemon and revert to the previous binary. Because `tracker_scheduled_intakes` is an additive table, rolling back the binary does not affect existing sessions or ordinary tracker intake.
