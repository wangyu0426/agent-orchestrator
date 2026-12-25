package switchexec

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

// RunningUnit is what a unit manager reports about a running unit.
type RunningUnit struct {
	Digest  string // sha256 of the executable actually running
	BirthID string
}

// Host is one per-session host tree. It must live in its own scope, never in
// a unit the plan stops.
type Host struct {
	Scope   string // service-manager scope or unit holding the host tree
	BirthID string
	Digest  string
}

// Units is the typed unit seam. Stop affects exactly the named unit's control
// group and nothing else; there is no command string anywhere.
type Units interface {
	Running(ctx context.Context, unit string) (RunningUnit, error)
	Stop(ctx context.Context, unit string) error
	// Start starts the unit against the release the selector now names.
	Start(ctx context.Context, unit, release string) error
	Hosts(ctx context.Context) ([]Host, error)
}

// Evidence reads the two pieces of current evidence a plan binds. Neither can
// modify anything: the executor never clears a barrier.
type Evidence interface {
	BackupManifestHash(root, id string) (string, error)
	Barrier(planID string) (drainbarrier.Barrier, error)
}

// Config configures an executor.
type Config struct {
	Root           string // switch root, absolute
	Identity       string // this executor's name; never an approver
	Approver       ed25519.PublicKey
	Units          Units
	Evidence       Evidence
	Now            func() time.Time
	MaxEvidenceAge time.Duration
	// Hook is called before and after every journal record as "before:<event>"
	// and "after:<event>". A non-nil error simulates a crash at that point.
	Hook func(point string) error
}

// Executor carries out one approved plan.
type Executor struct{ c Config }

// New returns an executor. It does nothing until Execute.
func New(c Config) (*Executor, error) {
	if !filepath.IsAbs(c.Root) || filepath.Clean(c.Root) != c.Root || !idPattern.MatchString(c.Identity) ||
		c.Units == nil || c.Evidence == nil {
		return nil, fmt.Errorf("%w: executor configuration", ErrInvalidPlan)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.MaxEvidenceAge <= 0 {
		c.MaxEvidenceAge = 10 * time.Minute
	}
	return &Executor{c: c}, nil
}

func (e *Executor) dir() string          { return filepath.Join(e.c.Root, "executor") }
func (e *Executor) statePath() string    { return filepath.Join(e.dir(), "state") }
func (e *Executor) previousPath() string { return filepath.Join(e.dir(), "previous") }
func (e *Executor) journalPath(id string) string {
	return filepath.Join(e.dir(), "journal", id+".journal")
}
func (e *Executor) link() string            { return filepath.Join(e.c.Root, "current") }
func (e *Executor) release(r string) string { return filepath.Join(e.c.Root, "releases", r) }

// Install lays down a dormant executor in a scratch root and records the
// currently selected release as the retained previous set. It refuses an
// existing install and never touches the selector or any unit.
func (e *Executor) Install() error {
	cur, err := e.selected()
	if err != nil {
		return fmt.Errorf("%w: no current release: %w", ErrMismatch, err)
	}
	if err := os.MkdirAll(filepath.Join(e.dir(), "journal"), 0o700); err != nil {
		return err
	}
	if _, err := os.Lstat(e.statePath()); err == nil {
		return fmt.Errorf("%w: executor is already installed", ErrPlanUsed)
	}
	if err := writeAtomic(e.previousPath(), []byte(cur)); err != nil {
		return err
	}
	return writeAtomic(e.statePath(), []byte("dormant"))
}

// Activate arms the executor, but only when the selector still names the
// release recorded at install. On mismatch it stops before activation.
func (e *Executor) Activate() error {
	unlock, err := acquire(filepath.Join(e.dir(), "lock"))
	if err != nil {
		return err
	}
	defer unlock()
	prev, err := os.ReadFile(e.previousPath())
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMismatch, err)
	}
	cur, err := e.selected()
	if err != nil || cur != string(prev) {
		return fmt.Errorf("%w: selector %q, installed %q", ErrMismatch, cur, prev)
	}
	return writeAtomic(e.statePath(), []byte("active"))
}

func (e *Executor) active() error {
	b, err := os.ReadFile(e.statePath())
	if err != nil || string(b) != "active" {
		return ErrDormant
	}
	return nil
}

func (e *Executor) selected() (string, error) {
	t, err := os.Readlink(e.link())
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel("releases", t)
	if err != nil || !releasePattern.MatchString(rel) {
		return "", fmt.Errorf("selector target %q is not a release", t)
	}
	return rel, nil
}

