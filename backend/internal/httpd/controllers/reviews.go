package controllers

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewreceipt"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
)

// ListReviewsResponse is the body of GET /api/v1/sessions/{sessionId}/reviews.
// reviewerHandleId is the live reviewer pane's runtime handle, for the UI to
// attach its terminal over /mux (empty when no reviewer has run).
type ListReviewsResponse struct {
	ReviewerHandleID      string                     `json:"reviewerHandleId"`
	ReviewerHarness       domain.ReviewerHarness     `json:"reviewerHarness,omitempty"`
	ReviewerActivityState string                     `json:"reviewerActivityState,omitempty" enum:"active,idle,waiting_input,blocked,exited"`
	Reviews               []reviewcore.PRReviewState `json:"reviews"`
	// Runs is every recorded pass for this session, newest first. Reviews only
	// carries the current and previous run per PR, which cannot answer "what did
	// the other reviewer say" once a third pass has run — so the client cannot
	// show one summary across reviewers without this.
	Runs            []domain.ReviewRun      `json:"runs"`
	ReviewerSurface *domain.ReviewerSurface `json:"reviewerSurface,omitempty"`
	// ActiveReviewers is every reviewer with a live pane or a running pass,
	// selected reviewer first. Several reviewers can work on one worker at once.
	ActiveReviewers []domain.ReviewerSurface `json:"activeReviewers"`
}

// ReviewConvergenceDiagnosticsQuery selects one PR and a bounded page of
// persisted convergence diagnostics.
type ReviewConvergenceDiagnosticsQuery struct {
	PRURL       string `query:"prUrl" required:"true" description:"Pull request URL whose persisted review runs should be summarized."`
	Limit       int    `query:"limit,omitempty" minimum:"1" maximum:"50" description:"Maximum diagnostic runs to return (default 20)."`
	BeforeRunID string `query:"beforeRunId,omitempty" maxLength:"128" description:"Continue before the run ID returned by the previous page."`
}

// ReviewConvergenceDiagnosticsResponse is the envelope for
// GET /api/v1/sessions/{sessionId}/reviews/convergence.
type ReviewConvergenceDiagnosticsResponse struct {
	Version         int                           `json:"version"`
	PullRequestURL  string                        `json:"pullRequestUrl"`
	Items           []domain.ReviewRunDiagnostics `json:"items"`
	HasMore         bool                          `json:"hasMore"`
	NextBeforeRunID string                        `json:"nextBeforeRunId,omitempty"`
}

// ReviewRunResponse is the body of submit (200). It carries the run plus the
// reviewer pane handle so the UI can attach a terminal.
type ReviewRunResponse struct {
	Review           domain.ReviewRun   `json:"review"`
	Reviews          []domain.ReviewRun `json:"reviews"`
	ReviewerHandleID string             `json:"reviewerHandleId"`
	// AssessmentAccepted means one or more typed packets passed strict ingress.
	// The Review fields carry the committed result or a non-verdict hold.
	AssessmentAccepted bool `json:"assessmentAccepted,omitempty" description:"True when one or more strict assessment packets passed schema and run binding; inspect the review result for a verdict or non-verdict hold."`
}

// TriggerReviewResponse is the body of trigger (200/201). reviews carries the
// PR-scoped review state after the trigger.
type TriggerReviewResponse struct {
	ReviewerHandleID string                     `json:"reviewerHandleId"`
	Reviews          []reviewcore.PRReviewState `json:"reviews"`
	Runs             []domain.ReviewRun         `json:"runs"`
	ReviewerSurface  *domain.ReviewerSurface    `json:"reviewerSurface,omitempty"`
	// Created is true when a new review pass was started (HTTP 201) and false
	// when an existing run for the same commit was reused (HTTP 200).
	Created bool `json:"created" description:"True when a new review pass was started; false when an existing run for the same commit was reused."`
	// AutoInjectEnabled is true when this request turned the worker session's
	// review auto-inject on.
	AutoInjectEnabled bool `json:"autoInjectEnabled" description:"True when this request turned the worker session's review auto-inject on."`
}

// CancelReviewResponse is the body of cancel (200). reviews carries the
// PR-scoped review state after running passes have been stopped.
type CancelReviewResponse struct {
	ReviewerHandleID string                     `json:"reviewerHandleId"`
	Reviews          []reviewcore.PRReviewState `json:"reviews"`
}

// RestoreReviewResponse is the body of reviewer session restore (200).
type RestoreReviewResponse struct {
	ReviewerHandleID string                     `json:"reviewerHandleId"`
	ReviewerHarness  domain.ReviewerHarness     `json:"reviewerHarness,omitempty"`
	Reviews          []reviewcore.PRReviewState `json:"reviews"`
	Runs             []domain.ReviewRun         `json:"runs"`
}

