// Package soakqual is the support-envelope qualification of Execution OS V2
// (card SOAK, #213). It turns the recorded results of the qualification
// campaign (operations.md, "Qualification campaign", gates 5 and 6) into one
// redacted evidence packet and a per-tuple verdict.
//
// Rules the package enforces:
//
//   - A tuple is Supported only when it met every prescribed gate: forward and
//     back cycles, soak duration, injected replacements, zero safety
//     violations, no planner calls, a fully reconciled pending ledger, bounded
//     resource trends and the availability budget against the same-load
//     baseline.
//   - Safety failure blocks promotion and downgrades the claim. A missed
//     availability target downgrades it to Narrowed. A tuple missing evidence
//     is Held. Unknown means hold; nothing defaults to supported.
//   - An advertised tuple that requires staging evidence stays Held until a
//     separately authorized staging record is attached.
//   - The four required injections (provider loss, silent long tool, partial
//     observation, unrelated unit restart) must each have a recorded outcome;
//     an unsupported case must be Excluded or Held, never silently dropped.
//   - Counterexamples are preserved verbatim in the packet. A verdict never
//     promotes or broadens anything: the packet carries no approval, and a
//     tuple not advertised is never evaluated into support.
//
// The package consumes recorded facts only: it runs no binary, opens no
// database, calls no provider and touches no service. It is a lab component,
// not wired into any running daemon.
package soakqual