func (e *Executor) crash(point string) error {
	if e.c.Hook != nil {
		if err := e.c.Hook(point); err != nil {
			return fmt.Errorf("%w at %s: %w", ErrCrashed, point, err)
		}
	}
	return nil
}

func (e *Executor) record(j *journal, event string, fields map[string]string) error {
	if err := e.crash("before:" + event); err != nil {
		return err
	}
	if err := j.append(event, fields); err != nil {
		return err
	}
	return e.crash("after:" + event)
}

// Result is the outcome of a completed plan. AdmissionHeld is always true:
// the executor never releases the barrier.
type Result struct {
	Release       string
	Digests       map[string]string
	HostBirths    map[string]string
	AdmissionHeld bool
}

// Execute runs one plan. Every check happens before the first change; a
// failure after activation leaves a terminal failed record and admission held,
// and is never retried or rolled back here.
func (e *Executor) Execute(ctx context.Context, p Plan, a Approval) (Result, error) {
	if err := e.active(); err != nil {
		return Result{}, err
	}
	unlock, err := acquire(filepath.Join(e.dir(), "lock"))
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	if !idPattern.MatchString(p.ID) {
		return Result{}, fmt.Errorf("%w: id", ErrInvalidPlan)
	}
	if _, err := os.Lstat(e.journalPath(p.ID)); err == nil {
		return Result{}, ErrPlanUsed
	}
	if err := e.preflight(ctx, p, a); err != nil {
		return Result{}, err
	}
	hosts, err := e.c.Units.Hosts(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("%w: host inventory: %w", ErrUnsafeStopScope, err)
	}
	if err := safeScopes(p, hosts); err != nil {
		return Result{}, err
	}
	j, err := createJournal(e.journalPath(p.ID))
	if err != nil {
		return Result{}, err
	}
	births := hostBirths(hosts)
	res, err := e.run(ctx, j, p, births)
	if err != nil {
		if !errors.Is(err, ErrCrashed) {
			_ = j.append(EvFailed, map[string]string{"error": err.Error(), "admission": "held"})
		}
		return Result{}, err
	}
	return res, nil
}

func (e *Executor) preflight(ctx context.Context, p Plan, a Approval) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Root != e.c.Root || p.Executor != e.c.Identity {
		return fmt.Errorf("%w: plan is for another executor or root", ErrInvalidPlan)
	}
	if err := a.verify(e.c.Approver, p, e.c.Identity); err != nil {
		return err
	}
	now := e.c.Now()
	if !now.Before(p.Expires) {
		return ErrExpired
	}
	if now.Sub(p.EvidenceAt) > e.c.MaxEvidenceAge || p.EvidenceAt.After(now) {
		return fmt.Errorf("%w: evidence time", ErrStaleEvidence)
	}
	mh, err := e.c.Evidence.BackupManifestHash(p.Backup.Root, p.Backup.ID)
	if err != nil || mh != p.Backup.ManifestHash {
		return fmt.Errorf("%w: backup receipt", ErrStaleEvidence)
	}
	b, err := e.c.Evidence.Barrier(p.Barrier.PlanID)
	if err != nil || b.Epoch != p.Barrier.Epoch || b.Scope != p.Scope || b.State != drainbarrier.StateQuiescent ||
		len(drainbarrier.Check(b, nil).Missing) != 0 {
		return fmt.Errorf("%w: drain barrier is not the quiescent one the plan names", ErrStaleEvidence)
	}
	// The installed set must be what the plan expects, before anything moves.
	cur, err := e.selected()
	if err != nil || cur != p.Selector.FromRelease {
		return fmt.Errorf("%w: selector is %q", ErrMismatch, cur)
	}
	if err := e.checkRelease(p.Selector.FromRelease); err != nil {
		return err
	}
	if err := e.checkRelease(p.Selector.ToRelease); err != nil {
		return err
	}
	if got, err := fileDigest(filepath.Join(e.release(p.Selector.ToRelease), "ao")); err != nil || got != p.Selector.ToDigest {
		return fmt.Errorf("%w: target release digest", ErrMismatch)
	}
	for _, u := range p.Units {
		r, err := e.c.Units.Running(ctx, u.Name)
		if err != nil || r.Digest != u.FromDigest {
			return fmt.Errorf("%w: unit %s is not running the planned digest", ErrMismatch, u.Name)
		}
	}
	return nil
}

