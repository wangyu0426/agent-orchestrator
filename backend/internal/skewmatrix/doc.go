// Package skewmatrix is the packaged compatibility and migration verification
// of Execution OS V2 (card SKEW, #210, ADR V2-7). It builds the compatibility
// matrix for actual release digests and every claimed platform, checks that
// each cell has a recorded outcome equal to the expected one, and certifies a
// matrix only when it is complete.
//
// Rules the package enforces, none of which has an implicit exception:
//
//   - Adjacent released generations pass in both directions; N-2 and older are
//     rejected unless the older release is an explicitly retained legacy cohort.
//   - Data movement from a newer writer to an older reader (pending records,
//     backup restore, interrupted backfill) is accepted only when the older
//     reader declares it can honor the schema, pending effects and plan format.
//     Unknown capability is a refusal. This is the unsafe-downgrade refusal.
//   - A candidate whose release set differs from the trusted pinned digest is
//     rejected, and a failed certification never replaces the last certified
//     matrix.
//
// The package works on declared facts and recorded outcomes only: it runs no
// binary, opens no database and touches no service. Migration and rollback
// rehearsals that feed it use disposable copies. It is a lab component, not
// wired into any running daemon.
package skewmatrix
