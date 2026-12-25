package verifyexec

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
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/execevents"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/switchexec"
)

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

var errDown = errors.New("daemon is down")

type fakeUnits struct {
	mu      sync.Mutex
	digests map[string]string
	byRel   map[string]string
	hosts   []switchexec.Host
	started []string
}

func (f *fakeUnits) Running(_ context.Context, u string) (switchexec.RunningUnit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return switchexec.RunningUnit{Digest: f.digests[u], BirthID: "b-" + u}, nil
}
func (f *fakeUnits) Stop(_ context.Context, u string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digests[u] = ""
	return nil
}
func (f *fakeUnits) Start(_ context.Context, u, rel string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digests[u] = f.byRel[rel]
	f.started = append(f.started, u+"@"+rel)
	return nil
}
func (f *fakeUnits) Hosts(context.Context) ([]switchexec.Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]switchexec.Host(nil), f.hosts...), nil
}

// fakeProbe is configurable evidence; down makes every read fail.
type fakeProbe struct {
	down      bool
	endpoint  Endpoint
	store     StoreState
	grants    GrantState
	adoption  AdoptionState
	poller    PollerState
	readiness []execevents.Readiness
	alerts    []execevents.Alert
	pending   []PendingCommand
}

func (p *fakeProbe) err() error {
	if p.down {
		return errDown
	}
	return nil
}
func (p *fakeProbe) Endpoint(context.Context) (Endpoint, error) { return p.endpoint, p.err() }
func (p *fakeProbe) Store(context.Context) (StoreState, error)  { return p.store, p.err() }
func (p *fakeProbe) Grants(context.Context) (GrantState, error) { return p.grants, p.err() }
func (p *fakeProbe) Adoption(context.Context) (AdoptionState, error) {
	return p.adoption, p.err()
}
func (p *fakeProbe) Poller(context.Context) (PollerState, error) { return p.poller, p.err() }
func (p *fakeProbe) Telemetry(context.Context) ([]execevents.Readiness, []execevents.Alert, error) {
	return p.readiness, p.alerts, p.err()
}
func (p *fakeProbe) Pending(context.Context) ([]PendingCommand, error) { return p.pending, p.err() }

type fakeBarriers struct {
	pins   int
	mu     sync.Mutex
	b      drainbarrier.Barrier
	clears int
	fail   error
}

func (f *fakeBarriers) Barrier(string) (drainbarrier.Barrier, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.b, nil
}
func (f *fakeBarriers) Pin(_ context.Context, id string, epoch int64) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.b.PlanID != id || f.b.Epoch != epoch || f.b.State != drainbarrier.StateQuiescent {
		return nil, drainbarrier.ErrNotQuiescent
	}
	f.pins++
	return func() { f.mu.Lock(); f.pins--; f.mu.Unlock() }, nil
}
func (f *fakeBarriers) CompareAndClear(_ context.Context, id string, epoch int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pins > 0 {
		return drainbarrier.ErrHeld
	}
	if f.fail != nil {
		return f.fail
	}
	if f.b.PlanID != id || f.b.Epoch != epoch {
		return drainbarrier.ErrUnknownPlan
	}
	if f.b.State == drainbarrier.StateCleared {
		return nil
	}
	f.clears++
	f.b.State = drainbarrier.StateCleared
	return nil
}

type fakeCompat struct {
	r   Reader
	err error
}

func (c fakeCompat) Reader(string) (Reader, error) { return c.r, c.err }

