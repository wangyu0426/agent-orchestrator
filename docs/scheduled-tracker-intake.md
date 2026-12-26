# One-Shot Scheduled Tracker Intake

One-shot scheduled tracker intake lets the project owner pre-authorize a specific tracker issue with an explicit `notBefore` admission instant (RFC3339 with an offset or local date and time with an IANA zone, stored as a UTC instant) and optional worker route constraints (harness, model, effort, and fallback policy).

## Admission semantics

- **Hard `notBefore` gate**: Before `notBefore`, neither scheduled intake nor ordinary tracker intake will spawn a session for the issue.
- **Time alone is not permission or quota**: At or after `notBefore`, the intake observer rechecks that the issue is still open and authorized (matches the project's configured `trackerIntake.assignee`), passes dependency and concurrency gates, and has fresh, non-exhausted quota for an allowed route.
- **Codex-only / no spillover**: The fallback policy defaults to `--allow-fallback=false`. Use `--harness codex` to stay on Codex even if the project has AGY fallbacks. Codex is the default when using `--timezone` or `--assign`. Omit model and effort to use the selected harness’s defaults.
- **Strict quota coverage**: All returned applicable windows must be fresh and available. Quotum must include both session and weekly windows for Codex/Claude; AGY's model-group binding must enumerate applicable quota buckets. Missing coverage defers rather than guessing. Scheduled fallback is an admission-time choice; no unchecked later runtime fallback budget is persisted.
- **Quota deferral (#110)**: If quota is exhausted or stale at `notBefore`, the schedule transitions to `pending_quota` and reuses the durable `#110` quota deferral recovery loop.
- **Persistence**: Schedules are persisted in SQLite (`tracker_scheduled_intakes`) and survive daemon restarts. A terminal cancelled/dispatched schedule remains a durable hold against ordinary intake, even if the issue stays assigned. An explicit new schedule supersedes that hold; use a new not-before time to reauthorize.
- **Operator workflow**: Pass `--assign` to assign an open GitHub issue to the configured intake assignee after AO verifies the stored hold. Without `--assign`, save the schedule before assigning the issue manually. The observer still requires assignment at dispatch time and runs the usual dependency and quota checks.

## Operator authorization

Schedule creation, cancellation and reconciliation require a separate owner
capability. On Linux and macOS, create it once in the daemon’s data directory
(default `~/.ao/data`, overridable with `AO_DATA_DIR`), then start or restart AO
to load it. For example, in a trusted local shell:

```bash
intake_data_dir="${AO_DATA_DIR:-$HOME/.ao/data}"
mkdir -p "$intake_data_dir"
(umask 077; set -C; openssl rand -hex 32 > "$intake_data_dir/scheduled-intake-owner-token")
```

AO accepts an owner-only regular file and the command above refuses to overwrite
an existing file. The daemon retains a digest and the local CLI reads the file
when sending a mutation directly to loopback. The existing
`AO_SCHEDULED_INTAKE_OWNER_TOKEN` override remains supported and takes precedence.
Use it with a protected secret configuration on Windows. The daemon removes that
variable before launching workers. Keep the capability out of arguments, project
environment settings, issue bodies, chat, and logs. If the capability is absent
or invalid, mutations fail closed.

The CLI and the daemon both reject mutation calls that name an agent session, even
with a valid capability. The session header is self-declared, so its absence
authorizes nothing. A worker that can read the
owner’s files or inspect the owner’s processes under the same OS user can still
obtain the capability and bypass that check. Use a separate OS identity or a
sandbox that protects the owner’s data and processes for untrusted workers.

## CLI commands

### Schedule and optionally assign one issue

```bash
ao intake schedule --project demo --issue 115 \
  --not-before 2026-12-09T07:00 --timezone Australia/Sydney --assign
```

The command shows the schedule ID, `2026-12-09T07:00:00+11:00 Australia/Sydney`,
`2026-12-08T20:00:00Z`, the worker route and the assignment result. An explicit
RFC3339 timestamp such as `2026-12-09T07:00:00+11:00` also works without
`--timezone`. For a clock change that repeats a local time, use an explicit
offset. A local time skipped by a clock change is rejected.

- `--project <id>` defaults to `AO_PROJECT_ID` or the current registered repository.
- `--issue <ref>` accepts `115`, `owner/repo#115`, or `github:owner/repo#115`.
- `--harness`, `--model` and `--effort` override the route. `--allow-fallback` explicitly enables configured quota fallbacks.
- `--assign` uses the daemon’s GitHub tracker credentials and requires a specific configured intake assignee. In GitHub App mode, configure `AO_GITHUB_APP_OPERATOR_LOGIN` with a human operator who has repository write access. The App installation performs the write and needs issue-write permission. In user-token mode, AO checks the authenticated GitHub user’s repository write access.
- `--json` returns the schedule entry, including UTC `notBefore`, route overrides and assignment state.

When assignment cannot be confirmed, the CLI prints the saved schedule ID and
exits nonzero with a reason. Fix the issue reported and repeat the same command.
AO reuses the schedule ID, checks GitHub’s current assignees before retrying the
add, and holds admission while confirmation is pending, even past the deadline.
A hold governs admission in every registered project tracking that issue,
including schedules created without `--assign`. An exact retry returns the
completed or cancelled schedule. A changed request needs a new deadline, even
if you change the route, assignment option, or project.

### Schedule through the operator gateway

An external operator can create a schedule with an explicit route through
`POST /api/v1/scheduled-intakes` on the operator gateway. It uses the operator
gateway token, not the capability above. See
[Trusted work-intake writes](../operator-gateway/README.md#trusted-work-intake-writes-issue-368).

### List scheduled intakes

```bash
ao intake list --project agent-orchestrator
ao intake list --project agent-orchestrator --all   # include dispatched and cancelled
ao intake list sched_example  # includes a terminal entry when requested by ID
ao intake list --json
```

### Cancel a scheduled intake

```bash
ao intake cancel <schedule-id> --reason "postponed"
```

### Reconcile an ambiguous launch

A matching uncommitted session holds the schedule across daemon restarts, session termination, issue closure and unassignment. Ordinary cancellation returns a conflict with the session ID. Inspect the session and any work it produced, then acknowledge that session to close the schedule:

```bash
ao intake cancel <schedule-id> --project agent-orchestrator --reconcile-session <session-id>
```

Reconciliation records the session ID on the cancelled schedule and leaves the session untouched. The cancelled schedule continues to block ordinary tracker intake. Only create a new schedule after verifying that running the issue again would be safe.

## API and remote boundary

`POST /api/v1/projects/{id}/scheduled-intakes` accepts the existing fields
`issue`, `notBefore`, `harness`, `model`, `effort`, and `allowFallback`, plus
optional `timeZone` and `assign`. Using `timeZone` or `assign` defaults an omitted
harness to Codex. Legacy API requests with an omitted harness keep the existing
project route. A `201` response confirms a saved hold. When `assignmentAssignee`
is present, inspect `assignmentConfirmed` and `statusReason` before treating
the GitHub assignment as complete. Use `GET /api/v1/scheduled-intakes?scheduleId=<id>`
to inspect a known schedule, or the project-scoped cancellation endpoint with
the schedule ID.

The existing operator gateway has a read-only route allowlist. A future dashboard
mutation would need separate owner approval to expose an exact method and path,
its own authenticated owner principal, explicit confirmation of the project,
issue, time, route and assignment, and an auditable operation record. The remote
principal would need a dedicated scheduling capability, with any daemon-side
credential held by a trusted local component. The local owner token stays off
the network and out of dashboard and worker credentials.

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

- **Deploy**: Build and deploy the daemon binary as usual; the scheduled-intake migrations run automatically on daemon startup.
- **Rollback**: Cancel active schedules and remove intake assignment from held issues (or disable tracker intake) before reverting. Older binaries ignore schedule holds. Stop the daemon and revert to the previous binary. Because `tracker_scheduled_intakes` is an additive table, rolling back the binary does not affect existing sessions or ordinary tracker intake.
