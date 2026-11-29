//go:build !linux && !darwin && !windows

package processidentity

import "errors"

func currentBootID() (string, error) {
	return "", errors.New("host boot identity is unavailable on this platform")
}

func processStartTime(int) (string, error) {
	return "", errors.New("kernel process start identity is unavailable on this platform")
}
