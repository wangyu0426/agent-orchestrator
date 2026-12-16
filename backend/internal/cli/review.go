package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

const (
	reviewSubmitRetryWindow   = 30 * time.Second
	reviewSubmitRetryInterval = 250 * time.Millisecond
)

// reviewRun mirrors the daemon's domain.ReviewRun for the CLI client.
type reviewRun struct {
	ID                    string     `json:"id"`
	ReviewID              string     `json:"reviewId"`
	SessionID             string     `json:"sessionId"`
	BatchID               string     `json:"batchId"`
	Harness               string     `json:"harness"`
	PRURL                 string     `json:"prUrl"`
	TargetSHA             string     `json:"targetSha"`
	Status                string     `json:"status"`
	Verdict               string     `json:"verdict"`
	Body                  string     `json:"body"`
	GithubReviewID        string     `json:"githubReviewId"`
	GithubReviewState     string     `json:"githubReviewState,omitempty"`
	GithubReviewAuthor    string     `json:"githubReviewAuthor,omitempty"`
	GithubReviewCommitSHA string     `json:"githubReviewCommitSha,omitempty"`
	GithubReviewError     string     `json:"githubReviewError,omitempty"`
	WorkerHandoff         string     `json:"workerHandoff,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
	DeliveredAt           *time.Time `json:"deliveredAt,omitempty"`
}

type strictReviewStatus struct {
	Enrolled                  bool   `json:"enrolled"`
	EnrollmentState           string `json:"enrollmentState"`
	EffectiveMode             string `json:"effectiveMode"`
	QualificationProfile      string `json:"qualificationProfile,omitempty"`
	SourceID                  string `json:"sourceId,omitempty"`
	PolicyRevision            string `json:"policyRevision,omitempty"`
	PolicyDigest              string `json:"policyDigest,omitempty"`
	HoldActive                bool   `json:"holdActive,omitempty"`
	HoldReason                string `json:"holdReason,omitempty"`
	RefusalReason             string `json:"refusalReason,omitempty"`
	TrustedReceiptSourceReady bool   `json:"trustedReceiptSourceReady"`
	QualificationNote         string `json:"qualificationNote,omitempty"`
	IncrementalEnabled        bool   `json:"incrementalEnabled"`
}

type strictPilotCohortStatus struct {
	ProjectID            string `json:"projectId"`
	PRURL                string `json:"prUrl,omitempty"`
	SourceID             string `json:"sourceId"`
	QualificationProfile string `json:"qualificationProfile,omitempty"`
	AuthorityState       string `json:"authorityState"`
	PolicyRevision       string `json:"policyRevision,omitempty"`
	PolicyDigest         string `json:"policyDigest,omitempty"`
	Error                string `json:"error,omitempty"`
}

type strictReceiptProducerStatus struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Mode           string   `json:"mode"`
	Ready          bool     `json:"ready"`
	CoverageUnits  []string `json:"coverageUnits,omitempty"`
	RequiredChecks []string `json:"requiredChecks,omitempty"`
	Error          string   `json:"error,omitempty"`
}

type strictReceiptRef struct {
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

type strictPilotSummary struct {
	Enabled                 bool                          `json:"enabled"`
	EnrollmentPaused        bool                          `json:"enrollmentPaused"`
	PauseReason             string                        `json:"pauseReason,omitempty"`
	PauseActor              string                        `json:"pauseActor,omitempty"`
	UpdatedAt               *time.Time                    `json:"updatedAt,omitempty"`
	IncrementalEnabled      bool                          `json:"incrementalEnabled"`
	QualificationProfile    string                        `json:"qualificationProfile,omitempty"`
	RequiredReceiptCoverage []string                      `json:"requiredReceiptCoverage"`
	NativeTransportReady    bool                          `json:"nativeTransportReady"`
	TrustedReceiptReady     bool                          `json:"trustedReceiptReady"`
	ReceiptReadinessError   string                        `json:"receiptReadinessError,omitempty"`
	ReceiptProducers        []strictReceiptProducerStatus `json:"receiptProducers,omitempty"`
	QualificationNote       string                        `json:"qualificationNote,omitempty"`
	Cohort                  []strictPilotCohortStatus     `json:"cohort"`
}

type strictPilotStatusResponse struct {
	Pilot strictPilotSummary `json:"pilot"`
}

type strictPilotControl struct {
	EnrollmentPaused bool       `json:"enrollmentPaused"`
	Reason           string     `json:"reason,omitempty"`
	Actor            string     `json:"actor,omitempty"`
	UpdatedAt        *time.Time `json:"updatedAt,omitempty"`
}

type strictPilotControlResponse struct {
	Control strictPilotControl `json:"control"`
}

type ownerReviewPolicyAuthorization struct {
	Method       string    `json:"method"`
	Actor        string    `json:"actor"`
	Reason       string    `json:"reason"`
	AuthorizedAt time.Time `json:"authorizedAt"`
}

type ownerReviewPolicyRevision struct {
	ProjectID        string                         `json:"projectId"`
	SourceID         string                         `json:"sourceId"`
	Sequence         int64                          `json:"sequence"`
	Policy           json.RawMessage                `json:"policy"`
	PolicyPin        reviewcontract.PolicyPin       `json:"policyPin"`
	AcceptanceDigest string                         `json:"acceptanceDigest"`
	PreviousDigest   string                         `json:"previousDigest,omitempty"`
	LineageDigest    string                         `json:"lineageDigest"`
	Authorization    ownerReviewPolicyAuthorization `json:"authorization"`
	CreatedAt        time.Time                      `json:"createdAt"`
	Active           bool                           `json:"active"`
}

type ownerReviewPolicyResponse struct {
	Revision ownerReviewPolicyRevision `json:"revision"`
}

type reviewRunDiagnostics struct {
	Version               int      `json:"version"`
	RunID                 string   `json:"runId"`
	PlanState             string   `json:"planState"`
	PlanMissingReason     string   `json:"planMissingReason,omitempty"`
	PolicyDigest          string   `json:"policyDigest,omitempty"`
	ReviewerHarness       string   `json:"reviewerHarness,omitempty"`
	ReviewedHeadSHA       string   `json:"reviewedHeadSha"`
	Mode                  string   `json:"mode,omitempty"`
	CoverageOutcome       string   `json:"coverageOutcome,omitempty"`
	QualificationProfile  string   `json:"qualificationProfile,omitempty"`
	CoverageEvidenceState string   `json:"coverageEvidenceState,omitempty"`
	DeclaredCoverage      []string `json:"declaredCoverage"`
	VerifiedCoverage      []string `json:"verifiedCoverage"`
	FallbackReason        string   `json:"fallbackReason,omitempty"`
	Verdict               string   `json:"verdict,omitempty"`
	AssessmentState       string   `json:"assessmentState"`
	AssessmentReason      string   `json:"assessmentMissingReason,omitempty"`
	LedgerState           string   `json:"ledgerState"`
	OutstandingFindings   int      `json:"outstandingFindings"`
	ReviewHoldActive      bool     `json:"reviewHoldActive"`
	HoldReason            string   `json:"holdReason,omitempty"`
	BlockingFindings      int      `json:"blockingFindings"`
	AdvisoryFindings      int      `json:"advisoryFindings"`
	HeldFindings          int      `json:"heldFindings"`
	RoundNumber           int      `json:"roundNumber"`
	EscalationReason      string   `json:"escalationReason,omitempty"`
	RuleIDs               []string `json:"ruleIds"`
}

type reviewConvergenceDiagnosticsResponse struct {
	Version         int                    `json:"version"`
	PullRequestURL  string                 `json:"pullRequestUrl"`
	Items           []reviewRunDiagnostics `json:"items"`
	HasMore         bool                   `json:"hasMore"`
	NextBeforeRunID string                 `json:"nextBeforeRunId,omitempty"`
}

type evidenceCaptureState struct {
	SessionID      string     `json:"sessionId"`
	PRURL          string     `json:"prUrl"`
	TargetSHA      string     `json:"targetSha"`
	BaseSHA        string     `json:"baseSha"`
	Classification string     `json:"classification"`
	ReasonCode     string     `json:"reasonCode,omitempty"`
	Reason         string     `json:"reason"`
	Blocked        bool       `json:"blocked"`
	AttemptCount   int        `json:"attemptCount"`
	LastFailedAt   time.Time  `json:"lastFailedAt"`
	NextRetryAt    *time.Time `json:"nextRetryAt,omitempty"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

type reviewState struct {
	PRURL           string                `json:"prUrl"`
	PRNumber        int                   `json:"prNumber"`
	Title           string                `json:"title"`
	TargetSHA       string                `json:"targetSha"`
	Status          string                `json:"status"`
	RoundBudget     *reviewRoundBudget    `json:"roundBudget,omitempty"`
	StrictReview    *strictReviewStatus   `json:"strictReview,omitempty"`
	EvidenceCapture *evidenceCaptureState `json:"evidenceCapture,omitempty"`
	LatestRun       *reviewRun            `json:"latestRun,omitempty"`
	PreviousRun     *reviewRun            `json:"previousRun,omitempty"`
}

type reviewRoundBudget struct {
	RoundsUsed                int        `json:"roundsUsed"`
	EffectiveLimit            int        `json:"effectiveLimit"`
	LimitSource               string     `json:"limitSource"`
	LimitOverride             *int       `json:"limitOverride,omitempty"`
	Exhausted                 bool       `json:"exhausted"`
	NeedsHuman                bool       `json:"needsHuman"`
	Reason                    string     `json:"reason,omitempty"`
	LatestAuthorizationReason string     `json:"latestAuthorizationReason,omitempty"`
	LatestAuthorizationAt     *time.Time `json:"latestAuthorizationAt,omitempty"`
}

type listReviewsResponse struct {
	ReviewerHandleID string        `json:"reviewerHandleId"`
	Reviews          []reviewState `json:"reviews"`
}

// triggerReviewResponse mirrors controllers.TriggerReviewResponse: Created
// reports whether a new pass started, and the runs name which reviewer and
// commit it covers.
type triggerReviewResponse struct {
	Created           bool          `json:"created"`
	AutoInjectEnabled bool          `json:"autoInjectEnabled"`
	Runs              []reviewRun   `json:"runs"`
	Reviews           []reviewState `json:"reviews"`
}

// triggerReviewRequest mirrors controllers.TriggerReviewRequest.
type triggerReviewRequest struct {
	Harness            string             `json:"harness,omitempty"`
	InterfaceMode      string             `json:"interfaceMode,omitempty"`
	AgentConfig        *reviewAgentConfig `json:"agentConfig,omitempty"`
	PRURL              string             `json:"prUrl,omitempty"`
	RejectReviewedHead bool               `json:"rejectReviewedHead,omitempty"`
	Rerun              bool               `json:"rerun,omitempty"`
	EnableAutoInject   bool               `json:"enableAutoInject,omitempty"`
}

// reviewAgentConfig mirrors the model/effort subset of domain.AgentConfig a
// reviewer pass may override.
type reviewAgentConfig struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// reviewRunResponse mirrors controllers.ReviewRunResponse.
type reviewRunResponse struct {
	Review             reviewRun   `json:"review"`
	Reviews            []reviewRun `json:"reviews"`
	ReviewerHandleID   string      `json:"reviewerHandleId"`
	AssessmentAccepted bool        `json:"assessmentAccepted,omitempty"`
}

// submitReviewItem mirrors controllers.SubmitReviewItem.
type submitReviewItem struct {
	RunID          string                     `json:"runId"`
	Verdict        string                     `json:"verdict"`
	Event          string                     `json:"event,omitempty"`
	Body           string                     `json:"body,omitempty"`
	GithubReviewID string                     `json:"githubReviewId,omitempty"`
	Comments       []submitReviewComment      `json:"comments,omitempty"`
	Assessment     *reviewcontract.Assessment `json:"assessment,omitempty"`
}

type submitReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// submitReviewRequest mirrors controllers.SubmitReviewInput.
type submitReviewRequest struct {
	RunID          string                     `json:"runId,omitempty"`
	Verdict        string                     `json:"verdict,omitempty"`
	Event          string                     `json:"event,omitempty"`
	Body           string                     `json:"body,omitempty"`
	GithubReviewID string                     `json:"githubReviewId,omitempty"`
	Comments       []submitReviewComment      `json:"comments,omitempty"`
	Assessment     *reviewcontract.Assessment `json:"assessment,omitempty"`
	Reviews        []submitReviewItem         `json:"reviews,omitempty"`
}

type reviewSubmitOptions struct {
	session    string
	runID      string
	verdict    string
	body       string
	reviewID   string
	event      string
	reviews    string
	assessment string
}

type reviewSessionOptions struct {
	session string
}

type reviewTriggerOptions struct {
	session       string
	prURL         string
	harness       string
	interfaceMode string
	model         string
	effort        string
	rerun         bool
	noInject      bool
}

// envReviewSessionID is set only inside reviewer panes (see
// review.agentLauncher.runtimeEnv). Reviewers review; they never start reviews.
const envReviewSessionID = "AO_REVIEW_SESSION_ID"

// reviewTargetSession resolves the worker session a review command acts on:
// the explicit argument or --session, otherwise the calling AO session.
func reviewTargetSession(args []string, flag string) string {
	if len(args) == 1 {
		return strings.TrimSpace(args[0])
	}
	if session := strings.TrimSpace(flag); session != "" {
		return session
	}
	return strings.TrimSpace(os.Getenv("AO_SESSION_ID"))
}

type reviewListOptions struct {
	json bool
}

type reviewBudgetOptions struct {
	prURL   string
	limit   int
	reason  string
	inherit bool
	json    bool
}

type reviewBudgetResponse struct {
	Budget reviewRoundBudget `json:"budget"`
}

func newReviewCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review",
		Short: "Manage Orchestrator code reviews of a worker's PR",
	}
	cmd.AddCommand(newReviewListCommand(ctx))
	cmd.AddCommand(newReviewSubmitCommand(ctx))
	cmd.AddCommand(newReviewCancelCommand(ctx))
	cmd.AddCommand(newReviewTriggerCommand(ctx))
	cmd.AddCommand(newReviewBudgetCommand(ctx))
	cmd.AddCommand(newReviewConvergenceCommand(ctx))
	cmd.AddCommand(newReviewStrictPilotCommand(ctx))
	cmd.AddCommand(newReviewAuthorityCommand(ctx))
	cmd.AddCommand(newReviewHoldCommand(ctx))
	cmd.AddCommand(newReviewReceiptCommand(ctx))
	return cmd
}