// KillReviewResponse is the body of reviewer session kill (200).
type KillReviewResponse struct {
	ReviewerHandleID string                     `json:"reviewerHandleId"`
	ReviewerHarness  domain.ReviewerHarness     `json:"reviewerHarness,omitempty"`
	Reviews          []reviewcore.PRReviewState `json:"reviews"`
	Runs             []domain.ReviewRun         `json:"runs"`
}

// SubmitReviewItem is one review result in a batched submit request.
type SubmitReviewItem struct {
	RunID          string                     `json:"runId" description:"Review run id being completed."`
	Verdict        string                     `json:"verdict" description:"AO review verdict: approved or changes_requested."`
	Event          string                     `json:"event,omitempty" description:"Optional native GitHub review event: APPROVE, REQUEST_CHANGES, or COMMENT."`
	Body           string                     `json:"body,omitempty" description:"Review body recorded by AO. Required for changes_requested."`
	GithubReviewID string                     `json:"githubReviewId,omitempty" description:"Id of the GitHub PR review the reviewer posted, if any."`
	Comments       []SubmitReviewComment      `json:"comments,omitempty" description:"Inline comments submitted through AO's scoped provider path."`
	Assessment     *reviewcontract.Assessment `json:"assessment,omitempty" description:"Optional v1 full assessment bound to this server-issued review run."`
}

// SubmitReviewComment is one file/line comment included in a native provider review.
type SubmitReviewComment struct {
	Path string `json:"path" description:"Repository-relative file path."`
	Line int    `json:"line" description:"Positive changed-file line number."`
	Side string `json:"side" description:"Diff side: LEFT for the old version, RIGHT for the new version."`
	Body string `json:"body" description:"Inline review finding."`
}

// SubmitReviewInput is the body of POST /api/v1/sessions/{sessionId}/reviews/submit.
type SubmitReviewInput struct {
	RunID          string                     `json:"runId,omitempty" description:"Review run id being completed."`
	Verdict        string                     `json:"verdict,omitempty" description:"Review verdict: approved or changes_requested."`
	Event          string                     `json:"event,omitempty" description:"Optional native GitHub review event: APPROVE, REQUEST_CHANGES, or COMMENT."`
	Body           string                     `json:"body,omitempty" description:"Review body recorded by AO. Required for changes_requested."`
	GithubReviewID string                     `json:"githubReviewId,omitempty" description:"Id of the GitHub PR review the reviewer posted, if any."`
	Comments       []SubmitReviewComment      `json:"comments,omitempty" description:"Inline comments submitted through AO's scoped provider path."`
	Assessment     *reviewcontract.Assessment `json:"assessment,omitempty" description:"Optional v1 full assessment bound to this server-issued review run."`
	Reviews        []SubmitReviewItem         `json:"reviews,omitempty" description:"Batched review results recorded by one reviewer CLI command."`
}

// ReviewsController owns the session-scoped /reviews routes. A nil Svc returns 501.
type ReviewsController struct {
	Svc                     reviewsvc.Manager
	ReviewOwnerDigest       [32]byte
	ReviewPolicyOwnerDigest [32]byte
}

// Register mounts the review routes on the supplied router.
func (c *ReviewsController) Register(r chi.Router) {
	r.Get("/reviews/strict-pilot", c.strictPilotStatus)
	r.Post("/reviews/strict-pilot/stop", c.stopStrictPilot)
	r.Post("/reviews/strict-pilot/resume", c.resumeStrictPilot)
	r.Post("/reviews/runs/{runId}/receipts", c.submitTrustedReceipt)
	r.Post("/reviews/{reviewSessionID}/activity", c.activity)
	r.Get("/sessions/{sessionId}/reviews", c.list)
	r.Get("/sessions/{sessionId}/reviews/convergence", c.convergenceDiagnostics)
	r.Get("/sessions/{sessionId}/reviews/hold", c.inspectHold)
	r.Post("/sessions/{sessionId}/reviews/hold/dispose", c.disposeHoldFinding)
	r.Post("/sessions/{sessionId}/reviews/hold/recover", c.recoverHold)
	r.Get("/sessions/{sessionId}/reviews/runs/{runId}/receipts", c.listRunReceipts)
	r.Put("/sessions/{sessionId}/reviews/round-budget", c.authorizeRoundBudget)
	r.Post("/sessions/{sessionId}/reviews/trigger", c.trigger)
	r.Post("/sessions/{sessionId}/reviews/rerequest", c.rerequest)
	r.Post("/sessions/{sessionId}/reviews/comments/resolve", c.resolveComment)
	r.Post("/sessions/{sessionId}/reviews/cancel", c.cancel)
	r.Post("/sessions/{sessionId}/reviews/kill", c.kill)
	r.Post("/sessions/{sessionId}/reviews/restore", c.restore)
	r.Post("/sessions/{sessionId}/reviews/switch", c.switchReviewer)
	r.Post("/sessions/{sessionId}/reviews/submit", c.submit)
}

