// Package workerquota holds the daemon-wide worker admission policy.
package workerquota

import (
	"context"
	"errors"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Role identifies which AO execution role a quota policy governs.
type Role string

const (
	// RoleWorker governs automatic worker session launches and in-flight handoffs.
	RoleWorker Role = "worker"
	// RoleReviewer governs automatic PR reviewer invocations.
	RoleReviewer Role = "reviewer"
	// RoleOrchestrator governs automatic orchestrator launches and in-flight parking.
	RoleOrchestrator Role = "orchestrator"
)

// ErrDeferred indicates that quota blocked every otherwise eligible route.
var ErrDeferred = errors.New("automatic worker deferred: all eligible providers have exhausted quota")

// ErrNoReadyRoute indicates that no configured provider could be launched.
var ErrNoReadyRoute = errors.New("no configured worker quota route is ready to launch")

// Decision is the admission result for a configured worker quota route.
type Decision string

const (
	// DecisionAllowed means the route passes all current admission checks.
	DecisionAllowed Decision = "admitted"
	// DecisionQuotaExhausted means fresh quota evidence confirms a full bucket.
	DecisionQuotaExhausted Decision = "quota_exhausted"
	// DecisionQuotaReserved means a fresh bucket is at or below its reserve floor.
	DecisionQuotaReserved Decision = "quota_reserved"
	// DecisionEvidenceUnknown means the route lacks required fresh quota evidence.
	DecisionEvidenceUnknown Decision = "quota_evidence_unavailable"
)

// DeferredError wraps ErrDeferred with role attribution and an optional
// reset-aware retry deadline computed from the exhausted quota windows.
type DeferredError struct {
	Role             Role
	Decision         Decision
	RetryAt          time.Time
	Reason           string
	RouteConstraints []Target
	Windows          map[Target][]Window
	ObservedAt       time.Time
}

func (e *DeferredError) Error() string {
	role := e.Role
	if role == "" {
		role = RoleWorker
	}
	if e.Reason != "" {
		return "automatic " + string(role) + " deferred: " + e.Reason
	}
	return "automatic " + string(role) + " deferred: all eligible providers have exhausted quota"
}

func (e *DeferredError) Unwrap() error { return ErrDeferred }

// Target describes a worker launch choice.
type Target = domain.WorkerQuotaTarget

// Window is one provider limit for the account and pool associated with a target.
type Window struct {
	// BucketID is the stable source-provided quota bucket/window identifier.
	BucketID   string
	ObservedAt time.Time
	ValidUntil time.Time
	ResetAt    time.Time
	Exhausted  bool
	// Remaining is expressed in the quota source's units. RemainingKnown
	// distinguishes an observed zero from unavailable evidence.
	Remaining      float64
	RemainingKnown bool
	// ReserveFloor is a worker-admission threshold configured for this exact
	// bucket when HasReserveFloor is true. The boolean preserves a valid zero
	// floor and keeps absent policy distinct from a zero threshold.
	ReserveFloor    float64
	HasReserveFloor bool
	// Fresh and Decision are populated on a diagnostic copy by Assess.
	Fresh    bool
	Decision Decision
}

// Assessment describes one route's current worker-admission decision and the
// per-window evidence used to reach it.
type Assessment struct {
	Decision Decision
	Windows  []Window
}

// Source returns known applicable quota windows. An absent or unreadable
// reading is unknown. Policies must never manufacture an exhausted window.
type Source interface {
	Read(context.Context, []Target) (map[Target][]Window, error)
}

// Select chooses the first target with no applicable, currently exhausted
// window. Unknown quota is eligible. A reset expires the old evidence.
func Select(targets []Target, windows map[Target][]Window, now time.Time) (Target, bool) {
	for _, target := range targets {
		exhausted := false
		for _, w := range windows[target] {
			if w.Exhausted && Fresh(w, now) {
				exhausted = true
				break
			}
		}
		if !exhausted {
			return target, true
		}
	}
	return Target{}, false
}

// Fresh reports whether a quota observation is usable now. Resets expire old
// evidence even when its normal freshness deadline is later.
func Fresh(w Window, now time.Time) bool {
	return !w.ObservedAt.IsZero() && !w.ObservedAt.After(now) && now.Before(w.ValidUntil) &&
		(w.ResetAt.IsZero() || now.Before(w.ResetAt))
}

// Assess evaluates one route for a new automated worker admission. Existing
// quota exhaustion keeps its old behavior. A configured reserve requires fresh
// remaining-quota evidence; missing evidence never proves the floor is clear.
// requireFresh preserves scheduled intake's stricter all-window freshness rule.
func Assess(windows []Window, now time.Time, requireFresh bool) Assessment {
	assessment := Assessment{Decision: DecisionAllowed, Windows: append([]Window(nil), windows...)}
	if len(windows) == 0 && requireFresh {
		assessment.Decision = DecisionEvidenceUnknown
		return assessment
	}
	var exhausted, reserved, unknown bool
	for i := range assessment.Windows {
		window := &assessment.Windows[i]
		window.Fresh = Fresh(*window, now)
		switch {
		case window.Exhausted && window.Fresh:
			window.Decision = DecisionQuotaExhausted
			exhausted = true
		case window.HasReserveFloor && (!window.Fresh || !window.RemainingKnown):
			window.Decision = DecisionEvidenceUnknown
			unknown = true
		case window.HasReserveFloor && window.Remaining <= window.ReserveFloor:
			window.Decision = DecisionQuotaReserved
			reserved = true
		case requireFresh && !window.Fresh:
			window.Decision = DecisionEvidenceUnknown
			unknown = true
		default:
			window.Decision = DecisionAllowed
		}
	}
	switch {
	case exhausted:
		assessment.Decision = DecisionQuotaExhausted
	case reserved:
		assessment.Decision = DecisionQuotaReserved
	case unknown:
		assessment.Decision = DecisionEvidenceUnknown
	}
	return assessment
}

// NextResetAt returns the earliest future reset (or validity expiry when reset
// is unknown) among currently exhausted or reserve-blocked windows for the
// given targets. It is a retry hint; a new observation still decides admission.
func NextResetAt(targets []Target, windows map[Target][]Window, now time.Time) (time.Time, bool) {
	var earliest time.Time
	for _, target := range targets {
		for _, w := range windows[target] {
			quotaBlocked := w.Exhausted || (w.HasReserveFloor && w.RemainingKnown && w.Remaining <= w.ReserveFloor)
			if !quotaBlocked || !Fresh(w, now) {
				continue
			}
			candidate := w.ResetAt
			if candidate.IsZero() || w.ValidUntil.Before(candidate) {
				candidate = w.ValidUntil
			}
			if candidate.After(now) && (earliest.IsZero() || candidate.Before(earliest)) {
				earliest = candidate
			}
		}
	}
	return earliest, !earliest.IsZero()
}

// RolePolicies holds independent opt-in quota policies for Worker, Reviewer,
// and Orchestrator. All enabled roles share the same Quotum source and native
// failure evidence.
type RolePolicies struct {
	Worker       *Policy
	Reviewer     *Policy
	Orchestrator *Policy
}

// AnyEnabled reports whether at least one role has quota failover configured.
func (r RolePolicies) AnyEnabled() bool {
	return r.Worker != nil || r.Reviewer != nil || r.Orchestrator != nil
}

// ForRole returns the policy for role, or nil when that role is not opted in.
func (r RolePolicies) ForRole(role Role) *Policy {
	switch role {
	case RoleWorker:
		return r.Worker
	case RoleReviewer:
		return r.Reviewer
	case RoleOrchestrator:
		return r.Orchestrator
	default:
		return nil
	}
}

// Policy applies one ordered configuration across projects for a single role.
type Policy struct {
	Role                 Role
	Primary              *Target
	Fallbacks            []Target
	Source               Source
	ComputerLogin        func(context.Context, domain.AgentHarness) bool
	DiscoverDefaultModel func(context.Context, domain.ProjectRecord, domain.AgentHarness) string
	// LastResort is the optional, opt-in emergency pool. Worker role only.
	LastResort *LastResort
}

// Targets preserves the first occurrence of each launch choice.
func (p *Policy) Targets(project Target) []Target {
	if p.Primary != nil {
		project = *p.Primary
	}
	targets := make([]Target, 0, len(p.Fallbacks)+1)
	seen := make(map[Target]bool, cap(targets))
	for _, target := range append([]Target{project}, p.Fallbacks...) {
		if target.Harness != "" && !seen[target] {
			seen[target] = true
			targets = append(targets, target)
		}
	}
	return targets
}

// Session is the durable recovery budget and diagnostics for one worker.
type Session struct {
	ID        domain.SessionID
	Initial   Target
	Remaining []Target
	Target    Target
	Attempt   string
	Reason    string
	FailureAt time.Time
}

// Failure is authoritative native evidence for one launch route.
type Failure struct {
	Target  Target
	At      time.Time
	ResetAt time.Time
	Scope   string // durable AO account scope; empty disables new-worker admission evidence
}

// DefaultModels resolves each omitted model at most once per decision.
func (p *Policy) DefaultModels(ctx context.Context, project domain.ProjectRecord, targets []Target) map[domain.AgentHarness]string {
	if p.DiscoverDefaultModel == nil {
		return nil
	}
	defaults := make(map[domain.AgentHarness]string)
	for _, target := range targets {
		if _, seen := defaults[target.Harness]; target.Model == "" && !seen {
			defaults[target.Harness] = p.DiscoverDefaultModel(ctx, project, target.Harness)
		}
	}
	return defaults
}

// Windows reads the optional Quotum snapshot and durable native reset evidence.
// Quotum bindings scope evidence to the computer login or an explicitly
// configured saved account; matching only the harness would mix account pools.
func (p *Policy) Windows(ctx context.Context, targets []Target, failures []Failure, now time.Time, defaults map[domain.AgentHarness]string) (map[Target][]Window, error) {
	sourceTargets := make([]Target, 0, len(targets))
	for _, target := range targets {
		if target.Account == "" && (p.ComputerLogin == nil || p.ComputerLogin(ctx, target.Harness)) {
			sourceTargets = append(sourceTargets, target)
			continue
		}
		if target.Account != "" {
			if source, ok := p.Source.(interface{ hasTargetBinding(Target) bool }); ok && source.hasTargetBinding(target) {
				sourceTargets = append(sourceTargets, target)
			}
		}
	}
	windows := make(map[Target][]Window, len(targets))
	var err error
	if p.Source != nil && len(sourceTargets) != 0 {
		snapshot, readErr := p.Source.Read(ctx, sourceTargets)
		err = readErr
		for _, target := range sourceTargets {
			windows[target] = snapshot[target]
		}
	}
	for _, target := range targets {
		if target.Account == "" && p.ComputerLogin != nil && !p.ComputerLogin(ctx, target.Harness) {
			continue
		}
		model := target.Model
		if model == "" {
			model = defaults[target.Harness]
		}
		for _, f := range failures {
			scopeMatches := (target.Account == "" && f.Scope != "" && f.Scope == "computer login") ||
				(target.Account != "" && f.Scope == target.Account)
			modelMatches := (f.Target.Model == "" && f.Target.Harness == target.Harness) ||
				(model != "" && f.Target.Model == model && f.Target.Harness == target.Harness)
			if scopeMatches && modelMatches && f.ResetAt.After(now) {
				windows[target] = append(windows[target], Window{ObservedAt: f.At, ValidUntil: f.ResetAt, ResetAt: f.ResetAt, Exhausted: true})
			}
		}
	}
	return windows, err
}
