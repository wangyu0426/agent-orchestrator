//go:build !windows

package crashcampaign

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockFile takes an exclusive, blocking advisory lock. The kernel drops it when
// the holder is killed, so a crashed worker never wedges recovery.
func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil { //nolint:gosec // fd fits int
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
