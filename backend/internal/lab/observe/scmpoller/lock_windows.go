//go:build windows

package scmpoller

// The isolation experiment is Linux/POSIX-only (peer credentials are
// unsupported elsewhere, so no peer is ever accepted); these are no-ops.
func lockSocketDir(string) (func(), error) { return func() {}, nil }
func checkPrivateDir(string) error         { return nil }
