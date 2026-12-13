// Package capacity is the daemon-wide admission gate for resident agent
// processes. It bounds how many worker and reviewer processes AO keeps alive
// at once (globally and per project) and optionally refuses new launches while
// the host is short of available memory.
//
// The gate never stops, suspends or kills anything. A refused launch is simply
// not started; callers leave the work queued (tracker intake) or retry on their
// next sweep (auto-review). Live sessions that are idle or waiting on CI still
// hold a slot: AO has no proven-safe way to release their processes yet.
package capacity

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Role is the kind of resident process a slot is held for.
type Role string

const (
	// RoleWorker is a resident worker session.
	RoleWorker Role = "worker"
	// RoleReviewer is a resident reviewer process or controller.
	RoleReviewer Role = "reviewer"
)

// Scope names the limit that refused a request.
type Scope string

const (
	// ScopeGlobal is the daemon-wide per-role cap.
	ScopeGlobal Scope = "global"
	// ScopeProject is the per-project worker cap.
	ScopeProject Scope = "project"
	// ScopeMemory is the host available-memory guard.
	ScopeMemory Scope = "memory"
)

// ErrFull is wrapped by every *FullError so callers can test with errors.Is.
var ErrFull = errors.New("capacity: no free slot")

// Limits configures the gate. A zero cap means unlimited for that scope, and a
// zero MemoryPauseBytes disables the memory guard. The zero Limits value admits
// everything, so an unconfigured daemon behaves as before this gate existed.
type Limits struct {
	// Workers and Reviewers cap resident processes across every project.
	Workers   int
	Reviewers int
	// ProjectWorkers is the default per-project worker cap; ProjectOverrides
	// replaces it for named projects (0 in the map means unlimited there).
	ProjectWorkers   int
	ProjectOverrides map[string]int
	// MemoryPauseBytes stops new launches when host-available memory falls
	// below it. Launches resume only once available memory reaches
	// MemoryResumeBytes (defaulting to 125% of the pause level), so a host
	// hovering at the threshold does not flap.
	MemoryPauseBytes  uint64
	MemoryResumeBytes uint64
}

// Enabled reports whether any limit is configured.
func (l Limits) Enabled() bool {
	return l.Workers > 0 || l.Reviewers > 0 || l.ProjectWorkers > 0 || len(l.ProjectOverrides) > 0 || l.MemoryPauseBytes > 0
}

func (l Limits) resumeBytes() uint64 {
	if l.MemoryResumeBytes > l.MemoryPauseBytes {
		return l.MemoryResumeBytes
	}
	return l.MemoryPauseBytes + l.MemoryPauseBytes/4
}

// ProjectCap returns the worker cap for a project (0 = unlimited).
func (l Limits) ProjectCap(project string) int {
	if v, ok := l.ProjectOverrides[project]; ok {
		return v
	}
	return l.ProjectWorkers
}

// Usage is how many resident processes currently exist. Workers counts every
// live worker session, including idle and CI-waiting ones.
type Usage struct {
	Workers        int
	Reviewers      int
	ProjectWorkers map[string]int
}

// UsageSource reads durable resident-process counts. It must not include
// launches that are still being admitted; the gate adds those itself.
type UsageSource func(ctx context.Context) (Usage, error)

// MemorySource reports host-available memory. ok=false means unknown.
type MemorySource func() (availableBytes uint64, ok bool)

// Request asks for one slot.
type Request struct {
	Role      Role
	ProjectID string
	// Key labels the request in diagnostics (for example an issue id).
	Key string
	// Automatic marks unattended launches (tracker intake, auto-review).
	Automatic bool
	// Override lets an explicit operator action exceed the caps. It is logged
	// in the snapshot and never set by automatic paths.
	Override bool
}

// FullError explains a refusal.
type FullError struct {
	Role      Role
	Scope     Scope
	ProjectID string
	Limit     int
	Used      int
	// Memory fields are set for ScopeMemory.
	AvailableBytes uint64
	ResumeBytes    uint64
	Reason         string
}

