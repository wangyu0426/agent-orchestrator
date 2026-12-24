package crashcampaign

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
)

// Schedule is one deterministic fault schedule.
type Schedule struct {
	ID       string `json:"id"`
	Seed     uint64 `json:"seed"`
	Boundary string `json:"boundary"` // "<op>_<phase>"
	Effects  int    `json:"effects"`
	Hit      int    `json:"hit"`
	// Contender replays an old generation after recovery (a delayed frame from
	// a second owner).
	Contender bool `json:"contender,omitempty"`
	// RecoverTwice repeats recovery (duplicate restart events).
	RecoverTwice bool `json:"recoverTwice,omitempty"`
	// Opaque makes the provider unable to say what it received.
	Opaque bool `json:"opaque,omitempty"`
	// Deny is "quota" or "credential": the provider refuses every send.
	Deny string `json:"deny,omitempty"`
	// SyncFail fails the Hit-th journal sync instead of crashing. Such
	// schedules are auxiliary and never count toward a boundary.
	SyncFail bool `json:"syncFail,omitempty"`
}

// Boundaries lists every "<op>_<phase>" pair of the matrix.
func Boundaries() []string {
	out := make([]string, 0, 2*len(Ops))
	for _, op := range Ops {
		out = append(out, op+"_"+Before, op+"_"+After)
	}
	return out
}

// maxHits is how many times an op occurs in one failure-free run.
func maxHits(op string, n int) int {
	switch op {
	case "tx":
		return 2 + 2*n // lease, barrier, then intent+send_begin per effect
	case "send", "ack":
		return n
	case "sync":
		return 3 + 2*n // the fewest worker journal appends on any path (denied, barrier held)
	default:
		return 1
	}
}

func splitBoundary(b string) (op, phase string) {
	for _, o := range Ops {
		for _, p := range []string{Before, After} {
			if b == o+"_"+p {
				return o, p
			}
		}
	}
	return "", ""
}

// Schedules derives n schedules for one boundary from a seed. The same inputs
// always produce the same schedules.
func Schedules(seed uint64, boundary string, n int) []Schedule {
	h := fnv.New64a()
	_, _ = h.Write([]byte(boundary))
	rng := rand.New(rand.NewPCG(seed, h.Sum64())) //nolint:gosec // deterministic fault schedules, not security
	op, _ := splitBoundary(boundary)
	out := make([]Schedule, 0, n)
	for i := 0; i < n; i++ {
		eff := 1 + rng.IntN(3)
		s := Schedule{
			Seed: seed, Boundary: boundary, Effects: eff,
			Hit:          1 + rng.IntN(maxHits(op, eff)),
			Contender:    rng.IntN(3) == 0,
			RecoverTwice: rng.IntN(4) == 0,
			Opaque:       rng.IntN(6) == 0,
		}
		// A denied send never reaches send or ack, so those boundaries run
		// without denial and every schedule really crashes where it says.
		switch rng.IntN(10) {
		case 0:
			s.Deny = "quota"
		case 1:
			s.Deny = "credential"
		}
		if op == "send" || op == "ack" {
			s.Deny = ""
		}
		s.ID = fmt.Sprintf("%s-%d-%03d", boundary, seed, i)
		out = append(out, s)
	}
	return out
}

// SyncFailSchedules derives auxiliary schedules that fail the Nth journal sync
// instead of crashing. They are reported separately from boundary counts.
func SyncFailSchedules(seed uint64, n int) []Schedule {
	rng := rand.New(rand.NewPCG(seed, 0x53796e63)) //nolint:gosec // deterministic fault schedules, not security
	out := make([]Schedule, 0, n)
	for i := 0; i < n; i++ {
		eff := 1 + rng.IntN(3)
		out = append(out, Schedule{
			ID: fmt.Sprintf("syncfail-%d-%03d", seed, i), Seed: seed, Boundary: "sync_before",
			Effects: eff, Hit: 1 + rng.IntN(maxHits("sync", eff)), SyncFail: true,
			Contender: rng.IntN(3) == 0,
		})
	}
	return out
}

// Config is one campaign.
type Config struct {
	// Exe re-executes this binary as a child; it must call MaybeRunChild first.
	Exe  string
	Work string // scratch parent; each schedule gets a fresh directory
	Seed uint64
	// PerBoundary is the number of schedules per boundary.
	PerBoundary int
	// Defects are seeded bugs; only qualification of the checker sets them.
	Defects Defects
	// RetainDir receives minimized failures. Empty drops them.
	RetainDir string
}