func (c *ReviewsController) authorizeRoundBudget(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodPut, "/api/v1/sessions/{sessionId}/reviews/round-budget")
		return
	}
	if requestscope.IsLAN(r.Context()) {
		envelope.WriteError(w, r, apierr.Forbidden("LOOPBACK_ONLY", "automatic review round overrides are loopback-only"))
		return
	}
	if caller.From(r.Context()) != "" {
		envelope.WriteError(w, r, apierr.Forbidden("REVIEW_ROUND_OWNER_REQUIRED", "automatic review round overrides require an owner shell"))
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	digest := sha256.Sum256([]byte(token))
	if !ok || token == "" || c.ReviewOwnerDigest == ([32]byte{}) ||
		subtle.ConstantTimeCompare(digest[:], c.ReviewOwnerDigest[:]) != 1 {
		envelope.WriteError(w, r, apierr.Forbidden("REVIEW_ROUND_OWNER_REQUIRED", "automatic review round overrides require the configured owner capability"))
		return
	}
	authorizer, ok := c.Svc.(interface {
		AuthorizePRReviewRounds(context.Context, domain.SessionID, string, *int, string) (domain.AutoReviewRoundBudget, error)
	})
	if !ok {
		envelope.WriteAPIError(w, r, http.StatusNotImplemented, "not_implemented", "REVIEW_BUDGET_UNAVAILABLE", "Automatic review budget controls are unavailable", nil)
		return
	}
	var in AuthorizePRReviewRoundsRequest
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	budget, err := authorizer.AuthorizePRReviewRounds(r.Context(), sessionID(r), in.PullRequestURL, in.Limit, in.Reason)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, AuthorizePRReviewRoundsResponse{Budget: budget})
}

type strictPilotManager interface {
	StrictPilotSummary(context.Context) (domain.StrictPilotSummary, error)
	StopStrictPilot(context.Context, string) (reviewauthority.StrictPilotControl, error)
	ResumeStrictPilot(context.Context, string) (reviewauthority.StrictPilotControl, error)
}

func (c *ReviewsController) authorizeStrictPilotOwner(w http.ResponseWriter, r *http.Request) bool {
	return authorizeReviewOwnerCapability(w, r, c.ReviewPolicyOwnerDigest, "strict review pilot control")
}

func (c *ReviewsController) strictPilotStatus(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/reviews/strict-pilot")
		return
	}
	if !c.authorizeStrictPilotOwner(w, r) {
		return
	}
	mgr, ok := c.Svc.(strictPilotManager)
	if !ok {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/reviews/strict-pilot")
		return
	}
	summary, err := mgr.StrictPilotSummary(r.Context())
	if err != nil {
		writeReviewAuthorityError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, StrictPilotStatusResponse{Pilot: summary})
}

func (c *ReviewsController) stopStrictPilot(w http.ResponseWriter, r *http.Request) {
	c.mutateStrictPilot(w, r, "/api/v1/reviews/strict-pilot/stop", func(mgr strictPilotManager, reason string) (reviewauthority.StrictPilotControl, error) {
		return mgr.StopStrictPilot(r.Context(), reason)
	})
}

func (c *ReviewsController) resumeStrictPilot(w http.ResponseWriter, r *http.Request) {
	c.mutateStrictPilot(w, r, "/api/v1/reviews/strict-pilot/resume", func(mgr strictPilotManager, reason string) (reviewauthority.StrictPilotControl, error) {
		return mgr.ResumeStrictPilot(r.Context(), reason)
	})
}

func (c *ReviewsController) mutateStrictPilot(
	w http.ResponseWriter,
	r *http.Request,
	path string,
	do func(strictPilotManager, string) (reviewauthority.StrictPilotControl, error),
) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	if !c.authorizeStrictPilotOwner(w, r) {
		return
	}
	mgr, ok := c.Svc.(strictPilotManager)
	if !ok {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	var in StrictPilotControlRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	control, err := do(mgr, in.AuthorizationReason)
	if err != nil {
		writeReviewAuthorityError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, StrictPilotControlResponse{Control: control})
}

type strictHoldAndReceiptManager interface {
	RecordRunReceipt(context.Context, string, reviewreceipt.SignedReceipt) (domain.StrictReceiptRef, bool, error)
	ListRunReceipts(context.Context, domain.SessionID, string) ([]domain.StrictReceiptRef, error)
	InspectHold(context.Context, domain.SessionID, string) (reviewsvc.HoldInspection, error)
	DisposeHoldFinding(context.Context, domain.SessionID, reviewsvc.DisposeHoldFindingRequest) (reviewsvc.DisposeHoldFindingResult, error)
	RecoverHold(context.Context, domain.SessionID, reviewsvc.RecoverHoldRequest) (reviewsvc.RecoverHoldResult, error)
}

