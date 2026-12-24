//go:build windows

package verifyexec

// The verifier is Linux/POSIX-only in the lab; refuse rather than run unlocked.
func acquire(string) (func(), error) { return nil, ErrBusy }
