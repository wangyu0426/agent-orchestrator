// Package execlab is the disposable installation lab for Execution OS V2
// (card LAB, #189). It builds a two-release fixture with an independent
// supervisor model, fake native providers, Git repositories, a virtual tracker
// clock and a redacted before/after inventory, then reproduces distinct fault
// cases so later cards can compare against a recorded baseline.
//
// The lab is test support only: nothing in the daemon imports it, it never
// touches live services, credentials or ~/.ao, and it contains no release or
// live-inspection logic. All state lives in a scratch directory that Close
// destroys; results are preserved only as digest-named JSON in a caller-chosen
// results directory.
//
// The supervisor is a model: scopes are named sets of real fake-provider
// process groups, and stopping a scope SIGKILLs every group in it. That mirrors
// control-group cleanup without issuing any service-manager command.
package execlab
