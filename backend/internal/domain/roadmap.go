package domain

import "time"

// RoadmapContractVersion identifies the additive read-model contract served by
// the roadmap routes. Fields may be added within a version; a rename, removal,
// or changed meaning requires a new version string.
const RoadmapContractVersion = "roadmap.v1"

// Roadmap bounds. The snapshot never grows past these regardless of project
// size; truncation is reported, never silent.
const (
	RoadmapDefaultIssueLimit  = 100
	RoadmapMaxIssueLimit      = 200
	RoadmapMaxPRsPerAttempt   = 10
	RoadmapMaxReviewRunsPerPR = 20
)

// RoadmapStageName is a presentation grouping of evidence. The stages are not
// an ordered lifecycle: an issue can have several attempts and pull requests,
// and each stage is reported independently with its own evidence.
type RoadmapStageName string

// Roadmap stage names.
const (
	RoadmapStageIntake         RoadmapStageName = "intake"
	RoadmapStageImplementation RoadmapStageName = "implementation"
	RoadmapStageBuildTest      RoadmapStageName = "build_test"
	RoadmapStageReview         RoadmapStageName = "review"
	RoadmapStageCommentsRework RoadmapStageName = "comments_rework"
	RoadmapStageCI             RoadmapStageName = "ci"
	RoadmapStageHumanGate      RoadmapStageName = "human_gate"
	RoadmapStageMerge          RoadmapStageName = "merge"
)

// RoadmapStageStatus says what the stored evidence shows for one stage.
type RoadmapStageStatus string

// Roadmap stage statuses.
const (
	// RoadmapStatusNotApplicable means the stage cannot apply (for example a
	// discovery root, or a stage that needs a pull request when there is none
	// and none is expected).
	RoadmapStatusNotApplicable RoadmapStageStatus = "not_applicable"
	// RoadmapStatusUnknown means AO holds no usable evidence either way.
	RoadmapStatusUnknown RoadmapStageStatus = "unknown"
	// RoadmapStatusPending means the stage applies but has not started.
	RoadmapStatusPending RoadmapStageStatus = "pending"
	// RoadmapStatusActive means work or checks are in progress.
	RoadmapStatusActive RoadmapStageStatus = "active"
	// RoadmapStatusPassed means the evidence satisfies the stage.
	RoadmapStatusPassed RoadmapStageStatus = "passed"
	// RoadmapStatusAttention means the stage waits on a person or the worker
	// (changes requested, unresolved comments, awaiting approval).
	RoadmapStatusAttention RoadmapStageStatus = "attention"
	// RoadmapStatusFailed means the evidence shows a failure.
	RoadmapStatusFailed RoadmapStageStatus = "failed"
	// RoadmapStatusError means the evidence could not be read or is inconsistent.
	RoadmapStatusError RoadmapStageStatus = "error"
)

// RoadmapEvidenceState qualifies how much to trust a stage's status.
type RoadmapEvidenceState string

// Roadmap evidence states.
const (
	// RoadmapEvidenceCurrent means the evidence matches the current head and
	// the snapshot it came from is fresh.
	RoadmapEvidenceCurrent RoadmapEvidenceState = "current"
	// RoadmapEvidenceStale means the evidence concerns an older head, or comes
	// from a graph snapshot the resolver has marked stale.
	RoadmapEvidenceStale RoadmapEvidenceState = "stale"
	// RoadmapEvidencePartial means a provider observation hit a cap, so the
	// stored view is incomplete.
	RoadmapEvidencePartial RoadmapEvidenceState = "partial"
	// RoadmapEvidenceUnknown means nothing was observed.
	RoadmapEvidenceUnknown RoadmapEvidenceState = "unknown"
	// RoadmapEvidenceError means reading the evidence failed.
	RoadmapEvidenceError RoadmapEvidenceState = "error"
)

// RoadmapDispatchState distinguishes issues AO has not started from issues
// with at least one linked session.
type RoadmapDispatchState string

