# Review evidence: ephemeral Git-pinned inputs and legacy-store migration

Issue #279. Production incident: `$AO_DATA_DIR/review-evidence/sha256` grew to
127 GiB / 4.3M files because every review run captured a full source tree plus a
`snapshot.tar` (~107 MiB each) that was never reclaimed.

## What changed

Git is the source of truth for source content. AO keeps only the *identity* of a
review input, never a copy.

- **Durable (unchanged, in the run row):** repository identity, exact
  base/merge-base/head/tree OIDs, run identity, content digests
  (`snapshotSha256`, `archiveSha256`, `patchSha256`, `gitlinksSha256`), impact
  scope descriptors/digests, findings, verdicts, receipts, ledger. The plan also
  records `sourceRepositoryRoot`, the registered repository that supplied the
  objects. It is a locator and is excluded from the evidence id, so existing ids
  are unchanged.
- **Ephemeral (new root `review-evidence/ephemeral`):** the read-only tree,
  diff and gitlink manifest a reviewer needs, plus the bounded incremental scope
  packet. They are built from exact pinned OIDs (never the worker checkout or a
  moving branch), verified against the persisted digests, and rebuilt on demand
  by `Resolve`/`ResolveImpactScope` if absent. The tar is only hashed (streamed),
  never written. No `manifest.json` is written.
- **Verification without materialization:** `ResolvePinned` (used for incremental
  launches and for submission-time verification) checks that the exact commits,
  trees and gitlink facts still exist and match, without writing source.
  Incremental reviewers only ever receive the selected-files packet.
- **Bounds:** at most 2 concurrent materializations process-wide, one in-flight
  build per input, atomic publish by rename.
- **Cleanup:** the daemon reconciles at startup and every 5 minutes
  (`RunEphemeralReconciler`). It keeps inputs of `running` review runs and any
  entry touched within 15 minutes (concurrent readers, launches whose row is not
  yet visible, unknown liveness after restart) and removes the rest, including
  crash-leftover staging directories. If the running-run query fails, nothing is
  deleted. Only direct children of the ephemeral root are ever removed; symlinks
  are never followed. The legacy `sha256` tree is never touched by the daemon.

Failure semantics: a missing object, a repository that no longer matches the
plan's identity, a submodule/unsupported tree entry, or a digest mismatch is an
explicit error (classified transient/deterministic as before). Nothing is
substituted and nothing is marked verified.

## Compatibility limits and owner decisions

- Runs captured **before** this change have no `sourceRepositoryRoot`. Their
  legacy payload is intentionally not read, so any such run that is still
  `running` at upgrade fails verification with `source_repository_unknown` (a
  recoverable failure) and needs a fresh review of the same head. Drain running
  reviews before deploying where possible. Completed history stays readable:
  verdicts, findings, receipts and plans live in the database.
- Incremental planning against a *pre-change* baseline run falls back to a full
  review (`baseline_coverage_untrusted`). Planning an incremental scope still
  rebuilds the two full trees transiently (selection reads them); they are
  swept by the reconciler, and the reviewer receives only the bounded packet.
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
   restart the daemon) and confirm new bytes appear only under
   `review-evidence/ephemeral` and shrink after the reconcile window; the
   `sha256` tree's size is unchanged.
5. **Stop the daemon**, then apply:
   `scripts/review-evidence-cleanup.sh ... --apply --daemon-stopped`.
   It prints `bytes reclaimed`. It refuses to run without `--daemon-stopped` and
   a protection source, never crosses a mount, and never follows symlinks.
6. Restart the daemon.

Verified on a disposable fixture with `scripts/test-review-evidence-cleanup.sh`
(dry-run is non-destructive, protected entries survive, staging leftovers and
inactive entries are reclaimed, symlinks are not followed, `--db` protection).
