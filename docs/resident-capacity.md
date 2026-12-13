# Resident-process capacity and admission

AO can bound how many agent processes it keeps resident on a small self-hosted
host. The limits are **opt-in and off by default**: with none set, every launch
path behaves exactly as before. Nothing is ever killed, suspended or
interrupted by this feature; a launch that does not fit is simply not started
yet.

## Configuration (daemon environment, restart to apply)

| Variable | Meaning |
| --- | --- |
| `AO_MAX_WORKERS` | Global cap on resident worker sessions. `0`/unset = unlimited. |
| `AO_MAX_REVIEWERS` | Global cap on resident reviewer processes/controllers. |
| `AO_MAX_WORKERS_PER_PROJECT` | Default per-project worker cap. |
| `AO_PROJECT_WORKER_CAPS` | Per-project overrides, `projectId=n,other=0` (`0` = unlimited for that project). |
| `AO_ADMISSION_MIN_AVAILABLE_MEMORY_MB` | Optional guard: refuse new launches while host-available memory is below this. |
| `AO_ADMISSION_RESUME_AVAILABLE_MEMORY_MB` | Resume level for the guard (default 125% of the minimum). Must exceed the minimum. |

Recommended profile for a 4-core / 16 GB host (not applied automatically):

```ini
Environment=AO_MAX_WORKERS=4
Environment=AO_MAX_REVIEWERS=2
Environment=AO_ADMISSION_MIN_AVAILABLE_MEMORY_MB=2048
Environment=AO_ADMISSION_RESUME_AVAILABLE_MEMORY_MB=3072
```

## What counts as resident

* **Workers:** every non-terminated worker session. Idle sessions and sessions
  waiting on CI or review still hold their slot until they are archived or
  terminated, because AO has no proven-safe suspend/resume for them yet. A
  slot is therefore a *resident-process* slot, not an "actively running" slot;
  the resident cap also bounds concurrently active work. Orchestrator sessions
  are not counted.
* **Reviewers:** review rows that own a terminal handle not confirmed exited (a dead reviewer keeps its handle id for restore but holds no slot) or a Chat
  controller and are not archived, working or idle.
* A launch in flight holds a reservation until it returns, so concurrent
  launches cannot overshoot a cap. After a daemon restart the counts are
  rebuilt from the database; nothing is lost and nothing is double-counted.

## Behavior by launch path

| Path | When full |
| --- | --- |
| Tracker intake | The issue is left unspawned and unclaimed. Issues are admitted oldest first (lowest issue number, independent of provider list order); later issues in that project stay queued behind a refused one. The next poll retries, which also covers capacity released by a finished session. Nothing is persisted that could go stale. The project start order rotates every poll so one project cannot monopolise freed slots. |
| Automatic review | The review is skipped with reason `reviewer_capacity_deferred` and re-evaluated on the next sweep. Re-notifying a selected, live reusable reviewer needs no admission. A selected row that needs a replacement launch still passes the memory guard; replacements stay slot-neutral while the prior resident row holds the slot. Starting a different harness on a worker whose other-harness reviewer is idle (the engine replaces it) is also slot-neutral but still passes the memory guard; a reviewer that is still working is never reclaimed. |
| Manual / agent spawn (`ao spawn`, UI) | Enforced like automatic spawns and refused with `WORKER_CAPACITY_FULL` (HTTP 503) naming the scope (`global`, `project` or `memory`), limit and usage. Programmatic callers may set `SpawnConfig.CapacityOverride`; it is not exposed over HTTP yet, so an operator who needs more room raises the cap and restarts. |
| Manual review trigger | An explicit user action; counted once resident but not refused. |

A failed spawn releases its reservation immediately. Quota deferral
(`WORKER_QUOTA_DEFERRED`), Archive on Merge, temporary storage and provider
failover are independent mechanisms and are unchanged.

## Memory guard

When enabled it reads the kernel's available-memory estimate (never a sum of
process RSS, which double-counts shared pages). New launches pause when it
falls below the minimum and resume only once it reaches the resume level, so a
host hovering at the threshold does not flap. If the figure cannot be read
(unsupported platform, read error) the guard **admits** and does not change a
pause already latched. Running sessions are never touched.

## Diagnostics

* Spawn refusals carry `details` (`scope`, `limit`, `used`, `reason`,
  `projectId`, memory fields) in the API error.
* Intake logs `tracker intake: issue queued for worker capacity` with the same
  fields; auto-review logs `auto-review: deferred for reviewer capacity`.
* A scheduled-intake entry shows `waiting for worker capacity: ...` as its
  status reason.
* `capacity.Gate.Snapshot` reports usage, in-flight reservations, the latched
  memory pause and the refused queue (oldest first); an HTTP/CLI surface for it
  is a follow-up.

## Not implemented (follow-ups)

* Releasing idle completed or CI-waiting worker processes while keeping
  session, worktree and provider resume metadata. No harness has a proven safe
  resume yet, so such sessions are counted as resident; archive or terminate
  them to free a slot.
* An HTTP/CLI queue status endpoint and a request-level override flag.
* Live-host verification on the yuworker profile.
