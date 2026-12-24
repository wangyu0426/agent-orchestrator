package ptyowner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

var (
	idHost = processidentity.Identity{BootID: "b1", StartTime: "100"}
	idWork = processidentity.Identity{BootID: "b1", StartTime: "200"}
	fence1 = bootepoch.Fence{Epoch: 1, Incarnation: "i1"}
	fence2 = bootepoch.Fence{Epoch: 2, Incarnation: "i2"}
)

func launch(b Backend) Launch {
	return Launch{SessionID: "s1", LaunchID: "L1", Backend: b, Fence: fence1,
		Host: Process{10, idHost}, Workload: Process{11, idWork}}
}

func prober(host, work processidentity.Evidence) Prober {
	return func(pid int, _ processidentity.Identity) processidentity.Evidence {
		if pid == 10 {
			return host
		}
		return work
	}
}

var exact = prober(processidentity.Exact, processidentity.Exact)

type gate struct{ err error }

func (g gate) Admit(context.Context, string, bootepoch.Action) error { return g.err }

type writer struct {
	frames [][]byte
	script []func(p []byte) (int, error)
	gens   []uint64
	// hostEpoch models the host's guarded write: stale fences are refused.
	hostEpoch int64
}

func (w *writer) WriteFrame(_ context.Context, g Guard, p []byte) (int, error) {
	if w.hostEpoch != 0 && g.Fence.Epoch < w.hostEpoch {
		return 0, bootepoch.ErrStaleEpoch
	}
	w.gens = append(w.gens, g.Generation)
	i := len(w.gens) - 1
	if i < len(w.script) && w.script[i] != nil {
		n, err := w.script[i](p)
		w.frames = append(w.frames, p[:n])
		return n, err
	}
	w.frames = append(w.frames, p)
	return len(p), nil
}

func newTerm(b Backend, w *writer) *Terminal {
	return NewTerminal(launch(b), gate{}, exact, w)
}

var backends = []Backend{BackendNative, BackendConPTY, BackendTmux}