func newReviewBudgetCommand(ctx *commandContext) *cobra.Command {
	var opts reviewBudgetOptions
	cmd := &cobra.Command{
		Use:   "budget <worker-session-id>",
		Short: "Authorize more automatic review rounds for one PR",
		Long:  "Record an owner-authored per-PR round limit and reason. Raising an exhausted budget explicitly resumes automatic review for that PR.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if callerSession() != "" {
				return usageError{errors.New("automatic review round authorization is owner-only; run it from a local operator shell")}
			}
			token, err := config.AutoReviewRoundOwnerToken()
			if err != nil {
				return err
			}
			if token == "" {
				return usageError{errors.New("configure AO_AUTO_REVIEW_ROUND_OWNER_TOKEN in the daemon and local operator shell to authorize this change")}
			}
			session := strings.TrimSpace(args[0])
			if session == "" || strings.TrimSpace(opts.prURL) == "" {
				return usageError{errors.New("worker session id and --pr are required")}
			}
			if strings.TrimSpace(opts.reason) == "" {
				return usageError{errors.New("--reason is required and is recorded with the authorization")}
			}
			if opts.inherit == cmd.Flags().Changed("limit") {
				return usageError{errors.New("provide exactly one of --limit or --inherit")}
			}
			var limit *int
			if !opts.inherit {
				if opts.limit < 1 {
					return usageError{errors.New("--limit must be a positive integer")}
				}
				limit = &opts.limit
			}
			body := struct {
				PullRequestURL string `json:"pullRequestUrl"`
				Limit          *int   `json:"limit,omitempty"`
				Reason         string `json:"reason"`
			}{PullRequestURL: strings.TrimSpace(opts.prURL), Limit: limit, Reason: strings.TrimSpace(opts.reason)}
			var res reviewBudgetResponse
			path := "/api/v1/sessions/" + url.PathEscape(session) + "/reviews/round-budget"
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPut, path, body, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return writeReviewBudget(cmd, res.Budget)
		},
	}
	cmd.Flags().StringVar(&opts.prURL, "pr", "", "Tracked pull request URL (required)")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "New positive per-PR round limit")
	cmd.Flags().BoolVar(&opts.inherit, "inherit", false, "Remove the per-PR override and inherit project/global config")
	cmd.Flags().StringVar(&opts.reason, "reason", "", "Required owner reason recorded in the audit history")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output the budget as JSON")
	return cmd
}

func writeReviewBudget(cmd *cobra.Command, budget reviewRoundBudget) error {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Automatic review rounds: %d/%d used (source: %s)\n", budget.RoundsUsed, budget.EffectiveLimit, budget.LimitSource); err != nil {
		return err
	}
	if budget.NeedsHuman {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Needs owner action: %s\n", budget.Reason)
		return err
	}
	if budget.LatestAuthorizationReason != "" {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Latest authorization: %s\n", budget.LatestAuthorizationReason)
		return err
	}
	return nil
}

