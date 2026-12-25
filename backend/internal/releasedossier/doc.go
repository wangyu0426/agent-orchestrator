// Package releasedossier is the owner release decision of Execution OS V2
// (card ACCEPT, #214). It assembles an immutable release dossier from the
// recorded qualification evidence, reconciles it independently against
// trusted inputs, and stores the human owner's accept, narrow, defer or reject
// record.
//
// Rules the package enforces:
//
//   - The dossier never approves anything. Readiness only means no blocker was
//     found; acceptance is a separate owner record naming the exact dossier
//     digest, artifact set and scope.
//   - Reconciliation does not trust the dossier. Digests, revision, per-tuple
//     verdicts and gate results are recomputed against trusted inputs supplied
//     by the caller independently of the candidate. Missing proof, a changed
//     revision, an unapproved exception, a missing signature, an unverifiable
//     packet or a failed recovery drill each block acceptance.
//   - A task merge is never a decision. There is no path from any merge or
//     automation identity to a record; an owner must be on the trusted owner
//     list and carry an attestation reference.
//   - A rejection, deferral or failed acceptance leaves the previously
//     approved set untouched. Changed input requires requalification: a
//     decision against a stale dossier is refused.
//   - An accepted record authorizes no deploy, merge, production plan or root
//     closure. Those need separate approval.
//
// The package consumes recorded facts only and touches no service, database or
// provider. It is a lab component, not wired into any running daemon.
package releasedossier
