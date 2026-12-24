// Package rehearse is the lab-only rehearsal of Execution OS V2 (card
// REHEARSE, #212): deploy an update that AO itself produced while the planner
// is offline, without any live assignment, merge or deployment.
//
// It is a deterministic model. A hashed, immutable Fixture describes two
// concurrent roots, an independent task, a merge-gated chain, an invalid root
// and one active task that produces the candidate. A World schedules from the
// owner-approved manifest hashes only, models the separate human merge
// approval, and swaps one component at a time (controller, selector, poller,
// gateway) while a session is in tool use, pending input, CI failure or
// review. Every swap and revert is compared against exact identity, dirty
// edits, grants and pending work; any drift holds the world rather than being
// repaired. The planner is denied throughout: any path that needs it is
// refused and counted, and the rehearsal must complete with it unreachable.
//
// Results are written once, digest-named and immutable, so a staged rollback
// can be repeated and compared. Unsupported component combinations are
// quarantined and never applied. Nothing imports this package outside tests,
// and it touches no service, credential or ~/.ao state.
package rehearse