func (e *FullError) Error() string { return "capacity: " + e.Reason }
func (e *FullError) Unwrap() error { return ErrFull }

// Gate admits launches. It is safe for concurrent use.
type Gate struct {
	mu        sync.Mutex
	limits    Limits
	usage     UsageSource
	memory    MemorySource
	clock     func() time.Time
	pending   map[uint64]Request
	nextID    uint64
	memPaused bool
	deferred  map[string]Deferred
	overrides int
}

// Deferred is one launch the gate refused, kept for queue diagnostics until
// it is admitted or cleared.
type Deferred struct {
	Role      Role
	ProjectID string
	Key       string
	Scope     Scope
	Reason    string
	Since     time.Time
	LastSeen  time.Time
}

// New builds a gate. usage may be nil only when no count limit is set.
func New(limits Limits, usage UsageSource, memory MemorySource) *Gate {
	return &Gate{
		limits: limits, usage: usage, memory: memory, clock: time.Now,
		pending: map[uint64]Request{}, deferred: map[string]Deferred{},
	}
}

// SetClock overrides the time source (tests).
func (g *Gate) SetClock(clock func() time.Time) { g.clock = clock }

// Reservation is one admitted slot, held until Release. Release is idempotent.
type Reservation struct {
	gate *Gate
	id   uint64
	once sync.Once
}

// Release returns the slot. Call it once the launched process is visible to the
// usage source (or the launch failed); until then the reservation keeps the
// slot counted so concurrent launches cannot overshoot.
func (r *Reservation) Release() {
	if r == nil || r.gate == nil {
		return
	}
	r.once.Do(func() {
		r.gate.mu.Lock()
		delete(r.gate.pending, r.id)
		r.gate.mu.Unlock()
	})
}

// Reserve admits one launch or returns a *FullError. With no limits configured
// it always succeeds without reading usage. A usage-read failure is returned
// as an ordinary error (the caller must treat the launch as not admitted).
func (g *Gate) Reserve(ctx context.Context, req Request) (*Reservation, error) {
	if g == nil || !g.limits.Enabled() {
		return nil, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	if err := g.check(ctx, req); err != nil {
		var full *FullError
		if errors.As(err, &full) {
			g.noteDeferredLocked(req, full)
		}
		return nil, err
	}
	delete(g.deferred, deferKey(req))
	g.nextID++
	id := g.nextID
	g.pending[id] = req
	if req.Override {
		g.overrides++
	}
	return &Reservation{gate: g, id: id}, nil
}

// CheckMemory applies the host-memory admission guard without reserving a
// resident-process slot. Use it only when a launch replaces an existing
// process and therefore does not increase resident usage.
func (g *Gate) CheckMemory(req Request) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if req.Override {
		delete(g.deferred, deferKey(req))
		return nil
	}
	if full := g.memoryCheckLocked(req); full != nil {
		g.noteDeferredLocked(req, full)
		return full
	}
	delete(g.deferred, deferKey(req))
	return nil
}

func (g *Gate) check(ctx context.Context, req Request) error {
	// Memory guard first: it is the cheapest and applies to every role.
	if mem := g.memoryCheckLocked(req); mem != nil && !req.Override {
		return mem
	}
	roleLimit := g.limits.Workers
	if req.Role == RoleReviewer {
		roleLimit = g.limits.Reviewers
	}
	projectLimit := 0
	if req.Role == RoleWorker {
		projectLimit = g.limits.ProjectCap(req.ProjectID)
	}
	if roleLimit == 0 && projectLimit == 0 {
		return nil
	}
	if g.usage == nil {
		return fmt.Errorf("capacity: usage source not configured")
	}
	u, err := g.usage(ctx)
	if err != nil {
		return fmt.Errorf("capacity: read resident usage: %w", err)
	}
	used, projectUsed := u.Workers, u.ProjectWorkers[req.ProjectID]
	if req.Role == RoleReviewer {
		used = u.Reviewers
	}
	for _, p := range g.pending {
		if p.Role != req.Role {
			continue
		}
		used++
		if req.Role == RoleWorker && p.ProjectID == req.ProjectID {
			projectUsed++
		}
	}
	if req.Override {
		return nil
	}
	if roleLimit > 0 && used >= roleLimit {
		return &FullError{Role: req.Role, Scope: ScopeGlobal, Limit: roleLimit, Used: used,
			Reason: fmt.Sprintf("global %s limit reached (%d of %d resident)", req.Role, used, roleLimit)}
	}
	if projectLimit > 0 && projectUsed >= projectLimit {
		return &FullError{Role: req.Role, Scope: ScopeProject, ProjectID: req.ProjectID, Limit: projectLimit, Used: projectUsed,
			Reason: fmt.Sprintf("project %s worker limit reached (%d of %d resident)", req.ProjectID, projectUsed, projectLimit)}
	}
	return nil
}