func newReviewListCommand(ctx *commandContext) *cobra.Command {
	var opts reviewListOptions
	cmd := &cobra.Command{
		Use:     "ls [worker-session-id]",
		Aliases: []string{"list"},
		Short:   "List reviews for a worker session (default: this session)",
		Args:    atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			session := reviewTargetSession(args, "")
			if session == "" {
				return usageError{errors.New("usage: worker session id is required outside an Orchestrator-managed session")}
			}
			var res listReviewsResponse
			path := "sessions/" + url.PathEscape(session) + "/reviews"
			if err := ctx.getJSON(cmd.Context(), path, &res); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return writeReviewList(cmd, session, res)
		},
	}
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output reviews as JSON")
	return cmd
}

func newReviewSubmitCommand(ctx *commandContext) *cobra.Command {
	var opts reviewSubmitOptions
	cmd := &cobra.Command{
		Use:   "submit [worker-session-id]",
		Short: "Record a reviewer's result for a worker's PR",
		Args:  atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctx.submitReview(cmd, args, opts)
		},
	}
	// Reviewer agents routinely spell flags with underscores (--review_id) rather
	// than hyphens (--review-id); normalize so both resolve to the same flag.
	cmd.Flags().SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		return pflag.NormalizedName(strings.ReplaceAll(name, "_", "-"))
	})
	cmd.Flags().StringVar(&opts.session, "session", "", "Worker session id (or pass it as the positional argument)")
	cmd.Flags().StringVar(&opts.runID, "run", "", "Review run id (required)")
	cmd.Flags().StringVar(&opts.verdict, "verdict", "", "Review verdict: approved or changes_requested (required)")
	cmd.Flags().StringVar(&opts.body, "body", "", "Review body: a path to a Markdown file, or - to read from stdin (so nothing is written into the worktree)")
	cmd.Flags().StringVar(&opts.reviewID, "review-id", "", "Id of the GitHub PR review just posted (the .id from the gh api POST that created the review)")
	cmd.Flags().StringVar(&opts.event, "event", "", "Native GitHub review event when daemon App submission is enabled: APPROVE, REQUEST_CHANGES, or COMMENT")
	cmd.Flags().StringVar(&opts.reviews, "reviews", "", "JSON review results array or object: a path, or - to read from stdin")
	cmd.Flags().StringVar(&opts.assessment, "assessment", "", "Typed v1 assessment JSON: a path, or - to read from stdin")
	return cmd
}

func (c *commandContext) submitReview(cmd *cobra.Command, args []string, opts reviewSubmitOptions) error {
	session := strings.TrimSpace(opts.session)
	if len(args) == 1 {
		session = strings.TrimSpace(args[0])
	}
	if session == "" {
		return usageError{errors.New("usage: worker session id is required (positional or --session)")}
	}
	if strings.TrimSpace(opts.reviews) != "" {
		return c.submitReviewBatch(cmd, session, opts)
	}
	runID := strings.TrimSpace(opts.runID)
	if runID == "" {
		return usageError{errors.New("usage: --run is required")}
	}
	verdict := strings.TrimSpace(opts.verdict)
	if verdict == "" {
		return usageError{errors.New("usage: --verdict is required (approved or changes_requested)")}
	}
	var body string
	if path := strings.TrimSpace(opts.body); path != "" {
		var raw []byte
		var err error
		if path == "-" {
			// Read the review from stdin so the reviewer never has to write a file
			// into its checkout (where it could be committed onto the worker branch).
			raw, err = io.ReadAll(cmd.InOrStdin())
		} else {
			raw, err = os.ReadFile(path)
		}
		if err != nil {
			return usageError{fmt.Errorf("read review body: %w", err)}
		}
		body = string(raw)
	}
	var assessment *reviewcontract.Assessment
	if path := strings.TrimSpace(opts.assessment); path != "" {
		if path == "-" && strings.TrimSpace(opts.body) == "-" {
			return usageError{errors.New("usage: --body - and --assessment - cannot both read from stdin")}
		}
		raw, err := readReviewInput(cmd, path, "review assessment")
		if err != nil {
			return err
		}
		assessment = new(reviewcontract.Assessment)
		if err := json.Unmarshal(raw, assessment); err != nil {
			return usageError{fmt.Errorf("decode review assessment JSON: %w", err)}
		}
	}
	reviewID := strings.TrimSpace(opts.reviewID)
	path := "sessions/" + url.PathEscape(session) + "/reviews/submit"
	var res reviewRunResponse
	if err := c.postReviewJSON(cmd.Context(), path, submitReviewRequest{RunID: runID, Verdict: verdict, Event: strings.TrimSpace(opts.event), Body: body, GithubReviewID: reviewID, Assessment: assessment}, &res); err != nil {
		return err
	}
	// Strict assessment submissions may have committed a verdict, recorded a
	// hold, or remain pending when native credentials are unavailable.
	if strings.TrimSpace(res.Review.ID) == "" || (res.AssessmentAccepted && assessment == nil) || (!res.AssessmentAccepted && strings.TrimSpace(res.Review.Verdict) == "") {
		return fmt.Errorf("daemon returned empty review result for %s", session)
	}
	if res.AssessmentAccepted {
		return writeStrictAssessmentOutcome(cmd.OutOrStdout(), res.Review)
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "recorded %s review for %s%s\n", res.Review.Verdict, session, providerReviewSuffix(res.Review))
	return err
}

func (c *commandContext) submitReviewBatch(cmd *cobra.Command, session string, opts reviewSubmitOptions) error {
	if strings.TrimSpace(opts.runID) != "" || strings.TrimSpace(opts.verdict) != "" || strings.TrimSpace(opts.body) != "" || strings.TrimSpace(opts.reviewID) != "" || strings.TrimSpace(opts.event) != "" || strings.TrimSpace(opts.assessment) != "" {
		return usageError{errors.New("usage: --reviews cannot be combined with --run, --verdict, --event, --body, --assessment, or --review-id")}
	}
	reviews, err := readReviewItems(cmd, strings.TrimSpace(opts.reviews))
	if err != nil {
		return err
	}
	path := "sessions/" + url.PathEscape(session) + "/reviews/submit"
	var res reviewRunResponse
	if err := c.postReviewJSON(cmd.Context(), path, submitReviewRequest{Reviews: reviews}, &res); err != nil {
		return err
	}
	// Batch success is the recorded runs array. Strict assessments can return a
	// committed verdict, a no-verdict hold, or a pending candidate; legacy
	// results still require a verdict.
	assessmentRuns := make(map[string]bool, len(reviews))
	for _, item := range reviews {
		assessmentRuns[item.RunID] = item.Assessment != nil
	}
	returned := res.Reviews
	if len(returned) == 0 && strings.TrimSpace(res.Review.ID) != "" {
		returned = []reviewRun{res.Review}
	}
	acceptedAssessments := 0
	if len(returned) > 0 {
		for _, run := range returned {
			if strings.TrimSpace(run.ID) == "" {
				return fmt.Errorf("daemon returned empty review result for %s", session)
			}
			if assessmentRuns[run.ID] {
				acceptedAssessments++
			} else if strings.TrimSpace(run.Verdict) == "" {
				return fmt.Errorf("daemon returned empty review result for %s", session)
			}
		}
	} else if strings.TrimSpace(res.Review.ID) == "" || (!res.AssessmentAccepted && strings.TrimSpace(res.Review.Verdict) == "") {
		return fmt.Errorf("daemon returned empty review result for %s", session)
	}
	count := len(res.Reviews)
	if count == 0 {
		count = len(returned)
	}
	if acceptedAssessments > 0 {
		if !res.AssessmentAccepted {
			return fmt.Errorf("daemon did not confirm assessment acceptance for %s", session)
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "recorded %d review(s) for %s\n", count, session); err != nil {
			return err
		}
		for _, run := range returned {
			if assessmentRuns[run.ID] {
				if err := writeStrictAssessmentOutcome(cmd.OutOrStdout(), run); err != nil {
					return err
				}
				continue
			}
			if run.GithubReviewState != "" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  run %s%s%s\n", run.ID, providerReviewSuffix(run), workerReviewSuffix(run)); err != nil {
					return err
				}
			}
		}
		return nil
	} else if res.AssessmentAccepted {
		return fmt.Errorf("daemon confirmed an assessment that was not returned for %s", session)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "recorded %d review(s) for %s\n", count, session)
	if err != nil {
		return err
	}
	for _, run := range res.Reviews {
		if run.GithubReviewState == "" {
			continue
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  run %s%s\n", run.ID, providerReviewSuffix(run)+workerReviewSuffix(run)); err != nil {
			return err
		}
	}
	return nil
}

