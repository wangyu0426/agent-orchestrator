// Package verifyexec is the operator verification, rollback and resume step of
// Execution OS V2 (card VERIFY, #209). It follows switchexec: after one
// approved local transition it joins version evidence, store and migration
// state, grants, the process inventory, current observations (poller, adoption,
// telemetry readiness) and pending commands into one status, and holds
// whenever any piece is failed, unknown or unreadable.
//
// It offers exactly two consequential actions, each behind a signed, expiring,
// single-use authorization that the verifier itself cannot issue:
//
//   - Rollback reverts only the typed units and the selector pointer to the
//     retained previous release. It never restores or rewinds the store, so
//     newer writes survive, and it is refused unless the previous release can
//     honor the current schema, pending effects and active plan format.
//   - Resume compare-and-clears the plan's own drain barrier exactly once,
//     after a fresh scoped healthy receipt and a still valid authorization.
//     Repeating it converges and never clears a second time.
//
// Admission stays held by every failure, by a rollback, and by an unreadable
// journal. Status is read-only and works while the daemon is down: a probe that
// cannot answer is a hold, not an error. The package is a lab component and is
// not wired into any running daemon; it restores nothing and authorizes no
// production action.
package verifyexec
