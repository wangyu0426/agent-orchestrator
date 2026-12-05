package domain

import "time"

// MaxExternalManualRereviewsPerHead bounds explicit operator-requested
// re-reviews on a single admitted PR head commit.
const MaxExternalManualRereviewsPerHead = 3

// ExternalPRReviewIntentInitial is the dedupe intent for the first review pass
// on an admitted (PR, head SHA) pair.
const ExternalPRReviewIntentInitial = "initial"

// ExternalPRReviewTriggerSource records why an external PR review run started.
const (
	ExternalReviewTriggerManual         = "manual"
	ExternalReviewTriggerManualRereview = "manual_rereview"
)

// ExternalPRReviewRunStatus is the durable lifecycle state of an external PR review run.
type ExternalPRReviewRunStatus string

const (
	ExternalReviewRunRunning   ExternalPRReviewRunStatus = "running"
	ExternalReviewRunComplete  ExternalPRReviewRunStatus = "complete"
	ExternalReviewRunFailed    ExternalPRReviewRunStatus = "failed"
	ExternalReviewRunCancelled ExternalPRReviewRunStatus = "cancelled"
	ExternalReviewRunDeferred  ExternalPRReviewRunStatus = "deferred"
)

// ExternalPRReviewHandoffStatus reports operator-facing handoff state for an
// external PR review run. External PRs never route findings to a local worker.
const (
	ExternalHandoffOperatorPending = "operator_pending"
	ExternalHandoffNotRequired     = "not_required"
	ExternalHandoffStaleHead       = "stale_head"
	ExternalHandoffInvalidTarget   = "invalid_target"
	ExternalHandoffAcknowledged    = "acknowledged"
)

// ExternalPRAdmission records immutable owner-authorized admission and
// provenance for an external PR alongside its latest live provider observation.
type ExternalPRAdmission struct {
	ID                 string     `json:"id"`
	ProjectID          ProjectID  `json:"projectId"`
	Provider           string     `json:"provider"`
	Host               string     `json:"host"`
	Repo               string     `json:"repo"`
	PRNumber           int        `json:"prNumber"`
	PRURL              string     `json:"prUrl"`
	ExpectedBaseSHA    string     `json:"expectedBaseSha"`
	ExpectedHeadSHA    string     `json:"expectedHeadSha"`
	LinkedIssue        string     `json:"linkedIssue"`
	AllowedActor       string     `json:"allowedActor"`
	AdmittedBy         string     `json:"admittedBy"`
	AdmittedAt         time.Time  `json:"admittedAt"`
	ProviderPRID       string     `json:"providerPrId,omitempty"`
	PRState            string     `json:"prState"`
	IsDraft            bool       `json:"isDraft"`
	IsMerged           bool       `json:"isMerged"`
	IsClosed           bool       `json:"isClosed"`
	LiveHeadSHA        string     `json:"liveHeadSha"`
	LiveBaseSHA        string     `json:"liveBaseSha"`
	LiveAuthor         string     `json:"liveAuthor"`
	LiveAuthorType     string     `json:"liveAuthorType,omitempty"`
	LiveAuthorID       int64      `json:"liveAuthorId,omitempty"`
	PRTitle            string     `json:"prTitle,omitempty"`
	SourceBranch       string     `json:"sourceBranch,omitempty"`
	TargetBranch       string     `json:"targetBranch,omitempty"`
	ReviewCheckoutPath string     `json:"reviewCheckoutPath,omitempty"`
	ObservedAt         *time.Time `json:"observedAt,omitempty"`
	UpdatedAt          time.Time  `json:"updatedAt"`
}

// ExternalPRReviewFinding is one structured inline finding recorded by a reviewer.
type ExternalPRReviewFinding struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// ExternalPRReviewRun is one durable review pass for an admitted external PR.
// AO verdict, GitHub publication state, and operator handoff state are stored
// independently so a publication outage never drops local findings.
type ExternalPRReviewRun struct {
	ID                             string                    `json:"id"`
	AdmissionID                    string                    `json:"admissionId"`
	ProjectID                      ProjectID                 `json:"projectId"`
	PRURL                          string                    `json:"prUrl"`
	TargetHeadSHA                  string                    `json:"targetHeadSha"`
	TargetBaseSHA                  string                    `json:"targetBaseSha"`
	Harness                        ReviewerHarness           `json:"harness"`
	Model                          string                    `json:"model,omitempty"`
	Effort                         string                    `json:"effort,omitempty"`
	InterfaceMode                  ReviewerInterfaceMode     `json:"interfaceMode"`
	TriggerSource                  string                    `json:"triggerSource"`
	ReviewIntent                   string                    `json:"reviewIntent"`
	RereviewReason                 string                    `json:"rereviewReason,omitempty"`
	RequestedBy                    string                    `json:"requestedBy,omitempty"`
	Status                         ExternalPRReviewRunStatus `json:"status"`
	Verdict                        ReviewVerdict             `json:"verdict,omitempty"`
	Body                           string                    `json:"body,omitempty"`
	Findings                       []ExternalPRReviewFinding `json:"findings"`
	FindingsJSON                   string                    `json:"-"`
	ReviewerHandleID               string                    `json:"reviewerHandleId,omitempty"`
	DeferralReason                 string                    `json:"deferralReason,omitempty"`
	DeferralRetryAt                *time.Time                `json:"deferralRetryAt,omitempty"`
	GithubReviewID                 string                    `json:"githubReviewId,omitempty"`
	GithubReviewState              string                    `json:"githubReviewState,omitempty"`
	GithubReviewAuthor             string                    `json:"githubReviewAuthor,omitempty"`
	GithubReviewCommitSHA          string                    `json:"githubReviewCommitSha,omitempty"`
	GithubReviewError              string                    `json:"githubReviewError,omitempty"`
	GithubReviewRequestFingerprint string                    `json:"-"`
	GithubReviewEvent              string                    `json:"githubReviewEvent,omitempty"`
	GithubReviewExpectedActor      string                    `json:"-"`
	GithubReviewPRAuthor           string                    `json:"-"`
	HandoffStatus                  string                    `json:"handoffStatus,omitempty"`
	CreatedAt                      time.Time                 `json:"createdAt"`
	CompletedAt                    *time.Time                `json:"completedAt,omitempty"`
	UpdatedAt                      time.Time                 `json:"updatedAt"`
}
