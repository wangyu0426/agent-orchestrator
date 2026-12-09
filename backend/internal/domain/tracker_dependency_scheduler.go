package domain

import "time"

// TrackerDependencySchedulerHealth summarizes whether the dependency release
// scheduler is making progress for one project. It is independent of the
// daemon's HTTP liveness and readiness probes.
type TrackerDependencySchedulerHealth string

const (
	// TrackerDependencySchedulerHealthy means cycles complete and READY work is released.
	TrackerDependencySchedulerHealthy TrackerDependencySchedulerHealth = "healthy"
	// TrackerDependencySchedulerDegraded means the scheduler is progressing with
	// isolated failures, backoff, or a shrinking budget margin.
	TrackerDependencySchedulerDegraded TrackerDependencySchedulerHealth = "degraded"
	// TrackerDependencySchedulerFailing means observation fails, cycles are
	// overdue, or READY work is not being released.
	TrackerDependencySchedulerFailing TrackerDependencySchedulerHealth = "failing"
)

// TrackerDependencySchedulerReasonCode identifies why health is not healthy.
type TrackerDependencySchedulerReasonCode string

const (
	// TrackerDependencySchedulerObservationFailed means the last observation phase failed closed.
	TrackerDependencySchedulerObservationFailed TrackerDependencySchedulerReasonCode = "observation_failed"
	// TrackerDependencySchedulerCycleOverdue means no cycle completed within the expected cadence.
	TrackerDependencySchedulerCycleOverdue TrackerDependencySchedulerReasonCode = "cycle_overdue"
	// TrackerDependencySchedulerReleaseStalled means READY work exists but consecutive
	// cycles attempted releases and none succeeded.
	TrackerDependencySchedulerReleaseStalled TrackerDependencySchedulerReasonCode = "release_stalled"
	// TrackerDependencySchedulerReleaseFailures means the last cycle's release attempts all failed.
	TrackerDependencySchedulerReleaseFailures TrackerDependencySchedulerReasonCode = "release_failures"
	// TrackerDependencySchedulerCandidateBackoff means a READY issue's last release
	// attempt failed; it is retried with exponential backoff.
	TrackerDependencySchedulerCandidateBackoff TrackerDependencySchedulerReasonCode = "candidate_backoff"
	// TrackerDependencySchedulerRootSuppressed means a root's releases are paused after a root-scoped failure.
	TrackerDependencySchedulerRootSuppressed TrackerDependencySchedulerReasonCode = "root_suppressed"
	// TrackerDependencySchedulerRateLimited means GitHub rate-limited the scheduler.
	TrackerDependencySchedulerRateLimited TrackerDependencySchedulerReasonCode = "provider_rate_limited"
	// TrackerDependencySchedulerReadyWaiting means a READY issue has waited several cycles.
	TrackerDependencySchedulerReadyWaiting TrackerDependencySchedulerReasonCode = "ready_waiting"
	// TrackerDependencySchedulerObservationNearBudget means observation used most of its budget.
	TrackerDependencySchedulerObservationNearBudget TrackerDependencySchedulerReasonCode = "observation_near_budget"
	// TrackerDependencySchedulerSnapshotIncomplete means the last cycle released
	// work for unfenced roots but published no snapshot because a configured
	// root overlaps a fenced graph publication; graph freshness is stale.
	TrackerDependencySchedulerSnapshotIncomplete TrackerDependencySchedulerReasonCode = "snapshot_incomplete"
	// TrackerDependencySchedulerManifestInvalid means a configured root's
	// ao-dag manifest is missing or invalid. That root publishes and releases
	// nothing; healthy roots continue.
	TrackerDependencySchedulerManifestInvalid TrackerDependencySchedulerReasonCode = "manifest_invalid"
	// TrackerDependencySchedulerChangeFeedFailed means the change feed failed; freshness
	// falls back to rolling rechecks and release revalidation.
	TrackerDependencySchedulerChangeFeedFailed TrackerDependencySchedulerReasonCode = "change_feed_failed"
)

// TrackerDependencySchedulerReason is one health finding.
type TrackerDependencySchedulerReason struct {
	Code    TrackerDependencySchedulerReasonCode `json:"code" enum:"observation_failed,cycle_overdue,release_stalled,release_failures,candidate_backoff,root_suppressed,provider_rate_limited,ready_waiting,observation_near_budget,snapshot_incomplete,manifest_invalid,change_feed_failed"`
	Message string                               `json:"message"`
	Issue   int                                  `json:"issue,omitempty"`
}

