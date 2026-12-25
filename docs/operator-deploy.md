# Operator Deploy Runbook (`scripts/deploy.sh`)

Manual, version-aware upgrade and rollback workflow for the Linux user-systemd
AO daemon and `operator-gateway` installation. This is a standalone operator
command; agents must not run live deployments or automatic self-upgrades.

## Quick start

```bash
# Inspect live daemon revision, installed gateway release, health, and write-route denials
scripts/deploy.sh --status

# Default mode (--plan): fetch origin/main, resolve once to an immutable SHA, show delta & CI
scripts/deploy.sh

# Build/test/package affected components in an isolated detached worktree (no service switches)
scripts/deploy.sh --check --ref b70e401

# Apply a CI-green immutable commit (switches daemon first, then gateway)
scripts/deploy.sh --apply --ref b70e401

# Roll back the last successful non-noop apply transition (reverse order: gateway, then daemon)
scripts/deploy.sh --rollback
```

Only explicit `--apply` or `--rollback` may switch or restart services.

## Bootstrap and updating the script itself

`scripts/deploy.sh` fetches `origin/main` into git objects and builds targets in
a detached worktree. **`git fetch` alone does not update the checked-out
`scripts/deploy.sh` in your working tree.**

To bootstrap or update the script itself from a clean checkout:

```bash
git status            # ensure working tree is clean
git fetch origin main
git checkout --detach origin/main   # or fast-forward your operator branch: git merge --ff-only origin/main
```

When a target commit modifies `scripts/deploy.sh`, `--plan`/`--check`/`--apply`
prints a note reminding you to update the operator checkout before relying on
new script behavior.

## Machine configuration (`~/.config/ao-deploy/config`)

Keep host-specific values and secrets outside Git. Optional `KEY=VALUE` settings
may be placed in `~/.config/ao-deploy/config` (override path with `--config`
or `AO_DEPLOY_CONFIG`). The parser expands `$HOME`/`${HOME}` without executing
shell code.

Example for the standard Linux user-systemd layout:

```ini
AO_BIN="$HOME/orchestrator-eval/bin/ao"
AO_SERVICE="ao-orchestrator-eval.service"
AO_DAEMON_PORT="3301"
AO_GATEWAY_SERVICE="ao-operator-gateway.service"
AO_GATEWAY_PORT="3311"
AO_GATEWAY_ROOT="$HOME/.local/lib/ao-operator-gateway"
AO_BUILD_TMP_BASE="$HOME/ao-build-tmp"
AO_DEPLOY_STATE_DIR="$HOME/.ao/deploy"
# AO_DEPLOY_DATA_DIR="/path/to/daemon/data"  # only needed if the daemon is stopped
AO_REQUIRED_CHECKS="ci-ok"
```

Systemd overrides, routing, Quotum settings, gateway credentials, and
independent write-route switches are never modified by `scripts/deploy.sh`.

## Build temporary storage (`AO_BUILD_TMP_BASE`)

During the `b70e401` upgrade, Go compilation failed with `disk quota exceeded`
under `/tmp/go-build*` because `/tmp` was a quota-enabled tmpfs even though
global `df` reported free space.

For both `--check` and `--apply`:

1. `scripts/deploy.sh` sets the base directory to `0700`. A deploy run as root
   does not change an existing directory's mode, and requires it to be `0700`
   already. The script stops with an error if the base is `/`, is owned by
   another user, or is a shared (sticky) directory such as `/tmp` itself. It
   also stops if any ancestor of the resolved path is owned by another user
   (other than root), or is group- or world-writable without being a root-owned
   sticky directory. It then creates a private (`0700`), unique per-run
   directory via `mktemp -d "$AO_BUILD_TMP_BASE/ao-deploy-XXXXXX"` (default
   base: `$HOME/ao-build-tmp`).
2. It verifies writability before creating the worktree or switching services
   and prints the resolved path and free space.
3. It exports both `TMPDIR` and `GOTMPDIR` to that directory strictly for
   build, test, and packaging subprocesses. Service environments and persistent
   Go caches (`GOCACHE`, `GOMODCACHE`) are left unchanged.
