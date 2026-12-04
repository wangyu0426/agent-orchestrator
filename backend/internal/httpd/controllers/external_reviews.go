package controllers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/externalreview"
)

// ExternalReviewsManager is the service surface for external PR review intake.
type ExternalReviewsManager interface {
	Admit(ctx context.Context, req externalreview.AdmitRequest) (externalreview.AdmitResult, error)
	List(ctx context.Context, projectID domain.ProjectID) ([]externalreview.AdmissionStatus, error)
	Get(ctx context.Context, admissionID string, refresh bool) (externalreview.AdmissionStatus, error)
	Trigger(ctx context.Context, req externalreview.TriggerRequest) (externalreview.TriggerResult, error)
	Submit(ctx context.Context, req externalreview.SubmitRequest) (domain.ExternalPRReviewRun, error)
	ReplayPublication(ctx context.Context, runID string) (domain.ExternalPRReviewRun, error)
	AcknowledgeHandoff(ctx context.Context, runID string) (domain.ExternalPRReviewRun, error)
}

// ExternalAdmissionIDParam is the path parameter for /api/v1/external-reviews/{admissionId}.
type ExternalAdmissionIDParam struct {
	AdmissionID string `path:"admissionId" required:"true" description:"External PR admission identifier."`
}

// ExternalReviewRunIDParam is the path parameter for /api/v1/external-reviews/runs/{runId}/...
type ExternalReviewRunIDParam struct {
	RunID string `path:"runId" required:"true" description:"External PR review run identifier."`
}

// AdmitExternalPRRequest is the body of POST /api/v1/external-reviews/admit.
type AdmitExternalPRRequest struct {
	ProjectID       domain.ProjectID       `json:"projectId" description:"Registered AO project identifier."`
	Repo            string                 `json:"repo" description:"Canonical GitHub owner/repo."`
	PRNumber        int                    `json:"prNumber" description:"Pull request number."`
	ExpectedBaseSHA string                 `json:"expectedBaseSha" description:"Full expected base commit SHA."`
	ExpectedHeadSHA string                 `json:"expectedHeadSha" description:"Full expected head commit SHA."`
	LinkedIssue     string                 `json:"linkedIssue" description:"Linked issue reference (#10 or owner/repo#10)."`
	AllowedActor    string                 `json:"allowedActor" description:"Explicitly admitted external GitHub actor login."`
	AdmittedBy      string                 `json:"admittedBy,omitempty" description:"Operator provenance identifier."`
	DryRun          bool                   `json:"dryRun,omitempty" description:"Validate live provider facts and route readiness without persisting or mutating."`
	Trigger         bool                   `json:"trigger,omitempty" description:"Trigger review immediately when the admitted PR is ready."`
	Harness         domain.ReviewerHarness `json:"harness,omitempty" description:"Optional reviewer harness override."`
	Model           string                 `json:"model,omitempty" description:"Optional reviewer model override."`
	Effort          string                 `json:"effort,omitempty" description:"Optional reviewer reasoning effort override."`
}

// AdmitExternalPRResponse is the body of POST /api/v1/external-reviews/admit.
type AdmitExternalPRResponse struct {
	DryRun    bool                           `json:"dryRun"`
	Created   bool                           `json:"created"`
	Admission domain.ExternalPRAdmission     `json:"admission"`
	Status    externalreview.AdmissionStatus `json:"status"`
	Route     externalreview.PlannedRoute    `json:"route"`
	Run       *domain.ExternalPRReviewRun    `json:"run,omitempty"`
}

// ListExternalReviewsResponse is the body of GET /api/v1/external-reviews.
type ListExternalReviewsResponse struct {
	Admissions []externalreview.AdmissionStatus `json:"admissions"`
}

// ExternalReviewStatusResponse is the body of GET /api/v1/external-reviews/{admissionId}.
type ExternalReviewStatusResponse struct {
	Status externalreview.AdmissionStatus `json:"status"`
}

// TriggerExternalReviewRequest is the body of POST /api/v1/external-reviews/{admissionId}/trigger.
type TriggerExternalReviewRequest struct {
	Rereview     bool                   `json:"rereview,omitempty" description:"Explicitly request a bounded manual re-review on the same head."`
	Reason       string                 `json:"reason,omitempty" description:"Required audit reason when rereview is true."`
	ReviewIntent string                 `json:"reviewIntent,omitempty" description:"Optional caller-scoped dedupe intent."`
	RequestedBy  string                 `json:"requestedBy,omitempty" description:"Operator provenance identifier."`
	Harness      domain.ReviewerHarness `json:"harness,omitempty" description:"Optional reviewer harness override."`
	Model        string                 `json:"model,omitempty" description:"Optional reviewer model override."`
	Effort       string                 `json:"effort,omitempty" description:"Optional reviewer reasoning effort override."`
}

