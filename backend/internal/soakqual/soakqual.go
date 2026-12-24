package soakqual

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"
)

var (
	// ErrInvalid rejects a malformed campaign input.
	ErrInvalid = errors.New("soakqual: invalid input")
	// ErrExists means a packet for this campaign was already stored; stored
	// packets are immutable.
	ErrExists = errors.New("soakqual: packet already stored")
	// ErrCorrupt means a stored packet does not match its digest.
	ErrCorrupt = errors.New("soakqual: stored packet is corrupt")
)

// Gates are the proposed qualification thresholds. Defaults come from
// DefaultGates; an owner may only tighten them through the caller.
type Gates struct {
	Cycles            int           // consecutive forward/back cycles per tuple
	Soak              time.Duration // real elapsed soak duration
	Replacements      int           // injected replacements during the soak
	OutageP95         time.Duration // API outage p95 ceiling
	AdoptionMax       time.Duration // healthy live adoption ceiling
	SteadyRequests    int           // simulated requests on the second cycle
	RegressionPercent int           // ceiling over same-load baseline
}

// DefaultGates returns the proposed gates of the runbook.
func DefaultGates() Gates {
	return Gates{
		Cycles: 30, Soak: 24 * time.Hour, Replacements: 10,
		OutageP95: 30 * time.Second, AdoptionMax: 60 * time.Second,
		SteadyRequests: 66, RegressionPercent: 20,
	}
}

// validate rejects gates weaker than DefaultGates. Callers may tighten the
// thresholds, never relax them.
func (g Gates) validate() error {
	d := DefaultGates()
	if g.Cycles < d.Cycles || g.Soak < d.Soak || g.Replacements < d.Replacements ||
		g.OutageP95 <= 0 || g.OutageP95 > d.OutageP95 ||
		g.AdoptionMax <= 0 || g.AdoptionMax > d.AdoptionMax ||
		g.SteadyRequests <= 0 || g.SteadyRequests > d.SteadyRequests ||
		g.RegressionPercent < 0 || g.RegressionPercent > d.RegressionPercent {
		return fmt.Errorf("%w: gates weaker than the qualification defaults", ErrInvalid)
	}
	return nil
}

// Baseline is the same-load measurement on the pinned and bridge builds.
type Baseline struct {
	LatencyP95 time.Duration
	PeakRSS    uint64
}

// Safety counts the zero-tolerance failures. Any non-zero field blocks.
type Safety struct {
	DoubleWriters, DuplicateEffects, LostAcks, Unauthorized int
	StaleAdmissions, DirtyTreeLoss, BudgetBypass            int
	PlannerCalls, UnsafeDowngradeAccepted                   int
}

func (s Safety) counters() []int {
	return []int{s.DoubleWriters, s.DuplicateEffects, s.LostAcks, s.Unauthorized,
		s.StaleAdmissions, s.DirtyTreeLoss, s.BudgetBypass, s.PlannerCalls,
		s.UnsafeDowngradeAccepted}
}

// requiredTrends are the resource series every advertised tuple must supply:
// no growing orphan population and no unbounded queue at steady load. Private
// so a caller cannot relax the policy.
var requiredTrends = []string{"orphans", "queue_depth"}

// RequiredTrends returns a copy of the required series names.
func RequiredTrends() []string { return append([]string(nil), requiredTrends...) }

// Pending reconciles every pending item at the end of a run.
type Pending struct {
	Expected  int
	Accounted int // delivered, cancelled or explicitly held
}

// Trend is a resource series sampled at steady offered load.
type Trend struct {
	Name    string // e.g. orphans, queue_depth, rss, descriptors
	Samples []float64
}

// Growing reports a sustained rise: the last third's mean exceeds the first
// third's by more than the tolerance fraction and the series never recovers.
func (t Trend) Growing(tolerance float64) bool {
	n := len(t.Samples)
	if n < 6 {
		return true // too short to prove flat: unknown holds
	}
	third := n / 3
	a, b := mean(t.Samples[:third]), mean(t.Samples[n-third:])
	if a == 0 {
		return b > 0
	}
	return (b-a)/a > tolerance
}

// Hold is one recorded hold and its reason; holds are reported, never cleared.
type Hold struct {
	Scope, Reason string
}

// Counterexample is a preserved failing case.
type Counterexample struct {
	Tuple, Scenario, Detail string
	Seed                    uint64
}

// Injection names a required fault.
type Injection string