func (c *ReviewsController) submitTrustedReceipt(w http.ResponseWriter, r *http.Request) {
	const path = "/api/v1/reviews/runs/{runId}/receipts"
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	if !authorizeReviewOwnerCapability(w, r, c.ReviewPolicyOwnerDigest, "strict review receipt submission") {
		return
	}
	mgr, ok := c.Svc.(strictHoldAndReceiptManager)
	if !ok {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerReviewPolicyBytes)
	var in SubmitTrustedReviewReceiptRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	runID := chi.URLParam(r, "runId")
	ref, replay, err := mgr.RecordRunReceipt(r.Context(), runID, in)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	status := http.StatusCreated
	if replay {
		status = http.StatusOK
	}
	envelope.WriteJSON(w, status, SubmitTrustedReviewReceiptResponse{Receipt: ref, Replay: replay})
}

func (c *ReviewsController) listRunReceipts(w http.ResponseWriter, r *http.Request) {
	const path = "/api/v1/sessions/{sessionId}/reviews/runs/{runId}/receipts"
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodGet, path)
		return
	}
	if !authorizeReviewOwnerCapability(w, r, c.ReviewPolicyOwnerDigest, "strict review receipt inspection") {
		return
	}
	mgr, ok := c.Svc.(strictHoldAndReceiptManager)
	if !ok {
		apispec.NotImplemented(w, r, http.MethodGet, path)
		return
	}
	runID := chi.URLParam(r, "runId")
	refs, err := mgr.ListRunReceipts(r.Context(), sessionID(r), runID)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	if refs == nil {
		refs = []domain.StrictReceiptRef{}
	}
	envelope.WriteJSON(w, http.StatusOK, ListTrustedReviewReceiptsResponse{RunID: runID, Receipts: refs})
}

func (c *ReviewsController) inspectHold(w http.ResponseWriter, r *http.Request) {
	const path = "/api/v1/sessions/{sessionId}/reviews/hold"
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodGet, path)
		return
	}
	if !authorizeReviewOwnerCapability(w, r, c.ReviewPolicyOwnerDigest, "strict review hold inspection") {
		return
	}
	mgr, ok := c.Svc.(strictHoldAndReceiptManager)
	if !ok {
		apispec.NotImplemented(w, r, http.MethodGet, path)
		return
	}
	res, err := mgr.InspectHold(r.Context(), sessionID(r), r.URL.Query().Get("prUrl"))
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	findings := make([]ReviewHoldFindingSummary, 0, len(res.Findings))
	for _, f := range res.Findings {
		findings = append(findings, ReviewHoldFindingSummary{
			ID:              f.ID,
			RuleID:          f.RuleID,
			Origin:          f.Origin,
			State:           string(f.State),
			Disposition:     f.Disposition,
			RecurrenceCount: f.RecurrenceCount,
			OriginRunID:     f.OriginRunID,
			OriginHeadSHA:   f.OriginHeadSHA,
			LatestRunID:     f.LatestRunID,
			LatestHeadSHA:   f.LatestHeadSHA,
		})
	}
	var decReq *ReviewHoldDecisionRequestSummary
	if res.DecisionRequest != nil {
		decReq = &ReviewHoldDecisionRequestSummary{
			Revision:         res.DecisionRequest.Revision,
			ExpectedRevision: res.DecisionRequest.ExpectedRevision,
			LedgerRevision:   res.DecisionRequest.LedgerRevision,
			FindingIDs:       res.DecisionRequest.FindingIDs,
			TargetSHA:        res.DecisionRequest.TargetSHA,
			PolicyOwnerID:    res.DecisionRequest.PolicyOwnerID,
			PolicyRevision:   res.DecisionRequest.PolicyRevision,
			PolicyDigest:     res.DecisionRequest.PolicyDigest,
			CoverageRevision: res.DecisionRequest.CoverageRevision,
			PlanDigest:       res.DecisionRequest.PlanDigest,
			PayloadDigest:    res.DecisionRequest.PayloadDigest,
		}
	}
	transitions := make([]ReviewHoldTransitionSummary, 0, len(res.Transitions))
	for _, tr := range res.Transitions {
		transitions = append(transitions, ReviewHoldTransitionSummary{
			ID:             tr.ID,
			LedgerRevision: tr.LedgerRevision,
			Ordinal:        tr.Ordinal,
			FindingID:      tr.FindingID,
			Kind:           tr.Kind,
			RunID:          tr.RunID,
			Actor:          tr.Actor,
			HeadSHA:        tr.HeadSHA,
			FromState:      tr.FromState,
			ToState:        tr.ToState,
			Reason:         tr.Reason,
			CreatedAt:      tr.CreatedAt,
		})
	}
	envelope.WriteJSON(w, http.StatusOK, ReviewHoldInspectionResponse{
		PullRequestURL:      res.PullRequestURL,
		CurrentHeadSHA:      res.CurrentHeadSHA,
		LedgerExists:        res.LedgerExists,
		HoldActive:          res.HoldActive,
		HoldReason:          res.HoldReason,
		Revision:            res.Revision,
		TargetSHA:           res.TargetSHA,
		CoverageRevision:    res.CoverageRevision,
		PlanDigest:          res.PlanDigest,
		PolicyOwnerID:       res.PolicyOwnerID,
		PolicyRevision:      res.PolicyRevision,
		PolicyDigest:        res.PolicyDigest,
		FindingCount:        res.FindingCount,
		HeldFindings:        res.HeldFindings,
		OutstandingFindings: res.OutstandingFindings,
		Findings:            findings,
		DecisionRequest:     decReq,
		Transitions:         transitions,
		Adjudications:       res.Adjudications,
		StrictStatus:        res.StrictStatus,
		Receipts:            res.Receipts,
		RoundBudget:         res.RoundBudget,
	})
}