func writeStrictAssessmentOutcome(out io.Writer, run reviewRun) error {
	switch {
	case strings.TrimSpace(run.Verdict) != "":
		_, err := fmt.Fprintf(out, "recorded %s strict assessment for run %s%s%s\n",
			run.Verdict, run.ID, providerReviewSuffix(run), workerReviewSuffix(run))
		return err
	case run.Status == "complete" || run.Status == "delivered":
		_, err := fmt.Fprintf(out, "recorded strict assessment hold for run %s%s%s\n",
			run.ID, providerReviewSuffix(run), workerReviewSuffix(run))
		return err
	default:
		_, err := fmt.Fprintf(out, "accepted strict assessment for run %s; qualification pending\n", run.ID)
		return err
	}
}

func providerReviewSuffix(run reviewRun) string {
	switch run.GithubReviewState {
	case "APPROVED", "CHANGES_REQUESTED", "COMMENTED":
		return fmt.Sprintf("; verified GitHub state %s by %s on %s", run.GithubReviewState, run.GithubReviewAuthor, shortReviewSHA(run.GithubReviewCommitSHA))
	case "PENDING":
		return "; GitHub review publication pending"
	case "DEGRADED":
		return "; native GitHub review degraded: " + run.GithubReviewError
	case "BLOCKED":
		return "; native GitHub review blocked: " + run.GithubReviewError
	case "LEGACY_UNVERIFIED":
		return "; legacy GitHub review was recorded without daemon verification"
	case "NOT_POSTED":
		return "; no GitHub review was posted"
	default:
		return ""
	}
}

func workerReviewSuffix(run reviewRun) string {
	if run.WorkerHandoff == "" || run.WorkerHandoff == "not_required" {
		return ""
	}
	return "; worker handoff " + strings.ReplaceAll(run.WorkerHandoff, "_", " ")
}

// postReviewJSON retries only transport-level daemon unavailability. The
// service accepts an identical completed result idempotently, so replay is safe
// even when a connection drops after the daemon committed the first request.
// Validation/API errors still return immediately and are never retried.
func (c *commandContext) postReviewJSON(ctx context.Context, path string, body submitReviewRequest, out *reviewRunResponse) error {
	retryCtx, cancel := context.WithTimeout(ctx, reviewSubmitRetryWindow)
	defer cancel()

	var lastErr error
	for {
		err := c.postJSON(retryCtx, path, body, out)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, errDaemonUnavailable) {
			return err
		}
		lastErr = err
		if retryCtx.Err() != nil {
			return fmt.Errorf("%w; could not confirm the review result after retrying for %s. It may already be recorded; retry with the same review results", lastErr, reviewSubmitRetryWindow)
		}

		// Deps.Sleep keeps this loop deterministic in unit tests. The short
		// interval bounds cancellation latency without adding a retry goroutine.
		c.deps.Sleep(reviewSubmitRetryInterval)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if retryCtx.Err() != nil {
			return fmt.Errorf("%w; could not confirm the review result after retrying for %s. It may already be recorded; retry with the same review results", lastErr, reviewSubmitRetryWindow)
		}
	}
}

func newReviewCancelCommand(ctx *commandContext) *cobra.Command {
	var opts reviewSessionOptions
	cmd := &cobra.Command{
		Use:     "cancel [worker-session-id]",
		Aliases: []string{"stop"},
		Short:   "Cancel every running review for a worker's PR (default: this session)",
		Args:    atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctx.stopReview(cmd, args, opts)
		},
	}
	cmd.Flags().StringVar(&opts.session, "session", "", "Worker session id (or pass it as the positional argument)")
	return cmd
}

func newReviewTriggerCommand(ctx *commandContext) *cobra.Command {
	var opts reviewTriggerOptions
	cmd := &cobra.Command{
		Use:     "trigger [worker-session-id]",
		Aliases: []string{"execute", "restart"},
		Short:   "Request an Orchestrator review of a worker's PR from a human shell",
		Long: `Request an independent Orchestrator reviewer on the worker session's open PR heads from a human operator shell.

With no session argument the calling session is selected. Agent-originated
trigger attempts are rejected; unattended reviews are scheduled by the daemon
under the existing automatic-review policy. Orchestrator fetches the session's
PRs fresh from the provider first, so the pass reviews the commit really on the
PR. Right after opening a PR, pass --pr <url>: Orchestrator attaches it to the
session if it does not track it yet (never taking it from another active
session) and reviews only it. The reviewer defaults to the session's reviewer
choice, then the project's reviewer config, then the project's default worker
agent and model; --agent, --model, and --effort override it for this pass only.
Use --interface tui to force the native terminal Reviewer instead of the Chat
reviewer interface (useful for explicit sandbox and proxy validation).

A head that is already being reviewed, or already has a review, is not reviewed
again: the command fails and says why. Pass --rerun to review the same commit
again, or to add a different --agent alongside one that is still running.

The worker session's review auto-inject is turned on so the reviewer's inline
review comments are delivered to the worker; pass --no-inject to leave that
setting unchanged. Orchestrator's review is internal: an approval is not a
GitHub approval and does not authorize merging.`,
		Args: atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			return ctx.triggerReview(cmd, args, opts)
		},
	}
	f := cmd.Flags()
	f.SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "agent" {
			name = "harness"
		}
		return pflag.NormalizedName(name)
	})
	f.StringVar(&opts.session, "session", "", "Worker session id (or pass it positionally; default: this Orchestrator-managed session)")
	f.StringVar(&opts.prURL, "pr", "", "Review only this pull request URL, attaching it to the session if Orchestrator does not track it yet (default: every eligible PR on the session)")
	f.StringVar(&opts.harness, "harness", "", "Reviewer agent / --agent for this pass only (e.g. claude-code, codex)")
	f.StringVar(&opts.interfaceMode, "interface", "", "Reviewer interface for this pass: tui or chat (default: existing reviewer interface or adapter default)")
	f.StringVar(&opts.model, "model", "", "Reviewer model for this pass only")
	f.StringVar(&opts.effort, "effort", "", "Reviewer reasoning effort for this pass only")
	f.BoolVar(&opts.rerun, "rerun", false, "Review heads that already have a review again, or add another reviewer alongside a running one")
	f.BoolVar(&opts.noInject, "no-inject", false, "Leave the session's review auto-inject setting unchanged")
	return cmd
}

func (c *commandContext) triggerReview(cmd *cobra.Command, args []string, opts reviewTriggerOptions) error {
	if strings.TrimSpace(os.Getenv(envReviewSessionID)) != "" {
		return usageError{errors.New("ao review trigger cannot run inside a reviewer: reviewers review the requested PR and submit with `ao review submit`; they never start reviews")}
	}
	mode := strings.TrimSpace(opts.interfaceMode)
	if mode != "" && mode != "tui" && mode != "chat" {
		return usageError{errors.New("usage: --interface must be tui or chat")}
	}
	session := reviewTargetSession(args, opts.session)
	if session == "" {
		return usageError{errors.New("usage: worker session id is required (positional or --session) outside an Orchestrator-managed session")}
	}
	req := triggerReviewRequest{
		Harness:            strings.TrimSpace(opts.harness),
		InterfaceMode:      mode,
		PRURL:              strings.TrimSpace(opts.prURL),
		RejectReviewedHead: !opts.rerun,
		Rerun:              opts.rerun,
		EnableAutoInject:   !opts.noInject,
	}
	if model, effort := strings.TrimSpace(opts.model), strings.TrimSpace(opts.effort); model != "" || effort != "" {
		req.AgentConfig = &reviewAgentConfig{Model: model, Effort: effort}
	}
	path := "sessions/" + url.PathEscape(session) + "/reviews/trigger"
	var res triggerReviewResponse
	if err := c.postJSON(cmd.Context(), path, req, &res); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if !res.Created {
		// Only reachable from an older daemon that ignores the same-commit
		// policy; a current daemon answers 409 instead.
		_, err := fmt.Fprintf(out, "reused the existing review for %s\n", session)
		return err
	}
	if _, err := fmt.Fprintf(out, "started a new review for %s\n", session); err != nil {
		return err
	}
	for _, run := range startedRuns(res) {
		if _, err := fmt.Fprintf(out, "  %s reviewing %s at %s (run %s)\n", run.Harness, run.PRURL, shortReviewSHA(run.TargetSHA), run.ID); err != nil {
			return err
		}
	}
	switch {
	case res.AutoInjectEnabled:
		_, err := fmt.Fprintf(out, "turned on review auto-inject for %s; the reviewer's comments will be delivered to the session, and `ao review ls` shows the verdict\n", session)
		return err
	case opts.noInject:
		_, err := fmt.Fprintf(out, "left review auto-inject unchanged for %s; check results with `ao review ls %s`\n", session, session)
		return err
	}
	return nil
}