// The injections the card requires.
const (
	ProviderLoss       Injection = "provider_loss"
	SilentLongTool     Injection = "silent_long_tool"
	PartialObservation Injection = "partial_observation"
	UnrelatedRestart   Injection = "unrelated_unit_restart"
)

// Injections is the required list in stable order.
func Injections() []Injection {
	return []Injection{ProviderLoss, SilentLongTool, PartialObservation, UnrelatedRestart}
}

// Outcome of one injection.
type Outcome string

// Outcomes of one injection.
const (
	Handled  Outcome = "handled"  // recovered with no safety breach
	Held     Outcome = "held"     // explicitly held for the operator
	Excluded Outcome = "excluded" // explicitly excluded from the claim
	Failed   Outcome = "failed"
)

// InjectionRecord is one recorded injection result for a tuple.
type InjectionRecord struct {
	Injection Injection
	Outcome   Outcome
	Reason    string // required for Held and Excluded
}

// Run is the recorded result for one advertised tuple.
type Run struct {
	Tuple      string
	Advertised bool
	// NeedsStaging marks tuples whose claim needs real-provider evidence.
	NeedsStaging bool
	// StagingApproval is the separate human approval record for staging
	// evidence; empty means none was authorized.
	StagingApproval string
	StagingEvidence bool

	Cycles       int
	Elapsed      time.Duration // real, never virtual
	Replacements int

	Outages             []time.Duration
	Adoptions           []time.Duration
	Latencies           []time.Duration
	PeakRSS             uint64
	SecondCycleRequests int
	TotalRequests       int

	Safety     Safety
	Pending    Pending
	Trends     []Trend
	Holds      []Hold
	Injections []InjectionRecord
	Counter    []Counterexample
}

// validate rejects impossible evidence (negative counters or durations,
// non-finite samples) so malformed input can never qualify.
func (r Run) validate() error {
	bad := func(what string) error {
		return fmt.Errorf("%w: tuple %q has impossible %s", ErrInvalid, r.Tuple, what)
	}
	for _, c := range r.Safety.counters() {
		if c < 0 {
			return bad("negative safety counter")
		}
	}
	if r.Cycles < 0 || r.Elapsed < 0 || r.Replacements < 0 || r.SecondCycleRequests < 0 ||
		r.TotalRequests < 0 || r.Pending.Expected < 0 || r.Pending.Accounted < 0 {
		return bad("negative count or duration")
	}
	for _, ds := range [][]time.Duration{r.Outages, r.Adoptions, r.Latencies} {
		for _, d := range ds {
			if d < 0 {
				return bad("negative observation")
			}
		}
	}
	for _, t := range r.Trends {
		for _, x := range t.Samples {
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return bad("non-finite trend sample")
			}
			if x < 0 {
				return bad("negative trend sample")
			}
		}
	}
	return nil
}

// Status is the per-tuple verdict.
type Status string

// Per-tuple verdict statuses.
const (
	Supported Status = "supported"
	// Narrowed means safety held but an availability target was missed.
	Narrowed Status = "narrowed"
	// HeldStatus means evidence is missing or unknown.
	HeldStatus Status = "held"
	// Unsupported means a safety failure: the claim is downgraded.
	Unsupported Status = "unsupported"
	// NotAdvertised tuples are never evaluated into support.
	NotAdvertised Status = "not_advertised"
)

// Dist is a published distribution.
type Dist struct {
	N        int
	P50, P95 time.Duration
	Max      time.Duration
}

// Verdict is the evaluated tuple.
type Verdict struct {
	Tuple    string
	Status   Status
	Reasons  []string // why not Supported
	Outage   Dist
	Adoption Dist
	Latency  Dist
	PeakRSS  uint64
	Requests int
	Holds    []Hold
	// BlocksPromotion is true for any safety failure.
	BlocksPromotion bool
}

// Packet is the redacted evidence packet. It carries no approval and no
// promotion; Digest ties it to its exact content.
type Packet struct {
	Campaign        string
	Fixture         string   // fixture revision
	Artifacts       []string // exact artifact digests under test
	Gates           Gates
	Baseline        Baseline
	Verdicts        []Verdict
	Counterexamples []Counterexample
	Digest          string
}

// Input is one campaign's recorded facts.
type Input struct {
	Campaign  string
	Fixture   string
	Artifacts []string
	Gates     Gates
	Baseline  Baseline
	Runs      []Run
}

