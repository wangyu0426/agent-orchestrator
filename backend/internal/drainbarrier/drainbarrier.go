// Package drainbarrier defines the contract of the durable, scoped admission
// barrier used before a planned daemon replacement. A barrier is committed
// before quiescence is checked. It covers one scope, holds every admission
// source (ordinary and scheduled intake, manual launch, resolver assignment,
// automations, reviews, retries, handoffs, quota wake, interface transitions
// and destructive cleanup), and is cleared only against its own plan and the
// owner request recorded with it.
//
// It ships inactive. The admission checkpoints are wired (see
// daemon/drain_admission_wiring.go and the session manager), but nothing in
// the daemon activates the bridge: there is no activation entry. Until the
// bridge is explicitly activated at a known-safe point no admission path
// consults a barrier. It never stops,
// switches, signals or kills anything. Existing computation, observation,
// receipts and cancellation continue under a barrier; only new creation, retry
// and transfer are held. Unknown barrier state holds. Idle alone is not
// quiescence: every admission source must acknowledge the barrier and every
// in-scope item must be settled or in a documented adoptable state.
//
//ao:lifecycle dormant
package drainbarrier

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Source is one path that can create, retry or transfer work.
type Source string

// Sources. Every one must acknowledge a barrier before it is quiescent.
const (
	SourceIntakeScheduled    Source = "intake_scheduled"
	SourceIntakeOrdinary     Source = "intake_ordinary"
	SourceManualLaunch       Source = "manual_launch"
	SourceResolverAssign     Source = "resolver_assignment"
	SourceAutomation         Source = "automation"
	SourceReview             Source = "review"
	SourceRetry              Source = "retry"
	SourceHandoff            Source = "handoff"
	SourceQuotaWake          Source = "quota_wake"
	SourceInterface          Source = "interface_transition"
	SourceDestructiveCleanup Source = "destructive_cleanup"
)

// Sources lists every admission source.
var Sources = []Source{
	SourceIntakeScheduled, SourceIntakeOrdinary, SourceManualLaunch, SourceResolverAssign,
	SourceAutomation, SourceReview, SourceRetry, SourceHandoff, SourceQuotaWake,
	SourceInterface, SourceDestructiveCleanup,
}

// Valid reports whether s is a known source.
func (s Source) Valid() bool {
	for _, o := range Sources {
		if o == s {
			return true
		}
	}
	return false
}

// State of a barrier.
type State string

// States. Any other value is unknown and holds.
const (
	StateDraining  State = "draining"
	StateQuiescent State = "quiescent"
	StateCleared   State = "cleared"
	StateCancelled State = "cancelled"
)

// Active reports whether the barrier still holds admissions. An unknown state
// holds.
func (s State) Active() bool {
	switch s {
	case StateCleared, StateCancelled:
		return false
	}
	return true
}

// ScopeAll covers every project.
const ScopeAll = "*"

// ProjectScope is the scope of one project.
func ProjectScope(projectID string) string { return "project:" + projectID }

// ScopeForProject is the admission scope of a project id. An empty id is an
// unknown scope, returned as "", which every barrier holds; ProjectScope("")
// would yield a malformed "project:" that a project-level barrier misses.
func ScopeForProject(projectID string) string {
	if strings.TrimSpace(projectID) == "" {
		return ""
	}
	return ProjectScope(projectID)
}

// Covers reports whether a barrier scope holds an admission scope. An admission
// scope that is empty or malformed is covered by every barrier: unknown holds.
func Covers(barrier, admission string) bool {
	if barrier == ScopeAll || admission == "" || !strings.HasPrefix(admission, "project:") || admission == "project:" {
		return true
	}
	return barrier == admission
}

// ValidScope checks a barrier scope.
func ValidScope(s string) bool {
	return s == ScopeAll || (strings.HasPrefix(s, "project:") && len(s) > len("project:"))
}

var (
	// ErrInvalid rejects a malformed plan, scope, source or request.
	ErrInvalid = errors.New("drainbarrier: invalid request")
	// ErrBridgeInactive means the bridge has not been activated, so no barrier
	// can be committed.
	ErrBridgeInactive = errors.New("drainbarrier: bridge is not active")
	// ErrSourcesUngated means activation did not declare every admission
	// source as gated by the barrier and reporting its inventory.
	ErrSourcesUngated = errors.New("drainbarrier: not every admission source is gated")
	// ErrHeld means a barrier holds this admission. The caller commits nothing.
	ErrHeld = errors.New("drainbarrier: admission held by a barrier")
	// ErrPlanExists means the plan already has a barrier with different terms.
	ErrPlanExists = errors.New("drainbarrier: plan already committed with different terms")
	// ErrUnknownPlan means no barrier exists for the plan.
	ErrUnknownPlan = errors.New("drainbarrier: unknown plan")
	// ErrOwnerMismatch means the owner request does not match the one recorded
	// with the plan.
	ErrOwnerMismatch = errors.New("drainbarrier: owner request does not match the plan")
	// ErrNotQuiescent means the barrier cannot be cleared before quiescence is
	// verified.
	ErrNotQuiescent = errors.New("drainbarrier: barrier is not verified quiescent")
	// ErrReleased means the barrier was already cleared or cancelled.
	ErrReleased = errors.New("drainbarrier: barrier is already released")
)

