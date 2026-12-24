//go:build windows

package switchexec

// The executor is Linux/POSIX-only in the lab; refuse rather than run unlocked.
func acquire(string) (func(), error) { return nil, ErrBusy }