// Roadmap dispatch states.
const (
	// RoadmapUndispatched means no session is linked to the issue. It applies
	// to blocked and ready issues alike.
	RoadmapUndispatched RoadmapDispatchState = "undispatched"
	// RoadmapDispatched means at least one session is linked to the issue.
	RoadmapDispatched RoadmapDispatchState = "dispatched"
)

// RoadmapStageEvidence is the evidence behind one stage. Facts holds small
// counters with stable names (for example "checks_total"); it never carries
// log text, prompts, bodies, or provider payloads.
type RoadmapStageEvidence struct {
	Stage         RoadmapStageName     `json:"stage" enum:"intake,implementation,build_test,review,comments_rework,ci,human_gate,merge"`
	Status        RoadmapStageStatus   `json:"status" enum:"not_applicable,unknown,pending,active,passed,attention,failed,error"`
	EvidenceState RoadmapEvidenceState `json:"evidenceState" enum:"current,stale,partial,unknown,error"`
	// Reason is a stable machine code explaining the status.
	Reason string `json:"reason"`
	// HeadSha is the exact pull request head the evidence was judged against.
	// Empty for stages that are not tied to a head.
	HeadSha string `json:"headSha,omitempty"`
	// ObservedAt is when AO last stored the underlying evidence. Nil means
	// the time is unknown.
	ObservedAt *time.Time     `json:"observedAt,omitempty"`
	Facts      map[string]int `json:"facts,omitempty"`
}