type fx struct {
	t      *testing.T
	root   string
	pub    ed25519.PublicKey
	priv   ed25519.PrivateKey
	units  *fakeUnits
	probe  *fakeProbe
	bar    *fakeBarriers
	compat fakeCompat
	now    time.Time
	hook   func(string) error
	in     Input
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
	// State after a completed switch: the selector names the new release.
	if err := os.Symlink(filepath.Join("releases", "r2"), filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	units := &fakeUnits{
		digests: map[string]string{"ao-controller.service": sum("new"), "ao-poller.service": sum("new"), "ao-gateway.service": sum("new")},
		byRel:   map[string]string{"r1": sum("old"), "r2": sum("new")},
		hosts:   []switchexec.Host{{Scope: "ao-host-1.scope", BirthID: "h1"}, {Scope: "ao-host-2.scope", BirthID: "h2"}},
	}
	probe := &fakeProbe{
		endpoint: Endpoint{Live: true, Ready: true, Digest: sum("new")},
		store:    StoreState{Integrity: true, Schema: 5, Migration: MigrationComplete, NewerWrites: 12},
		grants:   GrantState{Revalidated: true},
		adoption: AdoptionState{HostsMatched: true, HeartbeatAdvanced: true, BacklogRecovered: true},
		poller:   PollerState{Mode: ModeEmbedded, IsolationResult: IsolationNegative, EmbeddedVerified: true, FreshRead: true},
		readiness: []execevents.Readiness{{Scope: execevents.ScopeWrite, State: execevents.StateReady},
			{Scope: execevents.ScopeAdopt, State: execevents.StateReady}, {Scope: execevents.ScopeObserve, State: execevents.StateIdle}},
		pending: []PendingCommand{{ID: "c1", EffectVersion: 2}},
	}
	bar := &fakeBarriers{b: drainbarrier.Barrier{PlanID: "drain-1", Scope: "*", Epoch: 7, State: drainbarrier.StateQuiescent, Acks: drainbarrier.Sources}}
	f := &fx{t: t, root: root, pub: pub, priv: priv, units: units, probe: probe, bar: bar, now: now,
		compat: fakeCompat{r: Reader{SchemaMax: 5, EffectMax: 3, PlanFormatMax: 1}}}
	f.in = Input{
		Plan: switchexec.Plan{
			ID: "sw-1", Scope: "*", Executor: "exec-1", Root: root,
			Selector: switchexec.Selector{FromRelease: "r1", ToRelease: "r2", ToDigest: sum("new")},
			Units: []switchexec.Unit{
				{Kind: switchexec.KindController, Name: "ao-controller.service", FromDigest: sum("old"), ToDigest: sum("new")},
				{Kind: switchexec.KindPoller, Name: "ao-poller.service", FromDigest: sum("old"), ToDigest: sum("new")},
				{Kind: switchexec.KindGateway, Name: "ao-gateway.service", FromDigest: sum("old"), ToDigest: sum("new")},
			},
			Backup:     switchexec.BackupRef{Root: filepath.Join(root, "backups"), ID: "bk-1", ManifestHash: "mh"},
			Barrier:    switchexec.BarrierRef{PlanID: "drain-1", Epoch: 7},
			EvidenceAt: now.Add(-time.Minute), Expires: now.Add(time.Hour),
		},
		Profile:    ModeEmbedded,
		HostBirths: map[string]string{"h1": "ao-host-1.scope", "h2": "ao-host-2.scope"},
		PlanFormat: 1,
	}
	return f
}

func (f *fx) verifier() *Verifier {
	v, err := New(Config{Root: f.root, Identity: "verify-1", Approver: f.pub, Units: f.units, Probe: f.probe,
		Barriers: f.bar, Compat: f.compat, Now: func() time.Time { return f.now },
		Hook: func(p string) error {
			if f.hook != nil {
				return f.hook(p)
			}
			return nil
		}})
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *fx) auth(a Action, nonce string) Authorization {
	return Authorize(f.priv, a, "owner", nonce, f.in.Plan, f.now.Add(time.Hour))
}

func (f *fx) selected() string {
	t, err := os.Readlink(filepath.Join(f.root, "current"))
	if err != nil {
		f.t.Fatal(err)
	}
	return filepath.Base(t)
}

func hasHold(st Status, code string) (Hold, bool) {
	for _, h := range st.Holds {
		if h.Code == code {
			return h, true
		}
	}
	return Hold{}, false
}

func mustHold(t *testing.T, st Status, code, recovery string) {
	t.Helper()
	h, ok := hasHold(st, code)
	if !ok {
		t.Fatalf("want hold %s, got %+v", code, st.Holds)
	}
	if recovery != "" && h.Recovery != recovery {
		t.Fatalf("hold %s recovery = %s, want %s", code, h.Recovery, recovery)
	}
	if st.Healthy || !st.AdmissionHeld {
		t.Fatalf("a held status must be unhealthy with admission held: %+v", st)
	}
}

func TestHealthyVerifyReceiptThenResumeClearsOnce(t *testing.T) {
	f := newFx(t)
	v := f.verifier()
	st, rc, err := v.Verify(context.Background(), f.in)
	if err != nil || !st.Healthy || rc.Epoch != 7 || rc.Target != "r2" {
		t.Fatalf("verify: %v %+v %+v", err, st, rc)
	}
	res, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n1"))
	if err != nil || !res.Cleared || f.bar.clears != 1 {
		t.Fatalf("resume: %v %+v clears=%d", err, res, f.bar.clears)
	}
	// Duplicate resume, same or fresh nonce: converges without a second clear.
	for _, n := range []string{"n1", "n2"} {
		res, err = v.Resume(context.Background(), f.in, f.auth(ActionResume, n))
		if err != nil || !res.Already || res.Cleared || f.bar.clears != 1 {
			t.Fatalf("duplicate resume %s: %v %+v clears=%d", n, err, res, f.bar.clears)
		}
	}
	after, _ := v.Status(context.Background(), f.in)
	if after.Phase != phaseResumed || after.AdmissionHeld || !after.Healthy {
		t.Fatalf("status after resume: %+v", after)
	}
}

func TestConcurrentResumeClearsExactlyOnce(t *testing.T) {
	f := newFx(t)
	if _, _, err := f.verifier().Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.verifier().Resume(context.Background(), f.in, f.auth(ActionResume, "n"+string(rune('a'+i))))
		}()
	}
	wg.Wait()
	if f.bar.clears != 1 {
		t.Fatalf("barrier cleared %d times", f.bar.clears)
	}
}