// TriggerExternalReviewResponse is the body of POST /api/v1/external-reviews/{admissionId}/trigger.
type TriggerExternalReviewResponse struct {
	Created   bool                        `json:"created"`
	Deduped   bool                        `json:"deduped"`
	Deferred  bool                        `json:"deferred"`
	Admission domain.ExternalPRAdmission  `json:"admission"`
	Run       domain.ExternalPRReviewRun  `json:"run"`
	Route     externalreview.PlannedRoute `json:"route"`
}

// SubmitExternalReviewRequest is the body of POST /api/v1/external-reviews/{admissionId}/submit.
type SubmitExternalReviewRequest struct {
	RunID    string                           `json:"runId" description:"External review run identifier."`
	Verdict  string                           `json:"verdict" description:"AO review verdict: approved or changes_requested."`
	Event    string                           `json:"event,omitempty" description:"Optional GitHub review event: APPROVE, REQUEST_CHANGES, or COMMENT."`
	Body     string                           `json:"body,omitempty" description:"Review summary markdown."`
	Comments []domain.ExternalPRReviewFinding `json:"comments,omitempty" description:"Structured inline findings."`
}

// ExternalReviewRunResponse is the body of submit, replay, and handoff acknowledgement endpoints.
type ExternalReviewRunResponse struct {
	Run domain.ExternalPRReviewRun `json:"run"`
}

// ExternalReviewsController owns the /api/v1/external-reviews routes.
type ExternalReviewsController struct {
	Svc ExternalReviewsManager
}

// Register mounts external PR review intake routes on the API router.
func (c *ExternalReviewsController) Register(r chi.Router) {
	r.Post("/external-reviews/admit", c.admit)
	r.Get("/external-reviews", c.list)
	r.Get("/external-reviews/{admissionId}", c.get)
	r.Post("/external-reviews/{admissionId}/trigger", c.trigger)
	r.Post("/external-reviews/{admissionId}/submit", c.submit)
	r.Post("/external-reviews/runs/{runId}/replay", c.replay)
	r.Post("/external-reviews/runs/{runId}/acknowledge", c.acknowledge)
}

func (c *ExternalReviewsController) admit(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/external-reviews/admit")
		return
	}
	var in AdmitExternalPRRequest
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	res, err := c.Svc.Admit(r.Context(), externalreview.AdmitRequest{
		ProjectID:       in.ProjectID,
		Repo:            in.Repo,
		PRNumber:        in.PRNumber,
		ExpectedBaseSHA: in.ExpectedBaseSHA,
		ExpectedHeadSHA: in.ExpectedHeadSHA,
		LinkedIssue:     in.LinkedIssue,
		AllowedActor:    in.AllowedActor,
		AdmittedBy:      in.AdmittedBy,
		DryRun:          in.DryRun,
		Trigger:         in.Trigger,
		Harness:         in.Harness,
		Model:           in.Model,
		Effort:          in.Effort,
	})
	if err != nil {
		writeExternalReviewError(w, r, err)
		return
	}
	status := http.StatusOK
	if res.Created && !res.DryRun {
		status = http.StatusCreated
	}
	envelope.WriteJSON(w, status, AdmitExternalPRResponse{
		DryRun:    res.DryRun,
		Created:   res.Created,
		Admission: res.Admission,
		Status:    res.Status,
		Route:     res.Route,
		Run:       res.Run,
	})
}

func (c *ExternalReviewsController) list(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/external-reviews")
		return
	}
	projectID := domain.ProjectID(strings.TrimSpace(r.URL.Query().Get("projectId")))
	items, err := c.Svc.List(r.Context(), projectID)
	if err != nil {
		writeExternalReviewError(w, r, err)
		return
	}
	if items == nil {
		items = []externalreview.AdmissionStatus{}
	}
	envelope.WriteJSON(w, http.StatusOK, ListExternalReviewsResponse{Admissions: items})
}

func (c *ExternalReviewsController) get(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/external-reviews/{admissionId}")
		return
	}
	admissionID := strings.TrimSpace(chi.URLParam(r, "admissionId"))
	refresh := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("refresh")), "true")
	status, err := c.Svc.Get(r.Context(), admissionID, refresh)
	if err != nil {
		writeExternalReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ExternalReviewStatusResponse{Status: status})
}

