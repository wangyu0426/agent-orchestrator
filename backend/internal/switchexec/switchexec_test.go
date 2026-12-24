package switchexec

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// fakeUnits models a service manager: stopping a unit stops only that unit.
// Hosts live in their own scopes and are never touched by Stop.
type fakeUnits struct {
	mu      sync.Mutex
	digests map[string]string // unit -> running digest, "" when stopped
	byRel   map[string]string // release -> digest started from it
	hosts   []Host
	stopped []string
	failRun map[string]bool
}

func (f *fakeUnits) Running(_ context.Context, u string) (RunningUnit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRun[u] {
		return RunningUnit{}, errors.New("unknown")
	}
	return RunningUnit{Digest: f.digests[u], BirthID: "b-" + u}, nil
}
func (f *fakeUnits) Stop(_ context.Context, u string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, u)
	f.digests[u] = ""
	return nil
}
func (f *fakeUnits) Start(_ context.Context, u, rel string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digests[u] = f.byRel[rel]
	return nil
}
func (f *fakeUnits) Hosts(context.Context) ([]Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Host(nil), f.hosts...), nil
}

type fakeEvidence struct {
	hash string
	b    drainbarrier.Barrier
}

func (e *fakeEvidence) BackupManifestHash(string, string) (string, error) { return e.hash, nil }
func (e *fakeEvidence) Barrier(string) (drainbarrier.Barrier, error)      { return e.b, nil }

type fx struct {
	t     *testing.T
	root  string
	pub   ed25519.PublicKey
	priv  ed25519.PrivateKey
	units *fakeUnits
	ev    *fakeEvidence
	now   time.Time
	hook  func(string) error
	plan  Plan
}