// RoadmapReviewRun is one AO review pass against a pull request head.
type RoadmapReviewRun struct {
	ID              string     `json:"id"`
	ReviewerHarness string     `json:"reviewerHarness"`
	TargetSha       string     `json:"targetSha"`
	HeadCurrent     bool       `json:"headCurrent"`
	Status          string     `json:"status"`
	Verdict         string     `json:"verdict,omitempty"`
	TriggerSource   string     `json:"triggerSource"`
	GithubState     string     `json:"githubReviewState,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	CompletedAt     *time.Time `json:"completedAt,omitempty"`
}

// RoadmapPullRequest is one pull request an attempt owns, with its own stage
// evidence judged against its exact head.
type RoadmapPullRequest struct {
	Number         int                    `json:"number" minimum:"1"`
	Repository     string                 `json:"repository,omitempty"`
	State          string                 `json:"state" enum:"draft,open,merged,closed"`
	HeadSha        string                 `json:"headSha,omitempty"`
	BaseBranch     string                 `json:"baseBranch,omitempty"`
	MergeCommitSha string                 `json:"mergeCommitSha,omitempty"`
	ObservedAt     *time.Time             `json:"observedAt,omitempty"`
	Stages         []RoadmapStageEvidence `json:"stages"`
	ReviewRuns     []RoadmapReviewRun     `json:"reviewRuns"`
	// ReviewRunsTruncated is true when older review runs were omitted.
	ReviewRunsTruncated bool `json:"reviewRunsTruncated"`
}

// RoadmapAttempt is one AO session linked to the issue. A provider switch
// changes Harness in place; AO retains only the current value, so the
// previous provider is not reported.
type RoadmapAttempt struct {
	SessionID      SessionID            `json:"sessionId"`
	Harness        AgentHarness         `json:"harness,omitempty"`
	CreatedAt      time.Time            `json:"createdAt"`
	IsTerminated   bool                 `json:"isTerminated"`
	ActivityState  ActivityState        `json:"activityState,omitempty"`
	Implementation RoadmapStageEvidence `json:"implementation"`
	PullRequests   []RoadmapPullRequest `json:"pullRequests"`
	// PullRequestsTruncated is true when older pull requests were omitted.
	PullRequestsTruncated bool `json:"pullRequestsTruncated"`
}

// RoadmapIssueSummary is the card shown for one issue in the graph. Stages is
// a rollup that follows the issue's current pull request; per-attempt and
// per-PR evidence is in the issue detail.
type RoadmapIssueSummary struct {
	Number          int                         `json:"number" minimum:"1"`
	Title           string                      `json:"title,omitempty"`
	IssueState      string                      `json:"issueState"`
	Scope           TrackerDependencyGraphScope `json:"scope" enum:"child,prerequisite,root"`
	ParentIssue     int                         `json:"parentIssue,omitempty" minimum:"1"`
	BlockedBy       []int                       `json:"blockedBy"`
	ResolverState   TrackerDependencyGraphState `json:"resolverState" enum:"READY,BLOCKED,RUNNING,DONE,ERROR"`
	ReleaseEligible bool                        `json:"releaseEligible"`
	Reason          string                      `json:"reason"`
	Blockers        []string                    `json:"blockers"`
	Dispatch        RoadmapDispatchState        `json:"dispatch" enum:"undispatched,dispatched"`
	// AttemptCount and PullRequestCount are lower bounds when the matching
	// *Truncated flag is true: the resolver caps linked sessions and the
	// roadmap caps pull requests per attempt.
	AttemptCount     int `json:"attemptCount"`
	PullRequestCount int `json:"pullRequestCount"`
	// AttemptsUnavailable counts linked sessions whose row could not be read
	// (deleted since the graph scan, or the session read failed). They are not
	// attempts in Stages or in the detail.
	AttemptsUnavailable   int                    `json:"attemptsUnavailable"`
	AttemptsTruncated     bool                   `json:"attemptsTruncated"`
	PullRequestsTruncated bool                   `json:"pullRequestsTruncated"`
	Stages                []RoadmapStageEvidence `json:"stages"`
}

// RoadmapGraphStatus carries the dependency resolver's freshness fields
// unchanged so consumers can render age and errors beside the graph.
type RoadmapGraphStatus struct {
	Freshness     TrackerDependencyGraphFreshness `json:"freshness" enum:"fresh,stale,unavailable"`
	Complete      bool                            `json:"complete"`
	StaleReason   string                          `json:"staleReason,omitempty"`
	SnapshotID    string                          `json:"snapshotId,omitempty"`
	ObservedAt    *time.Time                      `json:"observedAt,omitempty"`
	LastAttemptAt *time.Time                      `json:"lastAttemptAt,omitempty"`
	LastScanError string                          `json:"lastScanError,omitempty"`
}

// RoadmapRoot is a configured discovery root.
type RoadmapRoot struct {
	Issue int `json:"issue" minimum:"1"`
	// InSnapshot is true when the stored graph was observed with this root.
	InSnapshot bool `json:"inSnapshot"`
}

// RoadmapBounds reports how the response was limited.
type RoadmapBounds struct {
	Limit          int  `json:"limit"`
	TotalIssues    int  `json:"totalIssues"`
	ReturnedIssues int  `json:"returnedIssues"`
	Truncated      bool `json:"truncated"`
}

// RoadmapSnapshot is the bounded, versioned graph read model for one project.
type RoadmapSnapshot struct {
	Version   string             `json:"version" enum:"roadmap.v1"`
	ProjectID ProjectID          `json:"projectId"`
	Graph     RoadmapGraphStatus `json:"graph"`
	Roots     []RoadmapRoot      `json:"roots"`
	// SelectedRoot echoes the root filter. Nil means the whole graph.
	SelectedRoot *int                         `json:"selectedRoot,omitempty"`
	Bounds       RoadmapBounds                `json:"bounds"`
	Issues       []RoadmapIssueSummary        `json:"issues"`
	Edges        []TrackerDependencyGraphEdge `json:"edges"`
}

// RoadmapIssueDetail is one issue with every attempt and pull request AO has
// evidence for.
type RoadmapIssueDetail struct {
	Version   string              `json:"version" enum:"roadmap.v1"`
	ProjectID ProjectID           `json:"projectId"`
	Graph     RoadmapGraphStatus  `json:"graph"`
	Issue     RoadmapIssueSummary `json:"issue"`
	Attempts  []RoadmapAttempt    `json:"attempts"`
	// AttemptsTruncated is true when the resolver capped the linked sessions.
	// AttemptsUnavailable counts linked sessions whose row could not be read
	// (deleted since the graph scan, or the session read failed). They are not
	// attempts in Stages or in the detail.
	AttemptsUnavailable int  `json:"attemptsUnavailable"`
	AttemptsTruncated   bool `json:"attemptsTruncated"`
}
