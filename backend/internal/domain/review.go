package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// ErrDuplicateReviewRun is returned by InsertReviewRun when a run already exists
// for the same worker session and target commit (the partial unique index from
// migration 0013). It lets the review engine fall back to the recorded run
// instead of surfacing a raw storage error after a reviewer may have launched.
var ErrDuplicateReviewRun = errors.New("domain: review run already exists for session and target sha")

// ErrAutomaticReviewRoundLimitReached means the daemon declined a new auto
// review because the PR has no remaining authorized verdict rounds.
var ErrAutomaticReviewRoundLimitReached = errors.New("domain: automatic review round limit reached")

// Review is the per-worker, per-reviewer-harness code-review record. A repeat
// trigger for the same harness reuses this row; the per-pass facts live on
// ReviewRun.
type Review struct {
	ID        string          `json:"id"`
	SessionID SessionID       `json:"sessionId"`
	ProjectID ProjectID       `json:"projectId"`
	Harness   ReviewerHarness `json:"harness"`
	PRURL     string          `json:"prUrl"`
	// ReviewerHandleID is the runtime handle of the live reviewer pane, reused
	// across passes and exposed so the UI can attach its terminal.
	ReviewerHandleID string `json:"reviewerHandleId"`
	AgentSessionID   string `json:"agentSessionId"`
	// ReviewerLaunchID is the AO runtime generation that owns the live reviewer
	// pane on this row. It fences delayed hooks from an older replaced reviewer.
	ReviewerLaunchID string `json:"-"`
	// ReviewerActivityState is the latest activity hook reported by the review
	// pane itself. It is separate from ReviewRun.Status so the UI can distinguish
	// "review pass exists" from "reviewer is actively working right now".
	ReviewerActivityState ActivityState `json:"reviewerActivityState,omitempty"`
	// InterfaceMode selects the durable reviewer surface. Chat reviewers own a
	// native conversation; TUI reviewers continue to use their terminal handle.
	InterfaceMode          ReviewerInterfaceMode `json:"interfaceMode"`
	ProviderConversationID string                `json:"providerConversationId"`
	ControllerGeneration   string                `json:"controllerGeneration"`
	ControllerError        string                `json:"controllerError"`
	CreatedAt              time.Time             `json:"createdAt"`
	UpdatedAt              time.Time             `json:"updatedAt"`

	// IsArchived retires the reviewer surface without deleting its history.
	IsArchived bool `json:"-"`
}

// ReviewerInterfaceMode selects the durable UI surface for a reviewer.
type ReviewerInterfaceMode string

const (
	// ReviewerInterfaceTUI uses the reviewer's terminal handle.
	ReviewerInterfaceTUI ReviewerInterfaceMode = "tui"
	// ReviewerInterfaceChat uses a reviewer-owned native chat.
	ReviewerInterfaceChat ReviewerInterfaceMode = "chat"
)

// ReviewerSurface gives clients one stable identifier for either reviewer UI.
type ReviewerSurface struct {
	Mode            ReviewerInterfaceMode `json:"mode"`
	ReviewID        string                `json:"reviewId"`
	Harness         ReviewerHarness       `json:"harness"`
	HandleID        string                `json:"handleId,omitempty"`
	ControllerError string                `json:"controllerError,omitempty"`
}

// ReviewRun is one review pass against a worker's PR.
type ReviewRun struct {
	ID        string    `json:"id"`
	ReviewID  string    `json:"reviewId"`
	SessionID SessionID `json:"sessionId"`
	// BatchID groups review runs created by one trigger so worker feedback can
	// be delivered once after the whole trigger batch is terminal. Empty marks
	// legacy/single-run delivery.
	BatchID string          `json:"batchId"`
	Harness ReviewerHarness `json:"harness"`
	// TriggerSource records whether this pass was requested by a user, by an
	// AO agent session through the CLI, or by the daemon auto-review coordinator.
	TriggerSource ReviewTriggerSource `json:"triggerSource" enum:"manual,agent,auto"`
	PRURL         string              `json:"prUrl"`
	// TargetSHA is the PR head commit this pass reviewed.
	TargetSHA string `json:"targetSha"`
	// StrictPlanDigest pins full assessment authority for an automatic native run.
	StrictPlanDigest string `json:"-"`
	// ReviewPlan records the server-selected review scope and its durable outcome.
	ReviewPlan *ReviewPlan `json:"reviewPlan,omitempty"`
	// AssessmentAuthority is selected and persisted by the server before a
	// strict reviewer launch. It is never accepted from a submit request.
	AssessmentAuthority *reviewcontract.RunAuthority `json:"-"`
	// Assessment is the structurally validated reviewer packet awaiting the
	// downstream evidence qualifier and authoritative verdict commit.
	Assessment *reviewcontract.Assessment `json:"-"`
	// EvidencePlan pins the immutable source snapshot used by this run. It is
	// persisted with the run but is not exposed through review APIs.
	EvidencePlan *ReviewEvidencePlan `json:"-"`
	Status       ReviewRunStatus     `json:"status"`
	Verdict      ReviewVerdict       `json:"verdict"`
	// Body is the review text the reviewer submitted. It is recorded for AO's
	// own tracking; the reviewer also posts the review to the PR itself.
	Body string `json:"body"`
	// GithubReviewID is the id of the GitHub PR review the reviewer posted for
	// this pass (the `gh api .../pulls/{n}/reviews` object id), recorded at
	// submit time. It is empty when the reviewer could not post to the provider.
	// When the pass requests changes, AO includes it in the message to the
	// worker so the worker knows exactly which review to address and reply to.
	GithubReviewID string `json:"githubReviewId"`
	// GithubReviewState, GithubReviewAuthor, and GithubReviewCommitSHA are
	// populated only from a provider response AO verified. The AO verdict above
	// remains independent; DEGRADED and LEGACY_UNVERIFIED never imply a native
	// GitHub decision.
	GithubReviewState     string `json:"githubReviewState,omitempty"`
	GithubReviewAuthor    string `json:"githubReviewAuthor,omitempty"`
	GithubReviewCommitSHA string `json:"githubReviewCommitSha,omitempty"`
	GithubReviewError     string `json:"githubReviewError,omitempty"`
	// GithubReviewRequestFingerprint is an internal idempotency key for the
	// exact native event, body, and inline comments submitted for this run.
	GithubReviewRequestFingerprint string     `json:"-"`
	GithubReviewEvent              string     `json:"-"`
	GithubReviewComments           string     `json:"-"`
	GithubReviewExpectedActor      string     `json:"-"`
	GithubReviewPRAuthor           string     `json:"-"`
	WorkerHandoff                  string     `json:"workerHandoff,omitempty"`
	CreatedAt                      time.Time  `json:"createdAt"`
	CompletedAt                    *time.Time `json:"completedAt,omitempty"`
	DeliveredAt                    *time.Time `json:"deliveredAt,omitempty"`
	// AutoInjectReview snapshots the session policy when this result is first
	// recorded. Later toggle changes must not rewrite or deliver this run.
	AutoInjectReview bool `json:"autoInjectReview"`
}