// startedRuns returns the running passes on the PR heads the trigger covered.
func startedRuns(res triggerReviewResponse) []reviewRun {
	var out []reviewRun
	for _, review := range res.Reviews {
		if review.LatestRun != nil && review.LatestRun.Status == "running" {
			out = append(out, *review.LatestRun)
		}
	}
	return out
}

func shortReviewSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func (c *commandContext) stopReview(cmd *cobra.Command, args []string, opts reviewSessionOptions) error {
	session := reviewTargetSession(args, opts.session)
	if session == "" {
		return usageError{errors.New("usage: worker session id is required (positional or --session) outside an Orchestrator-managed session")}
	}
	path := "sessions/" + url.PathEscape(session) + "/reviews/cancel"
	if err := c.postJSON(cmd.Context(), path, struct{}{}, nil); err != nil {
		return err
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "cancelled review for %s\n", session)
	return err
}

func writeReviewList(cmd *cobra.Command, session string, res listReviewsResponse) error {
	out := cmd.OutOrStdout()
	if len(res.Reviews) == 0 {
		_, err := fmt.Fprintf(out, "No reviews found for %s.\n", session)
		return err
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "PR\tSTATUS\tVERDICT\tMODE\tROUNDS\tLIMIT SOURCE\tBUDGET STATUS\tTITLE"); err != nil {
		return err
	}
	var strictNotes []string
	var evidenceNotes []string
	for _, review := range res.Reviews {
		verdict := "-"
		if review.LatestRun != nil && review.LatestRun.Verdict != "" {
			verdict = review.LatestRun.Verdict
		} else if review.EvidenceCapture != nil {
			if review.EvidenceCapture.Blocked {
				verdict = "evidence_blocked"
			} else {
				verdict = "evidence_retrying"
			}
		}
		mode := "legacy"
		if review.StrictReview != nil && review.StrictReview.EffectiveMode != "" {
			mode = review.StrictReview.EffectiveMode
		}
		rounds, limitSource, budgetStatus := "-", "-", ""
		if review.RoundBudget != nil {
			rounds = fmt.Sprintf("%d/%d", review.RoundBudget.RoundsUsed, review.RoundBudget.EffectiveLimit)
			limitSource = review.RoundBudget.LimitSource
			if review.RoundBudget.NeedsHuman {
				budgetStatus = review.RoundBudget.Reason
			}
		}
		if _, err := fmt.Fprintf(tw, "#%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", review.PRNumber, review.Status, verdict, mode, rounds, limitSource, budgetStatus, review.Title); err != nil {
			return err
		}
		if s := review.StrictReview; s != nil && (s.Enrolled || s.EnrollmentState != "disabled" || s.HoldActive || s.RefusalReason != "") {
			note := fmt.Sprintf("#%d strict: state=%s mode=%s profile=%s receiptReady=%t incremental=%t",
				review.PRNumber, s.EnrollmentState, mode, emptyDash(s.QualificationProfile), s.TrustedReceiptSourceReady, s.IncrementalEnabled)
			if s.SourceID != "" {
				note += " source=" + s.SourceID
			}
			if s.PolicyRevision != "" {
				note += " revision=" + s.PolicyRevision
			}
			if s.HoldReason != "" {
				note += " hold=" + s.HoldReason
			}
			if s.RefusalReason != "" {
				note += " refusal=" + s.RefusalReason
			}
			strictNotes = append(strictNotes, note)
		}
		if ec := review.EvidenceCapture; ec != nil {
			state := "retrying"
			if ec.Blocked {
				state = "blocked"
			}
			note := fmt.Sprintf("#%d evidence: state=%s classification=%s attempts=%d",
				review.PRNumber, state, ec.Classification, ec.AttemptCount)
			if ec.ReasonCode != "" {
				note += " code=" + ec.ReasonCode
			}
			if ec.NextRetryAt != nil && !ec.Blocked {
				note += " nextRetry=" + ec.NextRetryAt.UTC().Format(time.RFC3339)
			}
			if ec.Reason != "" {
				note += " reason=" + ec.Reason
			}
			evidenceNotes = append(evidenceNotes, note)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, note := range strictNotes {
		if _, err := fmt.Fprintln(out, note); err != nil {
			return err
		}
	}
	for _, note := range evidenceNotes {
		if _, err := fmt.Fprintln(out, note); err != nil {
			return err
		}
	}
	return nil
}

func requireReviewPolicyOwnerToken() (string, error) {
	if callerSession() != "" {
		return "", usageError{errors.New("strict review pilot and owner authority controls are owner-only; run them from a local operator shell")}
	}
	token, err := config.ReviewPolicyOwnerToken()
	if err != nil {
		return "", err
	}
	if token == "" {
		return "", usageError{errors.New("configure AO_REVIEW_POLICY_OWNER_TOKEN in the daemon and local operator shell to authorize this action")}
	}
	return token, nil
}

func newReviewConvergenceCommand(ctx *commandContext) *cobra.Command {
	var prURL string
	var limit int
	var before string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "convergence [worker-session-id]",
		Short: "Inspect persisted review convergence diagnostics for a PR",
		Args:  atMostOneArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			session := reviewTargetSession(args, "")
			if session == "" {
				return usageError{errors.New("usage: worker session id is required outside an Orchestrator-managed session")}
			}
			trimmedPR := strings.TrimSpace(prURL)
			if trimmedPR == "" {
				return usageError{errors.New("--pr is required")}
			}
			query := url.Values{}
			query.Set("prUrl", trimmedPR)
			if limit > 0 {
				query.Set("limit", fmt.Sprintf("%d", limit))
			}
			if trimmedBefore := strings.TrimSpace(before); trimmedBefore != "" {
				query.Set("beforeRunId", trimmedBefore)
			}
			path := "sessions/" + url.PathEscape(session) + "/reviews/convergence?" + query.Encode()
			var res reviewConvergenceDiagnosticsResponse
			if err := ctx.getJSON(cmd.Context(), path, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			out := cmd.OutOrStdout()
			if len(res.Items) == 0 {
				_, err := fmt.Fprintf(out, "No convergence diagnostics found for %s.\n", res.PullRequestURL)
				return err
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "RUN\tROUND\tMODE\tPROFILE\tCOVERAGE\tDECLARED\tVERIFIED\tVERDICT\tHOLD\tOUTSTANDING\tBLOCKING\tHEAD"); err != nil {
				return err
			}
			for _, item := range res.Items {
				verdict := item.Verdict
				if verdict == "" {
					verdict = "-"
				}
				mode := item.Mode
				if mode == "" {
					mode = "-"
				}
				coverage := item.CoverageOutcome
				if coverage == "" {
					coverage = "-"
				}
				hold := "no"
				if item.ReviewHoldActive {
					hold = "yes"
					if item.HoldReason != "" {
						hold = item.HoldReason
					}
				}
				if _, err := fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
					item.RunID, item.RoundNumber, mode, emptyDash(item.QualificationProfile), coverage,
					coverageIDs(item.DeclaredCoverage), coverageIDs(item.VerifiedCoverage), verdict, hold,
					item.OutstandingFindings, item.BlockingFindings, item.ReviewedHeadSHA); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&prURL, "pr", "", "Tracked pull request URL (required)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum diagnostic runs to return (1-50)")
	cmd.Flags().StringVar(&before, "before", "", "Return runs before this run id")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output diagnostics as JSON")
	return cmd
}

func coverageIDs(ids []string) string {
	if len(ids) == 0 {
		return "-"
	}
	return strings.Join(ids, ",")
}

func newReviewStrictPilotCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "strict-pilot",
		Short: "Inspect and control owner opt-in Strict Full Review pilot enrollment",
	}
	cmd.AddCommand(newReviewStrictPilotStatusCommand(ctx))
	cmd.AddCommand(newReviewStrictPilotMutateCommand(ctx, "stop", "Pause new strict full review enrollment while preserving in-flight obligations", "/api/v1/reviews/strict-pilot/stop"))
	cmd.AddCommand(newReviewStrictPilotMutateCommand(ctx, "resume", "Resume new strict full review enrollment for the configured cohort", "/api/v1/reviews/strict-pilot/resume"))
	return cmd
}

