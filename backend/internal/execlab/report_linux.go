//go:build linux

package execlab

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Case names a distinct fault.
type Case string

// Fault cases. They are separate on purpose: each leaves a different set of
// processes alive.
const (
	CaseDaemonTermination Case = "daemon-only-termination"
	CaseQuit              Case = "quit"
	CaseServiceStop       Case = "whole-service-stop"
	CaseFailedProbe       Case = "failed-probe"
)

// Entry is one redacted inventory row. Pids and birth tokens are replaced with
// stable labels so reports compare across machines.
type Entry struct {
	Role      string `json:"role"`
	Scope     string `json:"scope"`
	Release   string `json:"release"`
	Native    string `json:"native,omitempty"`
	Birth     string `json:"birth"`
	Alive     bool   `json:"alive"`
	ToolAlive bool   `json:"toolAlive,omitempty"`
}

// Inventory is a redacted process snapshot.
type Inventory []Entry

// Report is the preserved result of one case. It holds no real-time values.
type Report struct {
	Layout          Layout            `json:"layout"`
	Case            Case              `json:"case"`
	Before          Inventory         `json:"before"`
	AfterFault      Inventory         `json:"afterFault"`
	AfterRestore    Inventory         `json:"afterRestore,omitempty"`
	Verdicts        map[string]string `json:"verdicts,omitempty"`
	Restore         map[string]string `json:"restore,omitempty"`
	OutageSeconds   int               `json:"controlOutageVirtualSeconds"`
	RequestsQueued  int               `json:"requestsQueued"`
	RequestsDrained int               `json:"requestsDrained"`
	QueuedSessions  []string          `json:"queuedSessions"`
	DrainedSessions []string          `json:"drainedSessions,omitempty"`
	Calls           map[string]int    `json:"calls"`
	BindingsBefore  []Binding         `json:"bindingsBefore"`
	BindingsAfter   []Binding         `json:"bindingsAfter"`
	WorktreeHeads   map[string]string `json:"worktreeHeads"`
}

// redactor assigns stable labels to birth tokens in order of first appearance.
type redactor struct{ births map[string]string }

func (r *redactor) birth(p *Proc) string {
	k := p.Identity.BootID + "/" + p.Identity.StartTime
	if r.births[k] == "" {
		r.births[k] = fmt.Sprintf("birth-%d", len(r.births)+1)
	}
	return r.births[k]
}

func (f *Fixture) snapshot(r *redactor) Inventory {
	f.Sup.mu.Lock()
	var all []*Proc
	for _, ps := range f.Sup.scopes {
		all = append(all, ps...)
	}
	f.Sup.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].Seq < all[j].Seq })
	inv := make(Inventory, 0, len(all))
	for _, p := range all {
		inv = append(inv, Entry{Role: p.Role, Scope: p.Scope, Release: p.Release, Native: p.Native,
			Birth: r.birth(p), Alive: p.Alive(), ToolAlive: p.ToolAlive()})
	}
	return inv
}

func (f *Fixture) heads() map[string]string {
	out := map[string]string{}
	for _, s := range f.Sessions {
		h, err := git(s.Worktree, "rev-parse", "HEAD")
		if err != nil {
			h = "unreadable"
		}
		out[s.ID] = h
	}
	return out
}

// Run builds a fixture under scratch, reproduces one case and destroys the
// scratch resources before returning.
func Run(scratch string, layout Layout, c Case) (rep Report, err error) {
	dir, err := os.MkdirTemp(scratch, "lab-")
	if err != nil {
		return rep, err
	}
	f, err := NewFixture(dir, layout)
	if err != nil {
		return rep, errors.Join(err, os.RemoveAll(dir))
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	red := &redactor{births: map[string]string{}}
	rep = Report{Layout: layout, Case: c, Before: f.snapshot(red), BindingsBefore: f.Tracker.Bindings()}
	start := f.Clock.Now()
	down := true
	switch c {
	case CaseDaemonTermination:
		err = f.FaultDaemonKill()
	case CaseQuit:
		err = f.FaultQuit()
	case CaseServiceStop:
		err = f.FaultServiceStop()
	case CaseFailedProbe:
		down = false
		rep.Verdicts = map[string]string{}
		for _, s := range f.Sessions {
			rep.Verdicts[s.Native] = f.Probe(s, true)
		}
	default:
		err = fmt.Errorf("unknown case %q", c)
	}
	if err != nil {
		return rep, err
	}
	if down {
		for _, s := range f.Sessions {
			f.Clock.Advance(OutageStep)
			rep.QueuedSessions = append(rep.QueuedSessions, f.Tracker.Enqueue(s.ID).Session)
		}
		rep.RequestsQueued = f.Tracker.Backlog()
	}
	rep.AfterFault = f.snapshot(red)
	if down {
		if rep.Restore, err = f.Restore(); err != nil {
			return rep, err
		}
		drained := f.Tracker.Drain()
		rep.RequestsDrained = len(drained)
		for _, r := range drained {
			rep.DrainedSessions = append(rep.DrainedSessions, r.Session)
		}
		rep.AfterRestore = f.snapshot(red)
		rep.OutageSeconds = int(f.Clock.Now().Sub(start).Seconds())
	}
	rep.Calls = f.Tracker.Calls()
	rep.BindingsAfter = f.Tracker.Bindings()
	rep.WorktreeHeads = f.heads()
	return rep, nil
}

// Digest is the SHA-256 of the report's canonical JSON encoding.
func (r Report) Digest() (string, []byte, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), b, nil
}

// Preserve writes the report to dir as <digest>.json and returns the digest.
// Existing files are never overwritten with different content.
func Preserve(dir string, r Report) (string, error) {
	d, b, err := r.Digest()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, d+".json")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		old, rerr := os.ReadFile(path)
		if rerr != nil {
			return "", rerr
		}
		if !bytes.Equal(old, b) {
			return "", fmt.Errorf("digest collision at %s", path)
		}
		return d, nil
	}
	if err != nil {
		return "", err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return "", err
	}
	return d, f.Close()
}

// Verify rereads a preserved result and checks its name matches its content.
func Verify(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	if got, want := hex.EncodeToString(sum[:])+".json", filepath.Base(path); !strings.EqualFold(got, want) {
		return fmt.Errorf("digest mismatch: content %s, file %s", got, want)
	}
	return nil
}
