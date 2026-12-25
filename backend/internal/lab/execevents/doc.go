// Package execevents defines the redacted lifecycle-evidence events, scoped
// readiness and bounded counters from docs/execution-os-v2/operations.md
// ("Instrumentation and acceptance").
//
// It is diagnostic only. Nothing here decides, admits, prunes or clears a hold:
// a failed, disabled or full sink drops events and counts the drop, and the
// caller's decision is unchanged. Durable decisions and receipts stay
// authoritative. The package is not wired into any running component, opens no
// listener, collects no tokens and adds no approval surface.
package execevents
