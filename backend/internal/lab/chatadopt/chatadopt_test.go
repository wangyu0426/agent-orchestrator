package chatadopt_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/chatadopt"
)

type store struct {
	mu     sync.Mutex
	epoch  int64
	scopes map[string]bootepoch.Scope
}

func (s *store) BeginBoot(context.Context, string, int64) (bootepoch.Fence, error) {
	s.epoch++
	return bootepoch.Fence{Epoch: s.epoch, Incarnation: "i"}, nil
}
func (s *store) ListScopes(context.Context) ([]bootepoch.Scope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []bootepoch.Scope
	for _, sc := range s.scopes {
		out = append(out, sc)
	}
	return out, nil
}
func (s *store) CheckFence(_ context.Context, f bootepoch.Fence) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Epoch != s.epoch {
		return bootepoch.ErrStaleEpoch
	}
	return nil
}
func (s *store) SetScope(_ context.Context, f bootepoch.Fence, n, st, r string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Epoch != s.epoch {
		return bootepoch.ErrStaleEpoch
	}
	s.scopes[n] = bootepoch.Scope{Name: n, State: st, Epoch: f.Epoch, Reason: r}
	return nil
}

var ctx = context.Background()

func gate(t *testing.T) (*bootepoch.Gate, *store) {
	t.Helper()
	st := &store{scopes: map[string]bootepoch.Scope{}}
	f, _ := st.BeginBoot(ctx, "i", 0)
	g := bootepoch.NewGate(st, f)
	if err := g.Load(ctx); err != nil {
		t.Fatal(err)
	}
	return g, st
}

func policy() chatadopt.Policy {
	return chatadopt.Policy{
		Enabled:          true,
		ProtocolVersions: map[int]bool{persistenthost.ProtocolVersion: true},
		Providers:        map[string]bool{"acp": true, "": true, "unreal": true},
		Required:         map[string]uint32{chatadopt.CapBirth: 1, chatadopt.CapReceipt: 1, chatadopt.CapEpoch: 1},
	}
}

func host(name string) chatadopt.Host {
	return chatadopt.Host{
		Name: name, DescriptorName: name, Authenticated: true,
		Version: persistenthost.ProtocolVersion, Provider: "acp",
		Capabilities: map[string]uint32{chatadopt.CapBirth: 1, chatadopt.CapReceipt: 1, chatadopt.CapEpoch: 1},
		Fingerprint:  "fp", WantFingerprint: "fp", BirthID: "b1", ProcessExact: true,
		ControllerGeneration: 2,
	}
}

func decide(t *testing.T, p chatadopt.Policy, g *bootepoch.Gate, r chatadopt.Request) chatadopt.Decision {
	t.Helper()
	return chatadopt.New(p, g).Decide(ctx, r)
}

func TestDisabledByDefault(t *testing.T) {
	g, _ := gate(t)
	d := decide(t, chatadopt.Policy{}, g, chatadopt.Request{Host: host("s1"), HasOwner: true, ControllerGeneration: 3})
	if d.Outcome != chatadopt.Hold || d.Reason != chatadopt.ReasonDisabled {
		t.Fatalf("got %+v", d)
	}
}

func TestAdoptCompatible(t *testing.T) {
	g, _ := gate(t)
	d := decide(t, policy(), g, chatadopt.Request{Host: host("s1"), HasOwner: true, ControllerGeneration: 3})
	if d.Outcome != chatadopt.Adopt {
		t.Fatalf("got %+v", d)
	}
}

