// Package scmpoller isolates GitHub polling in an optional local process
// (card POLL, #197). It is an experiment layered on the OBSERVE job contract
// (package scmjobs): the daemon keeps credential minting, canonical
// attribution and every write, and the poller only answers fixed, bounded,
// read-only jobs.
//
// The pieces are:
//
//   - a private job transport: one request per connection over a Unix domain
//     socket in a 0700 directory, length-prefixed strict JSON, and a kernel
//     peer-credential check on both ends. There is no TCP listener, no
//     generic request or proxy operation and no database or credential path.
//   - Server, which wraps any scmjobs.Executor (normally scmjobs.Embedded
//     bound to one source generation) behind that transport, and Client, an
//     scmjobs.Executor with a bounded queue, a rate-limit cooldown, a
//     revocable generation and strict result validation.
//   - Controller, which selects embedded, shadow or isolated reads per scope
//     (provider and host), tracks poller health and performs an explicit
//     guarded fallback: revoke the poller generation first, then read
//     embedded, then ask for every affected subject to be refreshed.
//
// Nothing here is wired into the daemon. The default and the fallback are the
// embedded path, which is also the measured baseline (see
// docs/execution-os-v2/poll-result.md).
package scmpoller
