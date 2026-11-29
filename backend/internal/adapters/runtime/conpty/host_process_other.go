//go:build !linux

package conpty

func preparePTYHostProcess() error { return nil }
