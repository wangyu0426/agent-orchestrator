# Local CI storage lifecycle, ownership, and cleanup (#157)

This document describes the ownership boundary, storage layout, cleanup triggers, cache/diagnostic retention policies, and operator remediation procedures for Local CI (`@redwoodjs/agent-ci` / `run-local-ci`).

## Ownership boundary

The local GitHub Actions runner (`@redwoodjs/agent-ci` / `run-local-ci`, `github.com/redwoodjs/local-ci`) is an external package. Rather than teaching AO's generic per-session temp GC (`backend/internal/sessiontemp`) to sweep arbitrary subdirectories inside active or unconfirmed sessions, cleanup and directory isolation live at the Local CI integration boundary:

- **Repo launcher wrapper**: [scripts/local-ci.mjs](../scripts/local-ci.mjs) (`npm run local-ci -- ...`), referenced from [AGENTS.md](../AGENTS.md).
- **Container UID/GID alignment**: [.github/local-ci/Dockerfile](../.github/local-ci/Dockerfile), which remaps the `runner` user/group in `ghcr.io/actions/actions-runner:latest` to match the unprivileged host `uid:gid` (without recursive overlayfs copy-ups).
- **AO merged-chat exit marker**: `ArchiveMergedSession` (`kill(..., archiveOnMerge=true)`) in [backend/internal/session_manager/manager.go](../backend/internal/session_manager/manager.go) records `exitedAt` via `markSessionTempExited` once `stopArchiveChat` confirms the Chat controller is stopped/released, matching `ExitAgent` and non-archive `Kill`.

## Why unbounded growth occurred

1. **Per-session duplication in `$TMPDIR`**: Invoking `npx @redwoodjs/agent-ci` directly without `LOCAL_CI_WORKING_DIR` defaulted `run-local-ci` to `$TMPDIR/local-ci/run-local-ci`. Because AO assigns each session a private `TMPDIR`, every session duplicated `cache/` (~1.9 GiB) and `runner/` (~708 MiB) and accumulated `runs/` workspaces.
2. **Container UID/GID mismatch (`EACCES`)**: Upstream `ghcr.io/actions/actions-runner:latest` runs as UID `1001:1001` (`runner`) with umask `0022`, and `container:` jobs (such as `mcr.microsoft.com/playwright:v1.60.0-noble`) run as `0:0` (`root`). Generated trees (`work/_actions`, `work/_PipelineMapping`, `work/_temp`, `frontend/node_modules`) were `0755` owned by `1001:1001` or `0:0`. `run-local-ci` only removed `work/` on passing jobs, silently swallowed `EACCES` in `catch {}`, and left failed/cancelled `work/` trees behind.
3. **Missing `exitedAt` on merged Chat sessions**: `ArchiveMergedSession` did not call `markSessionTempExited`, leaving `exitedAt` at `0001-01-01T00:00:00Z` so `ao session temp-gc` skipped those sessions indefinitely (`chat controller exit is not durably confirmed`).

## Storage layout and isolation

`scripts/local-ci.mjs` separates disposable workspaces, shared caches, and retained logs/diagnostics:

| Category | Default root (`AO_DATA_DIR` set) | Default root (`AO_DATA_DIR` unset) | Retention / cleanup owner |
| --- | --- | --- | --- |
| Disposable per-run workspaces | `$AO_DATA_DIR/local-ci/runs/<runId>` | `~/.ao/local-ci/runs/<runId>` | Reclaimed immediately on run exit (pass, fail, signal) and by `gc` on orphan recovery |
| Shared reusable caches + runner seed | `$AO_DATA_DIR/local-ci/cache-root/{cache,runner}` | `~/.ao/local-ci/cache-root/{cache,runner}` | Shared across runs; bounded by `pruneSharedCaches` when no run is active |
| Logs, run results, retained diagnostics | `$AO_DATA_DIR/local-ci/state/logs` | `~/.ao/local-ci/state/logs` | Bounded by `LOCAL_CI_LOG_RETAIN_DAYS` (7d) and `LOCAL_CI_LOG_RETAIN_RUNS` (20) |
| Go build cache (`GOCACHE`) | `~/.cache/go-build` (or `$GOCACHE`) | `~/.cache/go-build` (or `$GOCACHE`) | **External to Local CI and AO**; never inspected, modified, or cleared |

Override roots with `AO_LOCAL_CI_ROOT`, `AO_LOCAL_CI_RUNS_DIR`, `AO_LOCAL_CI_CACHE_DIR`, `LOCAL_CI_STATE_DIR`, or `LOCAL_CI_LOG_DIR`.