func TestResumeNeedsFreshHealthyReceipt(t *testing.T) {
	f := newFx(t)
	v := f.verifier()
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n1")); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("no receipt: %v", err)
	}
	if _, _, err := v.Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(10 * time.Minute)
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n2")); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("stale receipt: %v", err)
	}
	// A later held verification voids the earlier receipt.
	f.now = f.now.Add(-9 * time.Minute)
	if _, rc, err := v.Verify(context.Background(), f.in); err != nil || rc.Epoch == 0 {
		t.Fatal(err)
	}
	f.probe.grants.Denied = []string{"w1"}
	if st, _, _ := v.Verify(context.Background(), f.in); st.Healthy {
		t.Fatal("expected hold")
	}
	f.probe.grants.Denied = nil
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n3")); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("receipt voided by a later hold: %v", err)
	}
	if f.bar.clears != 0 {
		t.Fatal("barrier cleared without a receipt")
	}
}

func TestAuthorizationRejections(t *testing.T) {
	f := newFx(t)
	v := f.verifier()
	if _, _, err := v.Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	other := f.in.Plan
	other.ID = "sw-2"
	cases := map[string]Authorization{
		"wrong action":  f.auth(ActionRollback, "n"),
		"self issued":   Authorize(f.priv, ActionResume, "verify-1", "n", f.in.Plan, f.now.Add(time.Hour)),
		"executor":      Authorize(f.priv, ActionResume, "exec-1", "n", f.in.Plan, f.now.Add(time.Hour)),
		"other plan":    Authorize(f.priv, ActionResume, "owner", "n", other, f.now.Add(time.Hour)),
		"forged":        {Action: ActionResume, PlanDigest: f.in.Plan.Digest(), Approver: "owner", Nonce: "n", Expires: f.now.Add(time.Hour), Signature: []byte("x")},
		"empty nonce":   Authorize(f.priv, ActionResume, "owner", "", f.in.Plan, f.now.Add(time.Hour)),
		"zero value":    {},
		"tampered time": func() Authorization { a := f.auth(ActionResume, "n"); a.Expires = a.Expires.Add(time.Hour); return a }(),
	}
	for name, a := range cases {
		if _, err := v.Resume(context.Background(), f.in, a); !errors.Is(err, ErrNotAuthorized) {
			t.Errorf("%s: %v", name, err)
		}
	}
	exp := Authorize(f.priv, ActionResume, "owner", "n", f.in.Plan, f.now.Add(-time.Second))
	if _, err := v.Resume(context.Background(), f.in, exp); !errors.Is(err, ErrAuthExpired) {
		t.Errorf("expired: %v", err)
	}
	if f.bar.clears != 0 {
		t.Fatal("barrier cleared by a rejected authorization")
	}
}

func TestBadNewBinaryHoldsAndCompatibleRollbackPreservesWrites(t *testing.T) {
	f := newFx(t)
	f.units.digests["ao-controller.service"] = sum("rogue")
	f.probe.endpoint.Digest = sum("rogue")
	v := f.verifier()
	st, _, err := v.Verify(context.Background(), f.in)
	if err != nil {
		t.Fatal(err)
	}
	mustHold(t, st, HoldUnits, RecoverRollback)
	mustHold(t, st, HoldEndpoint, RecoverRollback)
	if !st.Rollback.Compatible {
		t.Fatalf("rollback should be compatible: %+v", st.Rollback)
	}
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "r")); !errors.Is(err, ErrHeld) && !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("resume while held: %v", err)
	}
	writesBefore := f.probe.store.NewerWrites
	st, err = v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "rb1"))
	if err != nil {
		t.Fatal(err)
	}
	if f.selected() != "r1" || st.Phase != phaseRolledBack || st.Target != "r1" {
		t.Fatalf("rollback state: %s %+v", f.selected(), st)
	}
	for _, u := range f.in.Plan.Units {
		if f.units.digests[u.Name] != u.FromDigest {
			t.Fatalf("unit %s not reverted", u.Name)
		}
	}
	if f.probe.store.NewerWrites != writesBefore || f.bar.b.State != drainbarrier.StateQuiescent || f.bar.clears != 0 {
		t.Fatal("rollback must keep newer writes and leave admission held")
	}
	if !st.AdmissionHeld {
		t.Fatal("admission must stay held after rollback")
	}
	// Hosts were never stopped: the stop scope was only the planned units.
	if len(f.units.hosts) != 2 {
		t.Fatal("hosts touched")
	}
	// Single use, and never twice for the same plan.
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "rb1")); !errors.Is(err, ErrNonceUsed) {
		t.Fatalf("replay: %v", err)
	}
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "rb2")); !errors.Is(err, ErrRollbackUsed) {
		t.Fatalf("second rollback: %v", err)
	}
}

func TestRollbackedReleaseThenVerifiedResume(t *testing.T) {
	f := newFx(t)
	f.units.digests["ao-gateway.service"] = sum("rogue")
	v := f.verifier()
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "rb")); err != nil {
		t.Fatal(err)
	}
	f.probe.endpoint.Digest = sum("old")
	st, rc, err := v.Verify(context.Background(), f.in)
	if err != nil || !st.Healthy || rc.Target != "r1" {
		t.Fatalf("verify after rollback: %v %+v", err, st)
	}
	if res, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "rs")); err != nil || !res.Cleared {
		t.Fatalf("resume after rollback: %v %+v", err, res)
	}
}

