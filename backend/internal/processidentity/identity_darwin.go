//go:build darwin

package processidentity

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func currentBootID() (string, error) { return unix.Sysctl("kern.bootsessionuuid") }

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