### Concurrency and symlink safety

- Each run receives its own `LOCAL_CI_WORKING_DIR` (`runs/<runId>`) and atomic ownership manifest (`.ao-local-ci-run.json` recording `pid`, `pidStartTimeTicks`, `childPid`, `childPidStartTimeTicks`, `sessionId`, `dockerLabel`, `createdAt`, `exitedAt`, `status`).
- `cacheRoot/runner` initialization is serialized with `.runner-seed.lock` and bootstrapped **only** from a trusted runner Docker image (`bootstrapTrustedRunnerSeed`, never copied back from a job-writable workspace), with an `.ao-runner-seed.json` SHA-256 integrity manifest verified before each copy (`prepareRunnerSeedInRun`). Each run receives independent file inodes (`cp -a --reflink=auto`, falling back to `fs.cpSync`, never `cp -al` hardlinks) so in-place writes to mutable runner files cannot corrupt the seed or concurrent sessions.
- Run admission (`runLocalCi`) and shared cache pruning (`pruneSharedCaches`) synchronize via `cacheRoot/.cache-gc.lock` and per-run active leases (`cacheRoot/leases/<runId>.json`). Lock recovery never steals a lock based solely on age; it requires positive confirmation that the owning PID has exited in the same PID namespace.
- `cacheRoot/cache` is symlinked into `runs/<runId>/cache`. Cleanup walkers (`verifyTreeContainment`, `measureTreeBytes`, `retainRunDiagnostics`, `removeDisposableTree`) read `/proc/self/mountinfo` to reject same-device bind mounts and nested mounts, fail closed on inaccessible (`EACCES`) subtrees without elevating deletion authority, never follow symlinks, and verify `(dev, ino)` identity before deletion.

## Cleanup triggers, liveness protection, and diagnostic retention

1. **Completion, failure, and cancellation**: Before marking `exitedAt` or deleting `runs/<runId>`, `scripts/local-ci.mjs` verifies positive termination of the full descendant process tree (matching `pidNamespace`, `/proc/<pid>/stat` PGID/start-time, `detached.json` workers, and `AO_LOCAL_CI_RUN_ID` in `/proc/<pid>/environ`) and positively owned Docker containers (via `docker inspect` bind-mount sources, runner/service names, and `ao.local_ci_run=<runId>`, never trusting reusable `local-ci.pid` alone). If any descendant, container, Docker probe, or container teardown fails, the run stays unmarked and the workspace is retained for deferred GC. Once exit is confirmed, bounded diagnostics (`run-state.json`, `diag/**`, `test-results/**`, `playwright-report/**`, capped at 32 MiB total / 4 MiB per file, skipping symlinks) are copied into `<logDir>/retained-diagnostics/<runId>/` before removing `runs/<runId>`.
2. **Container-created dependency trees (no `sudo`)**: Unprivileged host deletion runs first (keeping `.ao-local-ci-run.json` until last). With `.github/local-ci/Dockerfile`, standard runner jobs write files owned by host `uid:gid` and succeed directly. For `container:` jobs running as `0:0` or legacy `1001:1001` trees that fail with `EACCES`/`EPERM`, `removeDisposableTree` first verifies full host-side `verifyTreeContainment` (failing closed on `EACCES` subdirectories or nested mounts) and then runs a strictly scoped Docker container (`--rm`, mounted only to that single validated `runDir` at `/cleanup-target:rw`) which re-verifies `/proc/self/mountinfo`, `.ao-local-ci-run.json` `runId`, and `find -P -xdev` without `sudo` or broad `chmod`/`chown`. Errors are surfaced and recorded in `manifest.cleanupError`.
3. **Orphan / crash recovery (`gc`)**: Pre-run startup and `npm run local-ci -- gc` inspect `.ao-local-ci-run.json` manifests and require positive termination evidence in the same PID namespace before reclaiming workspaces or dead leases. Unowned directories are always skipped.

## Cache retention policy

When synchronized under `cacheRoot/.cache-gc.lock` and no active or indeterminate Local CI lease/run is present:

