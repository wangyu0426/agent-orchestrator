//go:build windows

package processidentity

import (
	"encoding/hex"
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func currentBootID() (string, error) {
	// SYSTEM_BOOT_ENVIRONMENT_INFORMATION contains an 8-byte-aligned field.
	// A byte array has alignment 1, which can make NtQuerySystemInformation
	// raise STATUS_DATATYPE_MISALIGNMENT on Windows hosts that enforce it.
	var buf [16]uint64
	var returned uint32
	if err := windows.NtQuerySystemInformation(
		int32(windows.SystemBootEnvironmentInformation),
		unsafe.Pointer(&buf[0]), uint32(unsafe.Sizeof(buf)), &returned,
	); err != nil {
		return "", err
	}
	bootID := (*[16]byte)(unsafe.Pointer(&buf[0]))
	if *bootID == [16]byte{} {
		return "", errors.New("windows boot identifier is empty")
	}
	return hex.EncodeToString(bootID[:]), nil
}

// BootTime reports when the current host boot began, from the wall clock and
// the tick count. A Fast Startup shutdown keeps the tick count, which only makes
// the boot look older.
func BootTime() (time.Time, error) {
	uptime := windows.DurationSinceBoot()
	if uptime <= 0 {
		return time.Time{}, errors.New("windows reports no uptime")
	}
	return time.Now().Add(-uptime), nil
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