// ReviewPlanMode identifies whether a run uses full or incremental scope.
type ReviewPlanMode string

// Review plan modes distinguish full review from an eligible delta review.
const (
	ReviewPlanModeFull         ReviewPlanMode = "full"
	ReviewPlanModeIncremental  ReviewPlanMode = "incremental"
	ReviewPlanModeFullFallback ReviewPlanMode = "full_fallback"
)

// ReviewPlanCoverageOutcome records whether the selected scope produced
// trustworthy coverage or ended without a qualified result.
type ReviewPlanCoverageOutcome string

// Review plan coverage outcomes are updated with the durable run result.
const (
	ReviewPlanCoveragePending  ReviewPlanCoverageOutcome = "pending"
	ReviewPlanCoverageComplete ReviewPlanCoverageOutcome = "complete"
	// ReviewPlanCoverageDeclared means all required coverage was structurally
	// accepted from reviewer declarations, while only pinned deterministic
	// receipt units were independently verified.
	ReviewPlanCoverageDeclared ReviewPlanCoverageOutcome = "declared"
	// ReviewPlanCoverageRecorded marks an ordinary native review whose result
	// was recorded through authorized daemon submission. The coverage is the
	// reviewer's own declaration; nothing is independently verified.
	ReviewPlanCoverageRecorded    ReviewPlanCoverageOutcome = "recorded"
	ReviewPlanCoverageHeld        ReviewPlanCoverageOutcome = "held"
	ReviewPlanCoverageUnqualified ReviewPlanCoverageOutcome = "unqualified"
	ReviewPlanCoverageFailed      ReviewPlanCoverageOutcome = "failed"
	ReviewPlanCoverageCancelled   ReviewPlanCoverageOutcome = "cancelled"
)

// ReviewPlan is the durable, server-selected scope for one review run. It is
// stored beside the immutable evidence plan and exposed through review-run
// inspection responses. CoverageOutcome is updated atomically with the
// authoritative assessment result; the other fields are immutable for a run.
type ReviewPlan struct {
	Version                      int                                 `json:"version"`
	Mode                         ReviewPlanMode                      `json:"mode" enum:"full,incremental,full_fallback"`
	BaselineRunID                string                              `json:"baselineRunId,omitempty"`
	BaselineSHA                  string                              `json:"baselineSha,omitempty"`
	BaselineQualificationProfile reviewcontract.QualificationProfile `json:"baselineQualificationProfile,omitempty" enum:"receipt_qualified,structural_only"`
	BaselineCoverageOutcome      ReviewPlanCoverageOutcome           `json:"baselineCoverageOutcome,omitempty" enum:"complete,declared,recorded"`
	BaseSHA                      string                              `json:"baseSha"`
	MergeBaseSHA                 string                              `json:"mergeBaseSha"`
	TargetSHA                    string                              `json:"targetSha"`
	PolicyHash                   string                              `json:"policyHash,omitempty"`
	FallbackReason               string                              `json:"fallbackReason,omitempty"`
	CoverageOutcome              ReviewPlanCoverageOutcome           `json:"coverageOutcome" enum:"pending,complete,declared,recorded,held,unqualified,failed,cancelled"`
	QualificationProfile         reviewcontract.QualificationProfile `json:"qualificationProfile,omitempty" enum:"receipt_qualified,structural_only"`
	Impact                       *ReviewImpactPlan                   `json:"impact,omitempty"`
	// Native is set only for ordinary native (non-strict) scope plans. Strict
	// plans never carry it and strict qualification never reads it.
	Native *NativeReviewPlan `json:"native,omitempty"`
}

// NativeReviewProvenanceReviewerDeclared labels native baselines: the verdict
// and findings are the reviewer's declaration, recorded through an authorized,
// exact-head-bound daemon submission, and never independently verified.
const NativeReviewProvenanceReviewerDeclared = "reviewer_declared"

// MaxNativeIncrementalChain bounds consecutive incremental native runs before
// a full review is required again.
const MaxNativeIncrementalChain = 5

// MaxNativeCarriedFindings bounds the obligations carried into one native run.
const MaxNativeCarriedFindings = 50

// NativeReviewPlan records the server-observed continuity of an ordinary
// native review: how the baseline was established and which prior findings are
// still outstanding. Carried findings are cleared only by an explicit approved
// verdict on a later recorded run, never by omission or a closed thread.
type NativeReviewPlan struct {
	Version         int                    `json:"version"`
	Provenance      string                 `json:"provenance"`
	ChainDepth      int                    `json:"chainDepth"`
	BaselineVerdict ReviewVerdict          `json:"baselineVerdict,omitempty"`
	Carried         []NativeCarriedFinding `json:"carried"`
}

