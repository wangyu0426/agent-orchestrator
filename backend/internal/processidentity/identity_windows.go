//go:build windows

package processidentity

import (
	"encoding/hex"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

func currentBootID() (string, error) {
	var buf [128]byte
	var returned uint32
	if err := windows.NtQuerySystemInformation(
		int32(windows.SystemBootEnvironmentInformation),
		unsafe.Pointer(&buf[0]), uint32(len(buf)), &returned,
	); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:16]), nil
}

func processStartTime(pid int) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return "", errProcessMissing
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return "", fmt.Errorf("read process %d start time: %w", pid, err)
	}
	return fmt.Sprintf("%d", uint64(creation.HighDateTime)<<32|uint64(creation.LowDateTime)), nil
}