func (c *ReviewsController) disposeHoldFinding(w http.ResponseWriter, r *http.Request) {
	const path = "/api/v1/sessions/{sessionId}/reviews/hold/dispose"
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	if !authorizeReviewOwnerCapability(w, r, c.ReviewPolicyOwnerDigest, "strict review hold adjudication") {
		return
	}
	mgr, ok := c.Svc.(strictHoldAndReceiptManager)
	if !ok {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerReviewPolicyBytes)
	var in DisposeReviewHoldFindingRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	svcReq := reviewsvc.DisposeHoldFindingRequest{
		PRURL:             in.PRURL,
		DispositionID:     in.DispositionID,
		FindingID:         in.FindingID,
		Disposition:       in.Disposition,
		ExpectedRevision:  in.ExpectedRevision,
		RequestRevision:   in.RequestRevision,
		TargetSHA:         in.TargetSHA,
		Evidence:          in.Evidence,
		DecisionBasisJSON: in.DecisionBasisJSON,
		Reason:            in.Reason,
		Actor:             "owner_capability",
		DeferralPolicyID:  in.DeferralPolicyID,
		DeferralPredicate: in.DeferralPredicate,
		Containment:       in.Containment,
		DeferralExpiry:    in.DeferralExpiry,
		AccountableRole:   in.AccountableRole,
	}
	if in.ExpiresAt != nil {
		svcReq.ExpiresAt = *in.ExpiresAt
	}
	res, err := mgr.DisposeHoldFinding(r.Context(), sessionID(r), svcReq)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, DisposeReviewHoldFindingResponse{
		PullRequestURL: res.PullRequestURL,
		Disposition: ReviewHoldDispositionSummary{
			ID:               res.Disposition.ID,
			FindingID:        res.Disposition.FindingID,
			RequestRevision:  res.Disposition.RequestRevision,
			ExpectedRevision: res.Disposition.ExpectedRevision,
			LedgerRevision:   res.Disposition.LedgerRevision,
			TargetSHA:        res.Disposition.TargetSHA,
			Disposition:      res.Disposition.Disposition,
			Reason:           res.Disposition.Reason,
			Actor:            res.Disposition.Actor,
			RequestDigest:    res.Disposition.RequestDigest,
		},
		Replay:         res.Replay,
		LedgerRevision: res.LedgerRevision,
		HoldActive:     res.HoldActive,
		HeldFindings:   res.HeldFindings,
	})
}

func (c *ReviewsController) recoverHold(w http.ResponseWriter, r *http.Request) {
	const path = "/api/v1/sessions/{sessionId}/reviews/hold/recover"
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	if !authorizeReviewOwnerCapability(w, r, c.ReviewPolicyOwnerDigest, "strict review hold recovery") {
		return
	}
	mgr, ok := c.Svc.(strictHoldAndReceiptManager)
	if !ok {
		apispec.NotImplemented(w, r, http.MethodPost, path)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerReviewPolicyBytes)
	var in RecoverReviewHoldRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	res, err := mgr.RecoverHold(r.Context(), sessionID(r), reviewsvc.RecoverHoldRequest{
		PRURL:                     in.PRURL,
		AdjudicationID:            in.AdjudicationID,
		ExpectedRevision:          in.ExpectedRevision,
		ExpectedHoldReason:        in.ExpectedHoldReason,
		TargetSHA:                 in.TargetSHA,
		CurrentHeadSHA:            in.CurrentHeadSHA,
		Evidence:                  in.Evidence,
		DecisionBasisJSON:         in.DecisionBasisJSON,
		Reason:                    in.Reason,
		Actor:                     "owner_capability",
		AcknowledgeActiveExposure: in.AcknowledgeActiveExposure,
	})
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, RecoverReviewHoldResponse{
		PullRequestURL: res.PullRequestURL,
		Adjudication:   res.Adjudication,
		Replay:         res.Replay,
		HoldActive:     res.HoldActive,
	})
}