func TestHealthyEndpointWithStalledAdoptionHolds(t *testing.T) {
	for name, mut := range map[string]func(*AdoptionState){
		"heartbeat":    func(a *AdoptionState) { a.HeartbeatAdvanced = false },
		"hosts":        func(a *AdoptionState) { a.HostsMatched = false },
		"backlog":      func(a *AdoptionState) { a.BacklogRecovered = false },
		"interactions": func(a *AdoptionState) { a.PendingInteractions = 2 },
	} {
		f := newFx(t)
		mut(&f.probe.adoption)
		v := f.verifier()
		st, _, err := v.Verify(context.Background(), f.in)
		if err != nil {
			t.Fatal(err)
		}
		if !f.probe.endpoint.Live || !f.probe.endpoint.Ready {
			t.Fatal("endpoint must be healthy in this scenario")
		}
		if _, ok := hasHold(st, HoldEndpoint); ok {
			t.Fatalf("%s: endpoint is healthy", name)
		}
		mustHold(t, st, HoldAdoption, RecoverRollback)
		if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n")); err == nil || f.bar.clears != 0 {
			t.Fatalf("%s: resume must be refused: %v", name, err)
		}
	}
}

func TestFailedMigration(t *testing.T) {
	f := newFx(t)
	f.probe.store.Migration = MigrationFailed
	st, _, _ := f.verifier().Verify(context.Background(), f.in)
	mustHold(t, st, HoldMigration, RecoverRollback)

	// The schema advanced past what the previous reader understands: rollback is
	// refused and the hold points to forward repair only.
	f = newFx(t)
	f.probe.store = StoreState{Integrity: true, Schema: 6, Migration: MigrationFailed}
	v := f.verifier()
	st, _, _ = v.Verify(context.Background(), f.in)
	mustHold(t, st, HoldMigration, RecoverForwardOnly)
	_, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n"))
	if !errors.Is(err, ErrRollbackBlocked) || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("rollback: %v", err)
	}
	if f.selected() != "r2" || len(f.units.started) != 0 {
		t.Fatal("refused rollback changed something")
	}

	f = newFx(t)
	f.probe.store.Migration = "running"
	st, _, _ = f.verifier().Verify(context.Background(), f.in)
	mustHold(t, st, HoldMigration, RecoverOperator)
	f = newFx(t)
	f.probe.store.Integrity = false
	st, _, _ = f.verifier().Verify(context.Background(), f.in)
	mustHold(t, st, HoldStore, RecoverOperator)
}

func TestGrantDenialHolds(t *testing.T) {
	for _, g := range []GrantState{{Revalidated: true, Denied: []string{"w9"}}, {Revalidated: false}} {
		f := newFx(t)
		f.probe.grants = g
		v := f.verifier()
		st, _, _ := v.Verify(context.Background(), f.in)
		mustHold(t, st, HoldGrants, RecoverForward)
		if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n")); err == nil || f.bar.clears != 0 {
			t.Fatalf("resume with denied grants: %v", err)
		}
	}
}

func TestNewerIncompatibleEffectsBlockRollbackButStayHeld(t *testing.T) {
	f := newFx(t)
	f.probe.pending = append(f.probe.pending, PendingCommand{ID: "c9", EffectVersion: 4})
	f.units.digests["ao-poller.service"] = sum("rogue")
	v := f.verifier()
	st, _, _ := v.Verify(context.Background(), f.in)
	mustHold(t, st, HoldUnits, RecoverForwardOnly)
	if st.Rollback.Compatible || !strings.Contains(strings.Join(st.Rollback.Reasons, ";"), "c9") {
		t.Fatalf("assessment: %+v", st.Rollback)
	}
	_, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n"))
	if !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback: %v", err)
	}
	if f.selected() != "r2" || len(f.units.started) != 0 {
		t.Fatal("blocked rollback changed something")
	}
	after, _ := v.Status(context.Background(), f.in)
	mustHold(t, after, HoldUnits, RecoverForwardOnly)
	// An incompatible plan format blocks as well.
	f = newFx(t)
	f.in.PlanFormat = 2
	if st, _ := f.verifier().Status(context.Background(), f.in); st.Rollback.Compatible {
		t.Fatal("plan format 2 must block rollback")
	}
}

func TestPreviousReleaseUnknownOrAlteredBlocksRollback(t *testing.T) {
	f := newFx(t)
	f.compat.err = errors.New("no entry")
	if st, _ := f.verifier().Status(context.Background(), f.in); st.Rollback.Compatible {
		t.Fatal("unknown reader must block")
	}
	f = newFx(t)
	if err := os.WriteFile(filepath.Join(f.root, "releases", "r1", "ao"), []byte("tampered"), 0o700); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.verifier().Status(context.Background(), f.in); st.Rollback.Compatible {
		t.Fatal("altered previous release must block")
	}
}