func newReviewStrictPilotStatusCommand(ctx *commandContext) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show strict full-review pilot status, readiness, and cohort authority",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			var res strictPilotStatusResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodGet, "/api/v1/reviews/strict-pilot", nil, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			p := res.Pilot
			out := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(out, "Strict pilot enabled: %t\nQualification profile: %s\nRequired deterministic receipt coverage: %s\nEnrollment paused: %t\nIncremental selection: %t\nNative transport ready: %t\nTrusted receipt source ready: %t\n",
				p.Enabled, emptyDash(p.QualificationProfile), coverageIDs(p.RequiredReceiptCoverage), p.EnrollmentPaused, p.IncrementalEnabled, p.NativeTransportReady, p.TrustedReceiptReady); err != nil {
				return err
			}
			if p.PauseReason != "" {
				if _, err := fmt.Fprintf(out, "Pause reason: %s (actor: %s)\n", p.PauseReason, p.PauseActor); err != nil {
					return err
				}
			}
			if p.QualificationNote != "" {
				if _, err := fmt.Fprintf(out, "Qualification note: %s\n", p.QualificationNote); err != nil {
					return err
				}
			}
			if p.ReceiptReadinessError != "" {
				if _, err := fmt.Fprintf(out, "Receipt readiness error: %s\n", p.ReceiptReadinessError); err != nil {
					return err
				}
			}
			if len(p.ReceiptProducers) > 0 {
				ptw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				if _, err := fmt.Fprintln(ptw, "PRODUCER\tKIND\tMODE\tREADY\tERROR"); err != nil {
					return err
				}
				for _, rp := range p.ReceiptProducers {
					if _, err := fmt.Fprintf(ptw, "%s\t%s\t%s\t%t\t%s\n", rp.ID, rp.Kind, rp.Mode, rp.Ready, rp.Error); err != nil {
						return err
					}
				}
				if err := ptw.Flush(); err != nil {
					return err
				}
			}
			if len(p.Cohort) == 0 {
				_, err := fmt.Fprintln(out, "Cohort: empty (default off)")
				return err
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "PROJECT\tPR\tSOURCE\tAUTHORITY\tREVISION\tERROR"); err != nil {
				return err
			}
			for _, entry := range p.Cohort {
				pr := entry.PRURL
				if pr == "" {
					pr = "(project cohort)"
				}
				rev := entry.PolicyRevision
				if rev == "" {
					rev = "-"
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					entry.ProjectID, pr, entry.SourceID, entry.AuthorityState, rev, entry.Error); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output status as JSON")
	return cmd
}

func newReviewStrictPilotMutateCommand(ctx *commandContext, name, short, path string) *cobra.Command {
	var reason string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   name,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			trimmedReason := strings.TrimSpace(reason)
			if trimmedReason == "" {
				return usageError{errors.New("--reason is required and is recorded in the strict pilot audit log")}
			}
			body := struct {
				AuthorizationReason string `json:"authorizationReason"`
			}{AuthorizationReason: trimmedReason}
			var res strictPilotControlResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPost, path, body, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Strict pilot enrollment paused: %t (actor: %s, reason: %s)\n",
				res.Control.EnrollmentPaused, res.Control.Actor, res.Control.Reason)
			return err
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "Required owner authorization reason")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output result as JSON")
	return cmd
}

func newReviewAuthorityCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "authority",
		Short: "Inspect, register, or revoke owner-authorized strict review policy sources",
	}
	cmd.AddCommand(newReviewAuthorityInspectCommand(ctx))
	cmd.AddCommand(newReviewAuthorityRegisterCommand(ctx))
	cmd.AddCommand(newReviewAuthorityRevokeCommand(ctx))
	return cmd
}

func newReviewAuthorityInspectCommand(ctx *commandContext) *cobra.Command {
	var sourceID string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "inspect <project-id>",
		Short: "Inspect the current owner-authorized review policy revision for a source",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			project := strings.TrimSpace(args[0])
			source := strings.TrimSpace(sourceID)
			if project == "" || source == "" {
				return usageError{errors.New("project id and --source are required")}
			}
			path := "/api/v1/projects/" + url.PathEscape(project) + "/review-authority/" + url.PathEscape(source)
			var res ownerReviewPolicyResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodGet, path, nil, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			r := res.Revision
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Project: %s\nSource: %s\nSequence: %d\nActive: %t\nPolicy digest: %s\nAcceptance digest: %s\nLineage digest: %s\nReason: %s\n",
				r.ProjectID, r.SourceID, r.Sequence, r.Active, r.PolicyPin.Digest, r.AcceptanceDigest, r.LineageDigest, r.Authorization.Reason)
			return err
		},
	}
	cmd.Flags().StringVar(&sourceID, "source", "", "Owner review policy source id (required)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output revision as JSON")
	return cmd
}

func newReviewAuthorityRegisterCommand(ctx *commandContext) *cobra.Command {
	var sourceID string
	var policyPath string
	var expectedDigest string
	var reason string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "register <project-id>",
		Short: "Register or update an owner-authorized review policy revision",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			project := strings.TrimSpace(args[0])
			source := strings.TrimSpace(sourceID)
			trimmedReason := strings.TrimSpace(reason)
			if project == "" || source == "" || strings.TrimSpace(policyPath) == "" || trimmedReason == "" {
				return usageError{errors.New("project id, --source, --policy, and --reason are required")}
			}
			raw, err := readReviewInput(cmd, policyPath, "owner review policy JSON")
			if err != nil {
				return err
			}
			if !json.Valid(raw) {
				return usageError{errors.New("decode owner review policy JSON: invalid JSON")}
			}
			body := struct {
				Policy                 json.RawMessage `json:"policy"`
				ExpectedPreviousDigest string          `json:"expectedPreviousDigest,omitempty"`
				AuthorizationReason    string          `json:"authorizationReason"`
			}{
				Policy:                 json.RawMessage(raw),
				ExpectedPreviousDigest: strings.TrimSpace(expectedDigest),
				AuthorizationReason:    trimmedReason,
			}
			path := "/api/v1/projects/" + url.PathEscape(project) + "/review-authority/" + url.PathEscape(source)
			var res ownerReviewPolicyResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPut, path, body, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			r := res.Revision
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Registered policy %s/%s sequence=%d active=%t policyDigest=%s acceptanceDigest=%s\n",
				r.ProjectID, r.SourceID, r.Sequence, r.Active, r.PolicyPin.Digest, r.AcceptanceDigest)
			return err
		},
	}
	cmd.Flags().StringVar(&sourceID, "source", "", "Owner review policy source id (required)")
	cmd.Flags().StringVar(&policyPath, "policy", "", "Path to reviewcontract.Policy JSON file, or - for stdin (required)")
	cmd.Flags().StringVar(&expectedDigest, "expected-digest", "", "Expected current policy digest for compare-and-set updates")
	cmd.Flags().StringVar(&reason, "reason", "", "Required owner authorization reason")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output revision as JSON")
	return cmd
}

func newReviewAuthorityRevokeCommand(ctx *commandContext) *cobra.Command {
	var sourceID string
	var reason string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "revoke <project-id>",
		Short: "Revoke an owner-authorized review policy source",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			project := strings.TrimSpace(args[0])
			source := strings.TrimSpace(sourceID)
			trimmedReason := strings.TrimSpace(reason)
			if project == "" || source == "" || trimmedReason == "" {
				return usageError{errors.New("project id, --source, and --reason are required")}
			}
			body := struct {
				AuthorizationReason string `json:"authorizationReason"`
			}{AuthorizationReason: trimmedReason}
			path := "/api/v1/projects/" + url.PathEscape(project) + "/review-authority/" + url.PathEscape(source) + "/revoke"
			var res ownerReviewPolicyResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPost, path, body, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			r := res.Revision
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Revoked policy %s/%s sequence=%d active=%t\n", r.ProjectID, r.SourceID, r.Sequence, r.Active)
			return err
		},
	}
	cmd.Flags().StringVar(&sourceID, "source", "", "Owner review policy source id (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "Required owner authorization reason")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output revision as JSON")
	return cmd
}

func readReviewItems(cmd *cobra.Command, path string) ([]submitReviewItem, error) {
	raw, err := readReviewInput(cmd, path, "review results")
	if err != nil {
		return nil, err
	}
	const shapeHint = "expected {\"reviews\": [{\"runId\": ..., \"verdict\": ..., \"assessment\": {...}}]} (a bare array of items is also accepted); use the AO-generated submission template from your task"
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
		// Decode the object envelope once so a nested assessment error (for
		// example an unknown coverage key) reaches the reviewer unchanged.
		var req submitReviewRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, usageError{fmt.Errorf("decode review results JSON: %w; %s", err, shapeHint)}
		}
		if len(req.Reviews) == 0 {
			return nil, usageError{fmt.Errorf("usage: --reviews requires at least one review result; %s", shapeHint)}
		}
		if req.RunID != "" || req.Verdict != "" || req.Event != "" || req.Body != "" || req.GithubReviewID != "" || len(req.Comments) > 0 || req.Assessment != nil {
			return nil, usageError{errors.New("decode review results JSON: batch cannot also contain single-submission fields")}
		}
		return req.Reviews, nil
	}
	var reviews []submitReviewItem
	if err := json.Unmarshal(raw, &reviews); err != nil {
		return nil, usageError{fmt.Errorf("decode review results JSON: %w; %s", err, shapeHint)}
	}
	if len(reviews) == 0 {
		return nil, usageError{errors.New("usage: --reviews requires at least one review result")}
	}
	return reviews, nil
}