// memoryCheckLocked applies the pause/resume hysteresis. Unknown memory never
// blocks and never changes the latched state.
func (g *Gate) memoryCheckLocked(req Request) *FullError {
	if g.limits.MemoryPauseBytes == 0 || g.memory == nil {
		return nil
	}
	avail, ok := g.memory()
	if !ok {
		return nil
	}
	resume := g.limits.resumeBytes()
	switch {
	case avail < g.limits.MemoryPauseBytes:
		g.memPaused = true
	case avail >= resume:
		g.memPaused = false
	}
	if !g.memPaused {
		return nil
	}
	return &FullError{Role: req.Role, Scope: ScopeMemory, AvailableBytes: avail, ResumeBytes: resume,
		Reason: fmt.Sprintf("host available memory %d MiB is below the admission threshold; launches resume at %d MiB",
			avail>>20, resume>>20)}
}

func deferKey(r Request) string { return string(r.Role) + "|" + r.ProjectID + "|" + r.Key }

func (g *Gate) noteDeferredLocked(req Request, full *FullError) {
	if req.Key == "" {
		return
	}
	now := g.clock()
	k := deferKey(req)
	d, ok := g.deferred[k]
	if !ok {
		d = Deferred{Role: req.Role, ProjectID: req.ProjectID, Key: req.Key, Since: now}
	}
	d.Scope, d.Reason, d.LastSeen = full.Scope, full.Reason, now
	g.deferred[k] = d
}

// Forget drops a deferred entry whose work went away (issue closed, session
// created by another path). Admission also clears its own entry.
func (g *Gate) Forget(role Role, projectID, key string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	delete(g.deferred, deferKey(Request{Role: role, ProjectID: projectID, Key: key}))
	g.mu.Unlock()
}

// Snapshot is the operational view of the gate.
type Snapshot struct {
	Limits        Limits
	Usage         Usage
	UsageErr      string
	Pending       int
	MemoryPaused  bool
	Overrides     int
	Queue         []Deferred // oldest first, deterministic
	MemoryKnown   bool
	AvailableByte uint64
}

// Snapshot reports current usage, in-flight reservations and the refused queue.
func (g *Gate) Snapshot(ctx context.Context) Snapshot {
	if g == nil {
		return Snapshot{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s := Snapshot{Limits: g.limits, Pending: len(g.pending), MemoryPaused: g.memPaused, Overrides: g.overrides}
	if g.usage != nil {
		u, err := g.usage(ctx)
		if err != nil {
			s.UsageErr = err.Error()
		}
		s.Usage = u
	}
	if g.memory != nil {
		s.AvailableByte, s.MemoryKnown = g.memory()
	}
	for _, d := range g.deferred {
		s.Queue = append(s.Queue, d)
	}
	sort.Slice(s.Queue, func(i, j int) bool {
		a, b := s.Queue[i], s.Queue[j]
		if !a.Since.Equal(b.Since) {
			return a.Since.Before(b.Since)
		}
		if a.Role != b.Role {
			return a.Role < b.Role
		}
		if a.ProjectID != b.ProjectID {
			return a.ProjectID < b.ProjectID
		}
		return a.Key < b.Key
	})
	return s
}
