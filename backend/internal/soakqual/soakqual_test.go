package soakqual

import (
	"errors"
	"math"
	"testing"
	"time"
)

func flat(n int, v float64) []float64 {
	s := make([]float64, n)
	for i := range s {
		s[i] = v
	}
	return s
}

func good(tuple string) Run {
	g := DefaultGates()
	r := Run{
		Tuple: tuple, Advertised: true, Cycles: g.Cycles, Elapsed: g.Soak, Replacements: g.Replacements,
		Outages: []time.Duration{time.Second, 5 * time.Second}, Adoptions: []time.Duration{10 * time.Second},
		Latencies: []time.Duration{100 * time.Millisecond}, PeakRSS: 100, SecondCycleRequests: 60, TotalRequests: 500,
		Pending: Pending{Expected: 4, Accounted: 4},
		Trends:  []Trend{{Name: "orphans", Samples: flat(12, 0)}, {Name: "queue_depth", Samples: flat(12, 3)}},
	}
	for _, in := range Injections() {
		r.Injections = append(r.Injections, InjectionRecord{Injection: in, Outcome: Handled})
	}
	return r
}

func input(runs ...Run) Input {
	return Input{Campaign: "c1", Fixture: "fx@abc", Artifacts: []string{"sha-b", "sha-a"}, Gates: DefaultGates(),
		Baseline: Baseline{LatencyP95: 100 * time.Millisecond, PeakRSS: 100}, Runs: runs}
}

func status(t *testing.T, r Run) Verdict {
	t.Helper()
	p, err := Evaluate(input(r))
	if err != nil {
		t.Fatal(err)
	}
	return p.Verdicts[0]
}

func TestSupportedWhenEveryGateMet(t *testing.T) {
	v := status(t, good("n/n-1"))
	if v.Status != Supported || v.BlocksPromotion || len(v.Reasons) != 0 {
		t.Fatalf("%+v", v)
	}
	if v.Outage.N != 2 || v.Outage.Max != 5*time.Second || v.Outage.P95 != 5*time.Second {
		t.Fatalf("dist %+v", v.Outage)
	}
}

