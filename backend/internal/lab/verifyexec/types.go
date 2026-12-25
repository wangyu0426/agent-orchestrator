package verifyexec

import (
	"context"
	"errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/execevents"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/switchexec"
)

var (
	// ErrInvalid rejects a malformed request or configuration.
	ErrInvalid = errors.New("verifyexec: invalid request")
	// ErrBusy means another verifier holds the lock.
	ErrBusy = errors.New("verifyexec: another verifier holds the lock")
	// ErrNotAuthorized means the authorization is missing, forged, self-issued,
	// for another plan or for another action.
	ErrNotAuthorized = errors.New("verifyexec: action is not authorized")
	// ErrAuthExpired means the authorization's validity window has passed.
	ErrAuthExpired = errors.New("verifyexec: authorization expired")
	// ErrNonceUsed means the authorization was already consumed.
	ErrNonceUsed = errors.New("verifyexec: authorization already used")
	// ErrHeld means at least one hold is open; admission stays held.
	ErrHeld = errors.New("verifyexec: holds are open")
	// ErrNoReceipt means there is no fresh healthy receipt for this plan.
	ErrNoReceipt = errors.New("verifyexec: no fresh healthy receipt")
	// ErrRollbackBlocked means the previous release cannot honor the current
	// state. Nothing was changed and the holds remain.
	ErrRollbackBlocked = errors.New("verifyexec: rollback is not compatible")
	// ErrRollbackUsed means a rollback was already begun for this plan. It never
	// resumes; a new owner decision is required.
	ErrRollbackUsed = errors.New("verifyexec: rollback already begun for this plan")
	// ErrCrashed is returned by an injected crash.
	ErrCrashed = errors.New("verifyexec: crashed")
)

// Endpoint is what the daemon's health and ready routes report.
type Endpoint struct {
	Live   bool
	Ready  bool
	Digest string // digest of the running controller executable
}

// Migration states.
const (
	MigrationComplete = "complete"
	MigrationFailed   = "failed"
)

// StoreState is the store's integrity and migration evidence.
type StoreState struct {
	Integrity bool
	Schema    int
	Migration string
	// NewerWrites counts accepted writes made since the switch. Rollback never
	// rewinds them.
	NewerWrites int64
}

// GrantState is the result of revalidating worker grants.
type GrantState struct {
	Revalidated bool
	Denied      []string
}

// AdoptionState is the controller's adoption of surviving hosts.
type AdoptionState struct {
	HostsMatched        bool
	HeartbeatAdvanced   bool
	BacklogRecovered    bool
	PendingInteractions int // unresolved after adoption
}

// Poller modes and isolation results.
const (
	ModeEmbedded = "embedded"
	ModeIsolated = "isolated"

	IsolationPositive = "positive"
	IsolationNegative = "negative"
	IsolationUnknown  = "unknown"
)

// PollerState is the current observation path (card POLL, #197).
type PollerState struct {
	Mode             string
	IsolationResult  string
	EmbeddedVerified bool // the embedded path answers and was compared fresh
	IsolatedHealthy  bool // an isolated source is attached and healthy
	FreshRead        bool // a fresh provider read succeeded after the switch
}

// PendingCommand is one durable command intent not yet settled.
type PendingCommand struct {
	ID            string
	EffectVersion int
}

// Probe reads current evidence. It is strictly read-only. An error from any
// method is an unknown, which holds.
type Probe interface {
	Endpoint(ctx context.Context) (Endpoint, error)
	Store(ctx context.Context) (StoreState, error)
	Grants(ctx context.Context) (GrantState, error)
	Adoption(ctx context.Context) (AdoptionState, error)
	Poller(ctx context.Context) (PollerState, error)
	Telemetry(ctx context.Context) ([]execevents.Readiness, []execevents.Alert, error)
	Pending(ctx context.Context) ([]PendingCommand, error)
}

// Barriers reads and compare-and-clears the plan's drain barrier.
type Barriers interface {
	Barrier(planID string) (drainbarrier.Barrier, error)
	// Pin holds the barrier at epoch against any clear or cancel, by any actor,
	// until the returned release is called. It fails unless the barrier is still
	// this plan's quiescent one. A real implementation is a store transaction or
	// lease; a process crash must drop it (the barrier then simply stays held).
	Pin(ctx context.Context, planID string, epoch int64) (release func(), err error)
	// CompareAndClear clears the barrier only if it is still the one named by
	// planID at epoch and was verified quiescent. Clearing twice converges.
	CompareAndClear(ctx context.Context, planID string, epoch int64) error
}

// Reader describes what a release can read and honor.
type Reader struct {
	SchemaMax     int
	EffectMax     int // highest pending-effect version it can resume
	PlanFormatMax int
}

// Compat reports a retained release's reader capabilities from the pinned
// release set.
type Compat interface {
	Reader(release string) (Reader, error)
}

// Input names the plan under verification and the facts it is judged against.
type Input struct {
	Plan switchexec.Plan
	// Profile is the selected poller deployment profile, ModeEmbedded or
	// ModeIsolated. Qualification is against this profile only.
	Profile string
	// HostBirths is the host birth-ID to scope inventory the switch preserved
	// (switchexec.Result.HostBirths).
	HostBirths map[string]string
	// PlanFormat is the format version of the active plan.
	PlanFormat int
}

// Hold codes.
const (
	HoldPlanUnreadable  = "plan_unreadable"
	HoldSelector        = "selector_mismatch"
	HoldRollbackPartial = "rollback_incomplete"
	HoldUnits           = "unit_digest_mismatch"
	HoldHosts           = "host_inventory_changed"
	HoldEndpoint        = "endpoint_not_ready"
	HoldAdoption        = "adoption_stalled"
	HoldStore           = "store_unhealthy"
	HoldMigration       = "migration_failed"
	HoldGrants          = "grants_not_revalidated"
	HoldPoller          = "poller_not_qualified"
	HoldTelemetry       = "telemetry_not_ready"
	HoldPending         = "pending_unknown"
	HoldBarrier         = "barrier_unverified"
	HoldBarrierReleased = "barrier_released_externally"
	HoldReleaseEvidence = "release_evidence_missing"
	recoverRollback     = "rollback_compatible"
	recoverForwardOnly  = "forward_repair_only"
	recoverForward      = "forward_repair"
	recoverOperator     = "operator_inspect"
	phaseSwitched       = "switched"
	phaseRolledBack     = "rolled_back"
	phaseRollingBack    = "rolling_back"
	phaseResuming       = "resuming"
	phaseResumed        = "resumed"
)

// Recovery reasons a hold may carry.
const (
	RecoverRollback    = recoverRollback
	RecoverForwardOnly = recoverForwardOnly
	RecoverForward     = recoverForward
	RecoverOperator    = recoverOperator
)

// Hold is one reason admission stays held, with the recovery it points to.
type Hold struct {
	Code     string
	Detail   string
	Recovery string
}

// Assessment is whether a compatible rollback is possible right now.
type Assessment struct {
	Compatible bool
	Reasons    []string // why not
}

// Status is the joined, read-only view.
type Status struct {
	PlanID string
	Phase  string
	// Target is the release the evidence is judged against.
	Target        string
	Selected      string
	Healthy       bool
	AdmissionHeld bool
	Holds         []Hold
	Rollback      Assessment
	Evidence      string // digest of the facts judged, for the receipt
}
