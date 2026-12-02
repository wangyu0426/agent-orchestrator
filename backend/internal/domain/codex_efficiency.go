package domain

import "time"

// CodexEfficiencyEvent contains only observations needed for the local report.
type CodexEfficiencyEvent struct {
	Key, NativeID, TurnID, Model, Effort, Kind string
	At                                         time.Time
	Input, Cached, Output, Reasoning, Duration *int64
}

// CodexQuotaSnapshot is an account-level reading from a rollout. A rollout can
// survive account switches, so its author or native thread cannot identify the
// login that owned this reading.
type CodexQuotaSnapshot struct {
	Key           string    `json:"-"`
	At            time.Time `json:"at"`
	LimitID       string    `json:"limitId"`
	Slot          string    `json:"slot"`
	WindowMinutes *int64    `json:"windowMinutes,omitempty"`
	ResetsAt      *int64    `json:"resetsAtUnix,omitempty"`
	UsedPercent   float64   `json:"usedPercent"`
}

// CodexEfficiencySample groups a native turn (or the unscoped part of a
// thread) by the observed configuration. Counts accompany nullable metrics.
type CodexEfficiencySample struct {
	NativeID                                                 string
	TurnID                                                   string
	Model                                                    string
	Effort                                                   string
	FirstAt                                                  time.Time
	LastAt                                                   time.Time
	Usage, Gaps, Started, Completed, Interrupted, Configured int64
	Input, Cached, Output, Reasoning, Duration               *int64
	MissingCached, MissingReasoning                          int64
}

// CodexEfficiencyOwner identifies a candidate AO owner of a native thread.
type CodexEfficiencyOwner struct {
	NativeID, Role, ReviewID string
	SessionID                SessionID
	ProjectID                ProjectID
	IssueID                  string
}

// CodexEfficiencyReviewTurnLink connects a review turn to a dispatched AO review run.
type CodexEfficiencyReviewTurnLink struct {
	NativeID, TurnID, ReviewRunID string
}

// CodexEfficiencyReport is the local read model for a bounded observation window.
type CodexEfficiencyReport struct {
	Since      time.Time                 `json:"since"`
	Until      time.Time                 `json:"until"`
	Harness    string                    `json:"harness"`
	Attempts   []CodexEfficiencyAttempt  `json:"attempts"`
	Groups     []CodexEfficiencyGroup    `json:"groups"`
	Outcomes   []CodexEfficiencyOutcome  `json:"sessionOutcomes"`
	Deliveries []CodexEfficiencyDelivery `json:"taskDeliveries"`
}

// CodexEfficiencyAttempt groups usage and timing by native thread and turn.
type CodexEfficiencyAttempt struct {
	NativeID    string                 `json:"nativeSessionId"`
	TurnID      string                 `json:"nativeTurnId,omitempty"`
	Attribution string                 `json:"attribution" enum:"verified,unattributed,ambiguous"`
	Role        string                 `json:"role" enum:"worker,reviewer,orchestrator,unknown"`
	ProjectID   ProjectID              `json:"projectId,omitempty"`
	SessionID   SessionID              `json:"sessionId,omitempty"`
	IssueID     string                 `json:"issueId,omitempty"`
	ReviewID    string                 `json:"reviewId,omitempty"`
	ReviewRuns  []string               `json:"reviewRunIds,omitempty"`
	FirstAt     time.Time              `json:"firstObservedAt"`
	LastAt      time.Time              `json:"lastObservedAt"`
	Started     bool                   `json:"startObserved"`
	Completed   bool                   `json:"completionObserved"`
	Interrupted bool                   `json:"interruptionObserved"`
	Duration    *int64                 `json:"durationMs,omitempty"`
	Gaps        int64                  `json:"collectionGaps"`
	Usage       []CodexEfficiencyUsage `json:"usage"`
}

// CodexEfficiencyUsage contains usage counters and coverage for one observed configuration.
type CodexEfficiencyUsage struct {
	Model            string `json:"model,omitempty"`
	Effort           string `json:"effort,omitempty"`
	Events           int64  `json:"events"`
	Input            *int64 `json:"inputTokens,omitempty"`
	Cached           *int64 `json:"cachedInputTokens,omitempty"`
	Output           *int64 `json:"outputTokens,omitempty"`
	Reasoning        *int64 `json:"reasoningOutputTokens,omitempty"`
	Total            *int64 `json:"totalTokens,omitempty"`
	MissingCached    int64  `json:"eventsMissingCachedInput"`
	MissingReasoning int64  `json:"eventsMissingReasoningOutput"`
}

// CodexEfficiencyGroup compares samples for one configuration, role and project.
type CodexEfficiencyGroup struct {
	CodexEfficiencyUsage
	ProjectID            ProjectID `json:"projectId,omitempty"`
	Role                 string    `json:"role" enum:"worker,reviewer,orchestrator,unknown"`
	Attempts             int64     `json:"attempts"`
	CompletedTurns       int64     `json:"completedTurns"`
	CompletedTasks       int64     `json:"completedTasks"`
	TimedAttempts        int64     `json:"timedAttempts"`
	Duration             *int64    `json:"durationMs,omitempty"`
	MixedAttempts        int64     `json:"mixedConfigurationAttempts"`
	UnscopedThreads      int64     `json:"unscopedThreads"`
	PartialAttempts      int64     `json:"partialAttempts"`
	MissingUsageAttempts int64     `json:"attemptsMissingUsage"`
	VerifiedSamples      int64     `json:"verifiedSamples"`
}

// CodexEfficiencyOutcome holds delivery facts recorded for an AO session.
type CodexEfficiencyOutcome struct {
	SessionID SessionID           `json:"sessionId"`
	PRs       []CodexEfficiencyPR `json:"prs"`
}

// CodexEfficiencyPR holds a tracked PR and the review runs recorded for it.
type CodexEfficiencyPR struct {
	URL     string                  `json:"url"`
	HeadSHA string                  `json:"observedHeadSha,omitempty"`
	Merged  bool                    `json:"merged"`
	CI      string                  `json:"observedHeadCi,omitempty"`
	Reviews []CodexEfficiencyReview `json:"reviews"`
}

// CodexEfficiencyReview holds the durable outcome of a single AO review run.
type CodexEfficiencyReview struct {
	ID          string     `json:"id"`
	TargetSHA   string     `json:"targetSha"`
	Harness     string     `json:"harness"`
	Status      string     `json:"status"`
	Verdict     string     `json:"aoVerdict,omitempty"`
	Provider    string     `json:"providerReviewState,omitempty"`
	FirstPass   bool       `json:"firstRecordedPass"`
	StartedAt   time.Time  `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

// CodexEfficiencyTaskSession holds delivery and coverage facts for a worker on a tracked issue.
type CodexEfficiencyTaskSession struct {
	SessionID                           SessionID
	Unsupported, Delivered, MissingTurn bool
}

// CodexEfficiencyLifecycleTurn summarizes the evidence needed to attribute one full native turn.
type CodexEfficiencyLifecycleTurn struct {
	NativeID, TurnID, Model, Effort                                 string
	Configurations, UnknownConfigs, UsageEvents, Starts, Ends, Gaps int64
}

// CodexEfficiencyDelivery reports configuration attribution for an observed merged task.
type CodexEfficiencyDelivery struct {
	ProjectID   ProjectID `json:"projectId"`
	IssueID     string    `json:"issueId"`
	Attribution string    `json:"attribution" enum:"verified,mixed,partial,ambiguous,unsupported,unknown"`
	Model       string    `json:"model,omitempty"`
	Effort      string    `json:"effort,omitempty"`
}