// TrackerDependencySchedulerStatus is the in-memory scheduler state for one
// project. It resets when the daemon restarts.
type TrackerDependencySchedulerStatus struct {
	Health               TrackerDependencySchedulerHealth        `json:"health" enum:"healthy,degraded,failing"`
	Reasons              []TrackerDependencySchedulerReason      `json:"reasons"`
	Running              bool                                    `json:"running"`
	StartedAt            time.Time                               `json:"startedAt"`
	LastCycle            *TrackerDependencySchedulerCycle        `json:"lastCycle,omitempty"`
	ProviderBackoffUntil *time.Time                              `json:"providerBackoffUntil,omitempty"`
	Candidates           []TrackerDependencySchedulerCandidate   `json:"candidates"`
	SuppressedRoots      []TrackerDependencySchedulerRootBackoff `json:"suppressedRoots"`
	Budgets              TrackerDependencySchedulerBudgets       `json:"budgets"`
}

// TrackerDependencySchedulerCycleOutcome is how the last project cycle ended.
type TrackerDependencySchedulerCycleOutcome string

const (
	// TrackerDependencySchedulerCycleOK means observation and release both completed.
	TrackerDependencySchedulerCycleOK TrackerDependencySchedulerCycleOutcome = "ok"
	// TrackerDependencySchedulerCycleObservationFailed means nothing was released.
	TrackerDependencySchedulerCycleObservationFailed TrackerDependencySchedulerCycleOutcome = "observation_failed"
	// TrackerDependencySchedulerCyclePartial means observation and releases
	// completed for unfenced roots but no snapshot was published.
	TrackerDependencySchedulerCyclePartial TrackerDependencySchedulerCycleOutcome = "partial"
	// TrackerDependencySchedulerCycleReleaseFailed means the release phase stopped early.
	TrackerDependencySchedulerCycleReleaseFailed TrackerDependencySchedulerCycleOutcome = "release_failed"
)

// TrackerDependencySchedulerCycle summarizes the last completed project cycle.
type TrackerDependencySchedulerCycle struct {
	StartedAt        time.Time                              `json:"startedAt"`
	FinishedAt       time.Time                              `json:"finishedAt"`
	Outcome          TrackerDependencySchedulerCycleOutcome `json:"outcome" enum:"ok,observation_failed,release_failed,partial"`
	Error            string                                 `json:"error,omitempty"`
	ObserveMillis    int64                                  `json:"observeMillis"`
	ReleaseMillis    int64                                  `json:"releaseMillis"`
	ObserveRequests  int64                                  `json:"observeRequests"`
	ReleaseRequests  int64                                  `json:"releaseRequests"`
	Ready            int                                    `json:"ready"`
	Attempted        int                                    `json:"attempted"`
	Released         int                                    `json:"released"`
	Failed           int                                    `json:"failed"`
	Deferred         int                                    `json:"deferred"`
	StalledCycles    int                                    `json:"stalledCycles"`
	ObservationCache TrackerDependencySchedulerCacheStats   `json:"observationCache"`
	// Frontier is nil when the cycle failed before classification.
	Frontier *TrackerDependencySchedulerFrontier `json:"frontier,omitempty"`
	// Manifests reports each configured root's manifest as read this cycle.
	Manifests []TrackerDependencySchedulerManifest `json:"manifests"`
}

// TrackerDependencySchedulerManifest is one configured root's ao-dag manifest
// as read in a cycle. Hash is the semantic revision of a valid manifest; Error
// is the safe parse/validation failure of an invalid one. The source is always
// the root issue body.
type TrackerDependencySchedulerManifest struct {
	Root  int    `json:"root" minimum:"1"`
	Hash  string `json:"hash,omitempty"`
	Nodes int    `json:"nodes"`
	Edges int    `json:"edges"`
	Error string `json:"error,omitempty"`
	// ApprovedHash is the owner-approved revision configured for the root. A
	// manifest whose Hash differs (or a root with none approved) is unapproved:
	// Error says so and the root releases nothing until the owner approves Hash.
	ApprovedHash string `json:"approvedHash,omitempty"`
}

// TrackerDependencySchedulerCacheStats reports the observation cache for one cycle.
type TrackerDependencySchedulerCacheStats struct {
	Entries          int    `json:"entries"`
	Hits             int    `json:"hits"`
	Misses           int    `json:"misses"`
	RollingRechecked int    `json:"rollingRechecked"`
	FeedEvicted      int    `json:"feedEvicted"`
	ReleaseEvicted   int    `json:"releaseEvicted"`
	FeedStatus       string `json:"feedStatus" enum:"ok,unavailable,failed,overflow,skipped"`
	// StructureRetry is always false: sub-issue structure is no longer read.
	StructureRetry bool `json:"structureRetry"`
	Flushed        bool `json:"flushed"`
}