func TestStaleReleasePointerHoldsAndBlocksRollback(t *testing.T) {
	f := newFx(t)
	if err := os.Remove(filepath.Join(f.root, "current")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "r1"), filepath.Join(f.root, "current")); err != nil {
		t.Fatal(err)
	}
	v := f.verifier()
	st, _, _ := v.Verify(context.Background(), f.in)
	mustHold(t, st, HoldSelector, RecoverOperator)
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback on stale pointer: %v", err)
	}
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "r")); err == nil || f.bar.clears != 0 {
		t.Fatal("resume on stale pointer")
	}
	// A pointer to an unknown release is a hold too.
	_ = os.Remove(filepath.Join(f.root, "current"))
	_ = os.Symlink("/etc", filepath.Join(f.root, "current"))
	st, _ = v.Status(context.Background(), f.in)
	mustHold(t, st, HoldSelector, "")
}

func TestExecutorRebootKeepsHoldsAndNeverResumesARollback(t *testing.T) {
	f := newFx(t)
	f.units.digests["ao-controller.service"] = sum("rogue")
	f.hook = func(p string) error {
		if p == "swapped" {
			return errors.New("power loss")
		}
		return nil
	}
	_, err := f.verifier().Rollback(context.Background(), f.in, f.auth(ActionRollback, "rb"))
	if !errors.Is(err, ErrCrashed) {
		t.Fatalf("want crash: %v", err)
	}
	f.hook = nil
	// A brand-new verifier process reads the journal and the actual state.
	v2 := f.verifier()
	st, _ := v2.Status(context.Background(), f.in)
	mustHold(t, st, HoldRollbackPartial, RecoverOperator)
	mustHold(t, st, HoldSelector, "")
	if st.Selected != "r1" || st.Phase != phaseRollingBack {
		t.Fatalf("actual state not reported: %+v", st)
	}
	if _, err := v2.Rollback(context.Background(), f.in, f.auth(ActionRollback, "rb2")); !errors.Is(err, ErrRollbackUsed) {
		t.Fatalf("a crashed rollback must not resume: %v", err)
	}
	if _, err := v2.Resume(context.Background(), f.in, f.auth(ActionResume, "rs")); err == nil || f.bar.clears != 0 {
		t.Fatal("resume must be refused while a rollback is incomplete")
	}
	if f.bar.b.State != drainbarrier.StateQuiescent {
		t.Fatal("barrier must stay held")
	}
}

func TestHeldVerificationSurvivesReboot(t *testing.T) {
	f := newFx(t)
	f.probe.grants.Denied = []string{"w"}
	if _, _, err := f.verifier().Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(f.verifier().journalPath("sw-1"))
	if err != nil {
		t.Fatal(err)
	}
	r, ok := j.last(evHeld)
	if !ok || !strings.Contains(r.Fields["holds"], HoldGrants+":"+RecoverForward) {
		t.Fatalf("hold with recovery reason not journaled: %+v", r)
	}
	f.probe.grants.Denied = nil
	// Still no resume: the latest verification was a hold until a healthy one.
	if _, err := f.verifier().Resume(context.Background(), f.in, f.auth(ActionResume, "n")); !errors.Is(err, ErrNoReceipt) {
		t.Fatalf("resume: %v", err)
	}
}

func TestCrashBetweenClearAndRecordConvergesWithSameAuthorization(t *testing.T) {
	f := newFx(t)
	v := f.verifier()
	if _, _, err := v.Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	f.hook = func(p string) error {
		if p == "before:resumed" {
			return errors.New("crash")
		}
		return nil
	}
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n1")); !errors.Is(err, ErrCrashed) {
		t.Fatalf("want crash: %v", err)
	}
	f.hook = nil
	if f.bar.clears != 1 {
		t.Fatalf("clears = %d", f.bar.clears)
	}
	v2 := f.verifier()
	if _, err := v2.Resume(context.Background(), f.in, f.auth(ActionResume, "n2")); !errors.Is(err, ErrNonceUsed) {
		t.Fatalf("a different authorization must not finish another's resume: %v", err)
	}
	res, err := v2.Resume(context.Background(), f.in, f.auth(ActionResume, "n1"))
	if err != nil || f.bar.clears != 1 || res.Already {
		t.Fatalf("converge: %v %+v clears=%d", err, res, f.bar.clears)
	}
	if st, _ := v2.Status(context.Background(), f.in); st.Phase != phaseResumed || st.AdmissionHeld {
		t.Fatalf("status: %+v", st)
	}
}

func TestResumeClearFailureRemainsHeld(t *testing.T) {
	f := newFx(t)
	v := f.verifier()
	if _, _, err := v.Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	f.bar.fail = errors.New("store busy")
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n")); !errors.Is(err, ErrHeld) {
		t.Fatalf("resume: %v", err)
	}
	if st, _ := v.Status(context.Background(), f.in); !st.AdmissionHeld {
		t.Fatal("admission must stay held")
	}
}

