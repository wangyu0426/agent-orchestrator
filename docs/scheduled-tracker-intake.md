# One-Shot Scheduled Tracker Intake

One-shot scheduled tracker intake lets the project owner pre-authorize a specific tracker issue with an explicit `notBefore` admission instant (RFC3339 with timezone offset, stored as a UTC instant) and optional worker route constraints (harness, model, effort, and fallback policy).

## Admission semantics

- **Hard `notBefore` gate**: Before `notBefore`, neither scheduled intake nor ordinary tracker intake will spawn a session for the issue.
- **Time alone is not permission or quota**: At or after `notBefore`, the intake observer rechecks that the issue is still open and authorized (matches the project's configured `trackerIntake.assignee`), passes dependency and concurrency gates, and has fresh, non-exhausted quota for an allowed route.
- **Codex-only / no spillover**: By default (`--allow-fallback=false`), specifying `--harness codex` restricts admission strictly to Codex and never spills over to AGY or other configured fallbacks.
- **Quota deferral (#110)**: If quota is exhausted or stale at `notBefore`, the schedule transitions to `pending_quota` and reuses the durable `#110` quota deferral recovery loop.
- **Persistence**: Schedules are persisted in SQLite (`tracker_scheduled_intakes`) and survive daemon restarts.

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

## Local smoke test (mocked worker, future timestamp)

Run the fake-clock end-to-end tests that verify the `notBefore` gate, timezone conversion (`+11:00` -> UTC), single dispatch, restart persistence, `#110` quota deferral/recovery, Codex-only no-AGY spillover, stale quota safety, and cancellation:

```bash
cd backend
go test -v ./internal/service/scheduledintake/...
go test -v ./internal/observe/trackerintake -run TestScheduledIntake
go test -v ./internal/session_manager -run TestScheduledQuota
go test -v ./internal/cli -run TestIntakeCLI
```

For a live local daemon smoke test against an isolated data directory (without touching `~/.ao`):

```bash
export AO_DATA_DIR=/tmp/ao-sched-smoke
# 1. Start the daemon with tracker intake enabled in a separate terminal:
AO_TRACKER_INTAKE=on go run ./cmd/ao start

# 2. Schedule an issue 5 minutes in the future in Australia/Sydney (+11:00):
TARGET=$(TZ=Australia/Sydney date -d '+5 minutes' +%Y-%m-%dT%H:%M:%S%:z)
ao intake schedule --project <project-id> --issue <number> --not-before "$TARGET" --harness codex

# 3. Verify status shows "scheduled" and UTC notBefore instant:
ao intake list --project <project-id>

# 4. Cancel before the deadline and confirm it moves to "cancelled":
ao intake cancel <schedule-id> --project <project-id> --reason "smoke test cleanup"
ao intake list --project <project-id> --all
```

## Deployment and rollback

- **Deploy**: Build and deploy the daemon binary as usual; the `20261201072728670_tracker_scheduled_intakes.sql` migration runs automatically on daemon startup.
- **Rollback**: Cancel any active scheduled intakes (`ao intake cancel <id>`), stop the daemon, and revert to the previous binary. Because `tracker_scheduled_intakes` is an additive table, rolling back the binary does not affect existing sessions or ordinary tracker intake.
