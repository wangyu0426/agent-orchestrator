//go:build linux

package execlab

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Layout decides where provider hosts live relative to the controller's
// service scope.
type Layout string

const (
	// LayoutShared puts hosts in the controller's service scope. It is the
	// negative control: stopping the service removes the hosts.
	LayoutShared Layout = "shared-service-scope"
	// LayoutIsolated gives each host its own scope.
	LayoutIsolated Layout = "isolated-host-scopes"
)

const serviceScope = "ao.service"

// Session is one fixture worker: a worktree, a PR binding and a provider host.
type Session struct {
	ID, Native, Worktree string
	Host                 *Proc
}

// Fixture is the disposable two-release installation.
type Fixture struct {
	Dir        string
	Layout     Layout
	Clock      *Clock
	Tracker    *Tracker
	Sup        *Supervisor
	Controller *Proc
	Sessions   []*Session
	repo       string
}

// NewFixture builds releases v1 and v2, a Git repo with two worktrees bound to
// fake PRs, a v1 controller and one v1 provider host per session.
func NewFixture(dir string, layout Layout) (*Fixture, error) {
	if layout != LayoutShared && layout != LayoutIsolated {
		return nil, fmt.Errorf("unsupported layout %q", layout)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f := &Fixture{Dir: dir, Layout: layout, Clock: NewClock(), Sup: newSupervisor(dir)}
	f.Tracker = newTracker(f.Clock)
	for _, r := range []string{"v1", "v2"} {
		if _, err := f.Sup.addRelease(r); err != nil {
			return nil, errors.Join(err, f.Close())
		}
	}
	if err := f.build(); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func (f *Fixture) build() error {
	f.repo = filepath.Join(f.Dir, "repo")
	if err := newRepo(f.repo); err != nil {
		return err
	}
	var err error
	if f.Controller, err = f.Sup.Start("v1", "controller", "", serviceScope); err != nil {
		return err
	}
	for i := 1; i <= 2; i++ {
		s := &Session{ID: fmt.Sprintf("s%d", i), Native: fmt.Sprintf("native-%d", i)}
		s.Worktree = filepath.Join(f.Dir, "wt-"+s.ID)
		branch := "session/" + s.ID
		head, err := addWorktree(f.repo, s.Worktree, branch)
		if err != nil {
			return err
		}
		f.Tracker.Bind(Binding{Session: s.ID, Branch: branch, PR: 100 + i, Head: head})
		if err := f.launch(s, "v1"); err != nil {
			return err
		}
		f.Sessions = append(f.Sessions, s)
	}
	return nil
}

func (f *Fixture) hostScope(s *Session) string {
	if f.Layout == LayoutIsolated {
		return "host-" + s.ID
	}
	return serviceScope
}

func (f *Fixture) launch(s *Session, release string) error {
	h, err := f.Sup.Start(release, "provider", s.Native, f.hostScope(s))
	if err != nil {
		return err
	}
	s.Host = h
	f.Tracker.Call("provider.launch")
	return nil
}

// Probe is the controller's liveness check. A failing probe yields
// "unavailable", never "exited": failure to probe proves nothing.
func (f *Fixture) Probe(s *Session, fail bool) string {
	f.Tracker.Call("probe")
	switch {
	case fail:
		return "unavailable"
	case s.Host.Alive():
		return "alive"
	default:
		return "exited"
	}
}

// Close force-removes every process and destroys the scratch directory.
func (f *Fixture) Close() error {
	return errors.Join(f.Sup.killAll(), os.RemoveAll(f.Dir))
}

// Faults.

// FaultDaemonKill terminates only the controller process.
func (f *Fixture) FaultDaemonKill() error { return f.Sup.KillProc(f.Controller) }

// FaultQuit is the controller's own quit path: it explicitly terminates every
// host tree, then exits. Session and worktree records are preserved.
func (f *Fixture) FaultQuit() error {
	for _, s := range f.Sessions {
		if err := f.Sup.TerminateTree(s.Host); err != nil {
			return err
		}
		f.Tracker.Call("quit.stop_agent")
	}
	return f.Sup.TerminateTree(f.Controller)
}

// FaultServiceStop stops the whole service scope.
func (f *Fixture) FaultServiceStop() error { return f.Sup.StopScope(serviceScope) }

// Restore starts a v2 controller and reconciles each session: a host whose
// birth identity still matches is adopted, anything else is relaunched.
func (f *Fixture) Restore() (map[string]string, error) {
	var err error
	if f.Controller, err = f.Sup.Start("v2", "controller", "", serviceScope); err != nil {
		return nil, err
	}
	modes := map[string]string{}
	for _, s := range f.Sessions {
		if f.Probe(s, false) == "alive" {
			f.Tracker.Call("provider.adopt")
			modes[s.Native] = "adopted"
			continue
		}
		if err := f.launch(s, "v2"); err != nil {
			return nil, err
		}
		modes[s.Native] = "relaunched"
	}
	return modes, nil
}

// OutageStep is the virtual time between enqueued requests during an outage.
const OutageStep = 5 * time.Second