func TestOldReaderBlocksOnUnreadableOrNewerJournal(t *testing.T) {
	f := newFx(t)
	v := f.verifier()
	if _, _, err := v.Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	path := v.journalPath("sw-1")
	raw, _ := os.ReadFile(path)
	newer := strings.Replace(string(raw), `"v":1`, `"v":2`, 1)
	if err := os.WriteFile(path, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := v.Status(context.Background(), f.in)
	mustHold(t, st, HoldPlanUnreadable, RecoverOperator)
	if st.Rollback.Compatible {
		t.Fatal("rollback must block when the active plan cannot be read")
	}
	if _, _, err := v.Verify(context.Background(), f.in); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("verify: %v", err)
	}
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n")); !errors.Is(err, ErrHeld) || f.bar.clears != 0 {
		t.Fatalf("resume: %v", err)
	}
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback: %v", err)
	}
	// Tampering and a torn tail are corrupt, not guessed at.
	for _, body := range []string{strings.Replace(string(raw), `"seq":1`, `"seq":9`, 1), string(raw[:len(raw)-1])} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if st, _ := v.Status(context.Background(), f.in); st.Healthy {
			t.Fatal("corrupt journal must hold")
		}
	}
}

func TestDaemonDownStatusIsReadOnlyAndHeld(t *testing.T) {
	f := newFx(t)
	f.probe.down = true
	v := f.verifier()
	st, err := v.Status(context.Background(), f.in)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{HoldEndpoint, HoldStore, HoldGrants, HoldAdoption, HoldPoller, HoldTelemetry, HoldPending} {
		mustHold(t, st, c, "")
	}
	if _, err := os.Stat(filepath.Join(f.root, "verify")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("status must not write")
	}
}

func TestPollerProfileQualification(t *testing.T) {
	cases := []struct {
		name    string
		profile string
		ps      PollerState
		hold    bool
	}{
		{"embedded with negative isolation and verified fallback", ModeEmbedded, PollerState{Mode: ModeEmbedded, IsolationResult: IsolationNegative, EmbeddedVerified: true, FreshRead: true}, false},
		{"embedded with positive isolation not activated", ModeEmbedded, PollerState{Mode: ModeEmbedded, IsolationResult: IsolationPositive, EmbeddedVerified: true, FreshRead: true}, false},
		{"embedded unverified", ModeEmbedded, PollerState{Mode: ModeEmbedded, IsolationResult: IsolationNegative, FreshRead: true}, true},
		{"isolation unknown", ModeEmbedded, PollerState{Mode: ModeEmbedded, IsolationResult: IsolationUnknown, EmbeddedVerified: true, FreshRead: true}, true},
		{"no fresh read", ModeEmbedded, PollerState{Mode: ModeEmbedded, IsolationResult: IsolationNegative, EmbeddedVerified: true}, true},
		{"isolated profile with negative result is not forced", ModeIsolated, PollerState{Mode: ModeIsolated, IsolationResult: IsolationNegative, IsolatedHealthy: true, FreshRead: true}, true},
		{"isolated positive and healthy", ModeIsolated, PollerState{Mode: ModeIsolated, IsolationResult: IsolationPositive, IsolatedHealthy: true, FreshRead: true}, false},
		{"isolated unhealthy", ModeIsolated, PollerState{Mode: ModeIsolated, IsolationResult: IsolationPositive, FreshRead: true}, true},
		{"mode differs from the selected profile", ModeIsolated, PollerState{Mode: ModeEmbedded, IsolationResult: IsolationPositive, EmbeddedVerified: true, FreshRead: true}, true},
	}
	for _, c := range cases {
		f := newFx(t)
		f.in.Profile = c.profile
		f.probe.poller = c.ps
		st, _ := f.verifier().Status(context.Background(), f.in)
		if _, got := hasHold(st, HoldPoller); got != c.hold {
			t.Errorf("%s: hold=%v holds=%+v", c.name, got, st.Holds)
		}
	}
	f := newFx(t)
	f.in.Profile = "bogus"
	if _, err := f.verifier().Status(context.Background(), f.in); !errors.Is(err, ErrInvalid) {
		t.Fatalf("profile: %v", err)
	}
}

func TestTelemetryAndBarrierEvidence(t *testing.T) {
	f := newFx(t)
	f.probe.readiness[1].State = execevents.StateStale
	st, _ := f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldTelemetry, "")

	f = newFx(t)
	f.probe.alerts = []execevents.Alert{{Code: execevents.AlertConflictingOwner, Immediate: true}}
	st, _ = f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldTelemetry, "")

	f = newFx(t)
	f.probe.readiness = f.probe.readiness[:1]
	st, _ = f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldTelemetry, "")

	f = newFx(t)
	f.bar.b.Epoch = 8
	st, _ = f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldBarrier, "")

	// A barrier cleared by anyone but this verifier's resume is a hold.
	f = newFx(t)
	f.bar.b.State = drainbarrier.StateCleared
	st, _ = f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldBarrierReleased, "")
	if _, err := f.verifier().Resume(context.Background(), f.in, f.auth(ActionResume, "n")); err == nil {
		t.Fatal("resume against an externally released barrier")
	}
}

func TestHostInventoryAndMissingReleaseHold(t *testing.T) {
	f := newFx(t)
	f.units.hosts[1].BirthID = "h9"
	st, _ := f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldHosts, "")
	if _, err := f.verifier().Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback with changed hosts: %v", err)
	}

	f = newFx(t)
	if err := os.RemoveAll(filepath.Join(f.root, "releases", "r1")); err != nil {
		t.Fatal(err)
	}
	st, _ = f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldReleaseEvidence, "")
}

