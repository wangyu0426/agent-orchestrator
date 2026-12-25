//go:build !linux && !darwin && !windows

package processidentity

import (
	"errors"
	"time"
)

func currentBootID() (string, error) {
	return "", errors.New("host boot identity is unavailable on this platform")
}

// BootTime is unavailable on this platform.
func BootTime() (time.Time, error) {
	return time.Time{}, errors.New("host boot time is unavailable on this platform")
}

func processStartTime(int) (string, error) {
	return "", errors.New("kernel process start identity is unavailable on this platform")
}
