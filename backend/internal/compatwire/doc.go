// Package compatwire defines the private, local compatibility protocol from
// ADR V2-4: a role-specific hello, tested-tuple negotiation, a request envelope
// and reply, canonical digests, and bounded framing.
//
// The package is not wired into any running component. It opens no listener,
// routes no method, stores nothing and grants no authority. The legacy Chat and
// PTY host protocols are unchanged and stay in use. The contract is described
// in docs/execution-os-v2/local-wire-protocol.md, and testdata/conformance
// holds language-neutral vectors for it.
package compatwire