func (c *ReviewsController) activity(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/reviews/{reviewSessionID}/activity")
		return
	}
	reviewSessionID := strings.TrimSpace(chi.URLParam(r, "reviewSessionID"))
	if reviewSessionID == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "REVIEW_ACTIVITY_INVALID", "Review session id is required", nil)
		return
	}
	var in SetReviewActivityRequest
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	state := domain.ActivityState(strings.TrimSpace(in.State))
	if state != "" {
		switch state {
		case domain.ActivityActive, domain.ActivityIdle, domain.ActivityWaitingInput, domain.ActivityBlocked, domain.ActivityExited:
		default:
			// Reviewer hooks are best-effort. If a reviewer CLI stops emitting one
			// of AO's known activity states, degrade to a no-op instead of turning
			// review-run polling into a surfaced hook failure.
			state = ""
		}
	}
	agentSessionID := capActivityMeta(domain.SanitizeControlChars(strings.TrimSpace(in.AgentSessionID)))
	if state == "" && agentSessionID == "" {
		envelope.WriteJSON(w, http.StatusOK, SetReviewActivityResponse{OK: true, ReviewSessionID: reviewSessionID})
		return
	}
	if err := c.Svc.ApplyReviewActivitySignal(r.Context(), reviewSessionID, reviewsvc.ActivitySignal{
		Event:          capActivityMeta(domain.SanitizeControlChars(in.Event)),
		State:          state,
		AgentSessionID: agentSessionID,
		LaunchID:       capActivityMeta(domain.SanitizeControlChars(strings.TrimSpace(in.LaunchID))),
	}); err != nil {
		if errors.Is(err, reviewsvc.ErrNotFound) {
			envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "REVIEW_NOT_FOUND", "Unknown review session", nil)
			return
		}
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, SetReviewActivityResponse{OK: true, ReviewSessionID: reviewSessionID})
}

func (c *ReviewsController) list(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/sessions/{sessionId}/reviews")
		return
	}
	res, err := c.Svc.List(r.Context(), sessionID(r))
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	reviews := res.Reviews
	if reviews == nil {
		reviews = []reviewcore.PRReviewState{}
	}
	runs := res.Runs
	if runs == nil {
		runs = []domain.ReviewRun{}
	}
	envelope.WriteJSON(w, http.StatusOK, reviewsResponse(res, reviews, runs))
}

func (c *ReviewsController) convergenceDiagnostics(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/sessions/{sessionId}/reviews/convergence")
		return
	}
	prURL := strings.TrimSpace(r.URL.Query().Get("prUrl"))
	if prURL == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "REVIEW_DIAGNOSTICS_PR_REQUIRED", "prUrl is required", nil)
		return
	}
	limit := 20
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed < 1 || parsed > reviewsvc.MaxReviewConvergenceDiagnosticRuns {
			envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "REVIEW_DIAGNOSTICS_LIMIT_INVALID", "limit must be between 1 and 50", nil)
			return
		}
		limit = parsed
	}
	beforeRunID := strings.TrimSpace(r.URL.Query().Get("beforeRunId"))
	if len(beforeRunID) > 128 {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "REVIEW_DIAGNOSTICS_CURSOR_INVALID", "beforeRunId must be at most 128 characters", nil)
		return
	}
	diagnosticService, ok := c.Svc.(interface {
		ConvergenceDiagnostics(context.Context, domain.SessionID, string, string, int) (reviewsvc.ConvergenceDiagnosticsPage, error)
	})
	if !ok {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/sessions/{sessionId}/reviews/convergence")
		return
	}
	diagnostics, err := diagnosticService.ConvergenceDiagnostics(r.Context(), sessionID(r), prURL,
		beforeRunID, limit)
	if errors.Is(err, reviewsvc.ErrDiagnosticsUnavailable) {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/sessions/{sessionId}/reviews/convergence")
		return
	}
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ReviewConvergenceDiagnosticsResponse{
		Version: 1, PullRequestURL: diagnostics.PullRequestURL, Items: diagnostics.Items,
		HasMore: diagnostics.HasMore, NextBeforeRunID: diagnostics.NextBeforeRunID,
	})
}

