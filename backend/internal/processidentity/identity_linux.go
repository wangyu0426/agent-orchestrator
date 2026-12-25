//go:build linux

package processidentity

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

var errorsNewMalformedStat = errors.New("malformed process stat record")

func errorsIsNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }

func currentBootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// BootTime reports when the current host boot began, to the second. The kernel
// derives it from the wall clock, so stepping the clock moves it too.
func BootTime() (time.Time, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	return parseBootTime(data)
}

func parseBootTime(stat []byte) (time.Time, error) {
	for line := range strings.Lines(string(stat)) {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "btime" {
			continue
		}
		seconds, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || seconds <= 0 {
			return time.Time{}, fmt.Errorf("parse host boot time %q", fields[1])
		}
		return time.Unix(seconds, 0), nil
	}
	return time.Time{}, errors.New("host boot time is missing from /proc/stat")
}

func processStartTime(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errorsIsNotExist(err) {
		return "", errProcessMissing
	}
	if err != nil {
		return "", err
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return "", errorsNewMalformedStat
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) <= 19 {
		return "", errorsNewMalformedStat
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", fmt.Errorf("parse process start time: %w", err)
	}
	return fields[19], nil
}