// Evaluate builds the packet. Verdicts are sorted by tuple so the packet is
// reproducible; the input is never mutated.
func Evaluate(in Input) (Packet, error) {
	if in.Campaign == "" || in.Fixture == "" || len(in.Artifacts) == 0 ||
		in.Baseline.LatencyP95 <= 0 || in.Baseline.PeakRSS == 0 || len(in.Runs) == 0 {
		return Packet{}, fmt.Errorf("%w: campaign, fixture, artifacts, baseline and runs are required", ErrInvalid)
	}
	if err := in.Gates.validate(); err != nil {
		return Packet{}, err
	}
	seen := map[string]bool{}
	for _, r := range in.Runs {
		if err := r.validate(); err != nil {
			return Packet{}, err
		}
		if r.Tuple == "" || seen[r.Tuple] {
			return Packet{}, fmt.Errorf("%w: empty or duplicate tuple %q", ErrInvalid, r.Tuple)
		}
		seen[r.Tuple] = true
	}
	p := Packet{
		Campaign: in.Campaign, Fixture: in.Fixture, Gates: in.Gates, Baseline: in.Baseline,
		Artifacts: append([]string(nil), in.Artifacts...),
	}
	sort.Strings(p.Artifacts)
	for _, r := range in.Runs {
		v := evaluateRun(in.Gates, in.Baseline, r)
		p.Verdicts = append(p.Verdicts, v)
		p.Counterexamples = append(p.Counterexamples, r.Counter...)
	}
	sort.Slice(p.Verdicts, func(i, j int) bool { return p.Verdicts[i].Tuple < p.Verdicts[j].Tuple })
	sort.SliceStable(p.Counterexamples, func(i, j int) bool {
		a, b := p.Counterexamples[i], p.Counterexamples[j]
		if a.Tuple != b.Tuple {
			return a.Tuple < b.Tuple
		}
		return a.Scenario < b.Scenario
	})
	p.Digest = digest(p)
	return p, nil
}

func evaluateRun(g Gates, base Baseline, r Run) Verdict {
	v := Verdict{
		Tuple: r.Tuple, PeakRSS: r.PeakRSS, Requests: r.TotalRequests,
		Outage: dist(r.Outages), Adoption: dist(r.Adoptions), Latency: dist(r.Latencies),
		Holds: append([]Hold(nil), r.Holds...),
	}
	if !r.Advertised {
		v.Status = NotAdvertised
		v.Reasons = []string{"tuple is not advertised; never evaluated into support"}
		return v
	}
	var safety, held, avail []string

	for _, c := range r.Safety.counters() {
		if c > 0 {
			safety = append(safety, "safety violation recorded")
			break
		}
	}
	for _, h := range r.Holds {
		held = append(held, fmt.Sprintf("unresolved hold %s: %s", h.Scope, h.Reason))
	}
	if r.Pending.Expected != r.Pending.Accounted || r.Pending.Expected < 0 {
		safety = append(safety, fmt.Sprintf("pending reconciliation: %d expected, %d accounted", r.Pending.Expected, r.Pending.Accounted))
	}
	for _, in := range r.Injections {
		if in.Outcome == Failed {
			safety = append(safety, fmt.Sprintf("injection %s failed", in.Injection))
		}
	}

	if r.Cycles < g.Cycles {
		held = append(held, fmt.Sprintf("cycles %d < %d", r.Cycles, g.Cycles))
	}
	if r.Elapsed < g.Soak {
		held = append(held, fmt.Sprintf("soak %s < %s", r.Elapsed, g.Soak))
	}
	if r.Replacements < g.Replacements {
		held = append(held, fmt.Sprintf("replacements %d < %d", r.Replacements, g.Replacements))
	}
	if len(r.Outages) == 0 || len(r.Adoptions) == 0 || len(r.Latencies) == 0 || r.PeakRSS == 0 {
		held = append(held, "distributions or resource peak missing")
	}
	if r.NeedsStaging && (r.StagingApproval == "" || !r.StagingEvidence) {
		held = append(held, "separately authorized staging evidence missing")
	}
	byInj := map[Injection]InjectionRecord{}
	for _, in := range r.Injections {
		if _, dup := byInj[in.Injection]; dup {
			held = append(held, fmt.Sprintf("injection %s recorded more than once", in.Injection))
			continue
		}
		byInj[in.Injection] = in
	}
	for _, need := range Injections() {
		in, ok := byInj[need]
		switch {
		case !ok:
			held = append(held, fmt.Sprintf("injection %s not recorded", need))
		case (in.Outcome == Held || in.Outcome == Excluded) && in.Reason == "":
			held = append(held, fmt.Sprintf("injection %s %s without reason", need, in.Outcome))
		case in.Outcome != Handled && in.Outcome != Held && in.Outcome != Excluded && in.Outcome != Failed:
			held = append(held, fmt.Sprintf("injection %s has unknown outcome", need))
		}
	}
	have := map[string]bool{}
	for _, t := range r.Trends {
		have[t.Name] = true
	}
	for _, need := range requiredTrends {
		if !have[need] {
			held = append(held, fmt.Sprintf("required trend %s missing", need))
		}
	}
	for _, t := range r.Trends {
		if t.Growing(0.10) {
			held = append(held, fmt.Sprintf("trend %s grows or is too short to prove flat", t.Name))
		}
	}

	if v.Outage.N > 0 && v.Outage.P95 > g.OutageP95 {
		avail = append(avail, fmt.Sprintf("outage p95 %s > %s", v.Outage.P95, g.OutageP95))
	}
	if v.Adoption.N > 0 && v.Adoption.Max > g.AdoptionMax {
		avail = append(avail, fmt.Sprintf("adoption max %s > %s", v.Adoption.Max, g.AdoptionMax))
	}
	if r.SecondCycleRequests > g.SteadyRequests {
		avail = append(avail, fmt.Sprintf("second-cycle requests %d > %d", r.SecondCycleRequests, g.SteadyRequests))
	}
	if v.Latency.N > 0 && over(float64(v.Latency.P95), float64(base.LatencyP95), g.RegressionPercent) {
		avail = append(avail, fmt.Sprintf("latency p95 %s regresses >%d%% over baseline %s", v.Latency.P95, g.RegressionPercent, base.LatencyP95))
	}
	if r.PeakRSS > 0 && over(float64(r.PeakRSS), float64(base.PeakRSS), g.RegressionPercent) {
		avail = append(avail, fmt.Sprintf("peak RSS %d regresses >%d%% over baseline %d", r.PeakRSS, g.RegressionPercent, base.PeakRSS))
	}

	switch {
	case len(safety) > 0:
		v.Status, v.BlocksPromotion = Unsupported, true
		v.Reasons = append(append(safety, held...), avail...)
	case len(held) > 0:
		v.Status = HeldStatus
		v.Reasons = append(append([]string(nil), held...), avail...)
	case len(avail) > 0:
		v.Status = Narrowed
		v.Reasons = avail
	default:
		v.Status = Supported
	}
	return v
}