func TestValidateEveryBackend(t *testing.T) {
	for _, b := range backends {
		if err := launch(b).Validate(); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
	}
	bad := launch("screen")
	if !errors.Is(bad.Validate(), ErrInvalidLaunch) {
		t.Fatal("unknown backend accepted")
	}
	for name, mut := range map[string]func(*Launch){
		"pid zero":    func(l *Launch) { l.Host.PID = 0 },
		"no identity": func(l *Launch) { l.Workload.Identity = processidentity.Identity{} },
		"no launch":   func(l *Launch) { l.LaunchID = "" },
		"no fence":    func(l *Launch) { l.Fence = bootepoch.Fence{} },
	} {
		l := launch(BackendNative)
		mut(&l)
		if !errors.Is(l.Validate(), ErrInvalidLaunch) {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestVerifyNeverInfersDeath(t *testing.T) {
	cases := []struct {
		name       string
		host, work processidentity.Evidence
		want       State
	}{
		{"owned", processidentity.Exact, processidentity.Exact, Owned},
		{"host alive, workload dead", processidentity.Exact, processidentity.Missing, HostOnly},
		{"host alive, workload unknown", processidentity.Exact, processidentity.Unknown, HostOnly},
		{"host missing is not death", processidentity.Missing, processidentity.Missing, Unknown},
		{"reused host pid", processidentity.PIDReused, processidentity.Exact, Foreign},
		{"reused workload pid", processidentity.Exact, processidentity.PIDReused, Foreign},
		{"previous boot proves gone", processidentity.PreviousBoot, processidentity.Missing, Gone},
		{"unknown holds", processidentity.Unknown, processidentity.Unknown, Unknown},
	}
	for _, b := range backends {
		for _, c := range cases {
			if got := Verify(launch(b), prober(c.host, c.work)); got != c.want {
				t.Errorf("%s/%s: got %s want %s", b, c.name, got, c.want)
			}
		}
	}
	zero := launch(BackendNative)
	zero.Host.PID = 0
	if got := Verify(zero, exact); got != Unknown {
		t.Fatalf("pid zero: %s", got)
	}
}

func TestRealInspectReusedPID(t *testing.T) {
	// A recorded identity that cannot match the live process must not be Owned.
	l := launch(BackendNative)
	if got := Verify(l, processidentity.Inspect); got == Owned {
		t.Fatal("fabricated identity verified as owned")
	}
}

func TestRegistryBinding(t *testing.T) {
	l := launch(BackendConPTY)
	reg := Registry{SessionID: "s1", LaunchID: "L1", HostPID: 10, Identity: idHost}
	if err := l.CheckRegistry(reg); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Registry){
		"older launch":  func(r *Registry) { r.LaunchID = "L0" },
		"other session": func(r *Registry) { r.SessionID = "s2" },
		"other host":    func(r *Registry) { r.HostPID = 99 },
		"reused host":   func(r *Registry) { r.Identity.StartTime = "999" },
	} {
		r := reg
		mut(&r)
		if !errors.Is(l.CheckRegistry(r), ErrLaunchMismatch) {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestLegacyHandlesRecognizedButNeverOwned(t *testing.T) {
	ref, err := ParseHandle("s1")
	if err != nil || !ref.Legacy || ref.SessionID != "s1" {
		t.Fatalf("legacy handle: %+v %v", ref, err)
	}
	ref, err = ParseHandle("s1@L1")
	if err != nil || ref.Legacy || ref.LaunchID != "L1" || !launch(BackendTmux).Matches(ref) {
		t.Fatalf("bound handle: %+v %v", ref, err)
	}
	if launch(BackendTmux).Matches(Ref{SessionID: "s1", Legacy: true}) {
		t.Fatal("bare legacy ref matched a launch-bound record")
	}
	if !(Launch{SessionID: "s1", Backend: BackendTmux, Legacy: true}).Matches(Ref{SessionID: "s1", Legacy: true}) {
		t.Fatal("legacy ref should match legacy record")
	}
	if launch(BackendTmux).Matches(Ref{SessionID: "s1", LaunchID: "L0"}) {
		t.Fatal("old launch matched")
	}
	for _, bad := range []string{"", "@L1", "s1@", "a@b@c", "a b"} {
		if _, err := ParseHandle(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	old := Launch{SessionID: "s1", Backend: BackendTmux, Legacy: true}
	if old.Validate() != nil || Verify(old, exact) != Unknown || old.Handle() != "s1" {
		t.Fatal("legacy record mishandled")
	}
	if _, err := Transfer(context.Background(), old, fence2, auth{}, exact); !errors.Is(err, ErrTransferUnproven) {
		t.Fatalf("legacy transfer: %v", err)
	}
	if launch(BackendTmux).Handle() != "s1@L1" {
		t.Fatal("handle")
	}
}

type auth struct{ err error }

func (a auth) AuthorizeTransfer(context.Context, string, bootepoch.Fence, bootepoch.Fence) error {
	return a.err
}

type fenceStore struct {
	bootepoch.Store
	current bootepoch.Fence
}

func (s fenceStore) CheckFence(_ context.Context, f bootepoch.Fence) error {
	if f != s.current {
		return bootepoch.ErrStaleEpoch
	}
	return nil
}

func TestTransferNeedsIndependentAuthority(t *testing.T) {
	ctx := context.Background()
	l := launch(BackendNative)
	got, err := Transfer(ctx, l, fence2, auth{}, exact)
	if err != nil || got.Fence != fence2 {
		t.Fatalf("authorized transfer: %+v %v", got, err)
	}
	live := CurrentFenceAuthority{Store: fenceStore{current: fence2}}
	if got, err := Transfer(ctx, l, fence2, live, exact); err != nil || got.Fence != fence2 {
		t.Fatalf("live-fence transfer: %v", err)
	}
	// A caller-chosen higher fence that is not the live boot is refused.
	if _, err := Transfer(ctx, l, bootepoch.Fence{Epoch: 9, Incarnation: "x"}, live, exact); !errors.Is(err, ErrTransferUnproven) {
		t.Fatalf("arbitrary fence: %v", err)
	}
	for name, c := range map[string]struct {
		a     TransferAuthority
		to    bootepoch.Fence
		probe Prober
	}{
		"no authority":    {nil, fence2, exact},
		"denied":          {auth{err: errors.New("no")}, fence2, exact},
		"no store":        {CurrentFenceAuthority{}, fence2, exact},
		"not newer":       {auth{}, fence1, exact},
		"host only":       {auth{}, fence2, prober(processidentity.Exact, processidentity.Missing)},
		"foreign process": {auth{}, fence2, prober(processidentity.PIDReused, processidentity.Exact)},
	} {
		out, err := Transfer(ctx, l, c.to, c.a, c.probe)
		if !errors.Is(err, ErrTransferUnproven) || out.Fence != fence1 {
			t.Errorf("%s: err=%v fence=%v", name, err, out.Fence)
		}
	}
}

// raceGate advances the host epoch right after admitting, as a newer controller
// would between the preflight check and the write.
type raceGate struct{ w *writer }

func (g raceGate) Admit(context.Context, string, bootepoch.Action) error {
	g.w.hostEpoch = fence2.Epoch
	return nil
}

func TestFencedAfterAdmitCannotType(t *testing.T) {
	w := &writer{}
	tm := NewTerminal(launch(BackendNative), raceGate{w}, exact, w)
	err := tm.Send(context.Background(), tm.Attach(nil), "m1", "hi")
	if !errors.Is(err, bootepoch.ErrStaleEpoch) || len(w.frames) != 0 {
		t.Fatalf("fenced controller typed: %v frames=%q", err, w.frames)
	}
}

func TestAttachNeverWrites(t *testing.T) {
	w := &writer{}
	tm := newTerm(BackendNative, w)
	a := tm.Attach([]byte("history"))
	b := tm.Attach([]byte("history"))
	if len(w.frames) != 0 || string(a.Replay) != "history" || b.Generation != a.Generation+1 {
		t.Fatalf("attach wrote or mis-numbered: frames=%d", len(w.frames))
	}
}

func TestSendTextThenSeparateEnter(t *testing.T) {
	for _, b := range backends {
		w := &writer{}
		tm := newTerm(b, w)
		if err := tm.Send(context.Background(), tm.Attach(nil), "m1", "hello"); err != nil {
			t.Fatal(err)
		}
		if len(w.frames) != 2 || string(w.frames[0]) != "hello" || string(w.frames[1]) != "\r" {
			t.Fatalf("%s: frames %q", b, w.frames)
		}
	}
	w := &writer{}
	tm := newTerm(BackendNative, w)
	if err := tm.Send(context.Background(), tm.Attach(nil), "m1", ""); err != nil || len(w.frames) != 1 {
		t.Fatalf("enter-only nudge: %v %q", err, w.frames)
	}
}

func TestDuplicateMessageNotResent(t *testing.T) {
	w := &writer{}
	tm := newTerm(BackendNative, w)
	a := tm.Attach(nil)
	_ = tm.Send(context.Background(), a, "m1", "x")
	if err := tm.Send(context.Background(), a, "m1", "x"); !errors.Is(err, ErrDuplicate) || len(w.frames) != 2 {
		t.Fatalf("duplicate: %v frames=%d", err, len(w.frames))
	}
}

func TestPartialKeystrokesAreNotResent(t *testing.T) {
	w := &writer{script: []func([]byte) (int, error){func(p []byte) (int, error) { return 2, nil }}}
	tm := newTerm(BackendNative, w)
	a := tm.Attach(nil)
	err := tm.Send(context.Background(), a, "m1", "hello")
	if !errors.Is(err, ErrPartialWrite) {
		t.Fatalf("got %v", err)
	}
	// Neither a retry of the same id nor another message may type anything.
	for _, id := range []string{"m1", "m2"} {
		if err := tm.Send(context.Background(), a, id, "hello"); !errors.Is(err, ErrUnresolved) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if len(w.frames) != 1 {
		t.Fatalf("frames after partial: %q", w.frames)
	}
	if err := tm.FinishEnter(context.Background(), a, "m1"); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("enter after partial text: %v", err)
	}
	if err := tm.Resolve("m1", false); err != nil {
		t.Fatal(err)
	}
	if err := tm.Send(context.Background(), a, "m3", "ok"); err != nil {
		t.Fatal(err)
	}
}

func TestZeroByteFailureIsSafeToRetry(t *testing.T) {
	w := &writer{script: []func([]byte) (int, error){func([]byte) (int, error) { return 0, errors.New("busy") }}}
	tm := newTerm(BackendNative, w)
	a := tm.Attach(nil)
	if err := tm.Send(context.Background(), a, "m1", "hi"); err == nil {
		t.Fatal("expected failure")
	}
	if err := tm.Send(context.Background(), a, "m1", "hi"); err != nil {
		t.Fatalf("retry after nothing was written: %v", err)
	}
}

func TestEnterFailureOnlyResendsEnter(t *testing.T) {
	w := &writer{script: []func([]byte) (int, error){nil, func([]byte) (int, error) { return 0, errors.New("pipe") }}}
	tm := newTerm(BackendConPTY, w)
	a := tm.Attach(nil)
	if err := tm.Send(context.Background(), a, "m1", "hi"); !errors.Is(err, ErrEnterPending) {
		t.Fatalf("got %v", err)
	}
	if err := tm.Send(context.Background(), a, "m1", "hi"); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("resend text: %v", err)
	}
	if err := tm.FinishEnter(context.Background(), a, "m1"); err != nil {
		t.Fatal(err)
	}
	if len(w.frames) != 3 || string(w.frames[0]) != "hi" || string(w.frames[2]) != "\r" {
		t.Fatalf("frames %q", w.frames)
	}
	if err := tm.Send(context.Background(), a, "m1", "hi"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("after finish: %v", err)
	}
}

func TestLostAttachHoldsEvenWithZeroBytes(t *testing.T) {
	w := &writer{script: []func([]byte) (int, error){func([]byte) (int, error) { return 0, ErrLostAttach }}}
	tm := newTerm(BackendTmux, w)
	a := tm.Attach(nil)
	if err := tm.Send(context.Background(), a, "m1", "hi"); !errors.Is(err, ErrLostAttach) {
		t.Fatalf("got %v", err)
	}
	b := tm.Attach(nil) // reconnect
	if err := tm.Send(context.Background(), b, "m1", "hi"); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("reconnect must not retype: %v", err)
	}
	if len(w.frames) != 1 {
		t.Fatalf("reconnect typed: %q", w.frames)
	}
}

func TestOldGenerationInputRefused(t *testing.T) {
	w := &writer{}
	tm := newTerm(BackendNative, w)
	old := tm.Attach(nil)
	tm.Attach(nil)
	if err := tm.Send(context.Background(), old, "m1", "x"); !errors.Is(err, ErrStaleAttachment) || len(w.frames) != 0 {
		t.Fatalf("old generation: %v frames=%d", err, len(w.frames))
	}
}

func TestInputHeldWithoutProvenOwnership(t *testing.T) {
	for name, p := range map[string]Prober{
		"host alive, workload dead": prober(processidentity.Exact, processidentity.Missing),
		"reused pid":                prober(processidentity.PIDReused, processidentity.PIDReused),
		"unknown":                   prober(processidentity.Unknown, processidentity.Unknown),
	} {
		w := &writer{}
		tm := NewTerminal(launch(BackendNative), gate{}, p, w)
		if err := tm.Send(context.Background(), tm.Attach(nil), "m1", "x"); !errors.Is(err, ErrNotOwned) || len(w.frames) != 0 {
			t.Errorf("%s: %v frames=%d", name, err, len(w.frames))
		}
	}
}

func TestStaleControllerFenceHoldsInput(t *testing.T) {
	w := &writer{}
	tm := NewTerminal(launch(BackendNative), gate{err: bootepoch.ErrStaleEpoch}, exact, w)
	if err := tm.Send(context.Background(), tm.Attach(nil), "m1", "x"); !errors.Is(err, bootepoch.ErrStaleEpoch) || len(w.frames) != 0 {
		t.Fatalf("stale fence: %v", err)
	}
}

func TestStickyActivityNotRefreshedByReconnectOrReplay(t *testing.T) {
	tm := newTerm(BackendNative, &writer{})
	t0 := time.Unix(1000, 0)
	a := tm.Attach(nil)
	tm.Output(a, false, t0)
	b := tm.Attach([]byte("replay"))
	tm.Output(b, true, t0.Add(time.Hour))  // replay is history
	tm.Output(a, false, t0.Add(time.Hour)) // superseded attachment
	if got := tm.LastActivity(); !got.Equal(t0) {
		t.Fatalf("activity moved to %v", got)
	}
	tm.Output(b, false, t0.Add(time.Minute))
	if got := tm.LastActivity(); !got.Equal(t0.Add(time.Minute)) {
		t.Fatalf("live output ignored: %v", got)
	}
}

func TestLostAttachDuringEnterIsAmbiguous(t *testing.T) {
	w := &writer{script: []func([]byte) (int, error){nil, func([]byte) (int, error) { return 0, ErrLostAttach }}}
	tm := newTerm(BackendNative, w)
	a := tm.Attach(nil)
	if err := tm.Send(context.Background(), a, "m1", "hi"); !errors.Is(err, ErrEnterPending) {
		t.Fatalf("got %v", err)
	}
	if err := tm.FinishEnter(context.Background(), a, "m1"); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("enter retried after lost attach: %v", err)
	}
	if len(w.frames) != 2 {
		t.Fatalf("frames %q", w.frames)
	}
}
