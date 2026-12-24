package ptyowner

import (
	"errors"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

// Backend names the runtime that owns the terminal.
type Backend string

// Supported backends.
const (
	BackendNative Backend = "native" // Linux/macOS PTY host
	BackendConPTY Backend = "conpty" // Windows ConPTY host
	BackendTmux   Backend = "tmux"   // legacy tmux runtime
)

var (
	// ErrInvalidLaunch means a launch record cannot identify its processes safely.
	ErrInvalidLaunch = errors.New("launch record is invalid")
	// ErrLaunchMismatch means a registry record belongs to a different launch.
	ErrLaunchMismatch = errors.New("registry record does not match the launch")
	// ErrTransferUnproven means live ownership cannot move without proof.
	ErrTransferUnproven = errors.New("live transfer is not proven")
)

// Process is a PID with the identity captured at its birth.
type Process struct {
	PID      int
	Identity processidentity.Identity
}

// Usable reports whether the process can be identified without trusting the PID.
func (p Process) Usable() bool { return p.PID > 0 && !p.Identity.Empty() }

// Launch binds one terminal's registry entry, host, workload and controller.
type Launch struct {
	SessionID string
	LaunchID  string
	Backend   Backend
	// Fence is the controller boot that owns the launch.
	Fence    bootepoch.Fence
	Host     Process
	Workload Process
	// Legacy marks a record recognized from an old handle that has no launch id
	// or process identity. It is readable but never proves ownership.
	Legacy bool
}

// Validate checks that the launch is bound to a launch id, a controller fence
// and identified processes. Legacy records only need a session id.
func (l Launch) Validate() error {
	if l.SessionID == "" {
		return fmt.Errorf("%w: missing session id", ErrInvalidLaunch)
	}
	switch l.Backend {
	case BackendNative, BackendConPTY, BackendTmux:
	default:
		return fmt.Errorf("%w: unknown backend %q", ErrInvalidLaunch, l.Backend)
	}
	if l.Legacy {
		return nil
	}
	if l.LaunchID == "" {
		return fmt.Errorf("%w: missing launch id", ErrInvalidLaunch)
	}
	if !l.Fence.Valid() {
		return fmt.Errorf("%w: missing controller fence", ErrInvalidLaunch)
	}
	if !l.Host.Usable() {
		return fmt.Errorf("%w: host process is not identified", ErrInvalidLaunch)
	}
	if !l.Workload.Usable() {
		return fmt.Errorf("%w: workload process is not identified", ErrInvalidLaunch)
	}
	return nil
}

// Registry is the persisted entry the launch must agree with.
type Registry struct {
	SessionID string
	LaunchID  string
	HostPID   int
	Identity  processidentity.Identity
}

// CheckRegistry binds a registry entry to the launch: session, launch id, host
// PID and host identity must all match. A registry entry from an older launch
// of the same session is a mismatch, not a fallback.
func (l Launch) CheckRegistry(r Registry) error {
	switch {
	case l.Legacy:
		return fmt.Errorf("%w: legacy record carries no launch", ErrLaunchMismatch)
	case r.SessionID != l.SessionID:
		return fmt.Errorf("%w: session %q != %q", ErrLaunchMismatch, r.SessionID, l.SessionID)
	case r.LaunchID != l.LaunchID:
		return fmt.Errorf("%w: launch %q != %q", ErrLaunchMismatch, r.LaunchID, l.LaunchID)
	case r.HostPID != l.Host.PID || r.Identity != l.Host.Identity:
		return fmt.Errorf("%w: host process differs", ErrLaunchMismatch)
	}
	return nil
}

// Ref is a parsed runtime handle.
type Ref struct {
	SessionID string
	LaunchID  string
	// Legacy is true for an old handle: a bare session id with no launch.
	Legacy bool
}

// ParseHandle recognizes both handle shapes. A bare id is an old handle and is
// still accepted; "id@launch" is bound to one launch.
func ParseHandle(handle string) (Ref, error) {
	if strings.TrimSpace(handle) == "" || strings.ContainsAny(handle, " \t\r\n") {
		return Ref{}, fmt.Errorf("%w: empty or malformed handle", ErrInvalidLaunch)
	}
	id, launch, found := strings.Cut(handle, "@")
	if id == "" || (found && launch == "") || strings.Contains(launch, "@") {
		return Ref{}, fmt.Errorf("%w: malformed handle %q", ErrInvalidLaunch, handle)
	}
	return Ref{SessionID: id, LaunchID: launch, Legacy: !found}, nil
}

// Handle renders the launch-bound handle.
func (l Launch) Handle() string {
	if l.Legacy || l.LaunchID == "" {
		return l.SessionID
	}
	return l.SessionID + "@" + l.LaunchID
}

// Matches reports whether ref names this launch. A legacy ref names the session
// only, so it never matches a launch-bound record as that launch.
func (l Launch) Matches(ref Ref) bool {
	if ref.SessionID != l.SessionID {
		return false
	}
	if ref.Legacy {
		return l.Legacy
	}
	return ref.LaunchID == l.LaunchID
}