func TestOutcomesNeverTerminate(t *testing.T) {
	g, _ := gate(t)
	cases := map[string]struct {
		mut  func(*chatadopt.Host, *chatadopt.Request)
		want chatadopt.Outcome
	}{
		"old client":         {func(h *chatadopt.Host, r *chatadopt.Request) { r.ControllerGeneration = 1 }, chatadopt.Hold},
		"already attached":   {func(h *chatadopt.Host, r *chatadopt.Request) { h.Attached = true }, chatadopt.Hold},
		"host disappeared":   {func(h *chatadopt.Host, r *chatadopt.Request) { h.ProcessExact = false }, chatadopt.Hold},
		"no birth":           {func(h *chatadopt.Host, r *chatadopt.Request) { h.BirthID = "" }, chatadopt.Hold},
		"unauthenticated":    {func(h *chatadopt.Host, r *chatadopt.Request) { h.Authenticated = false }, chatadopt.Hold},
		"wrong session":      {func(h *chatadopt.Host, r *chatadopt.Request) { h.DescriptorName = "other" }, chatadopt.Hold},
		"no owner":           {func(h *chatadopt.Host, r *chatadopt.Request) { r.HasOwner = false }, chatadopt.Hold},
		"unknown protocol":   {func(h *chatadopt.Host, r *chatadopt.Request) { h.Version = 99 }, chatadopt.Drain},
		"unknown provider":   {func(h *chatadopt.Host, r *chatadopt.Request) { h.Provider = "new" }, chatadopt.Drain},
		"fingerprint":        {func(h *chatadopt.Host, r *chatadopt.Request) { h.Fingerprint = "x" }, chatadopt.Drain},
		"missing receipt":    {func(h *chatadopt.Host, r *chatadopt.Request) { delete(h.Capabilities, chatadopt.CapReceipt) }, chatadopt.Drain},
		"legacy no proof":    {func(h *chatadopt.Host, r *chatadopt.Request) { h.Capabilities = nil }, chatadopt.Drain},
		"side host":          {func(h *chatadopt.Host, r *chatadopt.Request) { h.Name, h.DescriptorName = "btw-run1-x", "btw-run1-x" }, chatadopt.Exclude},
		"side host no owner": {func(h *chatadopt.Host, r *chatadopt.Request) { h.Name = "btw-run1-x"; r.HasOwner = false }, chatadopt.Exclude},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, r := host("s1"), chatadopt.Request{HasOwner: true, ControllerGeneration: 3}
			c.mut(&h, &r)
			r.Host = h
			d := decide(t, policy(), g, r)
			if d.Outcome != c.want {
				t.Fatalf("got %+v want %s", d, c.want)
			}
		})
	}
}

func TestLegacyHostNeedsExclusiveDetach(t *testing.T) {
	g, _ := gate(t)
	p := policy()
	p.AllowLegacy = true
	h := host("s1")
	h.Capabilities = nil
	r := chatadopt.Request{Host: h, HasOwner: true, ControllerGeneration: 3}
	if d := decide(t, p, g, r); d.Outcome != chatadopt.Drain {
		t.Fatalf("no proof: %+v", d)
	}
	r.Host.ExclusiveDetach = true
	if d := decide(t, p, g, r); d.Outcome != chatadopt.Adopt {
		t.Fatalf("proof: %+v", d)
	}
}

func TestReviewOwnerAdopted(t *testing.T) {
	g, _ := gate(t)
	d := decide(t, policy(), g, chatadopt.Request{Host: host("review-r1"), HasOwner: true, ControllerGeneration: 3})
	if d.Outcome != chatadopt.Adopt || d.Kind != chatadopt.KindReview {
		t.Fatalf("got %+v", d)
	}
	d = decide(t, policy(), g, chatadopt.Request{Host: host("review-r1"), ControllerGeneration: 3})
	if d.Outcome != chatadopt.Hold {
		t.Fatalf("ownerless review must hold: %+v", d)
	}
}

func TestFenceHoldsAdoption(t *testing.T) {
	g, _ := gate(t)
	if err := g.Hold(ctx, "s1", "recovering"); err != nil {
		t.Fatal(err)
	}
	r := chatadopt.Request{Host: host("s1"), HasOwner: true, ControllerGeneration: 3}
	if d := decide(t, policy(), g, r); d.Outcome != chatadopt.Hold || !strings.Contains(d.Reason, chatadopt.ReasonFenceHold) {
		t.Fatalf("held scope: %+v", d)
	}
	// Other sessions are unaffected.
	r.Host = host("s2")
	if d := decide(t, policy(), g, r); d.Outcome != chatadopt.Adopt {
		t.Fatalf("other scope: %+v", d)
	}
}

