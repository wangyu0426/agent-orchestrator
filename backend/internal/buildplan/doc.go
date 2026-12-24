// Package buildplan is the pinned component planner for Execution OS V2
// (card BUILD, #193). Given an explicitly selected target revision and a
// read-only inventory of the installed legacy set, it computes which release
// units are affected from their transitive build inputs, emits a read-only
// plan with a compatibility and blocker report, and seals an immutable release
// set from trusted, attested builds. The release set carries detached host
// selectors, per-tree supervisor scope declarations and retained shims.
//
// The package is not wired into any running component. It never switches a
// selector, never signs, never publishes a build and never writes to the
// installed set: every output is a value, and discarding a candidate changes
// nothing. It reads source only through the Source interface (a Git-backed
// implementation runs read-only plumbing commands) and verifies artifacts only
// against a Trusted source that is independent of the candidate.
//
// Unknown means hold. A changed path that no unit definition classifies expands
// the affected set to every unit and raises a blocker. The target is always a
// full commit SHA chosen by the caller; the planner never resolves a newer head.
package buildplan