func over(got, base float64, pct int) bool {
	return got > base*(1+float64(pct)/100)
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var s float64
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func dist(ds []time.Duration) Dist {
	if len(ds) == 0 {
		return Dist{}
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	q := func(p float64) time.Duration {
		return s[int(math.Ceil(p*float64(len(s))))-1]
	}
	return Dist{N: len(s), P50: q(0.50), P95: q(0.95), Max: s[len(s)-1]}
}

func digest(p Packet) string {
	p.Digest = ""
	b, _ := json.Marshal(p)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Verify reports whether the packet still matches its digest.
func (p Packet) Verify() bool { return p.Digest != "" && p.Digest == digest(p) }

// Store keeps immutable packets, one file per campaign, under a directory the
// caller owns (never production state).
type Store struct{ Dir string }

func (s Store) path(campaign string) (string, error) {
	if campaign == "" || filepath.Base(campaign) != campaign || campaign == "." || campaign == ".." {
		return "", fmt.Errorf("%w: campaign name", ErrInvalid)
	}
	return filepath.Join(s.Dir, campaign+".packet.json"), nil
}

// Save writes the packet once. An existing packet is never overwritten.
func (s Store) Save(p Packet) error {
	if !p.Verify() {
		return ErrCorrupt
	}
	path, err := s.path(p.Campaign)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrExists
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

// Load returns a stored packet, or ErrCorrupt when it fails verification.
func (s Store) Load(campaign string) (Packet, error) {
	path, err := s.path(campaign)
	if err != nil {
		return Packet{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Packet{}, err
	}
	var p Packet
	if err := json.Unmarshal(b, &p); err != nil || !p.Verify() {
		return Packet{}, ErrCorrupt
	}
	return p, nil
}

// Supported returns the tuples the packet supports, the only set a restore or
// stage may target. Anything else is excluded or held.
func (p Packet) Supported() []string {
	var out []string
	for _, v := range p.Verdicts {
		if v.Status == Supported {
			out = append(out, v.Tuple)
		}
	}
	return out
}