// NativeCarriedFinding is one outstanding inline finding from a recorded
// changes-requested native review.
type NativeCarriedFinding struct {
	ID      string `json:"id"`
	RunID   string `json:"runId"`
	HeadSHA string `json:"headSha"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Side    string `json:"side"`
	Body    string `json:"body"`
}

// ReviewRunDiagnostics is a bounded, read-only summary derived from one
// persisted review run, its assessment, finding transitions, and round record.
// It is returned only when a caller explicitly requests review diagnostics.
type ReviewRunDiagnostics struct {
	Version int    `json:"version"`
	RunID   string `json:"runId"`

	PlanState                      string                              `json:"planState" enum:"recorded,missing"`
	PlanMissingReason              string                              `json:"planMissingReason,omitempty"`
	PolicyDigest                   string                              `json:"policyDigest,omitempty"`
	ReviewerHarness                ReviewerHarness                     `json:"reviewerHarness,omitempty"`
	ExecutionContextState          string                              `json:"executionContextState" enum:"observed,partial,missing"`
	ExecutionContextMissingReasons []string                            `json:"executionContextMissingReasons"`
	BaselineRunID                  string                              `json:"baselineRunId,omitempty"`
	BaselineSHA                    string                              `json:"baselineSha,omitempty"`
	BaselineQualificationProfile   reviewcontract.QualificationProfile `json:"baselineQualificationProfile,omitempty" enum:"receipt_qualified,structural_only"`
	BaselineCoverageOutcome        ReviewPlanCoverageOutcome           `json:"baselineCoverageOutcome,omitempty" enum:"complete,declared,recorded"`
	BaseSHA                        string                              `json:"baseSha,omitempty"`
	MergeBaseSHA                   string                              `json:"mergeBaseSha,omitempty"`
	ReviewedHeadSHA                string                              `json:"reviewedHeadSha"`
	Mode                           ReviewPlanMode                      `json:"mode,omitempty" enum:"full,incremental,full_fallback"`
	CoverageOutcome                ReviewPlanCoverageOutcome           `json:"coverageOutcome,omitempty" enum:"pending,complete,declared,recorded,held,unqualified,failed,cancelled"`
	QualificationProfile           reviewcontract.QualificationProfile `json:"qualificationProfile,omitempty" enum:"receipt_qualified,structural_only"`
	CoverageEvidenceState          string                              `json:"coverageEvidenceState" enum:"recorded,missing,unreadable,oversized"`
	DeclaredCoverage               []string                            `json:"declaredCoverage"`
	VerifiedCoverage               []string                            `json:"verifiedCoverage"`
	FallbackReason                 string                              `json:"fallbackReason,omitempty"`
	Verdict                        ReviewVerdict                       `json:"verdict,omitempty" enum:"approved,changes_requested"`
	AssessmentState                string                              `json:"assessmentState" enum:"recorded,missing"`
	AssessmentReason               string                              `json:"assessmentMissingReason,omitempty"`
	RuleIDs                        []string                            `json:"ruleIds"`
	Transitions                    ReviewFindingTransitionCounts       `json:"transitions"`
	TransitionStates               ReviewFindingStateCounts            `json:"transitionStates"`
	LedgerState                    string                              `json:"ledgerState" enum:"recorded,missing"`
	LedgerMissingReason            string                              `json:"ledgerMissingReason,omitempty"`
	LedgerRevision                 int64                               `json:"ledgerRevision"`
	FindingStates                  ReviewFindingStateCounts            `json:"findingStates"`
	OutstandingFindings            int                                 `json:"outstandingFindings"`
	FindingHistoryTruncated        bool                                `json:"findingHistoryTruncated"`
	LegacyHistoryUnknown           bool                                `json:"legacyHistoryUnknown"`
	ReviewHoldActive               bool                                `json:"reviewHoldActive"`
	HoldReason                     string                              `json:"holdReason,omitempty"`
	BlockingFindings               int                                 `json:"blockingFindings"`
	AdvisoryFindings               int                                 `json:"advisoryFindings"`
	HeldFindings                   int                                 `json:"heldFindings"`
	RoundNumber                    int                                 `json:"roundNumber"`
	EscalationReason               string                              `json:"escalationReason,omitempty"`
	UsageEvidence                  ReviewUsageEvidence                 `json:"usageEvidence"`
}

// ReviewFindingTransitionCounts reports only transitions attributed to this
// run. Counters are derived from the append-only per-PR transition log.
type ReviewFindingTransitionCounts struct {
	New      int `json:"new"`
	Resolved int `json:"resolved"`
	Reopened int `json:"reopened"`
}

// ReviewFindingStateCounts reports findings by lifecycle state. Diagnostics
// uses it for the current PR ledger and for one run's state transitions.
type ReviewFindingStateCounts struct {
	Open      int `json:"open"`
	Held      int `json:"held"`
	Resolved  int `json:"resolved"`
	Advisory  int `json:"advisory"`
	Confirmed int `json:"confirmed"`
	Rejected  int `json:"rejected"`
	Deferred  int `json:"deferred"`
}

// ReviewUsageEvidence reports attribution quality, never treating missing
// worker or reviewer usage as zero cost.
type ReviewUsageEvidence struct {
	State         string `json:"state" enum:"observed,partial,missing"`
	MissingReason string `json:"missingReason,omitempty"`
}

// ReviewImpactPlan is an immutable, bounded set of source objects selected for
// one incremental review. The server persists it with the run and binds it to
// the strict assessment digest. Full and full-fallback plans omit this value.
type ReviewImpactPlan struct {
	Version               int      `json:"version"`
	Algorithm             string   `json:"algorithm"`
	BaselineRunID         string   `json:"baselineRunId"`
	BaselineEvidenceID    string   `json:"baselineEvidenceId"`
	BaselineSHA           string   `json:"baselineSha"`
	TargetSHA             string   `json:"targetSha"`
	CurrentEvidenceID     string   `json:"currentEvidenceId"`
	ChangedPaths          []string `json:"changedPaths"`
	ChangedSymbols        []string `json:"changedSymbols"`
	ImpactedPaths         []string `json:"impactedPaths"`
	ContractPaths         []string `json:"contractPaths"`
	TestPaths             []string `json:"testPaths"`
	InvariantPaths        []string `json:"invariantPaths"`
	SelectedPaths         []string `json:"selectedPaths"`
	OutstandingFindingIDs []string `json:"outstandingFindingIds"`
	RelevantResolvedIDs   []string `json:"relevantResolvedFindingIds"`
	SelectedFileCount     int      `json:"selectedFileCount"`
	SelectedBytes         int64    `json:"selectedBytes"`
	DeltaPatchSHA256      string   `json:"deltaPatchSha256"`
	ScopeDigest           string   `json:"scopeDigest"`
	Digest                string   `json:"digest"`
}

// ReviewImpactPlanDigest returns the stable identity of an impact plan. The
// digest field itself is cleared so the value is safe to recompute after load.
func ReviewImpactPlanDigest(plan ReviewImpactPlan) (string, error) {
	plan.Digest = ""
	encoded, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ValidReviewImpactPlan checks the bounded shape and content-addressed
// identity of a version 1 Go impact selection.
func ValidReviewImpactPlan(plan ReviewImpactPlan) bool {
	if plan.Version != 1 || plan.Algorithm != "go-impact-v1" || plan.BaselineRunID == "" ||
		plan.BaselineEvidenceID == "" || plan.BaselineSHA == "" || plan.TargetSHA == "" || plan.CurrentEvidenceID == "" ||
		plan.SelectedFileCount != len(plan.SelectedPaths) || plan.SelectedFileCount == 0 || plan.SelectedFileCount > 64 ||
		plan.SelectedBytes < 0 || plan.SelectedBytes > 8<<20 || len(plan.ChangedPaths) == 0 ||
		len(plan.ChangedPaths) > 32 || len(plan.ChangedSymbols) > 256 || len(plan.ImpactedPaths) > 64 ||
		len(plan.ContractPaths) > 64 || len(plan.TestPaths) > 64 || len(plan.InvariantPaths) > 64 ||
		len(plan.OutstandingFindingIDs) > 256 || len(plan.RelevantResolvedIDs) > 256 ||
		!validReviewPlanDigest(plan.DeltaPatchSHA256) || !validReviewPlanDigest(plan.ScopeDigest) || !validReviewPlanDigest(plan.Digest) {
		return false
	}
	for _, paths := range [][]string{plan.ChangedPaths, plan.ImpactedPaths, plan.ContractPaths, plan.TestPaths, plan.InvariantPaths, plan.SelectedPaths} {
		if !sortedUniqueReviewPaths(paths) {
			return false
		}
	}
	for _, values := range [][]string{plan.ChangedSymbols, plan.OutstandingFindingIDs, plan.RelevantResolvedIDs} {
		if !sortedUniqueReviewIDs(values) {
			return false
		}
	}
	selected := make(map[string]bool, len(plan.SelectedPaths))
	for _, path := range plan.SelectedPaths {
		selected[path] = true
	}
	for _, paths := range [][]string{plan.ChangedPaths, plan.ImpactedPaths, plan.ContractPaths, plan.TestPaths, plan.InvariantPaths} {
		for _, path := range paths {
			if !selected[path] {
				return false
			}
		}
	}
	want, err := ReviewImpactPlanDigest(plan)
	return err == nil && want == plan.Digest
}

func sortedUniqueReviewPaths(paths []string) bool {
	for i, value := range paths {
		if !safeReviewPlanPath(value) || (i > 0 && paths[i-1] >= value) {
			return false
		}
	}
	return true
}

func sortedUniqueReviewIDs(values []string) bool {
	for i, value := range values {
		if strings.TrimSpace(value) == "" || (i > 0 && values[i-1] >= value) {
			return false
		}
	}
	return true
}

func safeReviewPlanPath(value string) bool {
	if value == "" || strings.ContainsAny(value, "\\\x00") || strings.HasPrefix(value, "/") || value == "." ||
		(len(value) >= 2 && value[1] == ':' && ((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z'))) {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func validReviewPlanDigest(value string) bool {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}

// ReviewEvidencePlan identifies the exact PR metadata and content-addressed
// source evidence prepared before a reviewer is launched.
type ReviewEvidencePlan struct {
	Version int    `json:"version"`
	RunID   string `json:"runId"`
	// RunPRURL is the exact PR URL stored on the review_run row. PRURL is the
	// canonical provider web URL used to identify the repository and PR.
	RunPRURL   string `json:"runPrUrl"`
	PRURL      string `json:"prUrl"`
	Provider   string `json:"provider"`
	Host       string `json:"host"`
	Repository string `json:"repository"`
	// HeadRepository pins the provider-observed source repository, which can
	// differ from Repository for a fork PR.
	HeadRepository string `json:"headRepository"`
	// WorkspaceRepositoryPath identifies the registered root/child repository
	// whose Git object database supplied this run's immutable evidence. The root
	// repository is represented by ".".
	WorkspaceRepositoryPath string `json:"workspaceRepositoryPath"`
	PRNumber                int    `json:"prNumber"`
	BaseSHA                 string `json:"baseSha"`
	MergeBaseSHA            string `json:"mergeBaseSha"`
	TargetSHA               string `json:"targetSha"`
	TargetTreeSHA           string `json:"targetTreeSha"`
	ArchiveSHA256           string `json:"archiveSha256"`
	SnapshotSHA256          string `json:"snapshotSha256"`
	PatchSHA256             string `json:"patchSha256"`
	GitlinksSHA256          string `json:"gitlinksSha256,omitempty"`
	// SourceRepositoryRoot is the absolute Git repository that supplied the
	// pinned objects. Source bytes are never persisted: reviewers get an
	// ephemeral materialization rebuilt from these exact OIDs. It is a locator,
	// not part of the evidence identity, and is empty on plans captured before
	// payload persistence was removed.
	SourceRepositoryRoot string `json:"sourceRepositoryRoot,omitempty"`
	EvidenceID           string `json:"evidenceId"`
}

// ReviewEvidenceGitlink records an unchanged, uninitialized gitlink as an
// opaque immutable path/mode/OID fact whose nested submodule contents are not
// captured and must never be represented as reviewed files.
type ReviewEvidenceGitlink struct {
	Path            string `json:"path"`
	Mode            string `json:"mode"`
	ObjectType      string `json:"objectType"`
	OID             string `json:"oid"`
	ContentCaptured bool   `json:"contentCaptured"`
	Disclosure      string `json:"disclosure"`
}

// EvidenceCaptureClassification distinguishes deterministic evidence-capture
// blockers from transient failures eligible for bounded retry/backoff.
type EvidenceCaptureClassification string

// Evidence capture failure classifications.
const (
	EvidenceCaptureDeterministic EvidenceCaptureClassification = "deterministic"
	EvidenceCaptureTransient     EvidenceCaptureClassification = "transient"
)

// ReviewEvidenceCaptureState persists the latest failed immutable evidence
// capture for a worker session and PR so the UI exposes an actionable blocked
// or retrying state and auto-review avoids hot-looping while preserving manual
// recovery.
type ReviewEvidenceCaptureState struct {
	SessionID      SessionID                     `json:"sessionId"`
	PRURL          string                        `json:"prUrl"`
	TargetSHA      string                        `json:"targetSha"`
	BaseSHA        string                        `json:"baseSha"`
	Classification EvidenceCaptureClassification `json:"classification" enum:"deterministic,transient"`
	ReasonCode     string                        `json:"reasonCode,omitempty"`
	Reason         string                        `json:"reason"`
	AttemptCount   int                           `json:"attemptCount"`
	Blocked        bool                          `json:"blocked"`
	NextRetryAt    *time.Time                    `json:"nextRetryAt,omitempty"`
	LastFailedAt   time.Time                     `json:"lastFailedAt"`
	UpdatedAt      time.Time                     `json:"updatedAt"`
}

// IsAutoReviewEvidenceCaptureBlocked reports whether a persisted evidence
// capture failure blocks automatic review for (pr.HeadSHA, pr.BaseSHA) at now.
func IsAutoReviewEvidenceCaptureBlocked(state ReviewEvidenceCaptureState, pr PullRequest, now time.Time) (blocked bool, reason string, retryAt time.Time) {
	if state.PRURL == "" || state.PRURL != pr.URL || pr.HeadSHA == "" ||
		state.TargetSHA != pr.HeadSHA || state.BaseSHA != pr.BaseSHA {
		return false, "", time.Time{}
	}
	if state.Blocked || state.Classification == EvidenceCaptureDeterministic {
		return true, "evidence_capture_blocked", time.Time{}
	}
	if state.NextRetryAt != nil && now.Before(*state.NextRetryAt) {
		return true, "evidence_capture_retry_backoff", *state.NextRetryAt
	}
	return false, "", time.Time{}
}

// MatchesRun confirms the persisted evidence belongs to the exact review run
// and canonical PR identity it claims to cover.
func (p ReviewEvidencePlan) MatchesRun(run ReviewRun) bool {
	if p.Version != 1 || p.RunID != run.ID || p.TargetSHA != run.TargetSHA || p.EvidenceID == "" ||
		p.BaseSHA == "" || p.MergeBaseSHA == "" || p.TargetTreeSHA == "" || p.Provider == "" || p.Host == "" || p.Repository == "" || p.HeadRepository == "" || p.WorkspaceRepositoryPath == "" || p.PRNumber <= 0 {
		return false
	}
	if p.RunPRURL != run.PRURL {
		return false
	}
	planPR, err := ParseChangeRequestURL(p.PRURL)
	if err != nil {
		return false
	}
	if !strings.EqualFold(p.Provider, planPR.Provider) || !strings.EqualFold(p.Host, planPR.Host) ||
		!strings.EqualFold(p.Repository, planPR.Repository) || p.PRNumber != planPR.Number {
		return false
	}
	headRepository, err := ParseRepositoryIdentity("https://" + p.Host + "/" + p.HeadRepository)
	if err != nil || !strings.EqualFold(headRepository.Provider, p.Provider) || !strings.EqualFold(headRepository.Host, p.Host) ||
		!strings.EqualFold(headRepository.Namespace+"/"+headRepository.Name, p.HeadRepository) {
		return false
	}
	runPR, err := ParseChangeRequestURL(run.PRURL)
	if err != nil {
		// Some trackers persist an opaque API URL as their run key. The evidence
		// identity is still canonical and was checked above; bind that key exactly.
		return p.RunPRURL == run.PRURL
	}
	return planPR.Key() == runPR.Key() && strings.EqualFold(p.Provider, planPR.Provider) && strings.EqualFold(p.Host, planPR.Host) &&
		strings.EqualFold(p.Repository, planPR.Repository) && p.PRNumber == planPR.Number
}

// AutoReviewRoundBudget is the durable per-PR convergence summary shown to
// owners. Automatic verdict rounds are counted across sessions and heads.
type AutoReviewRoundBudget struct {
	RoundsUsed                int           `json:"roundsUsed"`
	EffectiveLimit            int           `json:"effectiveLimit"`
	LimitSource               string        `json:"limitSource"`
	LimitOverride             *int          `json:"limitOverride,omitempty"`
	Exhausted                 bool          `json:"exhausted"`
	NeedsHuman                bool          `json:"needsHuman"`
	Reason                    string        `json:"reason,omitempty"`
	LatestHeadSHA             string        `json:"latestHeadSha,omitempty"`
	LatestVerdict             ReviewVerdict `json:"latestVerdict,omitempty"`
	LatestReviewRunID         string        `json:"latestReviewRunId,omitempty"`
	LatestAuthorizationReason string        `json:"latestAuthorizationReason,omitempty"`
	LatestAuthorizationAt     *time.Time    `json:"latestAuthorizationAt,omitempty"`
}

// Provider review states are observations from the SCM submission path. They
// never replace the AO review verdict.
const (
	GithubReviewStateApproved         = "APPROVED"
	GithubReviewStateChangesRequested = "CHANGES_REQUESTED"
	GithubReviewStateCommented        = "COMMENTED"
	GithubReviewStateDegraded         = "DEGRADED"
	GithubReviewStatePending          = "PENDING"
	GithubReviewStateBlocked          = "BLOCKED"
	GithubReviewStateLegacyUnverified = "LEGACY_UNVERIFIED"
	GithubReviewStateNotPosted        = "NOT_POSTED"
)

// ReviewTriggerSource identifies who initiated a review pass.
type ReviewTriggerSource string

const (
	// ReviewTriggerManual marks a user-initiated review pass.
	ReviewTriggerManual ReviewTriggerSource = "manual"
	// ReviewTriggerAgent identifies legacy or internal agent-requested passes.
	// The API no longer admits these; automatic dispatch is daemon-owned.
	ReviewTriggerAgent ReviewTriggerSource = "agent"
	// ReviewTriggerAuto marks a daemon-initiated review pass.
	ReviewTriggerAuto ReviewTriggerSource = "auto"
)

// ReviewRunStatus is the lifecycle state of a single review pass.
type ReviewRunStatus = contract.AOReviewRunStatus

// Review run statuses.
const (
	ReviewRunRunning   = contract.AOReviewRunRunning
	ReviewRunComplete  = contract.AOReviewRunComplete
	ReviewRunDelivered = contract.AOReviewRunDelivered
	ReviewRunFailed    = contract.AOReviewRunFailed
	ReviewRunCancelled = contract.AOReviewRunCancelled
)

// ReviewVerdict is the outcome a reviewer reports. The empty verdict marks a
// run that has not produced an outcome yet.
type ReviewVerdict = contract.AOReviewVerdict

// Review verdicts.
const (
	VerdictNone             = contract.AOReviewVerdictNone
	VerdictApproved         = contract.AOReviewVerdictApproved
	VerdictChangesRequested = contract.AOReviewVerdictChangesRequested
)

// CurrentHeadReviewRun is one AO review pass recorded against a PR's current
// head commit, reduced to the fields a derived read model needs.
type CurrentHeadReviewRun struct {
	SessionID SessionID
	Harness   ReviewerHarness
	PRURL     string
	Status    ReviewRunStatus
	Verdict   ReviewVerdict
	Body      string
	ID        string
	CreatedAt time.Time
	// FailedAutoRuns counts every failed auto review pass on this PR head.
	FailedAutoRuns int
	// LatestFailedAutoBody is the body of the most recent non-quota failed
	// auto review pass on this PR head for this harness.
	LatestFailedAutoBody string
	// AutoRetryBlocked reports a cancelled pass, verdict, or permanent auto
	// failure on this PR head for this harness.
	AutoRetryBlocked bool
	// EvidenceCaptureFailed and EvidenceCaptureBlocked report a current-head
	// immutable evidence capture failure (before or without a review run row).
	EvidenceCaptureFailed  bool
	EvidenceCaptureBlocked bool
}

// Auto-review bounded exponential backoff defaults for recoverable failures.
const (
	AutoReviewRetryBaseDelay     = time.Minute
	AutoReviewRetryMaxDelay      = 30 * time.Minute
	AutoReviewEvidenceRetryLimit = 5
)

// AutoReviewFailureClass categorizes a failed auto-review run so recovery
// policy can distinguish transient errors, quota exhaustion, and permanent
// configuration/authentication failures.
type AutoReviewFailureClass string

// Auto-review failure classifications.
const (
	AutoReviewFailureTransient AutoReviewFailureClass = "transient"
	AutoReviewFailureQuota     AutoReviewFailureClass = "quota"
	AutoReviewFailurePermanent AutoReviewFailureClass = "permanent"
)

// ReviewRunQuotaExhaustedBody is the durable review_run body recorded when a
// reviewer Chat turn fails with typed failure_code = 'quota_exhausted'.
const ReviewRunQuotaExhaustedBody = "reviewer Chat turn failed: quota_exhausted"

// Durable review_run bodies recorded when a reviewer Chat turn fails with a
// typed permanent authentication/configuration failure_code.
const (
	ReviewRunAuthRequiredBody       = "reviewer Chat turn failed: auth_required"
	ReviewRunProviderKeyMissingBody = "reviewer Chat turn failed: provider_key_missing"
)

// IsQuotaFailedReviewRun reports whether a failed review run was caused by
// provider quota exhaustion rather than an ordinary review failure.
func IsQuotaFailedReviewRun(run ReviewRun) bool {
	return run.Status == ReviewRunFailed && run.Body == ReviewRunQuotaExhaustedBody
}

// ClassifyAutoReviewFailure classifies a failed review run into quota,
// permanent configuration/authentication, or transient failure.
func ClassifyAutoReviewFailure(run ReviewRun) AutoReviewFailureClass {
	if IsQuotaFailedReviewRun(run) {
		return AutoReviewFailureQuota
	}
	if run.Body == ReviewRunAuthRequiredBody || run.Body == ReviewRunProviderKeyMissingBody {
		return AutoReviewFailurePermanent
	}
	body := strings.ToLower(strings.TrimSpace(run.Body))
	if body == "" {
		return AutoReviewFailureTransient
	}
	permanentMarkers := []string{
		"unknown reviewer harness",
		"does not support chat",
		"invalid api key",
		"invalid_api_key",
		"authentication failed",
		"chat driver requires authentication",
		"unauthorized",
		"forbidden",
		"permission denied",
		"not logged in",
		"login required",
		"missing credentials",
		"invalid configuration",
		"status 401",
		"status 403",
		"http 401",
		"http 403",
	}
	for _, marker := range permanentMarkers {
		if strings.Contains(body, marker) {
			return AutoReviewFailurePermanent
		}
	}
	return AutoReviewFailureTransient
}

// AutoReviewRetryBackoff returns the bounded exponential backoff delay for the
// given 1-based failed auto-review attempt count.
func AutoReviewRetryBackoff(attempt int) time.Duration {
	if attempt <= 1 {
		return AutoReviewRetryBaseDelay
	}
	delay := AutoReviewRetryBaseDelay
	for i := 1; i < attempt; i++ {
		if delay >= AutoReviewRetryMaxDelay/2 {
			return AutoReviewRetryMaxDelay
		}
		delay *= 2
	}
	if delay > AutoReviewRetryMaxDelay {
		return AutoReviewRetryMaxDelay
	}
	return delay
}

// AutoReviewHeadDecision is the shared eligibility and retry/deferral decision
// for automatic review of a single (prURL, targetSHA, harness) tuple.
type AutoReviewHeadDecision struct {
	Blocked      bool
	Permanent    bool
	Reason       string
	RetryAt      time.Time
	AttemptCount int
	Detail       string
}

// EvaluateAutoReviewHead evaluates whether automatic review for (prURL,
// targetSHA, harness) is currently blocked, deferred in backoff, permanently
// blocked by a config/auth error, or eligible to run at now.
//
// Both the auto-review coordinator and the review engine call this function so
// eligibility, backoff, and permanent-failure classification never drift.
func EvaluateAutoReviewHead(
	runs []ReviewRun,
	prURL, targetSHA string,
	harness ReviewerHarness,
	now time.Time,
	ignoreQuotaFailures bool,
) AutoReviewHeadDecision {
	failedAutoRuns := 0
	var latestFailed ReviewRun
	var latestFailedAt time.Time
	hasLatestFailed := false

	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA != targetSHA {
			continue
		}
		if harness != "" && run.Harness != harness && run.Harness != "" {
			continue
		}
		if run.Status == ReviewRunRunning {
			return AutoReviewHeadDecision{Blocked: true, Reason: "review_running"}
		}
		if run.Status == ReviewRunCancelled {
			return AutoReviewHeadDecision{Blocked: true, Reason: "cancelled_same_sha"}
		}
		if run.Verdict == VerdictApproved {
			return AutoReviewHeadDecision{Blocked: true, Reason: "already_approved"}
		}
		if run.Verdict == VerdictChangesRequested {
			return AutoReviewHeadDecision{Blocked: true, Reason: "changes_requested_same_sha"}
		}
		if run.Status == ReviewRunFailed && run.TriggerSource == ReviewTriggerAuto {
			if ignoreQuotaFailures && IsQuotaFailedReviewRun(run) {
				continue
			}
			failedAutoRuns++
			failedAt := run.CreatedAt
			if run.CompletedAt != nil && !run.CompletedAt.IsZero() {
				failedAt = *run.CompletedAt
			}
			if !hasLatestFailed || failedAt.After(latestFailedAt) ||
				(failedAt.Equal(latestFailedAt) && failedAt.IsZero()) {
				latestFailed = run
				latestFailedAt = failedAt
				hasLatestFailed = true
			}
		}
	}

	if failedAutoRuns == 0 {
		return AutoReviewHeadDecision{}
	}

	detail := strings.TrimSpace(latestFailed.Body)
	if ClassifyAutoReviewFailure(latestFailed) == AutoReviewFailurePermanent {
		return AutoReviewHeadDecision{
			Blocked:      true,
			Permanent:    true,
			Reason:       "permanent_review_failure",
			AttemptCount: failedAutoRuns,
			Detail:       detail,
		}
	}

	if !latestFailedAt.IsZero() {
		retryAt := latestFailedAt.Add(AutoReviewRetryBackoff(failedAutoRuns))
		if now.Before(retryAt) {
			return AutoReviewHeadDecision{
				Blocked:      true,
				Reason:       "auto_review_retry_backoff",
				RetryAt:      retryAt,
				AttemptCount: failedAutoRuns,
				Detail:       detail,
			}
		}
	}

	return AutoReviewHeadDecision{
		Blocked:      false,
		AttemptCount: failedAutoRuns,
		Detail:       detail,
	}
}

// ReviewerHandle names one live reviewer pane's runtime handle, independent
// of whether the worker session that spawned it still exists. A reviewer has
// no session row of its own — its identity is this review's id and
// SessionID (the worker it reviews) plus Harness — so the memory diagnostic
// needs this to find it by anything other than walking session roots.
type ReviewerHandle struct {
	ReviewID  string
	SessionID SessionID
	Harness   ReviewerHarness
	HandleID  string
}

// StrictReviewStatus exposes the effective strict full-review enrollment,
// authority readiness, and actionable refusal or hold reasons for one PR.
type StrictReviewStatus struct {
	Enrolled                  bool                                `json:"enrolled"`
	EnrollmentState           string                              `json:"enrollmentState" enum:"disabled,enrolled,paused,blocked,continuity_locked"`
	EffectiveMode             string                              `json:"effectiveMode" enum:"legacy,strict_full,blocked"`
	QualificationProfile      reviewcontract.QualificationProfile `json:"qualificationProfile" enum:"receipt_qualified,structural_only"`
	SourceID                  string                              `json:"sourceId,omitempty"`
	PolicyRevision            string                              `json:"policyRevision,omitempty"`
	PolicyDigest              string                              `json:"policyDigest,omitempty"`
	HoldActive                bool                                `json:"holdActive,omitempty"`
	HoldReason                string                              `json:"holdReason,omitempty"`
	RefusalReason             string                              `json:"refusalReason,omitempty"`
	TrustedReceiptSourceReady bool                                `json:"trustedReceiptSourceReady"`
	QualificationNote         string                              `json:"qualificationNote,omitempty"`
	IncrementalConfigured     bool                                `json:"incrementalConfigured"`
	IncrementalEnabled        bool                                `json:"incrementalEnabled"`
}

// StrictPilotCohortStatus summarizes one configured strict pilot cohort entry
// and its resolved owner policy authority state.
type StrictPilotCohortStatus struct {
	ProjectID            string                              `json:"projectId"`
	PRURL                string                              `json:"prUrl,omitempty"`
	SourceID             string                              `json:"sourceId"`
	QualificationProfile reviewcontract.QualificationProfile `json:"qualificationProfile" enum:"receipt_qualified,structural_only"`
	AuthorityState       string                              `json:"authorityState" enum:"active,missing,revoked,invalid,error"`
	PolicyRevision       string                              `json:"policyRevision,omitempty"`
	PolicyDigest         string                              `json:"policyDigest,omitempty"`
	Error                string                              `json:"error,omitempty"`
}

// StrictReceiptProducerStatus summarizes one configured trusted receipt producer
// and its runtime readiness.
type StrictReceiptProducerStatus struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Mode           string   `json:"mode"`
	Ready          bool     `json:"ready"`
	CoverageUnits  []string `json:"coverageUnits,omitempty"`
	RequiredChecks []string `json:"requiredChecks,omitempty"`
	Error          string   `json:"error,omitempty"`
}

// StrictReceiptRef describes the read-only reference coordinates of a verified
// trusted producer receipt stored by the daemon for a strict review run.
type StrictReceiptRef struct {
	EvidenceID       string   `json:"evidenceId,omitempty"`
	EvidenceIDs      []string `json:"evidenceIds,omitempty"`
	ProducerID       string   `json:"producerId"`
	ProducerKind     string   `json:"producerKind"`
	ReceiptSHA256    string   `json:"receiptSha256"`
	SubjectSHA256    string   `json:"subjectSha256"`
	FindingDigest    string   `json:"findingDigest,omitempty"`
	ComparisonDigest string   `json:"comparisonDigest,omitempty"`
	CoverageUnitIDs  []string `json:"coverageUnitIds,omitempty"`
	SourceKind       string   `json:"sourceKind,omitempty"`
	CreatedAt        string   `json:"createdAt,omitempty"`
}

// StrictPilotSummary exposes daemon-level strict full-review pilot activation,
// owner-controlled enrollment pause state, transport readiness, and cohort status.
type StrictPilotSummary struct {
	Enabled                 bool                                `json:"enabled"`
	QualificationProfile    reviewcontract.QualificationProfile `json:"qualificationProfile" enum:"receipt_qualified,structural_only"`
	RequiredReceiptCoverage []string                            `json:"requiredReceiptCoverage"`
	EnrollmentPaused        bool                                `json:"enrollmentPaused"`
	PauseReason             string                              `json:"pauseReason,omitempty"`
	PauseActor              string                              `json:"pauseActor,omitempty"`
	UpdatedAt               *time.Time                          `json:"updatedAt,omitempty"`
	IncrementalConfigured   bool                                `json:"incrementalConfigured"`
	IncrementalEnabled      bool                                `json:"incrementalEnabled"`
	NativeTransportReady    bool                                `json:"nativeTransportReady"`
	TrustedReceiptReady     bool                                `json:"trustedReceiptReady"`
	ReceiptReadinessError   string                              `json:"receiptReadinessError,omitempty"`
	ReceiptProducers        []StrictReceiptProducerStatus       `json:"receiptProducers,omitempty"`
	QualificationNote       string                              `json:"qualificationNote,omitempty"`
	Cohort                  []StrictPilotCohortStatus           `json:"cohort"`
}

// TrustedReviewReceiptRecord is the durable SQLite storage representation of
// a cryptographically verified receipt bound to one strict review run.
type TrustedReviewReceiptRecord struct {
	RunID                string
	Provider             string
	Host                 string
	Repository           string
	PRNumber             int
	PRURL                string
	BaseSHA              string
	TargetSHA            string
	PlanDigest           string
	PolicyDigest         string
	EvidencePlanID       string
	ProducerID           string
	ProducerKind         string
	KeyID                string
	ReceiptSHA256        string
	SubjectSHA256        string
	FindingDigest        string
	ComparisonDigest     string
	CoverageUnitIDsJSON  string
	VerifiedEvidenceJSON string
	EvidenceIDsJSON      string
	ActiveExposure       bool
	Contained            bool
	SignatureAlg         string
	SignatureBase64      string
	PayloadJSON          string
	SourceKind           string
	CreatedAt            string
}