4. It never silently falls back to `/tmp`. On quota or space errors
   (`disk quota exceeded`, `no space left on device`, `EDQUOT`, `ENOSPC`), it
   identifies the affected path and prints override instructions.
5. On exit, failure, `INT`, or `TERM`, cleanup removes only this invocation's
   `ao-deploy-*` directory and detached worktree, preserving sibling
   directories, backups, AO data, and unrelated `/tmp` contents.

Override via config (`AO_BUILD_TMP_BASE=/path/with/space`) or environment:

```bash
AO_BUILD_TMP_BASE=/mnt/scratch/ao-build-tmp scripts/deploy.sh --apply --ref b70e401
```

## Example output (`82abdb5` + gateway `1.3.0` -> `b70e401` + `1.3.1`)

```text
=== AO Deploy (plan) ===
Target ref:      b70e401
Target SHA:      b70e40118...
Daemon current:  82abdb5b8...
Daemon target:   b70e40118...
Gateway current: 1.3.0
Gateway target:  1.3.1

Delta files:     27 total, 8 skipped non-runtime
  - backend/internal/cli/project.go
  - backend/internal/httpd/apispec/openapi.yaml
  - operator-gateway/VERSION
  - operator-gateway/gateway.py
  ...

Planned daemon action:  REBUILD & RESTART
  - backend runtime changed: backend/internal/cli/project.go
Planned gateway action: TEST, PACKAGE & UPGRADE
  - gateway version change 1.3.0 -> 1.3.1
  - differing files: README.md, VERSION, gateway.py

Active work: 1 active session(s) out of 4 returned
CI check 'ci-ok' for b70e40118...: success
Plan complete. No build, test, or service changes performed.
```

Non-runtime-only deltas (docs, tests, `.github/`, `frontend/src/api/schema.ts`
alone) are skipped as a no-op. If target and installed gateway `VERSION` match
but runtime file contents differ (or `releases/<version>` already exists with
different content), `scripts/deploy.sh` fails with a version/content conflict
before switching services.

## Build permissions, backups, and verification

- **Permissions:** Go tests and builds run under a scoped `umask 022` to avoid
  artifact permission regressions. Deployment state, lock, history
  (`history.jsonl`), and daemon backups (`backups/<tx-id>/ao.prev`) are kept
  private (`umask 077`, dirs `0700`, files `0600`).
- **Switch order:** On combined upgrades, the daemon binary is replaced and
  `ao-orchestrator-eval.service` is restarted **first**. The gateway is then
  installed and activated via `operator-gateway/deploy.py install`.
- **Verification:** Checks daemon `/healthz` and `/readyz`, gateway `/healthz`,
  `/readyz`, and `/api/v1/identity`, and confirms anonymous `POST` denial on
  each write route (`merge`, `register`, `send`) matches its pre-upgrade
  status (`401` or `403` independently). No real merge, registration, or
  message send is performed, and no credentials are logged.

## Database backup

`--apply` backs up `ao.db` before it replaces anything when the daemon changes
and any of these holds:

- the delta touches `backend/internal/storage/sqlite/migrations/*.sql`;
- the delta touches `backend/internal/storage/sqlite/db.go`, which also rewrites
  schema at startup;
- the live daemon revision is unknown, so the delta cannot be inspected.

Otherwise no database backup is taken. `--plan` prints which case applies.

- **Which database:** the script reads `AO_DATA_DIR` from the running daemon
  process. If the daemon is not running, set `AO_DEPLOY_DATA_DIR`. It stops if
  neither gives a path, or if the two disagree.
- **Method:** SQLite's online backup API through Python's `sqlite3` module, in
  one step, so the copy is a single consistent snapshot while the daemon keeps
  writing. The live file is never copied with `cp`. There is no fallback: without
  a usable module the deploy stops.
- **Space:** free space under `$AO_DEPLOY_STATE_DIR` must cover the database and
  its `-wal` file plus `AO_DEPLOY_DB_BACKUP_RESERVE_BYTES` (default 10 GiB, for
  build temp space and margin). This is checked before the build and again
  before the backup.
