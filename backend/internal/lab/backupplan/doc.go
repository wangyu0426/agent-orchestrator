// Package backupplan is the offline backup and recoverable-release validator
// for Execution OS V2 (card BACKUP, #196). It takes a consistent snapshot of
// the SQLite database (VACUUM INTO, safe amid WAL writes), copies the named
// private sidecars, records watermarks and retained artifacts in a restricted
// plan journal, restores the snapshot into an isolated scratch directory and
// compares integrity, later writes and sidecars. A viable receipt is issued
// only when every comparison matches.
//
// The package is not wired into any running component. It never restores over
// a live data directory, never switches anything live and never opens the
// source for writing. The journal has its own format version, separate from
// the database schema; readers for predecessor versions are retained and a
// newer version is refused rather than guessed at. Cleanup removes only
// incomplete staging directories, never a committed backup.
package backupplan