- `cache/node-modules-v2/<repo>/<pm>/<lockfileHash>`: keeps up to `LOCAL_CI_CACHE_RETAIN_SNAPSHOTS` (default `3`) newest lockfile hashes per repo/package manager and removes abandoned `.staging-*` / `.publish-lock` entries older than 24h.
- Shared cache buckets (`remote-workflows`, `dtu`, `npm-cache`, `playwright`, `toolcache`): pruned when older than `LOCAL_CI_CACHE_RETAIN_DAYS` (default `14`).
- **Global byte cap**: `LOCAL_CI_CACHE_MAX_BYTES` (default `8 GiB`) is enforced across **all** shared cache entries (both `node-modules-v2` snapshots and other cache buckets, oldest-first). `pruneSharedCaches` accounts only actually reclaimed bytes (never subtracting failed removals) and reports `totalCacheBytesAfter`, `withinCap`, and `overshootBytes`.
- Retained diagnostics under `<logDir>/retained-diagnostics/`: pruned independently when exceeding `LOCAL_CI_LOG_RETAIN_RUNS` (`20`) newest runs **or** older than `LOCAL_CI_LOG_RETAIN_DAYS` (`7`).

## Verification

Inspect Local CI runs and shared caches read-only:

```bash
npm run local-ci -- status --json
npm run local-ci -- gc --dry-run
```

Reclaim eligible orphaned runs (and optionally pruned caches):

```bash
npm run local-ci -- gc
npm run local-ci -- gc --include-caches
```

Inspect AO per-session temp storage read-only:

```bash
ao session temp-gc --dry-run --limit 256
```

## Operator remediation for historical leftovers

Historical sessions created before this fix may have left `local-ci/run-local-ci/runs/` trees inside `$AO_DATA_DIR/tmp/session-<hash>/` (default `~/.ao/tmp/session-<hash>/` when `AO_DATA_DIR` is unset) with `1001:1001` or `0:0` permissions and zero `exitedAt` markers. Do **not** run broad `chmod`/`chown` across `$AO_DATA_DIR`.

1. **Inventory read-only first** (verify which sessions are terminated and inactive):
   ```bash
   data_dir="${AO_DATA_DIR:-$HOME/.ao}"
   ao session ls
   ao session temp-gc --dry-run --limit 256
   du -sh "$data_dir"/tmp/session-*/local-ci/run-local-ci/* 2>/dev/null
   ```
2. **Confirm no active runner container or live session process** owns the target session:
   ```bash
   ao session get <session-id>
   docker ps --filter "name=local-ci-" --filter "name=agent-ci-"
   ```
   Only proceed for sessions confirmed `terminated: true` with no live worker process or running `local-ci-*` container.
3. **Reclaim only the disposable `runs/` subdirectory** of each confirmed-dead session using the same ownership, symlink, and mount-boundary guards as `removeDisposableTree` (no `sudo` on AO data, preserving `.ao-session-temp.json`, `cache/`, `runner/`, SQLite, and session history):
   ```bash
   data_dir="${AO_DATA_DIR:-$HOME/.ao}"
   session_dir="$data_dir/tmp/session-<hash>"
   target="$session_dir/local-ci/run-local-ci/runs"
   test -f "$session_dir/.ao-session-temp.json" && test -d "$target" && ! test -L "$target" && \
     symlinks="$(find "$target" -xdev -type l)" && test -z "$symlinks" && \
     awk -v p="$(readlink -f "$target")" '$5 == p || index($5, p "/") == 1 { exit 1 }' /proc/self/mountinfo && \
     docker run --rm --user 0:0 -v "$target:/cleanup-target:rw" --entrypoint sh \
       ghcr.io/actions/actions-runner:latest -c '
         set -eu
         if awk '\''$5 ~ /^\/cleanup-target\// { exit 1 }'\'' /proc/self/mountinfo; then :; else
           echo "nested mount detected inside cleanup view" >&2; exit 2
         fi
         find -P /cleanup-target -xdev -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
       '
   ```
4. **Verify reclaimed space** with `df -h` and `du -sh "${AO_DATA_DIR:-$HOME/.ao}/tmp"`.

## Follow-ups

- **Remote CI workflow wiring (`config` lane)**: Wire `npm run test:scripts` (or `scripts/local-ci.test.mjs`) into `.github/workflows/ci.yml`'s `config` job using a workflow-permitted token so remote CI executes the new Local CI lifecycle tests alongside `ci-lanes`, `ci-sharding`, and `create-migration`.
- **Historical session exit markers**: Historical sessions archived/terminated before the `ArchiveMergedSession` fix still carry `exitedAt: "0001-01-01T00:00:00Z"` in `.ao-session-temp.json`. Reconciling pre-existing manifests or evaluating whether `ReconcileSessionTemp` should backfill exit timestamps for archived Chat sessions is left as a separate follow-up.
- **Global disk-pressure admission controls / `~/.cache/go-build` sizing**: Bounding global Go build cache (`GOCACHE`) and daemon-wide disk-pressure admission controls are intentionally out of scope for Local CI storage ownership.