func TestSafetyFailureBlocksAndDowngrades(t *testing.T) {
	for name, mut := range map[string]func(*Run){
		"double writer": func(r *Run) { r.Safety.DoubleWriters = 1 },
		"planner call":  func(r *Run) { r.Safety.PlannerCalls = 1 },
		"dirty loss":    func(r *Run) { r.Safety.DirtyTreeLoss = 1 },
		"unsafe down":   func(r *Run) { r.Safety.UnsafeDowngradeAccepted = 1 },
		"pending lost":  func(r *Run) { r.Pending.Accounted = 3 },
		"injection":     func(r *Run) { r.Injections[0].Outcome = Failed },
	} {
		r := good("t")
		mut(&r)
		v := status(t, r)
		if v.Status != Unsupported || !v.BlocksPromotion {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestAvailabilityMissNarrowsNotPromotes(t *testing.T) {
	for name, mut := range map[string]func(*Run){
		"outage":   func(r *Run) { r.Outages = []time.Duration{31 * time.Second} },
		"adoption": func(r *Run) { r.Adoptions = []time.Duration{61 * time.Second} },
		"requests": func(r *Run) { r.SecondCycleRequests = 67 },
		"latency":  func(r *Run) { r.Latencies = []time.Duration{121 * time.Millisecond} },
		"rss":      func(r *Run) { r.PeakRSS = 121 },
	} {
		r := good("t")
		mut(&r)
		if v := status(t, r); v.Status != Narrowed || v.BlocksPromotion {
			t.Errorf("%s: %+v", name, v)
		}
	}
	// exactly at the ceiling passes
	r := good("t")
	r.Latencies, r.PeakRSS = []time.Duration{120 * time.Millisecond}, 120
	if v := status(t, r); v.Status != Supported {
		t.Fatalf("%+v", v)
	}
}

func TestMissingEvidenceHolds(t *testing.T) {
	for name, mut := range map[string]func(*Run){
		"cycles":       func(r *Run) { r.Cycles = 29 },
		"short soak":   func(r *Run) { r.Elapsed = 23 * time.Hour },
		"replacements": func(r *Run) { r.Replacements = 9 },
		"no outages":   func(r *Run) { r.Outages = nil },
		"no injection": func(r *Run) { r.Injections = r.Injections[:3] },
		"held no why":  func(r *Run) { r.Injections[1] = InjectionRecord{Injection: SilentLongTool, Outcome: Held} },
		"unknown out":  func(r *Run) { r.Injections[1].Outcome = "" },
		"growing":      func(r *Run) { r.Trends[1].Samples = []float64{1, 1, 2, 3, 5, 8, 13, 21, 34} },
		"short trend":  func(r *Run) { r.Trends[0].Samples = flat(3, 0) },
		"staging":      func(r *Run) { r.NeedsStaging = true },
		"staging no ok": func(r *Run) {
			r.NeedsStaging, r.StagingEvidence = true, true
		},
	} {
		r := good("t")
		mut(&r)
		if v := status(t, r); v.Status != HeldStatus || v.BlocksPromotion {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestExplicitExclusionWithReasonIsAccepted(t *testing.T) {
	r := good("t")
	r.Injections[2] = InjectionRecord{Injection: PartialObservation, Outcome: Excluded, Reason: "embedded observer only"}
	r.Injections[0] = InjectionRecord{Injection: ProviderLoss, Outcome: Held, Reason: "operator hold"}
	if v := status(t, r); v.Status != Supported {
		t.Fatalf("%+v", v)
	}
}

func TestStagingEvidenceNeedsApproval(t *testing.T) {
	r := good("t")
	r.NeedsStaging, r.StagingEvidence, r.StagingApproval = true, true, "appr-1"
	if v := status(t, r); v.Status != Supported {
		t.Fatalf("%+v", v)
	}
}

func TestUnadvertisedNeverSupported(t *testing.T) {
	r := good("legacy")
	r.Advertised = false
	if v := status(t, r); v.Status != NotAdvertised {
		t.Fatalf("%+v", v)
	}
}

func TestPacketPreservesCounterexamplesAndIsDeterministic(t *testing.T) {
	a, b := good("b"), good("a")
	a.Safety.DuplicateEffects = 1
	a.Counter = []Counterexample{{Tuple: "b", Scenario: "kill-executor", Seed: 7, Detail: "dup"}}
	p1, err := Evaluate(input(a, b))
	if err != nil {
		t.Fatal(err)
	}
	p2, _ := Evaluate(input(b, a))
	if p1.Digest != p2.Digest || !p1.Verify() {
		t.Fatal("not deterministic")
	}
	if len(p1.Counterexamples) != 1 || p1.Counterexamples[0].Seed != 7 {
		t.Fatalf("%+v", p1.Counterexamples)
	}
	if got := p1.Supported(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("supported %v", got)
	}
	p1.Verdicts[1].Status = Supported
	if p1.Verify() {
		t.Fatal("tamper undetected")
	}
}

func TestInvalidInput(t *testing.T) {
	in := input(good("t"))
	in.Baseline = Baseline{}
	if _, err := Evaluate(in); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := Evaluate(input(good("t"), good("t"))); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestStoreImmutable(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	p, _ := Evaluate(input(good("t")))
	if err := s.Save(p); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(p); !errors.Is(err, ErrExists) {
		t.Fatal(err)
	}
	got, err := s.Load("c1")
	if err != nil || got.Digest != p.Digest {
		t.Fatal(err)
	}
	bad := p
	bad.Campaign = "c2"
	if err := s.Save(bad); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	p.Campaign = "../x"
	p.Digest = digest(p)
	if err := s.Save(p); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestWeakerGatesRejectedStricterAccepted(t *testing.T) {
	for name, mut := range map[string]func(*Gates){
		"zero":     func(g *Gates) { *g = Gates{} },
		"cycles":   func(g *Gates) { g.Cycles = 1 },
		"soak":     func(g *Gates) { g.Soak = time.Hour },
		"replace":  func(g *Gates) { g.Replacements = 0 },
		"outage":   func(g *Gates) { g.OutageP95 = time.Hour },
		"adoption": func(g *Gates) { g.AdoptionMax = time.Hour },
		"requests": func(g *Gates) { g.SteadyRequests = 1000 },
		"regress":  func(g *Gates) { g.RegressionPercent = 500 },
	} {
		in := input(good("t"))
		mut(&in.Gates)
		if _, err := Evaluate(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := input(good("t"))
	in.Gates.OutageP95 = 10 * time.Second
	if _, err := Evaluate(in); err != nil {
		t.Fatal(err)
	}
}

func TestUnresolvedHoldPreventsSupport(t *testing.T) {
	r := good("t")
	r.Holds = []Hold{{Scope: "unit-a", Reason: "unknown merge"}}
	if v := status(t, r); v.Status != HeldStatus || len(v.Holds) != 1 {
		t.Fatalf("%+v", v)
	}
}

func TestSafetyCountersCannotCancel(t *testing.T) {
	r := good("t")
	r.Safety.DoubleWriters, r.Safety.Unauthorized = 1, -1
	if _, err := Evaluate(input(r)); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestImpossibleEvidenceRejected(t *testing.T) {
	for name, mut := range map[string]func(*Run){
		"neg outage":  func(r *Run) { r.Outages = []time.Duration{-time.Second} },
		"neg adopt":   func(r *Run) { r.Adoptions = []time.Duration{-1} },
		"neg latency": func(r *Run) { r.Latencies = []time.Duration{-1} },
		"neg cycles":  func(r *Run) { r.Cycles = -1 },
		"neg pending": func(r *Run) { r.Pending = Pending{Expected: -1, Accounted: -1} },
		"nan":         func(r *Run) { r.Trends[0].Samples[3] = math.NaN() },
		"inf":         func(r *Run) { r.Trends[0].Samples[3] = math.Inf(1) },
	} {
		r := good("t")
		mut(&r)
		if _, err := Evaluate(input(r)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRequiredTrendsMustBePresent(t *testing.T) {
	for name, trends := range map[string][]Trend{
		"none":    nil,
		"orphans": {{Name: "orphans", Samples: flat(12, 0)}},
		"queue":   {{Name: "queue_depth", Samples: flat(12, 0)}},
		"empty":   {{Name: "orphans"}, {Name: "queue_depth", Samples: flat(12, 0)}},
	} {
		r := good("t")
		r.Trends = trends
		if v := status(t, r); v.Status != HeldStatus {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestDuplicateInjectionCannotEraseUnresolved(t *testing.T) {
	r := good("t")
	r.Injections[0] = InjectionRecord{Injection: ProviderLoss, Outcome: Held}
	r.Injections = append(r.Injections, InjectionRecord{Injection: ProviderLoss, Outcome: Handled})
	if v := status(t, r); v.Status != HeldStatus {
		t.Fatalf("%+v", v)
	}
	// a failed first record still downgrades even when a later one is Handled
	r = good("t")
	r.Injections[0].Outcome = Failed
	r.Injections = append(r.Injections, InjectionRecord{Injection: ProviderLoss, Outcome: Handled})
	if v := status(t, r); v.Status != Unsupported {
		t.Fatalf("%+v", v)
	}
}

func TestRequiredTrendsPolicyIsFixed(t *testing.T) {
	got := RequiredTrends()
	got[0] = "x"
	if RequiredTrends()[0] != "orphans" {
		t.Fatal("policy mutated through accessor")
	}
	r := good("t")
	r.Trends = nil
	if v := status(t, r); v.Status != HeldStatus {
		t.Fatalf("%+v", v)
	}
}

func TestNegativeTrendSamplesRejected(t *testing.T) {
	r := good("t")
	r.Trends[0].Samples = []float64{-10, -10, 0, 0, 10, 10}
	if _, err := Evaluate(input(r)); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}