func TestRollbackRefusesUnsafeStopScope(t *testing.T) {
	f := newFx(t)
	f.units.hosts[0].Scope = "ao-controller.service"
	f.in.HostBirths["h1"] = "ao-controller.service"
	if _, err := f.verifier().Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback: %v", err)
	}
	if f.selected() != "r2" || len(f.units.started) != 0 {
		t.Fatal("unsafe scope changed something")
	}
}

func TestParallelVerifierRejected(t *testing.T) {
	f := newFx(t)
	v := f.verifier()
	if err := os.MkdirAll(v.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := acquire(filepath.Join(v.dir(), "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, _, err := v.Verify(context.Background(), f.in); !errors.Is(err, ErrBusy) {
		t.Fatalf("verify: %v", err)
	}
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrBusy) {
		t.Fatalf("rollback: %v", err)
	}
}

func TestNewRejectsBadConfigAndPlans(t *testing.T) {
	if _, err := New(Config{Root: "relative"}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	f := newFx(t)
	bad := f.in
	bad.Plan.ID = "../x"
	if _, err := f.verifier().Status(context.Background(), bad); err == nil {
		t.Fatal("traversal plan id accepted")
	}
	bad = f.in
	bad.Plan.Root = t.TempDir()
	if _, err := f.verifier().Status(context.Background(), bad); err == nil {
		t.Fatal("foreign root accepted")
	}
}

func TestRollbackRefusedWhenStoreIntegrityUnproven(t *testing.T) {
	f := newFx(t)
	f.probe.store.Integrity = false
	f.units.digests["ao-controller.service"] = sum("rogue")
	v := f.verifier()
	st, _ := v.Status(context.Background(), f.in)
	if st.Rollback.Compatible {
		t.Fatal("unproven store must make rollback incompatible")
	}
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback: %v", err)
	}
	if f.selected() != "r2" || len(f.units.started) != 0 {
		t.Fatal("refused rollback changed something")
	}
}

func TestRolledBackResumeKeepsTargetThroughCrashRetry(t *testing.T) {
	f := newFx(t)
	f.units.digests["ao-gateway.service"] = sum("rogue")
	v := f.verifier()
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "rb")); err != nil {
		t.Fatal(err)
	}
	f.probe.endpoint.Digest = sum("old")
	if _, _, err := v.Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	f.hook = func(p string) error {
		if p == "before:resumed" {
			return errors.New("crash")
		}
		return nil
	}
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "rs")); !errors.Is(err, ErrCrashed) {
		t.Fatalf("want crash: %v", err)
	}
	f.hook = nil
	st, _ := f.verifier().Status(context.Background(), f.in)
	if !st.Healthy || st.Target != "r1" || st.Phase != phaseResuming {
		t.Fatalf("status mid-resume after rollback: %+v", st)
	}
	res, err := f.verifier().Resume(context.Background(), f.in, f.auth(ActionResume, "rs"))
	if err != nil || f.bar.clears != 1 || res.Already {
		t.Fatalf("retry: %v %+v clears=%d", err, res, f.bar.clears)
	}
	st, _ = f.verifier().Status(context.Background(), f.in)
	if !st.Healthy || st.Phase != phaseResumed || st.Target != "r1" || st.AdmissionHeld {
		t.Fatalf("status after resume: %+v", st)
	}
}

func TestRollbackRequiresQuiescentBarrier(t *testing.T) {
	for name, mut := range map[string]func(*drainbarrier.Barrier){
		"draining":    func(b *drainbarrier.Barrier) { b.State = drainbarrier.StateDraining },
		"unknown":     func(b *drainbarrier.Barrier) { b.State = "mystery" },
		"missing ack": func(b *drainbarrier.Barrier) { b.Acks = b.Acks[1:] },
	} {
		f := newFx(t)
		mut(&f.bar.b)
		f.units.digests["ao-controller.service"] = sum("rogue")
		v := f.verifier()
		st, _ := v.Status(context.Background(), f.in)
		mustHold(t, st, HoldBarrier, "")
		if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
			t.Fatalf("%s: rollback: %v", name, err)
		}
		if f.selected() != "r2" || len(f.units.started) != 0 {
			t.Fatalf("%s: refused rollback changed something", name)
		}
		if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "r")); err == nil || f.bar.clears != 0 {
			t.Fatalf("%s: resume must be refused", name)
		}
	}
}

func TestBarrierCannotBeClearedDuringRollback(t *testing.T) {
	f := newFx(t)
	f.units.digests["ao-controller.service"] = sum("rogue")
	var raced []error
	f.hook = func(p string) error {
		// Another actor tries to release admission at every point of the window
		// between the barrier check and the unit stops.
		if p == "before:rollback_begin" || p == "after:rollback_begin" || p == "stopped" {
			raced = append(raced, f.bar.CompareAndClear(context.Background(), "drain-1", 7))
		}
		return nil
	}
	if _, err := f.verifier().Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); err != nil {
		t.Fatal(err)
	}
	if len(raced) != 3 {
		t.Fatalf("race points hit: %d", len(raced))
	}
	for _, err := range raced {
		if !errors.Is(err, drainbarrier.ErrHeld) {
			t.Fatalf("concurrent clear must be refused while rollback runs: %v", err)
		}
	}
	if f.bar.clears != 0 || f.bar.b.State != drainbarrier.StateQuiescent || f.bar.pins != 0 {
		t.Fatalf("barrier %+v clears=%d pins=%d", f.bar.b, f.bar.clears, f.bar.pins)
	}
}