func readReviewInput(cmd *cobra.Command, path, description string) ([]byte, error) {
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(cmd.InOrStdin())
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, usageError{fmt.Errorf("read %s: %w", description, err)}
	}
	return raw, nil
}

type reviewHoldInspectionResponse struct {
	PullRequestURL      string              `json:"pullRequestUrl"`
	CurrentHeadSHA      string              `json:"currentHeadSha,omitempty"`
	LedgerExists        bool                `json:"ledgerExists"`
	HoldActive          bool                `json:"holdActive"`
	HoldReason          string              `json:"holdReason,omitempty"`
	Revision            int64               `json:"revision"`
	TargetSHA           string              `json:"targetSha,omitempty"`
	CoverageRevision    int64               `json:"coverageRevision"`
	PlanDigest          string              `json:"planDigest,omitempty"`
	PolicyOwnerID       string              `json:"policyOwnerId,omitempty"`
	PolicyRevision      string              `json:"policyRevision,omitempty"`
	PolicyDigest        string              `json:"policyDigest,omitempty"`
	FindingCount        int                 `json:"findingCount"`
	HeldFindings        int                 `json:"heldFindings"`
	OutstandingFindings int                 `json:"outstandingFindings"`
	Findings            []reviewHoldFinding `json:"findings"`
	StrictStatus        *strictReviewStatus `json:"strictStatus,omitempty"`
	Receipts            []strictReceiptRef  `json:"receipts,omitempty"`
	RoundBudget         *reviewRoundBudget  `json:"roundBudget,omitempty"`
	Adjudications       []json.RawMessage   `json:"adjudications,omitempty"`
	Transitions         []json.RawMessage   `json:"transitions,omitempty"`
}

type reviewHoldFinding struct {
	ID              string `json:"id"`
	RuleID          string `json:"ruleId"`
	Origin          string `json:"origin"`
	State           string `json:"state"`
	Disposition     string `json:"disposition"`
	RecurrenceCount int    `json:"recurrenceCount"`
	LatestRunID     string `json:"latestRunId"`
	LatestHeadSHA   string `json:"latestHeadSha"`
}

type submitTrustedReceiptResponse struct {
	Receipt strictReceiptRef `json:"receipt"`
	Replay  bool             `json:"replay"`
}

type listTrustedReceiptsResponse struct {
	RunID    string             `json:"runId"`
	Receipts []strictReceiptRef `json:"receipts"`
}

type disposeReviewHoldResponse struct {
	PullRequestURL string `json:"pullRequestUrl"`
	Replay         bool   `json:"replay"`
	LedgerRevision int64  `json:"ledgerRevision"`
	HoldActive     bool   `json:"holdActive"`
	HeldFindings   int    `json:"heldFindings"`
	Disposition    struct {
		ID             string `json:"dispositionId"`
		FindingID      string `json:"findingId"`
		Disposition    string `json:"disposition"`
		LedgerRevision int64  `json:"ledgerRevision"`
		RequestDigest  string `json:"requestDigest"`
	} `json:"disposition"`
}

type recoverReviewHoldResponse struct {
	PullRequestURL string `json:"pullRequestUrl"`
	Replay         bool   `json:"replay"`
	HoldActive     bool   `json:"holdActive"`
	Adjudication   struct {
		ID             string `json:"adjudicationId"`
		LedgerRevision int64  `json:"ledgerRevision"`
		Action         string `json:"action"`
		CurrentHeadSHA string `json:"currentHeadSha"`
		RequestDigest  string `json:"requestDigest"`
	} `json:"adjudication"`
}

func newReviewHoldCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hold",
		Short: "Inspect and adjudicate owner-controlled Strict Full Review holds",
	}
	cmd.AddCommand(newReviewHoldInspectCommand(ctx))
	cmd.AddCommand(newReviewHoldDisposeCommand(ctx))
	cmd.AddCommand(newReviewHoldRecoverCommand(ctx))
	return cmd
}

func newReviewHoldInspectCommand(ctx *commandContext) *cobra.Command {
	var prURL string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "inspect <worker-session-id>",
		Short: "Inspect the durable strict finding ledger, holds, findings, and receipts for a PR",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			session := strings.TrimSpace(args[0])
			if session == "" {
				return usageError{errors.New("worker session id is required")}
			}
			path := "/api/v1/sessions/" + url.PathEscape(session) + "/reviews/hold"
			if trimmedPR := strings.TrimSpace(prURL); trimmedPR != "" {
				path += "?prUrl=" + url.QueryEscape(trimmedPR)
			}
			var res reviewHoldInspectionResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodGet, path, nil, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			out := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(out, "PR: %s\nHold active: %t\nHold reason: %s\nRevision: %d\nTarget SHA: %s\nCurrent head SHA: %s\nOutstanding: %d (held: %d)\n",
				res.PullRequestURL, res.HoldActive, res.HoldReason, res.Revision, res.TargetSHA, res.CurrentHeadSHA, res.OutstandingFindings, res.HeldFindings); err != nil {
				return err
			}
			if len(res.Findings) > 0 {
				tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				if _, err := fmt.Fprintln(tw, "FINDING\tRULE\tORIGIN\tSTATE\tDISPOSITION\tRUN"); err != nil {
					return err
				}
				for _, f := range res.Findings {
					if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", f.ID, f.RuleID, f.Origin, f.State, f.Disposition, f.LatestRunID); err != nil {
						return err
					}
				}
				return tw.Flush()
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&prURL, "pr", "", "Tracked pull request URL (optional when session tracks one PR)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output hold state as JSON")
	return cmd
}

func newReviewHoldDisposeCommand(ctx *commandContext) *cobra.Command {
	var (
		prURL, dispositionID, findingID, disposition, targetSHA string
		evidencePath, basisJSON, reason                         string
		deferPolicyID, deferPredicate, containment, deferExpiry string
		accountableRole, expiresAtStr                           string
		expectedRevision, requestRevision                       int64
		asJSON                                                  bool
	)
	cmd := &cobra.Command{
		Use:   "dispose <worker-session-id>",
		Short: "Record an evidence-verified owner disposition on a held finding",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			session := strings.TrimSpace(args[0])
			if session == "" || strings.TrimSpace(dispositionID) == "" || strings.TrimSpace(findingID) == "" ||
				strings.TrimSpace(disposition) == "" || expectedRevision <= 0 ||
				strings.TrimSpace(targetSHA) == "" || strings.TrimSpace(evidencePath) == "" || strings.TrimSpace(reason) == "" {
				return usageError{errors.New("session, --disposition-id, --finding, --disposition, --expected-revision, --target-sha, --evidence, and --reason are required")}
			}
			rawEvidence, err := readReviewInput(cmd, evidencePath, "evidence JSON array")
			if err != nil {
				return err
			}
			var evidence []reviewcontract.EvidenceReference
			if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
				return usageError{fmt.Errorf("decode evidence JSON array: %w", err)}
			}
			var expiresAt *time.Time
			if trimmedExp := strings.TrimSpace(expiresAtStr); trimmedExp != "" {
				parsed, parseErr := time.Parse(time.RFC3339, trimmedExp)
				if parseErr != nil {
					return usageError{fmt.Errorf("parse --expires-at RFC3339 timestamp: %w", parseErr)}
				}
				expiresAt = &parsed
			}
			body := map[string]any{
				"prUrl":             strings.TrimSpace(prURL),
				"dispositionId":     strings.TrimSpace(dispositionID),
				"findingId":         strings.TrimSpace(findingID),
				"disposition":       strings.TrimSpace(disposition),
				"expectedRevision":  expectedRevision,
				"targetSha":         strings.TrimSpace(targetSHA),
				"evidence":          evidence,
				"reason":            strings.TrimSpace(reason),
				"decisionBasisJson": strings.TrimSpace(basisJSON),
			}
			if requestRevision > 0 {
				body["requestRevision"] = requestRevision
			}
			if strings.TrimSpace(deferPolicyID) != "" {
				body["deferralPolicyId"] = strings.TrimSpace(deferPolicyID)
				body["deferralPredicate"] = strings.TrimSpace(deferPredicate)
				body["containment"] = strings.TrimSpace(containment)
				body["deferralExpiry"] = strings.TrimSpace(deferExpiry)
				body["accountableRole"] = strings.TrimSpace(accountableRole)
				body["expiresAt"] = expiresAt
			}
			path := "/api/v1/sessions/" + url.PathEscape(session) + "/reviews/hold/dispose"
			var res disposeReviewHoldResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPost, path, body, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Disposed finding %s (%s) revision=%d heldRemaining=%d replay=%t\n",
				res.Disposition.FindingID, res.Disposition.Disposition, res.LedgerRevision, res.HeldFindings, res.Replay)
			return err
		},
	}
	cmd.Flags().StringVar(&prURL, "pr", "", "Tracked pull request URL")
	cmd.Flags().StringVar(&dispositionID, "disposition-id", "", "Idempotent disposition id (required)")
	cmd.Flags().StringVar(&findingID, "finding", "", "Held finding id (required)")
	cmd.Flags().StringVar(&disposition, "disposition", "", "Owner disposition: confirmed|rejected|resolved|deferred (required)")
	cmd.Flags().Int64Var(&expectedRevision, "expected-revision", 0, "Expected ledger revision CAS token (required)")
	cmd.Flags().Int64Var(&requestRevision, "request-revision", 0, "Existing grouped owner request revision (optional)")
	cmd.Flags().StringVar(&targetSHA, "target-sha", "", "Exact held commit SHA (required)")
	cmd.Flags().StringVar(&evidencePath, "evidence", "", "Path to JSON array of EvidenceReference, or - for stdin (required)")
	cmd.Flags().StringVar(&basisJSON, "basis-json", "", "Optional JSON object describing decision basis")
	cmd.Flags().StringVar(&reason, "reason", "", "Required owner adjudication reason")
	cmd.Flags().StringVar(&deferPolicyID, "deferral-policy-id", "", "Deferral policy id (when --disposition=deferred)")
	cmd.Flags().StringVar(&deferPredicate, "deferral-predicate", "", "Deferral predicate")
	cmd.Flags().StringVar(&containment, "containment", "", "Deferral containment")
	cmd.Flags().StringVar(&deferExpiry, "deferral-expiry", "", "Deferral expiry policy clause")
	cmd.Flags().StringVar(&accountableRole, "accountable-role", "", "Accountable role for deferral")
	cmd.Flags().StringVar(&expiresAtStr, "expires-at", "", "Deferral RFC3339 expiry timestamp")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output result as JSON")
	return cmd
}