func TestStaleEpochAndNilGateHold(t *testing.T) {
	g, st := gate(t)
	st.epoch++ // a newer boot took over
	r := chatadopt.Request{Host: host("s1"), HasOwner: true, ControllerGeneration: 3}
	if d := decide(t, policy(), g, r); d.Outcome != chatadopt.Hold {
		t.Fatalf("stale: %+v", d)
	}
	if d := decide(t, policy(), nil, r); d.Outcome != chatadopt.Hold {
		t.Fatalf("nil gate: %+v", d)
	}
}

func TestVerifyContinuity(t *testing.T) {
	before := chatadopt.Continuity{
		NativeTurnActive: true, PendingResultEventID: "e1",
		PendingInteractions: []string{"p1", "p2"}, NextRequestID: 10, JournalAckedThrough: 5,
	}
	if err := chatadopt.VerifyContinuity(before, before); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*chatadopt.Continuity){
		"turn lost":        func(c *chatadopt.Continuity) { c.NativeTurnActive, c.PendingResultEventID = false, "" },
		"idle result lost": func(c *chatadopt.Continuity) { c.PendingResultEventID = "" },
		"wrong ack":        func(c *chatadopt.Continuity) { c.PendingResultEventID, c.AckedResultEventID = "", "e0" },
		"result swap":      func(c *chatadopt.Continuity) { c.PendingResultEventID = "e2" },
		"interaction":      func(c *chatadopt.Continuity) { c.PendingInteractions = []string{"p1"} },
		"high-water":       func(c *chatadopt.Continuity) { c.NextRequestID = 9 },
		"journal ack":      func(c *chatadopt.Continuity) { c.JournalAckedThrough = 4 },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			after := before
			after.PendingInteractions = append([]string(nil), before.PendingInteractions...)
			mut(&after)
			if err := chatadopt.VerifyContinuity(before, after); !errors.Is(err, chatadopt.ErrContinuity) {
				t.Fatalf("got %v", err)
			}
		})
	}
	// An inactive turn's result may go only with explicit ACK evidence.
	idle := chatadopt.Continuity{PendingResultEventID: "e1"}
	if err := chatadopt.VerifyContinuity(idle, chatadopt.Continuity{AckedResultEventID: "e1"}); err != nil {
		t.Fatal(err)
	}
	// A finished turn that retained its result, and a higher mark, are fine.
	after := before
	after.NativeTurnActive, after.NextRequestID, after.JournalAckedThrough = false, 12, 8
	if err := chatadopt.VerifyContinuity(before, after); err != nil {
		t.Fatal(err)
	}
}

func TestBackpressure(t *testing.T) {
	if chatadopt.Backpressure(chatadopt.Continuity{JournalBytes: 9, JournalLimit: 10}) {
		t.Fatal("not exhausted")
	}
	if !chatadopt.Backpressure(chatadopt.Continuity{JournalBytes: 10, JournalLimit: 10}) {
		t.Fatal("exhausted")
	}
	if chatadopt.Backpressure(chatadopt.Continuity{JournalBytes: 10}) {
		t.Fatal("unknown limit must not claim exhaustion")
	}
}

func TestClassifyHostMatchesDaemonKeepNames(t *testing.T) {
	for name, want := range map[string]chatadopt.Kind{
		"ao-1": chatadopt.KindSession, "review-x": chatadopt.KindReview, "btw-run-1": chatadopt.KindSide,
	} {
		if got := chatadopt.ClassifyHost(name); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestInactiveTurnPendingResultLossRejected(t *testing.T) {
	before := chatadopt.Continuity{NativeTurnActive: false, PendingResultEventID: "e1"}
	for name, after := range map[string]chatadopt.Continuity{
		"no ack":    {},
		"wrong ack": {AckedResultEventID: "e0"},
		"stale ack": {AckedResultEventID: ""},
	} {
		t.Run(name, func(t *testing.T) {
			if err := chatadopt.VerifyContinuity(before, after); !errors.Is(err, chatadopt.ErrContinuity) {
				t.Fatalf("got %v", err)
			}
		})
	}
	if err := chatadopt.VerifyContinuity(before, chatadopt.Continuity{PendingResultEventID: "e1"}); err != nil {
		t.Fatalf("retained result: %v", err)
	}
}