// Failure is a retained, minimized breach.
type Failure struct {
	Schedule Schedule `json:"schedule"`
	Original string   `json:"original"`
	Defects  Defects  `json:"defects"`
	Breaches []Breach `json:"breaches"`
	Ledger   []Record `json:"ledger"`
	File     string   `json:"-"`
}

// Report is a campaign result.
type Report struct {
	Seed     uint64
	PerBound map[string]int
	Crashed  int // schedules whose worker actually died at the boundary
	// Unreached counts boundary schedules whose worker finished without
	// crashing; they are not counted toward PerBound.
	Unreached int
	// SyncFailCases counts auxiliary failed-sync schedules.
	SyncFailCases int
	Total         int
	Failures      []Failure
	Blocked       bool // promotion is blocked
	BlockedBy     []string
}

// Meets reports whether every boundary ran at least min schedules.
func (r Report) Meets(atLeast int) bool {
	if len(r.PerBound) != len(Boundaries()) {
		return false
	}
	for _, n := range r.PerBound {
		if n < atLeast {
			return false
		}
	}
	return true
}

// Run executes the whole matrix.
func Run(c Config) (Report, error) {
	if c.Exe == "" || c.Work == "" {
		return Report{}, errors.New("crashcampaign: Exe and Work are required")
	}
	rep := Report{Seed: c.Seed, PerBound: map[string]int{}}
	type result struct {
		total, crashed, unreached int
		failures                  []Failure
		err                       error
	}
	bounds := Boundaries()
	results := make([]result, len(bounds))
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(2, runtime.GOMAXPROCS(0)))
	for i, b := range bounds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := &results[i]
			for _, s := range Schedules(c.Seed, b, c.PerBoundary) {
				breaches, crashed, err := RunSchedule(c, s)
				if err != nil {
					r.err = err
					return
				}
				if crashed {
					r.total++
					r.crashed++
				} else {
					r.unreached++
				}
				if len(breaches) == 0 {
					continue
				}
				f, err := retain(c, s)
				if err != nil {
					r.err = err
					return
				}
				r.failures = append(r.failures, f)
			}
		}()
	}
	wg.Wait()
	for i, r := range results {
		if r.err != nil {
			return rep, r.err
		}
		rep.PerBound[bounds[i]] = r.total
		rep.Total += r.total
		rep.Crashed += r.crashed
		rep.Unreached += r.unreached
		rep.Failures = append(rep.Failures, r.failures...)
	}
	for _, s := range SyncFailSchedules(c.Seed, c.PerBoundary/4+1) {
		breaches, _, err := RunSchedule(c, s)
		if err != nil {
			return rep, err
		}
		rep.SyncFailCases++
		if len(breaches) > 0 {
			f, err := retain(c, s)
			if err != nil {
				return rep, err
			}
			rep.Failures = append(rep.Failures, f)
		}
	}
	if len(rep.Failures) > 0 {
		rep.Blocked = true
		for _, f := range rep.Failures {
			for _, b := range f.Breaches {
				rep.BlockedBy = append(rep.BlockedBy, b.Code)
			}
		}
		sort.Strings(rep.BlockedBy)
	}
	return rep, nil
}

func effects(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("e%d", i+1)
	}
	return out
}

func child(c Config, spec Spec) (int, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(c.Exe) //nolint:forbidigo // lab child must be a plain re-exec of the test binary
	cmd.Env = append(os.Environ(), ChildEnv+"="+string(raw))
	err = cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return ExitOK, nil
	case errors.As(err, &ee):
		return ee.ExitCode(), nil
	default:
		return 0, err
	}
}

// RunSchedule runs one schedule in a fresh disposable image and returns its
// breaches and whether the worker died at the boundary. The image is removed.
func RunSchedule(c Config, s Schedule) (breaches []Breach, crashed bool, err error) {
	dir, err := os.MkdirTemp(c.Work, "img-")
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	return runIn(c, s, dir)
}

