package rehearse

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
)

var (
	// ErrPlannerDenied is returned by every path that would need the planner.
	ErrPlannerDenied = errors.New("rehearse: planner is offline")
	// ErrBusy means another component swap is still in flight.
	ErrBusy = errors.New("rehearse: another component swap is in flight")
	// ErrQuarantined means the resulting combination is not qualified.
	ErrQuarantined = errors.New("rehearse: unsupported combination is quarantined")
	// ErrHeld means the world is held and refuses further change.
	ErrHeld = errors.New("rehearse: world is held")
	// ErrNotHuman rejects a merge by anyone but a configured human.
	ErrNotHuman = errors.New("rehearse: merge requires a human approver")
	// ErrStale rejects a release minted from superseded evidence.
	ErrStale = errors.New("rehearse: release evidence is stale")
	// ErrNotEligible rejects a release for an issue the roots do not release.
	ErrNotEligible = errors.New("rehearse: issue is not eligible")
)

// Fault injects a deliberately bad swap so drift detection can be proven.
type Fault func(w *World)

// Evidence is what a release is minted from.
type Evidence struct {
	Root  int
	Hash  string
	Epoch int64
	Issue int
}

// World is the mutable rehearsal state. It is safe for concurrent use.
type World struct {
	mu       sync.Mutex
	fx       Fixture
	releases Combo
	sessions map[string]*Session
	merged   map[int]bool
	assigned map[int]bool
	approved map[int]string
	epoch    map[int]int64
	feedback map[string]int
	pending  map[string]bool
	inflight Component
	held     string
	plannerN int
	phase    Phase
}

// NewWorld builds a world whose active session is in phase.
func NewWorld(fx Fixture, phase Phase) *World {
	w := &World{fx: fx, releases: Combo{}, sessions: map[string]*Session{},
		merged: map[int]bool{}, assigned: map[int]bool{}, approved: map[int]string{},
		epoch: map[int]int64{}, feedback: map[string]int{}, pending: map[string]bool{}, phase: phase}
	for k, v := range fx.Current {
		w.releases[k] = v
	}
	for _, r := range fx.Roots {
		w.approved[r.Number] = r.ApprovedHash
	}
	add := func(s Session) {
		c := s
		c.Grants = append([]string(nil), s.Grants...)
		w.sessions[s.ID] = &c
		w.assigned[s.Issue] = true
	}
	add(fx.Active)
	for _, s := range fx.Others {
		add(s)
	}
	if phase == PendingInput {
		w.sessions[fx.Active.ID].Pending = "ask-1"
		w.pending["ask-1"] = true
	}
	return w
}

// Planner is the planner entry point. It is always denied and counted; the
// rehearsal must never need it.
func (w *World) Planner(op string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.plannerN++
	return fmt.Errorf("%w: %s", ErrPlannerDenied, op)
}

// PlannerAttempts is how many times anything reached for the planner.
func (w *World) PlannerAttempts() int { w.mu.Lock(); defer w.mu.Unlock(); return w.plannerN }

// Held returns the hold reason, or "".
func (w *World) Held() string { w.mu.Lock(); defer w.mu.Unlock(); return w.held }

// Releases returns a copy of the running release per component.
func (w *World) Releases() Combo {
	w.mu.Lock()
	defer w.mu.Unlock()
	return cloneCombo(w.releases)
}

func cloneCombo(c Combo) Combo {
	o := Combo{}
	for k, v := range c {
		o[k] = v
	}
	return o
}

// Eligible lists the issues each root releases right now, from owner-approved
// manifests only. A root that is invalid, unapproved or edited after approval
// releases nothing, and a prerequisite is satisfied only by a human merge.
func (w *World) Eligible() []int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.eligible()
}

func (w *World) eligible() []int {
	var out []int
	for _, r := range w.eligibleByRoot() {
		out = append(out, r...)
	}
	sort.Ints(out)
	return out
}

// eligibleByRoot keeps each eligible issue attached to the root that releases
// it, so evidence can be checked against the root that authorized it.
func (w *World) eligibleByRoot() map[int][]int {
	byRoot := map[int][]int{}
	for _, r := range w.fx.Roots {
		var out []int
		m, err := dagmanifest.Extract(r.Body, r.Number)
		if err != nil || m.Hash() != w.approved[r.Number] {
			continue
		}
		for _, n := range m.Members() {
			if w.assigned[n] || w.merged[n] {
				continue
			}
			ok := true
			for _, d := range m.Nodes[n] {
				if !w.merged[d] {
					ok = false
				}
			}
			if ok {
				out = append(out, n)
			}
		}
		byRoot[r.Number] = out
	}
	return byRoot
}

// Evidence mints release evidence for issue from the current approved root.
func (w *World) Evidence(issue int) (Evidence, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.evidence(issue)
}

func (w *World) evidence(issue int) (Evidence, error) {
	for _, r := range w.fx.Roots {
		m, err := dagmanifest.Extract(r.Body, r.Number)
		if err != nil {
			continue
		}
		if _, ok := m.Nodes[issue]; ok {
			return Evidence{r.Number, m.Hash(), w.epoch[r.Number], issue}, nil
		}
	}
	return Evidence{}, ErrNotEligible
}

// Assign releases issue using ev. It is refused when ev is stale or the issue
// is not currently eligible, so a swap can never resurrect an old release.
func (w *World) Assign(ev Evidence) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.held != "" {
		return ErrHeld
	}
	if ev.Hash != w.approved[ev.Root] || ev.Epoch != w.epoch[ev.Root] {
		return ErrStale
	}
	for _, n := range w.eligibleByRoot()[ev.Root] {
		if n == ev.Issue {
			w.assigned[n] = true
			return nil
		}
	}
	return ErrNotEligible
}