func newFx(t *testing.T) *fx {
	t.Helper()
	root := t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	for rel, body := range map[string]string{"r1": "old", "r2": "new"} {
		d := filepath.Join(root, "releases", rel)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "ao"), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("releases", "r1"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	all := drainbarrier.Sources
	b := drainbarrier.Barrier{PlanID: "drain-1", Scope: "*", Epoch: 7, State: drainbarrier.StateQuiescent, Acks: all}
	u := &fakeUnits{
		digests: map[string]string{"ao-controller.service": sum("old"), "ao-gateway.service": sum("old"), "ao-poller.service": sum("old")},
		byRel:   map[string]string{"r2": sum("new"), "r1": sum("old")},
		hosts:   []Host{{Scope: "ao-host-1.scope", BirthID: "h1", Digest: sum("old")}, {Scope: "ao-host-2.scope", BirthID: "h2", Digest: sum("old")}},
		failRun: map[string]bool{},
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	f := &fx{t: t, root: root, pub: pub, priv: priv, units: u, ev: &fakeEvidence{hash: "mh", b: b}, now: now}
	f.plan = Plan{
		ID: "sw-1", Scope: "*", Executor: "exec-1", Root: root,
		Selector: Selector{FromRelease: "r1", ToRelease: "r2", ToDigest: sum("new")},
		Units: []Unit{
			{Kind: KindController, Name: "ao-controller.service", FromDigest: sum("old"), ToDigest: sum("new")},
			{Kind: KindPoller, Name: "ao-poller.service", FromDigest: sum("old"), ToDigest: sum("new")},
			{Kind: KindGateway, Name: "ao-gateway.service", FromDigest: sum("old"), ToDigest: sum("new")},
		},
		Backup:     BackupRef{Root: filepath.Join(root, "backups"), ID: "bk-1", ManifestHash: "mh"},
		Barrier:    BarrierRef{PlanID: "drain-1", Epoch: 7},
		EvidenceAt: now.Add(-time.Minute), Expires: now.Add(time.Hour),
	}
	return f
}

func (f *fx) exec() *Executor {
	e, err := New(Config{Root: f.root, Identity: "exec-1", Approver: f.pub, Units: f.units, Evidence: f.ev,
		Now: func() time.Time { return f.now }, Hook: func(p string) error {
			if f.hook != nil {
				return f.hook(p)
			}
			return nil
		}})
	if err != nil {
		f.t.Fatal(err)
	}
	return e
}

func (f *fx) active() *Executor {
	e := f.exec()
	if err := e.Install(); err != nil {
		f.t.Fatal(err)
	}
	if err := e.Activate(); err != nil {
		f.t.Fatal(err)
	}
	return e
}

func (f *fx) approve() Approval { return Approve(f.priv, "owner", f.plan) }

func (f *fx) selected() string {
	t, err := os.Readlink(filepath.Join(f.root, "current"))
	if err != nil {
		f.t.Fatal(err)
	}
	return filepath.Base(t)
}

func (f *fx) untouched() {
	f.t.Helper()
	if f.selected() != "r1" || len(f.units.stopped) != 0 {
		f.t.Fatalf("something changed: selector %s stopped %v", f.selected(), f.units.stopped)
	}
}

func TestExecuteSwitchesAndKeepsAdmissionHeld(t *testing.T) {
	f := newFx(t)
	res, err := f.active().Execute(context.Background(), f.plan, f.approve())
	if err != nil {
		t.Fatal(err)
	}
	if f.selected() != "r2" || !res.AdmissionHeld || res.Release != "r2" {
		t.Fatalf("result %+v selected %s", res, f.selected())
	}
	for u, d := range res.Digests {
		if d != sum("new") {
			t.Fatalf("%s runs %s", u, d)
		}
	}
	if len(res.HostBirths) != 2 || len(f.units.stopped) != 3 {
		t.Fatalf("hosts %v stopped %v", res.HostBirths, f.units.stopped)
	}
	for _, s := range f.units.stopped {
		if strings.Contains(s, "host") {
			t.Fatalf("stopped host scope %s", s)
		}
	}
	if _, err := os.Stat(filepath.Join(f.root, "releases", "r1", "ao")); err != nil {
		t.Fatal("previous set not retained")
	}
	// Plans never resume or rerun.
	if _, err := f.exec().Execute(context.Background(), f.plan, f.approve()); !errors.Is(err, ErrPlanUsed) {
		t.Fatalf("rerun: %v", err)
	}
}

func TestDormantByDefaultAndActivationMismatchStops(t *testing.T) {
	f := newFx(t)
	e := f.exec()
	if err := e.Install(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background(), f.plan, f.approve()); !errors.Is(err, ErrDormant) {
		t.Fatalf("dormant: %v", err)
	}
	if err := e.Install(); err == nil {
		t.Fatal("reinstall must fail")
	}
	// The selector moved after install: activation stops.
	if err := os.Remove(filepath.Join(f.root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "r2"), filepath.Join(f.root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := e.Activate(); !errors.Is(err, ErrMismatch) {
		t.Fatalf("activate: %v", err)
	}
	if _, err := e.Execute(context.Background(), f.plan, f.approve()); !errors.Is(err, ErrDormant) {
		t.Fatalf("still dormant: %v", err)
	}
}

func TestRejectionsChangeNothing(t *testing.T) {
	cases := map[string]struct {
		mut  func(f *fx, a *Approval)
		want error
	}{
		"expired plan": {func(f *fx, _ *Approval) { f.now = f.plan.Expires.Add(time.Second) }, ErrExpired},
		"stale evidence time": {func(f *fx, _ *Approval) {
			f.now = f.plan.EvidenceAt.Add(time.Hour)
			f.plan.Expires = f.now.Add(time.Hour)
		}, ErrStaleEvidence},
		"changed backup":   {func(f *fx, _ *Approval) { f.ev.hash = "other" }, ErrStaleEvidence},
		"new epoch":        {func(f *fx, _ *Approval) { f.ev.b.Epoch = 8 }, ErrStaleEvidence},
		"not quiescent":    {func(f *fx, _ *Approval) { f.ev.b.State = drainbarrier.StateDraining }, ErrStaleEvidence},
		"missing ack":      {func(f *fx, _ *Approval) { f.ev.b.Acks = f.ev.b.Acks[1:] }, ErrStaleEvidence},
		"cleared barrier":  {func(f *fx, _ *Approval) { f.ev.b.State = drainbarrier.StateCleared }, ErrStaleEvidence},
		"forged signature": {func(f *fx, a *Approval) { a.Signature[0] ^= 1 }, ErrNotApproved},
		"self approval":    {func(f *fx, a *Approval) { a.Approver = "exec-1" }, ErrNotApproved},
		"other plan":       {func(f *fx, a *Approval) { a.PlanDigest = sum("x") }, ErrNotApproved},
		"selector drifted": {func(f *fx, _ *Approval) {
			_ = os.Remove(filepath.Join(f.root, "current"))
			_ = os.Symlink(filepath.Join("releases", "r2"), filepath.Join(f.root, "current"))
		}, ErrMismatch},
		"unit digest mismatch": {func(f *fx, _ *Approval) { f.units.digests["ao-gateway.service"] = sum("rogue") }, ErrMismatch},
		"target tampered": {func(f *fx, _ *Approval) {
			_ = os.WriteFile(filepath.Join(f.root, "releases", "r2", "ao"), []byte("evil"), 0o700)
		}, ErrMismatch},
		"host shares stop unit": {func(f *fx, _ *Approval) { f.units.hosts[0].Scope = "ao-controller.service" }, ErrUnsafeStopScope},
		"host without scope":    {func(f *fx, _ *Approval) { f.units.hosts[1].Scope = "" }, ErrUnsafeStopScope},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFx(t)
			e := f.active()
			a := f.approve()
			tc.mut(f, &a)
			if strings.Contains(name, "stale evidence time") || name == "expired plan" {
				a = Approve(f.priv, "owner", f.plan)
			}
			_, err := e.Execute(context.Background(), f.plan, a)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
			if len(f.units.stopped) != 0 {
				t.Fatalf("stopped %v", f.units.stopped)
			}
			if _, err := os.Stat(e.journalPath(f.plan.ID)); err == nil {
				t.Fatal("journal created for a rejected plan")
			}
		})
	}
}

func TestMaliciousPathsAndScopesRejected(t *testing.T) {
	mut := map[string]func(p *Plan){
		"traversal release": func(p *Plan) { p.Selector.ToRelease = "../../etc" },
		"slash release":     func(p *Plan) { p.Selector.ToRelease = "a/b" },
		"relative root":     func(p *Plan) { p.Root = "rel/root" },
		"dirty root":        func(p *Plan) { p.Root = p.Root + "/../x" },
		"relative backup":   func(p *Plan) { p.Backup.Root = "backups" },
		"same release":      func(p *Plan) { p.Selector.ToRelease = "r1" },
		"shell unit":        func(p *Plan) { p.Units[0].Name = "ao-controller.service; rm -rf /" },
		"host unit":         func(p *Plan) { p.Units[0].Name = "ao-host-1.scope" },
		"foreign unit":      func(p *Plan) { p.Units[0].Name = "sshd.service" },
		"kind mismatch":     func(p *Plan) { p.Units[0].Kind = KindGateway },
		"no units":          func(p *Plan) { p.Units = nil },
		"bad expiry":        func(p *Plan) { p.Expires = p.EvidenceAt },
	}
	for name, m := range mut {
		t.Run(name, func(t *testing.T) {
			f := newFx(t)
			e := f.active()
			m(&f.plan)
			_, err := e.Execute(context.Background(), f.plan, f.approve())
			if !errors.Is(err, ErrInvalidPlan) && !errors.Is(err, ErrUnsafeStopScope) {
				t.Fatalf("err %v", err)
			}
			f.untouched()
		})
	}
	t.Run("release symlink out of root", func(t *testing.T) {
		f := newFx(t)
		e := f.active()
		out := t.TempDir()
		_ = os.WriteFile(filepath.Join(out, "ao"), []byte("new"), 0o700)
		_ = os.RemoveAll(filepath.Join(f.root, "releases", "r2"))
		_ = os.Symlink(out, filepath.Join(f.root, "releases", "r2"))
		if _, err := e.Execute(context.Background(), f.plan, f.approve()); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("err %v", err)
		}
		f.untouched()
	})
}

func TestParallelExecutorRejected(t *testing.T) {
	f := newFx(t)
	e := f.active()
	other := f.exec()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.hook = func(p string) error {
		if p == "before:stopped" {
			once.Do(func() { close(entered); <-release })
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { _, err := e.Execute(context.Background(), f.plan, f.approve()); done <- err }()
	<-entered
	p2 := f.plan
	p2.ID = "sw-2"
	if _, err := other.Execute(context.Background(), p2, Approve(f.priv, "owner", p2)); !errors.Is(err, ErrBusy) {
		t.Fatalf("parallel: %v", err)
	}
	if _, err := other.Recover(context.Background(), f.plan); !errors.Is(err, ErrBusy) {
		t.Fatalf("recover during run: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func crashAt(t *testing.T, point string) (*fx, *Executor) {
	f := newFx(t)
	e := f.active()
	f.hook = func(p string) error {
		if p == point {
			return errors.New("power loss")
		}
		return nil
	}
	if _, err := e.Execute(context.Background(), f.plan, f.approve()); !errors.Is(err, ErrCrashed) {
		t.Fatalf("crash %s: %v", point, err)
	}
	f.hook = nil
	return f, f.exec()
}

func TestCrashBeforeSwapRecoversUnswapped(t *testing.T) {
	f, e := crashAt(t, "after:swap_begin")
	rep, err := e.Recover(context.Background(), f.plan)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Swapped || rep.Selected != "r1" || !rep.Consistent || !rep.AdmissionHeld || !rep.HostsPreserved {
		t.Fatalf("%+v", rep)
	}
	// Units were stopped before the crash; recovery reports, does not restart.
	if rep.Digests["ao-controller.service"] != "" {
		t.Fatalf("digests %v", rep.Digests)
	}
}

func TestCrashAfterSwapBeforeRecordRecoversSwapped(t *testing.T) {
	f, e := crashAt(t, "before:swap_done")
	rep, err := e.Recover(context.Background(), f.plan)
	if err != nil {
		t.Fatal(err)
	}
	// Journal never recorded swap_done, selector shows the swap: actual wins.
	if !rep.Swapped || rep.Selected != "r2" || rep.LastEvent != EvSwapBegin || !rep.AdmissionHeld || !rep.HostsPreserved {
		t.Fatalf("%+v", rep)
	}
}

func TestRecoverReportsActualRunningDigestAndNeverMutates(t *testing.T) {
	f, e := crashAt(t, "after:started")
	f.units.digests["ao-gateway.service"] = sum("rogue")
	before := len(f.units.stopped)
	rep, err := e.Recover(context.Background(), f.plan)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Consistent || rep.Digests["ao-gateway.service"] != sum("rogue") {
		t.Fatalf("%+v", rep)
	}
	if len(f.units.stopped) != before || f.selected() != "r2" {
		t.Fatal("recover mutated state")
	}
	if _, err := e.Execute(context.Background(), f.plan, f.approve()); !errors.Is(err, ErrPlanUsed) {
		t.Fatalf("resume must be refused: %v", err)
	}
}

func TestRecoverDetectsHostBirthChangeAndSelectorMismatch(t *testing.T) {
	f, e := crashAt(t, "after:swap_done")
	f.units.hosts[0].BirthID = "h1-reborn"
	_ = os.Remove(filepath.Join(f.root, "current"))
	_ = os.Symlink(filepath.Join("releases", "elsewhere"), filepath.Join(f.root, "current"))
	rep, err := e.Recover(context.Background(), f.plan)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HostsPreserved || rep.Consistent || len(rep.Findings) < 2 {
		t.Fatalf("%+v", rep)
	}
}

func TestRecoverFlagsReleasedBarrierButLeavesIt(t *testing.T) {
	f, e := crashAt(t, "after:staged")
	f.ev.b.State = drainbarrier.StateCleared
	rep, err := e.Recover(context.Background(), f.plan)
	if err != nil || rep.Consistent || rep.AdmissionHeld {
		t.Fatalf("%+v %v", rep, err)
	}
	j, err := openJournal(e.journalPath(f.plan.ID))
	if err != nil {
		t.Fatal(err)
	}
	last := j.recs[len(j.recs)-1]
	if last.Event != EvRecovered || last.Fields["admission"] != "released" {
		t.Fatalf("recovery record %+v", last)
	}
}

func TestRecoverEmptyJournalFromCrashBeforeBegun(t *testing.T) {
	f, e := crashAt(t, "before:begun")
	if _, err := e.Recover(context.Background(), f.plan); !errors.Is(err, ErrMismatch) {
		t.Fatalf("empty journal: %v", err)
	}
	f.untouched()
}

func TestPostActivationFailureIsTerminalAndHeld(t *testing.T) {
	f := newFx(t)
	e := f.active()
	f.units.byRel["r2"] = sum("wrong") // started unit runs the wrong digest
	_, err := e.Execute(context.Background(), f.plan, f.approve())
	if !errors.Is(err, ErrMismatch) {
		t.Fatalf("err %v", err)
	}
	j, err := openJournal(e.journalPath(f.plan.ID))
	if err != nil || j.recs[len(j.recs)-1].Event != EvFailed || j.recs[len(j.recs)-1].Fields["admission"] != "held" {
		t.Fatalf("journal %v %v", j, err)
	}
}

func TestHostBirthChangeFailsVerification(t *testing.T) {
	f := newFx(t)
	e := f.active()
	f.hook = func(p string) error {
		if p == "after:swap_done" {
			f.units.hosts[0].BirthID = "h1-reborn"
		}
		return nil
	}
	if _, err := e.Execute(context.Background(), f.plan, f.approve()); !errors.Is(err, ErrMismatch) {
		t.Fatalf("err %v", err)
	}
}

func TestJournalTamperTornAndVersion(t *testing.T) {
	f := newFx(t)
	e := f.active()
	if _, err := e.Execute(context.Background(), f.plan, f.approve()); err != nil {
		t.Fatal(err)
	}
	path := e.journalPath(f.plan.ID)
	raw, _ := os.ReadFile(path)
	for name, data := range map[string][]byte{
		"edited": []byte(strings.Replace(string(raw), "held", "HELD", 1)),
		"torn":   raw[:len(raw)-5],
		"future": []byte(strings.Replace(string(raw), `"v":1`, `"v":2`, 1)),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Recover(context.Background(), f.plan); err == nil {
			t.Fatalf("%s journal accepted", name)
		}
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	if _, err := New(Config{Root: "rel", Identity: "x"}); err == nil {
		t.Fatal("relative root accepted")
	}
}

func TestTraversalPlanIDRejectedAtBothEntryPoints(t *testing.T) {
	f := newFx(t)
	e := f.active()
	// A journal outside the executor journal directory that a traversal ID would reach.
	outside := filepath.Join(f.root, "executor", "evil.journal")
	if err := os.WriteFile(outside, []byte("sentinel\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../evil", "../../executor/evil", "a/b", "", ".."} {
		p := f.plan
		p.ID = id
		if _, err := e.Execute(context.Background(), p, Approve(f.priv, "owner", p)); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("execute %q: %v", id, err)
		}
		if _, err := e.Recover(context.Background(), p); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("recover %q: %v", id, err)
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "sentinel\n" {
		t.Fatalf("outside journal modified: %q", b)
	}
	f.untouched()
}

func TestRecoverBarrierMustMatchPlan(t *testing.T) {
	for name, mut := range map[string]func(b *drainbarrier.Barrier){
		"epoch": func(b *drainbarrier.Barrier) { b.Epoch++ },
		"scope": func(b *drainbarrier.Barrier) { b.Scope = "project:other" },
		"plan":  func(b *drainbarrier.Barrier) { b.PlanID = "drain-other" },
	} {
		t.Run(name, func(t *testing.T) {
			f, e := crashAt(t, "after:staged")
			f.ev.b.State = drainbarrier.StateDraining // active, but not the bound one
			mut(&f.ev.b)
			rep, err := e.Recover(context.Background(), f.plan)
			if err != nil || rep.Consistent || rep.AdmissionHeld {
				t.Fatalf("%+v %v", rep, err)
			}
			j, _ := openJournal(e.journalPath(f.plan.ID))
			if last := j.recs[len(j.recs)-1]; last.Fields["admission"] != "unknown" {
				t.Fatalf("recorded %+v", last)
			}
		})
	}
}