// TrackerDependencySchedulerCandidate is one pending READY issue.
type TrackerDependencySchedulerCandidate struct {
	Issue         int        `json:"issue"`
	Root          int        `json:"root"`
	ReadySince    time.Time  `json:"readySince"`
	Failures      int        `json:"failures"`
	LastAttemptAt *time.Time `json:"lastAttemptAt,omitempty"`
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	LastOutcome   string     `json:"lastOutcome,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
}

// TrackerDependencySchedulerRootBackoff is a root whose releases are paused.
type TrackerDependencySchedulerRootBackoff struct {
	Root  int       `json:"root"`
	Until time.Time `json:"until"`
}

// TrackerDependencySchedulerBudgets are the effective scheduler bounds.
type TrackerDependencySchedulerBudgets struct {
	TickIntervalMillis        int64 `json:"tickIntervalMillis"`
	ObservationTimeoutMillis  int64 `json:"observationTimeoutMillis"`
	CandidateTimeoutMillis    int64 `json:"candidateTimeoutMillis"`
	MaxReleasesPerCycle       int   `json:"maxReleasesPerCycle"`
	CandidateBackoffMinMillis int64 `json:"candidateBackoffMinMillis"`
	CandidateBackoffMaxMillis int64 `json:"candidateBackoffMaxMillis"`
	RollingRechecks           int   `json:"rollingRechecks"`
	RootRetireAfterMillis     int64 `json:"rootRetireAfterMillis"`
	RootAuditIntervalMillis   int64 `json:"rootAuditIntervalMillis"`
}

// TrackerDependencyRootLifecycle is the derived scheduling lifecycle of one
// configured dependency root. It is a scheduling hint only: it never changes
// root configuration, GitHub state, or release authorization.
type TrackerDependencyRootLifecycle string

const (
	// TrackerDependencyRootActive means the root has unresolved work, or its
	// completion is not yet verified; it is fully observed every cycle.
	TrackerDependencyRootActive TrackerDependencyRootLifecycle = "active"
	// TrackerDependencyRootQuiescent means every child is verified DONE but the
	// root has not stayed complete long enough to retire; still fully observed.
	TrackerDependencyRootQuiescent TrackerDependencyRootLifecycle = "quiescent"
	// TrackerDependencyRootRetired means the root's verified-DONE snapshot is
	// retained and its root reads are skipped until an audit, a change-feed
	// signal, or invalidated evidence reactivates it. History stays readable.
	TrackerDependencyRootRetired TrackerDependencyRootLifecycle = "retired"
)

// TrackerDependencyRootFrontier is one root's lifecycle and state counts.
type TrackerDependencyRootFrontier struct {
	Root               int                            `json:"root"`
	Lifecycle          TrackerDependencyRootLifecycle `json:"lifecycle" enum:"active,quiescent,retired"`
	Children           int                            `json:"children"`
	Ready              int                            `json:"ready"`
	Running            int                            `json:"running"`
	Blocked            int                            `json:"blocked"`
	Done               int                            `json:"done"`
	Error              int                            `json:"error"`
	LastVerifiedAt     time.Time                      `json:"lastVerifiedAt"`
	NextAuditAt        *time.Time                     `json:"nextAuditAt,omitempty"`
	ReactivationReason string                         `json:"reactivationReason,omitempty"`
	ReactivatedAt      *time.Time                     `json:"reactivatedAt,omitempty"`
}

// TrackerDependencySchedulerFrontier separates the total historical graph from
// the active scheduling working set for one project cycle.
type TrackerDependencySchedulerFrontier struct {
	// TotalNodes counts every observed child across configured roots, including
	// completed history. FrontierNodes counts unresolved (not DONE) children of
	// roots that are not retired.
	TotalNodes     int `json:"totalNodes"`
	FrontierNodes  int `json:"frontierNodes"`
	Ready          int `json:"ready"`
	Running        int `json:"running"`
	Blocked        int `json:"blocked"`
	Done           int `json:"done"`
	Error          int `json:"error"`
	RootsActive    int `json:"rootsActive"`
	RootsQuiescent int `json:"rootsQuiescent"`
	RootsRetired   int `json:"rootsRetired"`
	// RetainedRoots are retired roots served without root reads this cycle;
	// Reactivated roots returned to full observation this cycle; Refreshed is
	// how many retained history nodes were re-verified live (rolling audit).
	RetainedRoots int                             `json:"retainedRoots"`
	Reactivated   int                             `json:"reactivated"`
	Refreshed     int                             `json:"refreshed"`
	Roots         []TrackerDependencyRootFrontier `json:"roots"`
}
