//go:build !windows

package scmpoller

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// lockSocketDir serializes socket creation across processes with an advisory
// lock beside the socket, so two starters cannot both decide a path is stale.
func lockSocketDir(path string) (func(), error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil { //nolint:gosec // fd fits int
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil // closing releases the lock
}

// checkPrivateDir refuses a socket directory other users could modify.
func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("scmpoller: %s is not a directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("scmpoller: cannot inspect %s", dir)
	}
	if int(st.Uid) != os.Getuid() || fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("scmpoller: %s must be owned by the current user with mode 0700, is %v", dir, fi.Mode().Perm())
	}
	return nil
}