// checkRelease requires the release directory to be a real directory directly
// under releases, never a link out of the root.
func (e *Executor) checkRelease(name string) error {
	for _, d := range []string{filepath.Join(e.c.Root, "releases"), e.release(name)} {
		fi, err := os.Lstat(d)
		if err != nil || !fi.IsDir() {
			return fmt.Errorf("%w: %s is not a plain directory", ErrInvalidPlan, d)
		}
	}
	return nil
}

// safeScopes proves the stop cannot reach a host: no host may sit in a unit the
// plan stops, and every host must have its own scope. Unknown means drain.
func safeScopes(p Plan, hosts []Host) error {
	stop := map[string]bool{}
	for _, u := range p.Units {
		stop[u.Name] = true
	}
	for _, h := range hosts {
		if h.Scope == "" || h.BirthID == "" || stop[h.Scope] {
			return fmt.Errorf("%w: host %q shares or lacks a scope", ErrUnsafeStopScope, h.BirthID)
		}
	}
	return nil
}

func hostBirths(hs []Host) map[string]string {
	m := map[string]string{}
	for _, h := range hs {
		m[h.BirthID] = h.Scope
	}
	return m
}

func (e *Executor) run(ctx context.Context, j *journal, p Plan, births map[string]string) (Result, error) {
	f := map[string]string{"plan": p.Digest(), "from": p.Selector.FromRelease, "to": p.Selector.ToRelease,
		"previous": p.Selector.FromRelease, "hosts": encodeHosts(births)}
	if err := e.record(j, EvBegun, f); err != nil {
		return Result{}, err
	}
	if err := e.record(j, EvPreflight, map[string]string{"backup": p.Backup.ManifestHash,
		"barrierEpoch": strconv.FormatInt(p.Barrier.Epoch, 10)}); err != nil {
		return Result{}, err
	}
	for _, u := range p.Units {
		if err := e.c.Units.Stop(ctx, u.Name); err != nil {
			return Result{}, fmt.Errorf("stop %s: %w", u.Name, err)
		}
		if err := e.record(j, EvStopped, map[string]string{"unit": u.Name}); err != nil {
			return Result{}, err
		}
	}
	if err := e.stage(p); err != nil {
		return Result{}, err
	}
	if err := e.record(j, EvStaged, nil); err != nil {
		return Result{}, err
	}
	if err := e.record(j, EvSwapBegin, nil); err != nil {
		return Result{}, err
	}
	if err := os.Rename(e.link()+".next", e.link()); err != nil {
		return Result{}, err
	}
	if err := e.record(j, EvSwapDone, nil); err != nil {
		return Result{}, err
	}
	for _, u := range p.Units {
		if err := e.c.Units.Start(ctx, u.Name, p.Selector.ToRelease); err != nil {
			return Result{}, fmt.Errorf("start %s: %w", u.Name, err)
		}
		if err := e.record(j, EvStarted, map[string]string{"unit": u.Name}); err != nil {
			return Result{}, err
		}
	}
	digests, err := e.verify(ctx, p, births)
	if err != nil {
		return Result{}, err
	}
	if err := e.record(j, EvVerified, nil); err != nil {
		return Result{}, err
	}
	if err := e.record(j, EvHeld, map[string]string{"admission": "held"}); err != nil {
		return Result{}, err
	}
	return Result{Release: p.Selector.ToRelease, Digests: digests, HostBirths: births, AdmissionHeld: true}, nil
}

// stage writes the next pointer beside the live one; the swap is one rename.
func (e *Executor) stage(p Plan) error {
	next := e.link() + ".next"
	if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(filepath.Join("releases", p.Selector.ToRelease), next)
}

func (e *Executor) verify(ctx context.Context, p Plan, births map[string]string) (map[string]string, error) {
	digests := map[string]string{}
	for _, u := range p.Units {
		r, err := e.c.Units.Running(ctx, u.Name)
		if err != nil || r.Digest != u.ToDigest {
			return nil, fmt.Errorf("%w: unit %s is not running the target digest", ErrMismatch, u.Name)
		}
		digests[u.Name] = r.Digest
	}
	hs, err := e.c.Units.Hosts(ctx)
	if err != nil || !sameBirths(hostBirths(hs), births) {
		return nil, fmt.Errorf("%w: host birth IDs changed", ErrMismatch)
	}
	return digests, nil
}