func (c *ReviewsController) trigger(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/trigger")
		return
	}
	// Body is optional: omitting it runs under the project's configured reviewer.
	var in TriggerReviewRequest
	if err := decodeJSON(r, &in); err != nil && !isEmptyBody(err) {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	// The shared caller middleware records the AO CLI session when present.
	// Never accept a source label from the request body.
	source := domain.ReviewTriggerManual
	if caller.From(r.Context()) != "" {
		source = domain.ReviewTriggerAgent
	}
	res, err := c.Svc.TriggerRequested(r.Context(), sessionID(r), reviewsvc.TriggerRequest{
		Harness:            in.Harness,
		Config:             in.AgentConfig,
		Source:             source,
		InterfaceMode:      in.InterfaceMode,
		PRURL:              strings.TrimSpace(in.PRURL),
		RejectReviewedHead: in.RejectReviewedHead,
		Rerun:              in.Rerun,
		EnableAutoInject:   in.EnableAutoInject,
	})
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	// 201 when a new pass was started; 200 when an existing run for the same
	// commit was reused.
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	reviews := res.Reviews
	if reviews == nil {
		reviews = []reviewcore.PRReviewState{}
	}
	runs := res.Runs
	if runs == nil {
		runs = []domain.ReviewRun{}
	}
	envelope.WriteJSON(w, status, TriggerReviewResponse{
		ReviewerHandleID:  res.ReviewerHandleID,
		Reviews:           reviews,
		Runs:              runs,
		Created:           res.Created,
		AutoInjectEnabled: res.AutoInjectEnabled,
		ReviewerSurface:   reviewerSurfacePayload(res.ReviewerSurface),
	})
}

func (c *ReviewsController) resolveComment(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/comments/resolve")
		return
	}
	var in ResolveReviewCommentRequest
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	if err := c.Svc.ResolveReviewComment(r.Context(), sessionID(r), in.PullRequestURL, in.CommentURL); err != nil {
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ResolveReviewCommentResponse{OK: true})
}

func (c *ReviewsController) rerequest(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/rerequest")
		return
	}
	var in RequestRereviewRequest
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	if err := c.Svc.RequestRereview(r.Context(), sessionID(r), in.PullRequestURL, in.ReviewerID); err != nil {
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, RequestRereviewResponse{OK: true})
}

func (c *ReviewsController) cancel(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/cancel")
		return
	}
	res, err := c.Svc.Cancel(r.Context(), sessionID(r))
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	reviews := res.Reviews
	if reviews == nil {
		reviews = []reviewcore.PRReviewState{}
	}
	envelope.WriteJSON(w, http.StatusOK, CancelReviewResponse{
		ReviewerHandleID: res.ReviewerHandleID,
		Reviews:          reviews,
	})
}

func (c *ReviewsController) kill(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/kill")
		return
	}
	workerID := sessionID(r)
	if err := c.Svc.ArchiveReviewer(r.Context(), workerID); err != nil {
		writeReviewError(w, r, err)
		return
	}
	res, err := c.Svc.List(r.Context(), workerID)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	response := reviewsResponse(res, nil, nil)
	envelope.WriteJSON(w, http.StatusOK, KillReviewResponse{ReviewerHandleID: response.ReviewerHandleID, ReviewerHarness: response.ReviewerHarness, Reviews: response.Reviews, Runs: response.Runs})
}

func (c *ReviewsController) restore(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/restore")
		return
	}
	workerID := sessionID(r)
	if err := c.Svc.RestoreReviewer(r.Context(), workerID); err != nil {
		writeReviewError(w, r, err)
		return
	}
	res, err := c.Svc.List(r.Context(), workerID)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	reviews := res.Reviews
	if reviews == nil {
		reviews = []reviewcore.PRReviewState{}
	}
	runs := res.Runs
	if runs == nil {
		runs = []domain.ReviewRun{}
	}
	envelope.WriteJSON(w, http.StatusOK, RestoreReviewResponse{ReviewerHandleID: res.ReviewerHandleID, ReviewerHarness: res.ReviewerHarness, Reviews: reviews, Runs: runs})
}

func (c *ReviewsController) switchReviewer(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/switch")
		return
	}
	var in SetSessionReviewerRequest
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	res, err := c.Svc.SwitchReviewer(r.Context(), sessionID(r), in.Harness, in.AgentConfig)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, reviewsResponse(res, nil, nil))
}

func reviewsResponse(res reviewcore.SessionReviews, reviews []reviewcore.PRReviewState, runs []domain.ReviewRun) ListReviewsResponse {
	if reviews == nil {
		reviews = res.Reviews
	}
	if reviews == nil {
		reviews = []reviewcore.PRReviewState{}
	}
	if runs == nil {
		runs = res.Runs
	}
	if runs == nil {
		runs = []domain.ReviewRun{}
	}
	return ListReviewsResponse{
		ReviewerHandleID:      res.ReviewerHandleID,
		ReviewerHarness:       res.ReviewerHarness,
		ReviewerActivityState: string(res.ReviewerActivityState),
		Reviews:               reviews,
		Runs:                  runs,
		ReviewerSurface:       reviewerSurfacePayload(res.ReviewerSurface),
		ActiveReviewers:       activeReviewersPayload(res.ActiveReviewers),
	}
}

