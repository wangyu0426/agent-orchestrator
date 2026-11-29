// Package processidentity captures and verifies operating-system process
// identities without treating a reused PID as the original process.
package processidentity

import "errors"

// Identity is the process's boot epoch and kernel start token. Both values
// must match before a persisted PID can be treated as the same process.
type Identity struct {
	BootID    string `json:"bootId,omitempty"`
	StartTime string `json:"startTime,omitempty"`
}

// Evidence describes the result of comparing a saved process identity with
// current platform evidence.
type Evidence string

// Evidence values describe the relation between a saved and current process.
const (
	Exact        Evidence = "exact"
	PreviousBoot Evidence = "previous_boot"
	PIDReused    Evidence = "pid_reused"
	Missing      Evidence = "missing"
	Unknown      Evidence = "unknown"
)

var errProcessMissing = errors.New("process is absent")

var (
	readBootID       = currentBootID
	readProcessStart = processStartTime
)

// Empty reports that the value cannot identify a process safely.
func (i Identity) Empty() bool { return i.BootID == "" || i.StartTime == "" }

// Capture identifies pid on the current host boot.
func Capture(pid int) (Identity, error) {
	if pid <= 0 {
		return Identity{}, errors.New("process identity requires a positive pid")
	}
	boot, err := readBootID()
	if err != nil || boot == "" {
		return Identity{}, errors.Join(errors.New("read host boot identity"), err)
	}
	start, err := readProcessStart(pid)
	if err != nil {
		return Identity{}, err
	}
	return Identity{BootID: boot, StartTime: start}, nil
}

// Inspect compares the saved identity with the process currently using pid.
// PreviousBoot proves every process from the recorded boot has ended. Missing
// or reused PIDs on the same boot remain unknown because descendants may have
// outlived their recorded root.
func Inspect(pid int, expected Identity) Evidence {
	if pid <= 0 || expected.Empty() {
		return Unknown
	}
	boot, err := readBootID()
	if err != nil || boot == "" {
		return Unknown
	}
	if boot != expected.BootID {
		return PreviousBoot
	}
	start, err := readProcessStart(pid)
	if errors.Is(err, errProcessMissing) {
		return Missing
	}
	if err != nil {
		return Unknown
	}
	if start != expected.StartTime {
		return PIDReused
	}
	return Exact
}