func TestRollbackRefusedWhenBarrierCannotBePinned(t *testing.T) {
	f := newFx(t)
	f.units.digests["ao-controller.service"] = sum("rogue")
	f.bar.b.State = drainbarrier.StateCleared
	if _, err := f.verifier().Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback: %v", err)
	}
	if f.selected() != "r2" || len(f.units.started) != 0 {
		t.Fatal("refused rollback changed something")
	}
}

func TestEndpointJudgedAgainstControllerNotFirstUnit(t *testing.T) {
	// Reordered units: the poller comes first and is the only one the endpoint
	// happens to match. The endpoint reports the poller's digest, not the
	// selected release's.
	f := newFx(t)
	us := f.in.Plan.Units
	f.in.Plan.Units = []switchexec.Unit{us[1], us[0], us[2]}
	f.in.Plan.Units[0].ToDigest = sum("poller-bin")
	f.units.digests["ao-poller.service"] = sum("poller-bin")
	f.probe.endpoint.Digest = sum("poller-bin")
	v := f.verifier()
	st, _ := v.Status(context.Background(), f.in)
	mustHold(t, st, HoldEndpoint, "")
	if _, _, err := v.Verify(context.Background(), f.in); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Resume(context.Background(), f.in, f.auth(ActionResume, "n")); err == nil || f.bar.clears != 0 {
		t.Fatalf("resume on mismatched endpoint evidence: %v", err)
	}

	// Reordered but consistent units: the endpoint on the release digest passes.
	f = newFx(t)
	us = f.in.Plan.Units
	f.in.Plan.Units = []switchexec.Unit{us[2], us[1], us[0]}
	if st, _ := f.verifier().Status(context.Background(), f.in); !st.Healthy {
		t.Fatalf("reordered units: %+v", st.Holds)
	}

	// A controller planned on a digest other than the release's binary holds,
	// even when the endpoint reports that planned digest.
	f = newFx(t)
	f.in.Plan.Units[0].ToDigest = sum("other")
	f.units.digests["ao-controller.service"] = sum("other")
	f.probe.endpoint.Digest = sum("other")
	st, _ = f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldReleaseEvidence, "")
	mustHold(t, st, HoldEndpoint, "")

	// No controller unit, or two, cannot be judged.
	f = newFx(t)
	f.in.Plan.Units = f.in.Plan.Units[1:]
	st, _ = f.verifier().Status(context.Background(), f.in)
	mustHold(t, st, HoldReleaseEvidence, "")
}

func TestRetainedReleaseMustMatchTheControllerUnit(t *testing.T) {
	// Reordered units where only the poller's FromDigest matches the retained
	// release: it must not make rollback compatible.
	f := newFx(t)
	us := f.in.Plan.Units
	f.in.Plan.Units = []switchexec.Unit{us[1], us[0], us[2]}
	f.in.Plan.Units[1].FromDigest = sum("other-controller")
	f.units.digests["ao-controller.service"] = sum("rogue")
	v := f.verifier()
	st, _ := v.Status(context.Background(), f.in)
	if st.Rollback.Compatible {
		t.Fatalf("rollback matched a non-controller unit: %+v", st.Rollback)
	}
	if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
		t.Fatalf("rollback: %v", err)
	}
	if f.selected() != "r2" || len(f.units.started) != 0 {
		t.Fatal("refused rollback changed something")
	}

	// Reordered units with the controller matching: compatible.
	f = newFx(t)
	us = f.in.Plan.Units
	f.in.Plan.Units = []switchexec.Unit{us[1], us[0], us[2]}
	if st, _ := f.verifier().Status(context.Background(), f.in); !st.Rollback.Compatible {
		t.Fatalf("assessment: %+v", st.Rollback)
	}

	// No controller: not provable.
	f = newFx(t)
	f.in.Plan.Units = f.in.Plan.Units[1:]
	if st, _ := f.verifier().Status(context.Background(), f.in); st.Rollback.Compatible {
		t.Fatal("no controller must block rollback")
	}
}

func TestUnsetOrInvalidPlanFormatBlocksRollback(t *testing.T) {
	for _, pf := range []int{0, -1} {
		f := newFx(t)
		f.in.PlanFormat = pf
		f.units.digests["ao-controller.service"] = sum("rogue")
		v := f.verifier()
		st, _ := v.Status(context.Background(), f.in)
		if st.Rollback.Compatible {
			t.Fatalf("plan format %d must not be compatible", pf)
		}
		if _, err := v.Rollback(context.Background(), f.in, f.auth(ActionRollback, "n")); !errors.Is(err, ErrRollbackBlocked) {
			t.Fatalf("plan format %d: %v", pf, err)
		}
		if f.selected() != "r2" || len(f.units.started) != 0 {
			t.Fatal("refused rollback changed something")
		}
	}
}