func activeReviewersPayload(surfaces []domain.ReviewerSurface) []domain.ReviewerSurface {
	if surfaces == nil {
		return []domain.ReviewerSurface{}
	}
	return surfaces
}

func reviewerSurfacePayload(surface domain.ReviewerSurface) *domain.ReviewerSurface {
	if surface.ReviewID == "" {
		return nil
	}
	return &surface
}

func (c *ReviewsController) submit(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/sessions/{sessionId}/reviews/submit")
		return
	}
	var in SubmitReviewInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_BODY", "Invalid request body", nil)
		return
	}
	if len(in.Reviews) > 0 && (in.RunID != "" || in.Verdict != "" || in.Event != "" || in.Body != "" || in.GithubReviewID != "" || len(in.Comments) > 0 || in.Assessment != nil) {
		writeReviewError(w, r, fmt.Errorf("%w: batch cannot also contain single-submission fields", reviewsvc.ErrInvalid))
		return
	}
	reviews := make([]reviewsvc.SubmittedReview, 0, len(in.Reviews))
	if len(in.Reviews) > 0 {
		for _, item := range in.Reviews {
			comments := make([]githubreview.Comment, 0, len(item.Comments))
			for _, comment := range item.Comments {
				comments = append(comments, githubreview.Comment{Path: comment.Path, Line: comment.Line, Side: comment.Side, Body: comment.Body})
			}
			reviews = append(reviews, reviewsvc.SubmittedReview{
				RunID:          item.RunID,
				Verdict:        domain.ReviewVerdict(item.Verdict),
				Event:          item.Event,
				Body:           item.Body,
				GithubReviewID: item.GithubReviewID,
				Comments:       comments,
				Assessment:     item.Assessment,
			})
		}
	} else {
		comments := make([]githubreview.Comment, 0, len(in.Comments))
		for _, comment := range in.Comments {
			comments = append(comments, githubreview.Comment{Path: comment.Path, Line: comment.Line, Side: comment.Side, Body: comment.Body})
		}
		reviews = append(reviews, reviewsvc.SubmittedReview{
			RunID:          in.RunID,
			Verdict:        domain.ReviewVerdict(in.Verdict),
			Event:          in.Event,
			Body:           in.Body,
			GithubReviewID: in.GithubReviewID,
			Comments:       comments,
			Assessment:     in.Assessment,
		})
	}
	runs, err := c.Svc.SubmitMany(r.Context(), sessionID(r), reviews)
	if err != nil {
		writeReviewError(w, r, err)
		return
	}
	first := domain.ReviewRun{}
	if len(runs) > 0 {
		first = runs[0]
	}
	assessmentAccepted := false
	for _, run := range runs {
		if run.Assessment != nil {
			assessmentAccepted = true
			break
		}
	}
	envelope.WriteJSON(w, http.StatusOK, ReviewRunResponse{Review: first, Reviews: runs, AssessmentAccepted: assessmentAccepted})
}

func writeReviewError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, reviewsvc.ErrEvidenceBlocked):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "unprocessable", "REVIEW_EVIDENCE_BLOCKED", err.Error(), nil)
	case errors.Is(err, reviewsvc.ErrInvalid):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "unprocessable", "REVIEW_INVALID", err.Error(), nil)
	case errors.Is(err, reviewsvc.ErrNotFound):
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "REVIEW_NOT_FOUND", err.Error(), nil)
	case errors.Is(err, reviewsvc.ErrReviewAlreadyRunning):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "REVIEW_ALREADY_RUNNING", err.Error(), nil)
	case errors.Is(err, reviewsvc.ErrHeadAlreadyReviewed):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "REVIEW_HEAD_ALREADY_REVIEWED", err.Error(), nil)
	case errors.Is(err, reviewsvc.ErrPROwnedElsewhere):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "REVIEW_PR_OWNED_BY_OTHER_SESSION", err.Error(), nil)
	case errors.Is(err, reviewsvc.ErrConflict):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "REVIEW_CONFLICT", err.Error(), nil)
	case errors.Is(err, reviewsvc.ErrAgentBinaryNotFound):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "unprocessable", "REVIEWER_BINARY_NOT_FOUND", err.Error(), nil)
	case errors.Is(err, ports.ErrChatAuthRequired):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "REVIEWER_AUTH_REQUIRED", "The reviewer agent is installed but not authenticated", nil)
	default:
		envelope.CaptureError(r, err)
		envelope.WriteAPIError(w, r, http.StatusInternalServerError, "internal", "REVIEW_OPERATION_FAILED", "Review operation failed", nil)
	}
}