func (c *ExternalReviewsController) trigger(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/external-reviews/{admissionId}/trigger")
		return
	}
	var in TriggerExternalReviewRequest
	if err := decodeJSON(r, &in); err != nil && !isEmptyBody(err) {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	res, err := c.Svc.Trigger(r.Context(), externalreview.TriggerRequest{
		AdmissionID:  strings.TrimSpace(chi.URLParam(r, "admissionId")),
		Rereview:     in.Rereview,
		Reason:       in.Reason,
		ReviewIntent: in.ReviewIntent,
		RequestedBy:  in.RequestedBy,
		Harness:      in.Harness,
		Model:        in.Model,
		Effort:       in.Effort,
	})
	if err != nil {
		writeExternalReviewError(w, r, err)
		return
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	envelope.WriteJSON(w, status, TriggerExternalReviewResponse{
		Created:   res.Created,
		Deduped:   res.Deduped,
		Deferred:  res.Deferred,
		Admission: res.Admission,
		Run:       res.Run,
		Route:     res.Route,
	})
}

func (c *ExternalReviewsController) submit(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/external-reviews/{admissionId}/submit")
		return
	}
	var in SubmitExternalReviewRequest
	if err := decodeJSON(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	run, err := c.Svc.Submit(r.Context(), externalreview.SubmitRequest{
		AdmissionID: strings.TrimSpace(chi.URLParam(r, "admissionId")),
		RunID:       strings.TrimSpace(in.RunID),
		Verdict:     domain.ReviewVerdict(strings.TrimSpace(in.Verdict)),
		Event:       strings.TrimSpace(in.Event),
		Body:        in.Body,
		Findings:    in.Comments,
	})
	if err != nil {
		writeExternalReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ExternalReviewRunResponse{Run: run})
}

func (c *ExternalReviewsController) replay(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/external-reviews/runs/{runId}/replay")
		return
	}
	run, err := c.Svc.ReplayPublication(r.Context(), strings.TrimSpace(chi.URLParam(r, "runId")))
	if err != nil {
		writeExternalReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ExternalReviewRunResponse{Run: run})
}

func (c *ExternalReviewsController) acknowledge(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/external-reviews/runs/{runId}/acknowledge")
		return
	}
	run, err := c.Svc.AcknowledgeHandoff(r.Context(), strings.TrimSpace(chi.URLParam(r, "runId")))
	if err != nil {
		writeExternalReviewError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ExternalReviewRunResponse{Run: run})
}

func writeExternalReviewError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, externalreview.ErrNotFound):
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "EXTERNAL_REVIEW_NOT_FOUND", err.Error(), nil)
	case errors.Is(err, externalreview.ErrPRDraft):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_PR_DRAFT", err.Error(), nil)
	case errors.Is(err, externalreview.ErrStaleHead):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_PR_STALE_HEAD", err.Error(), nil)
	case errors.Is(err, externalreview.ErrStaleBase):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_PR_STALE_BASE", err.Error(), nil)
	case errors.Is(err, externalreview.ErrPRNotOpen):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_PR_NOT_OPEN", err.Error(), nil)
	case errors.Is(err, externalreview.ErrQuotaUnavailable):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_REVIEW_QUOTA_UNAVAILABLE", err.Error(), nil)
	case errors.Is(err, externalreview.ErrRereviewLimitExceeded):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_REVIEW_REREVIEW_LIMIT", err.Error(), nil)
	case errors.Is(err, externalreview.ErrReviewAlreadyRunning):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_REVIEW_ALREADY_RUNNING", err.Error(), nil)
	case errors.Is(err, externalreview.ErrConflict):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "EXTERNAL_REVIEW_CONFLICT", err.Error(), nil)
	case errors.Is(err, externalreview.ErrUnauthorizedProject):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "invalid", "EXTERNAL_REVIEW_UNAUTHORIZED_PROJECT", err.Error(), nil)
	case errors.Is(err, externalreview.ErrUnauthorizedActor):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "invalid", "EXTERNAL_REVIEW_UNAUTHORIZED_ACTOR", err.Error(), nil)
	case errors.Is(err, externalreview.ErrIssueMismatch):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "invalid", "EXTERNAL_REVIEW_ISSUE_MISMATCH", err.Error(), nil)
	case errors.Is(err, externalreview.ErrInvalid):
		envelope.WriteAPIError(w, r, http.StatusUnprocessableEntity, "invalid", "EXTERNAL_REVIEW_INVALID", err.Error(), nil)
	default:
		envelope.WriteAPIError(w, r, http.StatusInternalServerError, "internal", "EXTERNAL_REVIEW_FAILED", err.Error(), nil)
	}
}
