package verifyexec

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/execevents"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/switchexec"
)

// Config configures a verifier.
type Config struct {
	Root     string // switch root, absolute; the same root the switch executor used
	Identity string // this verifier's name; never an approver
	Approver ed25519.PublicKey
	Units    switchexec.Units
	Probe    Probe
	Barriers Barriers
	Compat   Compat
	Now      func() time.Time
	// MaxReceiptAge bounds how old a healthy receipt may be at resume.
	MaxReceiptAge time.Duration
	// Hook is called before and after every journal record as "before:<event>"
	// and "after:<event>"; a non-nil error simulates a crash there.
	Hook func(point string) error
}

// Verifier joins evidence, rolls back compatibly and resumes once.
type Verifier struct{ c Config }

// New returns a verifier. It does nothing until called.
func New(c Config) (*Verifier, error) {
	if !filepath.IsAbs(c.Root) || filepath.Clean(c.Root) != c.Root || c.Identity == "" || c.Units == nil ||
		c.Probe == nil || c.Barriers == nil || c.Compat == nil {
		return nil, fmt.Errorf("%w: verifier configuration", ErrInvalid)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.MaxReceiptAge <= 0 {
		c.MaxReceiptAge = 5 * time.Minute
	}
	return &Verifier{c: c}, nil
}

func (v *Verifier) dir() string { return filepath.Join(v.c.Root, "verify") }
func (v *Verifier) journalPath(id string) string {
	return filepath.Join(v.dir(), id+".journal")
}
func (v *Verifier) link() string            { return filepath.Join(v.c.Root, "current") }
func (v *Verifier) release(r string) string { return filepath.Join(v.c.Root, "releases", r) }

func (v *Verifier) check(in Input) error {
	if err := in.Plan.Validate(); err != nil {
		return err
	}
	if in.Plan.Root != v.c.Root {
		return fmt.Errorf("%w: plan is for another root", ErrInvalid)
	}
	if in.Profile != ModeEmbedded && in.Profile != ModeIsolated {
		return fmt.Errorf("%w: poller profile", ErrInvalid)
	}
	return nil
}

func (v *Verifier) crash(point string) error {
	if v.c.Hook != nil {
		if err := v.c.Hook(point); err != nil {
			return fmt.Errorf("%w at %s: %w", ErrCrashed, point, err)
		}
	}
	return nil
}

func (v *Verifier) record(j *journal, event string, f map[string]string) error {
	if err := v.crash("before:" + event); err != nil {
		return err
	}
	if err := j.append(event, f); err != nil {
		return err
	}
	return v.crash("after:" + event)
}

func (v *Verifier) selected() (string, error) {
	t, err := os.Readlink(v.link())
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel("releases", t)
	if err != nil || rel == "." || strings.ContainsAny(rel, `/\`) || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("selector target %q is not a release", t)
	}
	return rel, nil
}

// Status is read-only and takes no lock, so it works while the daemon is down
// and while another verifier acts. Anything it cannot read is a hold.
func (v *Verifier) Status(ctx context.Context, in Input) (Status, error) {
	if err := v.check(in); err != nil {
		return Status{}, err
	}
	j, jerr := openJournal(v.journalPath(in.Plan.ID))
	return v.status(ctx, in, j, jerr), nil
}

type collector struct {
	holds []Hold
	facts []string
}

func (c *collector) hold(code, detail, recovery string) {
	c.holds = append(c.holds, Hold{Code: code, Detail: detail, Recovery: recovery})
}

func (v *Verifier) status(ctx context.Context, in Input, j *journal, jerr error) Status {
	p := in.Plan
	c := &collector{}
	st := Status{PlanID: p.ID, Phase: phaseSwitched, Target: p.Selector.ToRelease, AdmissionHeld: true}
	if jerr != nil {
		// The old reader cannot honor the active plan record: block, never guess.
		c.hold(HoldPlanUnreadable, jerr.Error(), recoverOperator)
		j = &journal{}
	}
	if j.has(evRollbackDone) {
		// The target survives a later resume: it is judged against the release
		// the rollback restored.
		st.Target = p.Selector.FromRelease
	}
	switch {
	case j.has(evResumed):
		st.Phase = phaseResumed
	case j.has(evResumeBegin):
		st.Phase = phaseResuming
	case j.has(evRollbackDone):
		st.Phase = phaseRolledBack
	case j.has(evRollbackBeg):
		st.Phase = phaseRollingBack
		c.hold(HoldRollbackPartial, "a rollback began and has no completion record", recoverOperator)
	}
	target := st.Target
	sel, err := v.selected()
	st.Selected = sel
	if err != nil || sel != target {
		c.hold(HoldSelector, fmt.Sprintf("selector names %q, evidence expects %q", sel, target), recoverOperator)
	}
	wantDigest := func(u switchexec.Unit) string {
		if target == p.Selector.FromRelease {
			return u.FromDigest
		}
		return u.ToDigest
	}
	// Process inventory.
	for _, u := range p.Units {
		r, err := v.c.Units.Running(ctx, u.Name)
		if err != nil || r.Digest != wantDigest(u) {
			c.hold(HoldUnits, "unit "+u.Name+" is not running the expected digest", recoverRollback)
		}
		c.facts = append(c.facts, "unit:"+u.Name+"="+r.Digest+"/"+r.BirthID)
	}
	hs, err := v.c.Units.Hosts(ctx)
	got := map[string]string{}
	for _, h := range hs {
		got[h.BirthID] = h.Scope
	}
	if err != nil || !sameMap(got, in.HostBirths) {
		c.hold(HoldHosts, "host birth IDs differ from the preserved inventory", recoverOperator)
	}
	c.facts = append(c.facts, "hosts:"+encode(got))
	// Version evidence: the endpoint, not just liveness.
	// The expected digest is the selected release's own executable, which the
	// controller unit must also be planned to run; unit order is irrelevant.
	want, derr := fileDigest(filepath.Join(v.release(target), "ao"))
	ctl, nctl := "", 0
	for _, u := range p.Units {
		if u.Kind == switchexec.KindController {
			ctl, nctl = wantDigest(u), nctl+1
		}
	}
	if derr != nil || nctl != 1 || ctl != want {
		c.hold(HoldReleaseEvidence, "the controller unit's planned digest does not match the selected release", recoverOperator)
		want = ""
	}
	if ep, err := v.c.Probe.Endpoint(ctx); err != nil || !ep.Live || !ep.Ready || want == "" || ep.Digest != want {
		c.hold(HoldEndpoint, "endpoint is not live and ready on the expected digest", recoverRollback)
	}
	// Store and migration.
	store, serr := v.c.Probe.Store(ctx)
	switch {
	case serr != nil || !store.Integrity:
		c.hold(HoldStore, "store integrity is not proven", recoverOperator)
	case store.Migration == MigrationFailed:
		c.hold(HoldMigration, "the store migration failed", recoverRollback)
	case store.Migration != MigrationComplete:
		c.hold(HoldMigration, "the store migration state is unknown", recoverOperator)
	}
	c.facts = append(c.facts, fmt.Sprintf("store:%d/%s/%d", store.Schema, store.Migration, store.NewerWrites))
	// Grants.
	if g, err := v.c.Probe.Grants(ctx); err != nil || !g.Revalidated || len(g.Denied) > 0 {
		c.hold(HoldGrants, "worker grants were denied or not revalidated", recoverForward)
	}
	// Adoption is separate from a healthy endpoint.
	if a, err := v.c.Probe.Adoption(ctx); err != nil || !a.HostsMatched || !a.HeartbeatAdvanced ||
		!a.BacklogRecovered || a.PendingInteractions > 0 {
		c.hold(HoldAdoption, "adoption has not completed: hosts, heartbeat, backlog or pending interactions", recoverRollback)
	}
	// Poller qualification for the selected profile only.
	if d := v.pollerHold(ctx, in.Profile); d != "" {
		c.hold(HoldPoller, d, recoverForward)
	}
	// Telemetry readiness joins as evidence; unknown or stale holds.
	if d := v.telemetryHold(ctx); d != "" {
		c.hold(HoldTelemetry, d, recoverOperator)
	}
	// Pending commands and rollback compatibility.
	pend, perr := v.c.Probe.Pending(ctx)
	if perr != nil {
		c.hold(HoldPending, "pending commands cannot be read", recoverOperator)
	}
	st.Rollback = v.assess(in, jerr, store, serr, pend, perr)
	// Barrier.
	v.barrierHolds(c, in, j)
	// Release evidence: both releases must still be plain retained directories.
	for _, r := range []string{p.Selector.FromRelease, p.Selector.ToRelease} {
		if fi, err := os.Lstat(v.release(r)); err != nil || !fi.IsDir() {
			c.hold(HoldReleaseEvidence, "release "+r+" is not a retained plain directory", recoverOperator)
		}
	}
	// Recovery reasons reflect whether the rollback they point to is possible.
	for i := range c.holds {
		if c.holds[i].Recovery == recoverRollback && (!st.Rollback.Compatible || st.Phase == phaseRolledBack) {
			c.holds[i].Recovery = recoverForwardOnly
		}
	}
	sort.SliceStable(c.holds, func(a, b int) bool { return c.holds[a].Code < c.holds[b].Code })
	st.Holds = c.holds
	st.Healthy = len(c.holds) == 0
	sort.Strings(c.facts)
	sum := sha256.Sum256([]byte(p.Digest() + "\x00" + target + "\x00" + strings.Join(c.facts, "\x00")))
	st.Evidence = hex.EncodeToString(sum[:])
	st.AdmissionHeld = st.Phase != phaseResumed || !st.Healthy
	if b, err := v.c.Barriers.Barrier(p.Barrier.PlanID); err == nil && b.PlanID == p.Barrier.PlanID && !b.State.Active() &&
		(st.Phase == phaseResumed || st.Phase == phaseResuming) {
		st.AdmissionHeld = false
	}
	return st
}

func (v *Verifier) pollerHold(ctx context.Context, profile string) string {
	ps, err := v.c.Probe.Poller(ctx)
	switch {
	case err != nil:
		return "poller state is unknown"
	case ps.Mode != profile:
		return "poller runs " + ps.Mode + ", the selected profile is " + profile
	case !ps.FreshRead:
		return "no fresh provider read after the switch"
	}
	switch profile {
	case ModeIsolated:
		// Separate-process activation needs a positive result and a healthy source.
		if ps.IsolationResult != IsolationPositive || !ps.IsolatedHealthy {
			return "isolation is not positive and healthy"
		}
	default:
		// A negative or positive isolation result both qualify the embedded
		// profile, provided the embedded fallback is verified. Unknown holds.
		if ps.IsolationResult != IsolationNegative && ps.IsolationResult != IsolationPositive {
			return "isolation result is unknown"
		}
		if !ps.EmbeddedVerified {
			return "embedded fallback is not verified"
		}
	}
	return ""
}

func (v *Verifier) telemetryHold(ctx context.Context) string {
	rs, as, err := v.c.Probe.Telemetry(ctx)
	if err != nil {
		return "readiness is unknown"
	}
	var bad []string
	need := map[execevents.Scope]bool{execevents.ScopeWrite: true, execevents.ScopeAdopt: true, execevents.ScopeObserve: true}
	for _, r := range rs {
		if need[r.Scope] {
			delete(need, r.Scope)
			if r.State == execevents.StateStale || r.State == execevents.StateUnknown {
				bad = append(bad, string(r.Scope)+" "+string(r.State))
			}
		}
	}
	for s := range need {
		bad = append(bad, string(s)+" unreported")
	}
	for _, a := range as {
		if a.Immediate || a.Code == execevents.AlertVersionMismatch {
			bad = append(bad, a.Code)
		}
	}
	sort.Strings(bad)
	return strings.Join(bad, ", ")
}

func (v *Verifier) barrierHolds(c *collector, in Input, j *journal) {
	p := in.Plan
	b, err := v.c.Barriers.Barrier(p.Barrier.PlanID)
	switch {
	case err != nil:
		c.hold(HoldBarrier, "barrier state is unknown", recoverOperator)
	case b.PlanID != p.Barrier.PlanID || b.Epoch != p.Barrier.Epoch || b.Scope != p.Scope:
		c.hold(HoldBarrier, "barrier does not match the plan's identity, epoch or scope", recoverOperator)
	case !b.State.Active() && !j.has(evResumeBegin) && !j.has(evResumed):
		c.hold(HoldBarrierReleased, "the barrier was released without this verifier's resume", recoverOperator)
	case b.State.Active() && (b.State != drainbarrier.StateQuiescent || len(drainbarrier.Check(b, nil).Missing) != 0):
		// Draining and every unknown state hold: only a verified quiescent barrier
		// with every admission source acknowledged proves nothing can admit.
		c.hold(HoldBarrier, "barrier is not verified quiescent with every source acknowledged", recoverOperator)
	}
}

// assess decides whether reverting to the previous release can honor everything
// the store and pending commands now hold. Anything unprovable is incompatible.
func (v *Verifier) assess(in Input, jerr error, store StoreState, serr error, pend []PendingCommand, perr error) Assessment {
	p := in.Plan
	var why []string
	if jerr != nil {
		why = append(why, "the active plan journal cannot be read")
	}
	if serr != nil || perr != nil {
		why = append(why, "store or pending commands cannot be read")
	} else if !store.Integrity {
		why = append(why, "store integrity is not proven")
	}
	d, err := fileDigest(filepath.Join(v.release(p.Selector.FromRelease), "ao"))
	// The retained release must match exactly one controller unit's planned
	// previous digest, the same unit status judges the endpoint by.
	nctl, known := 0, false
	for _, u := range p.Units {
		if u.Kind == switchexec.KindController {
			nctl++
			known = err == nil && d == u.FromDigest
		}
	}
	if nctl != 1 || !known {
		why = append(why, "the retained previous release does not match the planned controller digest")
	}
	r, err := v.c.Compat.Reader(p.Selector.FromRelease)
	if err != nil {
		why = append(why, "previous release reader capabilities are unknown")
	} else {
		if serr == nil && store.Schema > r.SchemaMax {
			why = append(why, fmt.Sprintf("store schema %d is newer than the previous reader's %d", store.Schema, r.SchemaMax))
		}
		for _, pc := range pend {
			if pc.EffectVersion > r.EffectMax {
				why = append(why, fmt.Sprintf("pending command %s has effect version %d the previous release cannot honor", pc.ID, pc.EffectVersion))
			}
		}
		// An unset or negative format proves nothing about what the reader can parse.
		if in.PlanFormat < 1 || in.PlanFormat > r.PlanFormatMax {
			why = append(why, "the previous release is not proven able to read the active plan format")
		}
	}
	return Assessment{Compatible: len(why) == 0, Reasons: why}
}

// Receipt is a scoped healthy verification result bound to one plan and epoch.
type Receipt struct {
	PlanDigest string
	Epoch      int64
	Target     string
	Evidence   string
	At         time.Time
}

// Verify evaluates status under the lock and journals the outcome: a healthy
// receipt, or the holds with their recovery reasons. A hold is never cleared by
// anything but a later healthy verification.
func (v *Verifier) Verify(ctx context.Context, in Input) (Status, Receipt, error) {
	if err := v.check(in); err != nil {
		return Status{}, Receipt{}, err
	}
	if err := os.MkdirAll(v.dir(), 0o700); err != nil {
		return Status{}, Receipt{}, err
	}
	unlock, err := acquire(filepath.Join(v.dir(), "lock"))
	if err != nil {
		return Status{}, Receipt{}, err
	}
	defer unlock()
	j, jerr := openJournal(v.journalPath(in.Plan.ID))
	st := v.status(ctx, in, j, jerr)
	if jerr != nil {
		return st, Receipt{}, jerr
	}
	if !st.Healthy {
		codes := make([]string, 0, len(st.Holds))
		for _, h := range st.Holds {
			codes = append(codes, h.Code+":"+h.Recovery)
		}
		return st, Receipt{}, v.record(j, evHeld, map[string]string{"holds": strings.Join(codes, ","), "phase": st.Phase})
	}
	now := v.c.Now()
	rc := Receipt{PlanDigest: in.Plan.Digest(), Epoch: in.Plan.Barrier.Epoch, Target: st.Target, Evidence: st.Evidence, At: now}
	err = v.record(j, evVerified, map[string]string{"plan": rc.PlanDigest, "epoch": strconv.FormatInt(rc.Epoch, 10),
		"target": rc.Target, "evidence": rc.Evidence, "at": strconv.FormatInt(now.UnixNano(), 10)})
	return st, rc, err
}

// freshReceipt finds the latest verification record, which must be healthy,
// for this plan, epoch and target, and recent.
func (v *Verifier) freshReceipt(j *journal, in Input, target string) error {
	for i := len(j.recs) - 1; i >= 0; i-- {
		r := j.recs[i]
		switch r.Event {
		case evHeld:
			return fmt.Errorf("%w: the latest verification was held", ErrNoReceipt)
		case evVerified:
			at, err := strconv.ParseInt(r.Fields["at"], 10, 64)
			if err != nil || r.Fields["plan"] != in.Plan.Digest() ||
				r.Fields["epoch"] != strconv.FormatInt(in.Plan.Barrier.Epoch, 10) || r.Fields["target"] != target {
				return fmt.Errorf("%w: receipt is for another plan, epoch or release", ErrNoReceipt)
			}
			if age := v.c.Now().Sub(time.Unix(0, at)); age < 0 || age > v.c.MaxReceiptAge {
				return fmt.Errorf("%w: receipt is stale", ErrNoReceipt)
			}
			return nil
		}
	}
	return ErrNoReceipt
}

func holdCodes(hs []Hold) string {
	c := make([]string, len(hs))
	for i, h := range hs {
		c[i] = h.Code
	}
	return strings.Join(c, ",")
}

func sameMap(a, b map[string]string) bool { return encode(a) == encode(b) }

func encode(m map[string]string) string {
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
