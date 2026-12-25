//go:build darwin

package processidentity

import (
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

func currentBootID() (string, error) { return unix.Sysctl("kern.bootsessionuuid") }

// BootTime reports when the current host boot began.
func BootTime() (time.Time, error) {
	boot, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return time.Time{}, err
	}
	if boot.Sec <= 0 {
		return time.Time{}, errors.New("kernel reports no boot time")
	}
	sec, nsec := boot.Unix()
	return time.Unix(sec, nsec), nil
}

func processStartTime(pid int) (string, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if errors.Is(err, unix.ESRCH) {
		return "", errProcessMissing
	}
	if err != nil {
		return "", err
	}
	start := info.Proc.P_starttime
	if start.Sec <= 0 {
		return "", fmt.Errorf("process %d has no kernel start time", pid)
	}
	return fmt.Sprintf("%d:%d", start.Sec, start.Usec), nil
}
