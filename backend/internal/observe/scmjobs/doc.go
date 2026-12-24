// Package scmjobs defines the bounded, read-only job contract between the
// control daemon and an SCM read executor (card OBSERVE, #195).
//
// A Job names one fixed authenticated read operation, one bounded subject and
// the source generation the daemon expects to answer it. A Result carries the
// provider-neutral observations back in a typed envelope. Neither carries a
// credential, a database handle or a write operation: the daemon mints
// credentials and decides canonical attribution (which session owns which
// PR); an executor only reads.
//
// The only executor here is Embedded, which runs the jobs in-process against
// the existing provider. Adapter lets the unchanged SCM observer consume it, and
// Shadow compares a candidate executor to the embedded reads and discards the
// candidate's results. Nothing in this package is wired into the daemon, opens a
// listener or switches a process; GitLab and every unsupported operation keep
// their existing embedded path.
package scmjobs
