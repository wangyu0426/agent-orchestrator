// Package switchexec is the restricted local transition executor for Execution
// OS V2 (card SWITCH, #208). It carries one owner-approved, immutable plan
// through a staged selector switch and nothing else: it holds an exclusive
// lock, binds the plan to a signed approval and to current backup and drain
// evidence, restarts only the typed units the plan names (controller, poller,
// gateway), swaps the new-host selector pointer atomically, and journals every
// step in a private hash-chained journal.
//
// It is a lab component and is not wired into any running daemon. It runs no
// arbitrary command: every action is a typed Units operation or a rename in
// its own root. It holds only the approver's public key, so it cannot approve
// its own plan. It never resumes: after a crash Recover reports what is
// actually true (selector target, running digests, host birth IDs) and
// changes nothing. It never clears the drain barrier; admission stays held
// until a later verified step releases it. The executor ships dormant and is
// activated only against a matching installed set.
package switchexec