// Plan is the request that commits a barrier.
type Plan struct {
	PlanID string
	Scope  string
	// OwnerRequest is the owner's authorizing request. Only its digest is kept.
	OwnerRequest string
	Reason       string
}

// Validate checks the plan.
func (p Plan) Validate() error {
	switch {
	case strings.TrimSpace(p.PlanID) == "", strings.TrimSpace(p.OwnerRequest) == "":
		return fmt.Errorf("%w: plan id and owner request are required", ErrInvalid)
	case !ValidScope(p.Scope):
		return fmt.Errorf("%w: scope %q", ErrInvalid, p.Scope)
	}
	return nil
}

// OwnerDigest is the stored form of an owner request.
func OwnerDigest(request string) string {
	sum := sha256.Sum256([]byte("drain-owner-v1\x00" + request))
	return hex.EncodeToString(sum[:])
}

// MatchOwner compares a presented owner request with the stored digest.
func MatchOwner(stored, request string) bool {
	return strings.TrimSpace(request) != "" &&
		subtle.ConstantTimeCompare([]byte(stored), []byte(OwnerDigest(request))) == 1
}

// Barrier is a stored barrier.
type Barrier struct {
	PlanID string
	Scope  string
	Epoch  int64
	State  State
	Reason string
	Acks   []Source
}

// ItemState classifies an in-scope item of work.
type ItemState string

// Item states.
const (
	// ItemSettled has no outstanding effect.
	ItemSettled ItemState = "settled"
	// ItemAdoptable is in a documented state a successor adopts, for example a
	// frozen launch held for manual repair.
	ItemAdoptable ItemState = "adoptable"
	// ItemInflight may still produce an effect.
	ItemInflight ItemState = "inflight"
)

// Item is one unit of in-scope work.
type Item struct {
	Kind  string
	ID    string
	Scope string
	State ItemState
}

// Verdict is the result of a quiescence check.
type Verdict struct {
	Quiescent bool
	// Missing lists sources that have not acknowledged the barrier.
	Missing []Source
	// Blockers lists in-scope items that may still produce an effect, and any
	// item in an unknown state.
	Blockers []Item
}

// Check decides quiescence. A barrier that is not active, or whose state is
// unknown, is never quiescent. Out-of-scope items are ignored, so unrelated
// scopes never block. An item in an unknown state blocks.
func Check(b Barrier, items []Item) Verdict {
	var v Verdict
	if !b.State.Active() {
		v.Blockers = append(v.Blockers, Item{Kind: "barrier", ID: b.PlanID, State: ItemInflight})
		return v
	}
	acked := map[Source]bool{}
	for _, s := range b.Acks {
		acked[s] = true
	}
	for _, s := range Sources {
		if !acked[s] {
			v.Missing = append(v.Missing, s)
		}
	}
	for _, it := range items {
		if !Covers(b.Scope, it.Scope) {
			continue
		}
		switch it.State {
		case ItemSettled, ItemAdoptable:
		default:
			v.Blockers = append(v.Blockers, it)
		}
	}
	sort.Slice(v.Blockers, func(i, j int) bool {
		if v.Blockers[i].Kind != v.Blockers[j].Kind {
			return v.Blockers[i].Kind < v.Blockers[j].Kind
		}
		return v.Blockers[i].ID < v.Blockers[j].ID
	})
	known := b.State == StateDraining || b.State == StateQuiescent
	if !known {
		v.Blockers = append(v.Blockers, Item{Kind: "barrier", ID: b.PlanID, State: ItemInflight})
	}
	v.Quiescent = known && len(v.Missing) == 0 && len(v.Blockers) == 0
	return v
}

// CheckGated verifies that declared names every admission source. The bridge
// may be activated only when each source checks the barrier before admitting
// and contributes its in-flight work to the inventory.
func CheckGated(declared []Source) error {
	have := map[Source]bool{}
	for _, s := range declared {
		have[s] = true
	}
	var missing []string
	for _, s := range Sources {
		if !have[s] {
			missing = append(missing, string(s))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s", ErrSourcesUngated, strings.Join(missing, ", "))
	}
	return nil
}