// Report is what Recover found. It describes; it never repairs.
type Report struct {
	LastEvent      string
	Selected       string // release the selector actually names
	Swapped        bool
	Digests        map[string]string // actual running digests
	HostsPreserved bool
	AdmissionHeld  bool
	Consistent     bool
	Findings       []string
}

// Recover inspects a plan's journal after a crash and reports the actual
// state: the selector target, each unit's running digest and whether host
// birth IDs are preserved. It starts, stops and swaps nothing, never resumes,
// and leaves admission held. An inconsistent state is reported, not fixed.
func (e *Executor) Recover(ctx context.Context, p Plan) (Report, error) {
	if err := p.Validate(); err != nil {
		return Report{}, err
	}
	if p.Root != e.c.Root || p.Executor != e.c.Identity {
		return Report{}, fmt.Errorf("%w: plan is for another executor or root", ErrInvalidPlan)
	}
	unlock, err := acquire(filepath.Join(e.dir(), "lock"))
	if err != nil {
		return Report{}, err
	}
	defer unlock()
	j, err := openJournal(e.journalPath(p.ID))
	if err != nil {
		return Report{}, err
	}
	if len(j.recs) == 0 {
		return Report{}, fmt.Errorf("%w: journal has no records; the plan never began", ErrMismatch)
	}
	begun, ok := j.first(EvBegun)
	if !ok || begun.Fields["plan"] != p.Digest() {
		return Report{}, fmt.Errorf("%w: journal is not for this plan", ErrMismatch)
	}
	rep := Report{LastEvent: j.recs[len(j.recs)-1].Event, Digests: map[string]string{}, AdmissionHeld: true}
	sel, err := e.selected()
	if err != nil {
		rep.Findings = append(rep.Findings, "selector unreadable")
	}
	rep.Selected = sel
	rep.Swapped = sel == p.Selector.ToRelease
	switch {
	case sel != p.Selector.FromRelease && sel != p.Selector.ToRelease:
		rep.Findings = append(rep.Findings, "selector names neither the planned source nor target")
	case j.has(EvSwapDone) && !rep.Swapped:
		rep.Findings = append(rep.Findings, "journal records a swap the selector does not show")
	case !j.has(EvSwapBegin) && rep.Swapped:
		rep.Findings = append(rep.Findings, "selector swapped without a recorded swap")
	}
	for _, u := range p.Units {
		r, err := e.c.Units.Running(ctx, u.Name)
		if err != nil {
			rep.Findings = append(rep.Findings, "unit "+u.Name+" state unknown")
			continue
		}
		rep.Digests[u.Name] = r.Digest
		stopped := r.Digest == "" && j.stopped(u.Name)
		if r.Digest != u.FromDigest && r.Digest != u.ToDigest && !stopped {
			rep.Findings = append(rep.Findings, "unit "+u.Name+" runs an unplanned digest")
		}
	}
	hs, err := e.c.Units.Hosts(ctx)
	rep.HostsPreserved = err == nil && encodeHosts(hostBirths(hs)) == begun.Fields["hosts"]
	if !rep.HostsPreserved {
		rep.Findings = append(rep.Findings, "host birth IDs differ from the journal")
	}
	admission := "held"
	switch b, err := e.c.Evidence.Barrier(p.Barrier.PlanID); {
	case err != nil:
		admission = "unknown"
		rep.Findings = append(rep.Findings, "barrier state unknown")
	case b.PlanID != p.Barrier.PlanID || b.Epoch != p.Barrier.Epoch || b.Scope != p.Scope:
		admission = "unknown"
		rep.Findings = append(rep.Findings, "barrier does not match the plan's identity, epoch or scope")
	case !b.State.Active():
		admission = "released"
		rep.Findings = append(rep.Findings, "barrier is no longer held")
	}
	// Only a barrier verified as this plan's and still active is reported held.
	rep.AdmissionHeld = admission == "held"
	rep.Consistent = len(rep.Findings) == 0
	fields := map[string]string{"selected": sel, "consistent": strconv.FormatBool(rep.Consistent),
		"admission": admission}
	if err := j.append(EvRecovered, fields); err != nil {
		return rep, err
	}
	return rep, nil
}

func encodeHosts(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s := ""
	for _, k := range keys {
		s += k + "=" + m[k] + ";"
	}
	return s
}

func sameBirths(a, b map[string]string) bool { return encodeHosts(a) == encodeHosts(b) }

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