func newReviewHoldRecoverCommand(ctx *commandContext) *cobra.Command {
	var (
		prURL, adjudicationID, expectedHoldReason, targetSHA, currentHeadSHA string
		evidencePath, basisJSON, reason                                      string
		expectedRevision                                                     int64
		ackExposure, asJSON                                                  bool
	)
	cmd := &cobra.Command{
		Use:   "recover <worker-session-id>",
		Short: "Clear an active strict hold solely to permit a fresh strict full re-review",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			session := strings.TrimSpace(args[0])
			if session == "" || strings.TrimSpace(adjudicationID) == "" || expectedRevision <= 0 ||
				strings.TrimSpace(targetSHA) == "" || strings.TrimSpace(currentHeadSHA) == "" ||
				strings.TrimSpace(evidencePath) == "" || strings.TrimSpace(reason) == "" {
				return usageError{errors.New("session, --adjudication-id, --expected-revision, --target-sha, --current-head-sha, --evidence, and --reason are required")}
			}
			rawEvidence, err := readReviewInput(cmd, evidencePath, "evidence JSON array")
			if err != nil {
				return err
			}
			var evidence []reviewcontract.EvidenceReference
			if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
				return usageError{fmt.Errorf("decode evidence JSON array: %w", err)}
			}
			body := map[string]any{
				"prUrl":                     strings.TrimSpace(prURL),
				"adjudicationId":            strings.TrimSpace(adjudicationID),
				"expectedRevision":          expectedRevision,
				"expectedHoldReason":        strings.TrimSpace(expectedHoldReason),
				"targetSha":                 strings.TrimSpace(targetSHA),
				"currentHeadSha":            strings.TrimSpace(currentHeadSHA),
				"evidence":                  evidence,
				"decisionBasisJson":         strings.TrimSpace(basisJSON),
				"reason":                    strings.TrimSpace(reason),
				"acknowledgeActiveExposure": ackExposure,
			}
			path := "/api/v1/sessions/" + url.PathEscape(session) + "/reviews/hold/recover"
			var res recoverReviewHoldResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPost, path, body, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Recovered hold %s for re-review at head=%s revision=%d holdActive=%t replay=%t\n",
				res.Adjudication.ID, res.Adjudication.CurrentHeadSHA, res.Adjudication.LedgerRevision, res.HoldActive, res.Replay)
			return err
		},
	}
	cmd.Flags().StringVar(&prURL, "pr", "", "Tracked pull request URL")
	cmd.Flags().StringVar(&adjudicationID, "adjudication-id", "", "Idempotent adjudication id (required)")
	cmd.Flags().Int64Var(&expectedRevision, "expected-revision", 0, "Expected ledger revision CAS token (required)")
	cmd.Flags().StringVar(&expectedHoldReason, "expected-hold-reason", "", "Expected hold reason (optional CAS guard)")
	cmd.Flags().StringVar(&targetSHA, "target-sha", "", "Held ledger target commit SHA (required)")
	cmd.Flags().StringVar(&currentHeadSHA, "current-head-sha", "", "Current PR head SHA on provider (required)")
	cmd.Flags().StringVar(&evidencePath, "evidence", "", "Path to JSON array of EvidenceReference, or - for stdin (required)")
	cmd.Flags().StringVar(&basisJSON, "basis-json", "", "Optional JSON object describing decision basis")
	cmd.Flags().StringVar(&reason, "reason", "", "Required owner recovery reason")
	cmd.Flags().BoolVar(&ackExposure, "acknowledge-exposure", false, "Explicitly acknowledge verified active exposure hold")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output result as JSON")
	return cmd
}

func newReviewReceiptCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "receipt",
		Short: "Submit or inspect authenticated trusted receipts for strict review runs",
	}
	cmd.AddCommand(newReviewReceiptListCommand(ctx))
	cmd.AddCommand(newReviewReceiptSubmitCommand(ctx))
	return cmd
}

func newReviewReceiptListCommand(ctx *commandContext) *cobra.Command {
	var runID string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls <worker-session-id>",
		Short: "List verified trusted receipts recorded for one review run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			session := strings.TrimSpace(args[0])
			trimmedRun := strings.TrimSpace(runID)
			if session == "" || trimmedRun == "" {
				return usageError{errors.New("worker session id and --run are required")}
			}
			path := "/api/v1/sessions/" + url.PathEscape(session) + "/reviews/runs/" + url.PathEscape(trimmedRun) + "/receipts"
			var res listTrustedReceiptsResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodGet, path, nil, &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			out := cmd.OutOrStdout()
			if len(res.Receipts) == 0 {
				_, err := fmt.Fprintln(out, "No trusted receipts recorded.")
				return err
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "PRODUCER\tKIND\tSOURCE\tRECEIPT_SHA256\tSUBJECT_SHA256\tCOVERAGE"); err != nil {
				return err
			}
			for _, r := range res.Receipts {
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					r.ProducerID, r.ProducerKind, r.SourceKind, r.ReceiptSHA256, r.SubjectSHA256, strings.Join(r.CoverageUnitIDs, ",")); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&runID, "run", "", "Review run id (required)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output receipts as JSON")
	return cmd
}

func newReviewReceiptSubmitCommand(ctx *commandContext) *cobra.Command {
	var runID, filePath string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "submit",
		Short: "Submit an externally signed Ed25519 trusted receipt for a strict review run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			token, err := requireReviewPolicyOwnerToken()
			if err != nil {
				return err
			}
			trimmedRun := strings.TrimSpace(runID)
			if trimmedRun == "" || strings.TrimSpace(filePath) == "" {
				return usageError{errors.New("--run and --file are required")}
			}
			raw, err := readReviewInput(cmd, filePath, "signed receipt JSON")
			if err != nil {
				return err
			}
			if !json.Valid(raw) {
				return usageError{errors.New("decode signed receipt JSON: invalid JSON")}
			}
			path := "/api/v1/reviews/runs/" + url.PathEscape(trimmedRun) + "/receipts"
			var res submitTrustedReceiptResponse
			if err := ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPost, path, json.RawMessage(raw), &res,
				map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Recorded trusted receipt producer=%s sha256=%s subject=%s replay=%t\n",
				res.Receipt.ProducerID, res.Receipt.ReceiptSHA256, res.Receipt.SubjectSHA256, res.Replay)
			return err
		},
	}
	cmd.Flags().StringVar(&runID, "run", "", "Review run id (required)")
	cmd.Flags().StringVar(&filePath, "file", "", "Path to signed receipt JSON file, or - for stdin (required)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output receipt response as JSON")
	return cmd
}
