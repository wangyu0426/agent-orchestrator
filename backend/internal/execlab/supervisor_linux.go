//go:build linux

package execlab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/process"
	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

// Release is one packaged executable under test.
type Release struct {
	Name   string
	Binary string
}

// Proc is one fake process tree: a controller, or a provider host with a tool
// descendant sharing its process group.
type Proc struct {
	Role, Scope, Release, Native string
	PID, ToolPID, Seq            int
	Identity, ToolIdentity       processidentity.Identity
	done                         chan struct{}
}

// Alive reports whether the process itself is still running.
func (p *Proc) Alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// ToolAlive reports whether the tool descendant is still the same live process.
func (p *Proc) ToolAlive() bool {
	return p.ToolPID != 0 && processidentity.Inspect(p.ToolPID, p.ToolIdentity) == processidentity.Exact && !zombie(p.ToolPID)
}

// zombie reports a process that has exited but is not yet reaped by its new
// parent; it is not running, so it must not count as surviving.
func zombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	return i >= 0 && i+2 < len(b) && b[i+2] == 'Z'
}

// Supervisor models a service manager: named scopes own process groups and
// stopping a scope kills every group in it. It never contacts a real manager.
type Supervisor struct {
	dir      string
	mu       sync.Mutex
	scopes   map[string][]*Proc
	releases map[string]Release
	seq      int
}

func newSupervisor(dir string) *Supervisor {
	return &Supervisor{dir: dir, scopes: map[string][]*Proc{}, releases: map[string]Release{}}
}

func (s *Supervisor) addRelease(name string) (Release, error) {
	self, err := os.Executable()
	if err != nil {
		return Release{}, err
	}
	dst := filepath.Join(s.dir, "release-"+name)
	in, err := os.Open(self)
	if err != nil {
		return Release{}, err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700) //nolint:gosec // Release copy must be executable.
	if err != nil {
		return Release{}, err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return Release{}, err
	}
	if err := out.Close(); err != nil {
		return Release{}, err
	}
	r := Release{Name: name, Binary: dst}
	s.releases[name] = r
	return r, nil
}

// Start launches a helper from release in its own process group and places it
// in scope. It returns once the helper reports ready.
func (s *Supervisor) Start(release, role, native, scope string) (*Proc, error) {
	s.mu.Lock()
	rel, ok := s.releases[release]
	s.seq++
	seq := s.seq
	rp := readyPath(s.dir, fmt.Sprintf("%s-%d", role, s.seq))
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown release %q", release)
	}
	cmd := process.Command(rel.Binary) //nolint:gosec // Binary is a fixture-owned copy under the scratch dir.
	cmd.Env = append(os.Environ(), envRole+"="+role, envNative+"="+native, envRelease+"="+release, envReady+"="+rp)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &Proc{Role: role, Scope: scope, Release: release, Native: native, PID: cmd.Process.Pid, Seq: seq, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	abort := func(err error) (*Proc, error) {
		_ = syscall.Kill(-p.PID, syscall.SIGKILL)
		return nil, errors.Join(err, waitGone(func() bool { return !p.Alive() && !groupAlive(p.PID) }))
	}
	var r ready
	if err := waitReady(rp, &r); err != nil {
		return abort(err)
	}
	p.ToolPID = r.ToolPID
	var err error
	if p.Identity, err = processidentity.Capture(p.PID); err != nil {
		return abort(err)
	}
	if p.ToolPID != 0 {
		if p.ToolIdentity, err = processidentity.Capture(p.ToolPID); err != nil {
			return abort(err)
		}
	}
	s.mu.Lock()
	s.scopes[scope] = append(s.scopes[scope], p)
	s.mu.Unlock()
	return p, nil
}

// StopScope SIGKILLs every process group in the scope, like control-group
// cleanup when a service unit stops.
func (s *Supervisor) StopScope(scope string) error {
	s.mu.Lock()
	procs := append([]*Proc(nil), s.scopes[scope]...)
	s.mu.Unlock()
	for _, p := range procs {
		if err := killTree(p, syscall.SIGKILL); err != nil {
			return err
		}
	}
	return nil
}

// KillProc SIGKILLs only the process itself, leaving its descendants alone.
func (s *Supervisor) KillProc(p *Proc) error {
	if err := syscall.Kill(p.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return waitGone(func() bool { return !p.Alive() })
}

// TerminateTree asks a process group to exit and waits for the whole tree.
func (s *Supervisor) TerminateTree(p *Proc) error { return killTree(p, syscall.SIGTERM) }

// Scopes returns scope names in order.
func (s *Supervisor) Scopes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.scopes))
	for k := range s.scopes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// killAll force-removes every process the supervisor ever started.
func (s *Supervisor) killAll() error {
	s.mu.Lock()
	var all []*Proc
	for _, ps := range s.scopes {
		all = append(all, ps...)
	}
	s.mu.Unlock()
	errs := make([]error, 0, len(all))
	for _, p := range all {
		errs = append(errs, killTree(p, syscall.SIGKILL))
	}
	return errors.Join(errs...)
}

func killTree(p *Proc, sig syscall.Signal) error {
	if err := syscall.Kill(-p.PID, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return waitGone(func() bool { return !p.Alive() && !p.ToolAlive() && !groupAlive(p.PID) })
}

func waitGone(gone func() bool) error {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if gone() {
			return nil
		}
	}
	return errors.New("process did not exit in time")
}

func waitReady(path string, r *ready) error {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		b, err := os.ReadFile(path)
		if err == nil {
			return json.Unmarshal(b, r)
		}
	}
	return errors.New("helper never reported ready")
}

// groupAlive reports whether any non-zombie process still belongs to process
// group pgid, whether or not the fixture recorded it.
func groupAlive(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return true // unknown: do not claim the group is gone
	}
	for _, e := range entries {
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			continue
		}
		var state byte
		var ppid, pg int
		if _, err := fmt.Sscanf(string(b[i+2:]), "%c %d %d", &state, &ppid, &pg); err != nil {
			continue
		}
		if pg == pgid && state != 'Z' {
			return true
		}
	}
	return false
}