// EditRoot changes a root's body without owner approval. It supersedes all
// earlier evidence for the root and releases nothing until re-approved.
func (w *World) EditRoot(root int, body string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := range w.fx.Roots {
		if w.fx.Roots[i].Number == root {
			w.fx.Roots[i].Body = body
		}
	}
	w.epoch[root]++
}

// HumanMerge records a merge. Only a configured human may merge; the worker
// and the planner never can.
func (w *World) HumanMerge(issue int, approver string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ok := false
	for _, h := range w.fx.Humans {
		ok = ok || h == approver
	}
	if !ok {
		return ErrNotHuman
	}
	w.merged[issue] = true
	for _, r := range w.fx.Roots {
		w.epoch[r.Number]++ // new completion evidence supersedes older reads
	}
	return nil
}

// Feedback delivers review/CI feedback to a session at most once per key.
// A redelivery after a swap is dropped and reported false.
func (w *World) Feedback(session, key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	k := session + "/" + key
	w.feedback[k]++
	return w.feedback[k] == 1
}

// FeedbackCount is how many times key actually reached session. Dropped
// duplicates are not counted.
func (w *World) FeedbackCount(session, key string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.feedback[session+"/"+key] > 0 {
		return 1
	}
	return 0
}

// Snapshot is the exact state a swap must preserve.
type Snapshot struct {
	Sessions map[string]Session `json:"sessions"`
	Merged   []int              `json:"merged"`
	Assigned []int              `json:"assigned"`
	Epochs   map[int]int64      `json:"epochs"`
	Pending  []string           `json:"pending"`
	Feedback map[string]int     `json:"feedback"`
}

// Snapshot captures identity, dirty edits, grants and pending work.
func (w *World) Snapshot() Snapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.snapshot()
}

func (w *World) snapshot() Snapshot {
	s := Snapshot{Sessions: map[string]Session{}, Epochs: map[int]int64{}, Feedback: map[string]int{}}
	for id, v := range w.sessions {
		c := *v
		c.Grants = append([]string(nil), v.Grants...)
		sort.Strings(c.Grants)
		s.Sessions[id] = c
	}
	for k := range w.merged {
		s.Merged = append(s.Merged, k)
	}
	for k := range w.assigned {
		s.Assigned = append(s.Assigned, k)
	}
	for k := range w.pending {
		s.Pending = append(s.Pending, k)
	}
	for k, v := range w.epoch {
		s.Epochs[k] = v
	}
	for k, v := range w.feedback {
		s.Feedback[k] = v
	}
	sort.Ints(s.Merged)
	sort.Ints(s.Assigned)
	sort.Strings(s.Pending)
	return s
}

// Digest is the snapshot's content hash.
func (s Snapshot) Digest() string {
	b, _ := json.Marshal(s)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Diff names the first differing facts, or nil when equal.
func (s Snapshot) Diff(o Snapshot) []string {
	var d []string
	for id, a := range s.Sessions {
		b, ok := o.Sessions[id]
		switch {
		case !ok:
			d = append(d, "session "+id+" lost")
		case a.Identity != b.Identity:
			d = append(d, "identity of "+id)
		case a.Dirty != b.Dirty:
			d = append(d, "dirty edits of "+id)
		case fmt.Sprint(a.Grants) != fmt.Sprint(b.Grants):
			d = append(d, "grants of "+id)
		case a.Pending != b.Pending:
			d = append(d, "pending work of "+id)
		}
	}
	for id := range o.Sessions {
		if _, ok := s.Sessions[id]; !ok {
			d = append(d, "session "+id+" appeared")
		}
	}
	if s.Digest() != o.Digest() && len(d) == 0 {
		d = append(d, "world state")
	}
	return d
}

// Swap replaces one component with release, compares exact state before and
// after, and holds the world on any drift or unsupported combination. Only one
// swap may be in flight. fault, if set, runs mid-swap to prove detection.
func (w *World) Swap(c Component, release string, fault Fault) error {
	w.mu.Lock()
	if w.held != "" {
		w.mu.Unlock()
		return ErrHeld
	}
	if w.inflight != "" {
		w.mu.Unlock()
		return ErrBusy
	}
	next := cloneCombo(w.releases)
	next[c] = release
	if !w.supported(next) {
		w.mu.Unlock()
		return fmt.Errorf("%w: %v", ErrQuarantined, next)
	}
	w.inflight = c
	before := w.snapshot()
	w.mu.Unlock()
	if fault != nil {
		fault(w)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.inflight = ""
	w.releases = next
	if d := before.Diff(w.snapshot()); len(d) > 0 {
		w.held = fmt.Sprintf("drift after %s swap: %v", c, d)
		return fmt.Errorf("%w: %s", ErrHeld, w.held)
	}
	return nil
}

func (w *World) supported(c Combo) bool {
	for _, s := range w.fx.Supported {
		if fmt.Sprint(s) == fmt.Sprint(c) {
			return true
		}
	}
	return false
}

// Revert returns c to the release it ran before the update (the fixture's
// current release). It follows the same one-at-a-time and drift rules.
func (w *World) Revert(c Component) error { return w.Swap(c, w.fx.Current[c], nil) }

// Mutate runs fn under the lock; fault injectors use it to corrupt state.
func (w *World) Mutate(fn func(sessions map[string]*Session, pending map[string]bool, feedback map[string]int)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fn(w.sessions, w.pending, w.feedback)
}
