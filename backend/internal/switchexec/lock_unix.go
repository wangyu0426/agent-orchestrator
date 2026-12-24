//go:build !windows

package switchexec

import (
	"os"

	"golang.org/x/sys/unix"
)

// acquire takes the executor's exclusive lock without blocking. Closing the
// file releases it, including when the process dies.
func acquire(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { //nolint:gosec // fd fits int
		_ = f.Close()
		return nil, ErrBusy
	}
	return func() { _ = f.Close() }, nil
}
