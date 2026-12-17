# Review evidence: Git-object-only review inputs and legacy-store migration

Issue #279. Production incident: `$AO_DATA_DIR/review-evidence/sha256` grew to
127 GiB / 4.3M files because every review run captured a full source tree plus a
`snapshot.tar` (~107 MiB each) that was never reclaimed.

## What changed

Git owns source content. AO owns deterministic identity, scope, access
constraints and orchestration. The producer of snapshots is gone: there is no
tar, extracted tree, temporary checkout/worktree, persisted diff or scope
payload, cache, retention policy or GC.

- **Durable (in the run row, unchanged shape):** repository identity, exact
  base/merge-base/head/tree OIDs, run identity, `patchSha256`/`gitlinksSha256`,
  impact scope descriptors and digests, findings, verdicts, receipts, ledger.
  `sourceRepositoryRoot` records the registered repository that supplied the
  objects (a locator, excluded from the evidence id). New plans leave
  `archiveSha256`/`snapshotSha256` empty; historical values are preserved.
- **Capture and verification are Git object reads only:** `Capture`/`Resolve`
  confirm the exact commits, trees and gitlink facts exist and still match the
  plan; the pinned diff is streamed through a hash, never stored.
- **Full and incremental scope:** incremental planning reads blobs with bounded
  `git ls-tree`/`cat-file --batch` (in memory); recovery re-derives the selected
  files and delta from the baseline and target commits and must reproduce the
  stored scope digest, otherwise it fails explicitly.
- **Reviewer binding:** the launcher gives the reviewer `GIT_DIR` = the pinned
  repository's git directory with no work tree, `GIT_NO_REPLACE_OBJECTS=1`,
  no system/global config, and (for sandboxed adapters) a read grant on only
  that git dir. The reviewer's working directory is AO scratch space, so the
  worker's files, index, HEAD and branch refs are not reachable through plain
  `git show/diff <oid>`. The prompt lists the exact OIDs and read commands.
  This is access-path binding, not a process sandbox: an adapter that can read
  arbitrary host paths is still limited by its own policy and the prompt.
- **Strict/qualification paths:** span verification reads the pinned blob from
  Git. `snapshot_verifier` receipt producers ran a command in a copied tree; with
  no tree they are held (explicit "unsupported" warning, no receipt). The strict
  daemon integration test that depended on them is skipped pending #275/#276.
- **Failure semantics:** missing objects, a repository that no longer matches the
  plan, submodule/unsupported tree entries, or a digest mismatch return explicit
  errors. Mutable working-tree content is never substituted.

## Compatibility limits and owner decisions

- Runs captured **before** this change have no `sourceRepositoryRoot`. Their
  legacy payload is intentionally not read, so any such run still `running` at
  upgrade fails verification with `source_repository_unknown` (a recoverable
  failure) and needs a fresh review of the same head. Drain running reviews
  before deploying where possible. Completed history stays readable: verdicts,
  findings, receipts and plans live in the database; no provenance is invented.
- Incremental planning against a *pre-change* baseline run falls back to a full
  review (`baseline_coverage_untrusted`).
- If the worker's worktree/repository is deleted or its objects are garbage
  collected, source cannot be reconstructed: the run reports an explicit
  `pinned_object_unavailable`/`repository_unavailable` error. Historical
  provenance is never fabricated.
- Rollback: older binaries expect `review-evidence/sha256` payloads. After the
  legacy store is reclaimed, rolling back means pre-change runs cannot resume;
  keep a backup (or skip the cleanup) until the new build is accepted.
- Overlap with #275/#276 (qualification retirement): this change does not add,
  remove or alter any qualification gate; it only changes where the pinned input
  comes from.

## Operator procedure for the existing store (separate owner operation)

No destructive action is performed by the code change or by CI.

1. **Deploy** the new build. The old store is now unused by the runtime.
2. **Drain** (recommended): let `running` reviews finish, or accept that
   pre-change running runs will need a fresh review.
3. **Inventory (dry-run, default):**
   `scripts/review-evidence-cleanup.sh --data-dir "$AO_DATA_DIR" --db "$AO_DATA_DIR/<ao>.db"`
   lists every entry, marks entries referenced by running runs as `keep`, and
   prints entry/byte totals. `--db` is opened read-only.
4. **Verify the new runtime does not depend on old payloads:** run a review (or
   restart the daemon) and confirm nothing is written under `review-evidence/`
   and the `sha256` tree's size and mtimes are unchanged.
5. **Stop the daemon**, then apply:
   `scripts/review-evidence-cleanup.sh ... --apply --daemon-stopped`.
   It prints `bytes reclaimed`. It refuses to run without `--daemon-stopped` and
   a protection source, never crosses a mount, and never follows symlinks.
6. Restart the daemon.

Verified on a disposable fixture with `scripts/test-review-evidence-cleanup.sh`
(dry-run is non-destructive, protected entries survive, staging leftovers and
inactive entries are reclaimed, symlinks are not followed, `--db` protection).

## Unsupported / follow-ups (owner decision)

- A worker repository whose objects were garbage-collected or deleted cannot
  serve a review; the run holds/fails explicitly.
- One reviewer launch cannot span multiple repositories (`GIT_DIR` is single).
- Strict `snapshot_verifier` producers need #275/#276 to retire or redesign them.