func runIn(c Config, s Schedule, dir string) ([]Breach, bool, error) {
	op, phase := splitBoundary(s.Boundary)
	if op == "" {
		return nil, false, fmt.Errorf("crashcampaign: unknown boundary %q", s.Boundary)
	}
	spec := Spec{Dir: dir, Role: "worker", Effects: effects(s.Effects), Deny: s.Deny, Defects: c.Defects}
	if s.SyncFail {
		spec.SyncFailHit = s.Hit
	} else {
		spec.CrashOp, spec.CrashPhase, spec.CrashHit = op, phase, s.Hit
	}
	code, err := child(c, spec)
	if err != nil {
		return nil, false, err
	}
	if code != ExitOK && code != ExitCrash && code != ExitFail {
		return nil, false, fmt.Errorf("crashcampaign: worker exited %d", code)
	}
	img := Image{Dir: dir}
	// The contender is the worker's own generation: a real earlier owner. A
	// worker that died before taking a lease has no generation to replay.
	staleGen := 0
	if recs, err := img.Read(); err == nil {
		for _, r := range recs {
			if r.Kind == KLease && r.Owner == "worker" {
				staleGen = r.Gen
			}
		}
	}
	for i := 0; i < 1+b2i(s.RecoverTwice); i++ {
		if err := Recover(img, c.Defects, s.Opaque); err != nil {
			return []Breach{{BLedgerCorrupt, "recovery: " + err.Error()}}, code == ExitCrash, nil //nolint:nilerr // a failed recovery is the finding, not an error of the runner
		}
	}
	if s.Contender {
		stale := Spec{Dir: dir, Role: "stale", Effects: effects(s.Effects), StaleGen: staleGen, Defects: c.Defects}
		if code, err := child(c, stale); err != nil {
			return nil, false, err
		} else if code != ExitOK && code != ExitFenced {
			return nil, false, fmt.Errorf("crashcampaign: stale owner exited %d", code)
		}
	}
	return Check(img), code == ExitCrash, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Minimize greedily shrinks a breaching schedule while it still breaches.
func Minimize(c Config, s Schedule) (Schedule, error) {
	breaches := func(t Schedule) (bool, error) {
		dir, err := os.MkdirTemp(c.Work, "min-")
		if err != nil {
			return false, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		b, _, err := runIn(c, t, dir)
		return len(b) > 0, err
	}
	try := func(cur *Schedule, mutate func(*Schedule)) error {
		t := *cur
		mutate(&t)
		if t == *cur {
			return nil
		}
		ok, err := breaches(t)
		if err != nil {
			return err
		}
		if ok {
			*cur = t
		}
		return nil
	}
	cur := s
	for _, m := range []func(*Schedule){
		func(t *Schedule) { t.Contender = false },
		func(t *Schedule) { t.RecoverTwice = false },
		func(t *Schedule) { t.Opaque = false },
		func(t *Schedule) { t.Deny = "" },
		func(t *Schedule) { t.SyncFail = false },
		func(t *Schedule) { t.Hit = 1 },
		func(t *Schedule) { t.Effects = 1 },
	} {
		if err := try(&cur, m); err != nil {
			return s, err
		}
	}
	for cur.Hit > 1 { // lower the hit one at a time
		before := cur
		if err := try(&cur, func(t *Schedule) { t.Hit-- }); err != nil {
			return s, err
		}
		if cur == before {
			break
		}
	}
	return cur, nil
}

func retain(c Config, s Schedule) (Failure, error) {
	smallest, err := Minimize(c, s)
	if err != nil {
		return Failure{}, err
	}
	dir, err := os.MkdirTemp(c.Work, "keep-")
	if err != nil {
		return Failure{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	b, _, err := runIn(c, smallest, dir)
	if err != nil {
		return Failure{}, err
	}
	led, _ := Image{Dir: dir}.Read()
	f := Failure{Schedule: smallest, Original: s.ID, Defects: c.Defects, Breaches: b, Ledger: led}
	if c.RetainDir == "" {
		return f, nil
	}
	if err := os.MkdirAll(c.RetainDir, 0o700); err != nil {
		return f, err
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return f, err
	}
	sum := sha256.Sum256(raw)
	f.File = filepath.Join(c.RetainDir, "failure-"+hex.EncodeToString(sum[:6])+".json")
	return f, os.WriteFile(f.File, raw, 0o600)
}

// Replay re-runs a retained failure and reports whether it still breaches.
func Replay(c Config, path string) (bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var f Failure
	if err := json.Unmarshal(raw, &f); err != nil {
		return false, err
	}
	c.Defects = f.Defects
	b, _, err := RunSchedule(c, f.Schedule)
	return len(b) > 0, err
}