- **Verification:** full `PRAGMA integrity_check`, and the applied
  `goose_db_version` set must equal the live one. On this host (8.8 GB database,
  2026-12-25) the backup took 85 s, `integrity_check` 17 s and `quick_check`
  5 s, so the full check is used.
- **Failure:** any failure stops the run before a service is touched.
- **Result:** `$AO_DEPLOY_STATE_DIR/db-backups/<tx-id>/` holds `ao.db`,
  `ao.db.sha256` and `manifest.json` (daemon revision, target revision, schema
  version). `history.jsonl` records the path in `db_backup`.
- **Retention:** the newest 3 verified backups are kept (about 26 GB here). Only
  a directory with a `manifest.json` counts. Each retry of a migration deploy
  takes a new backup, so after a failed one, copy the pre-migration backup
  elsewhere before retrying more than once.

`search.db` is not backed up; it is a rebuildable index.

### Restoring a database backup

The script never restores a database: everything written after the backup is
lost, so the owner decides. Run these by hand, with the values from the history
entry:

```bash
DATA_DIR=/path/to/daemon/data          # AO_DATA_DIR of the daemon
TX=tx-YYYYMMDDTHHMMSSZ-PID             # the transaction to restore
STATE_DIR="$HOME/.ao/deploy"           # AO_DEPLOY_STATE_DIR
SERVICE=ao-orchestrator-eval.service

# 1. Check the backup, then stop the daemon. Nothing may still hold the database.
(cd "$STATE_DIR/db-backups/$TX" && sha256sum -c ao.db.sha256)
systemctl --user stop "$SERVICE"
fuser "$DATA_DIR"/ao.db*               # must print nothing

# 2. Move away the database AND its -wal and -shm files. A leftover -wal would be
#    replayed into the restored file and can corrupt it.
SAVED="$DATA_DIR/before-restore-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -m 700 "$SAVED"
for f in ao.db ao.db-wal ao.db-shm; do
  if [ -e "$DATA_DIR/$f" ]; then mv "$DATA_DIR/$f" "$SAVED/"; fi
done

# 3. Put the backup in place, with the daemon binary saved by the same deploy
#    (a newer binary would migrate the database again).
install -m 600 "$STATE_DIR/db-backups/$TX/ao.db" "$DATA_DIR/ao.db"
install -m 755 "$STATE_DIR/backups/$TX/ao.prev" "$HOME/orchestrator-eval/bin/ao"

# 4. Start and verify.
systemctl --user start "$SERVICE"
scripts/deploy.sh --status
```

Keep the `before-restore-*` directory until you are sure nothing in it is needed.

## Rollback, database safety, and interruption recovery

- **Automatic rollback:** If activation or post-activation verification fails,
  affected components are rolled back in reverse order (gateway first via
  `operator-gateway/deploy.py rollback`, then daemon binary restore and
  restart), health and auth probes are rechecked, and any rollback failure is
  surfaced with the backup directory path.
- **Manual rollback:** `scripts/deploy.sh --rollback` reads the last successful
  non-noop `apply` entry from `history.jsonl` (ignoring `noop` and failed
  attempts).
- **Database migrations:** Changes under
  `backend/internal/storage/sqlite/migrations/*.sql` are flagged in preflight.
  `--rollback` blocks by default when a transition included migrations because
  restoring an older binary against a migrated SQLite schema may be unsafe.
  Verify DB compatibility/backups before passing `--allow-migration-rollback`.
  `--rollback` restores programs only; see "Restoring a database backup".
- **Interrupted runs:** If a run is killed with `SIGKILL` or power loss, remove
  any stale detached worktree with `git worktree prune`, inspect
  `$AO_DEPLOY_STATE_DIR/history.jsonl` and `$AO_DEPLOY_STATE_DIR/backups/`, and
  verify both services with `scripts/deploy.sh --status`.

## Verification

Run the isolated test suite (uses a temp git repo and fake services/CI; never
touches live systemd units):

```bash
bash scripts/deploy.test.sh
```
