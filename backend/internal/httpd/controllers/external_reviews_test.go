package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/externalreview"
)

type fakeExternalReviewsManager struct {
	admitRes  externalreview.AdmitResult
	admitErr  error
	listRes   []externalreview.AdmissionStatus
	listErr   error
	getRes    externalreview.AdmissionStatus
	getErr    error
	trigRes   externalreview.TriggerResult
	trigErr   error
	submitRes domain.ExternalPRReviewRun
	submitErr error
	replayRes domain.ExternalPRReviewRun
	replayErr error
	ackRes    domain.ExternalPRReviewRun
	ackErr    error

	lastRefresh bool
	lastAdmit   externalreview.AdmitRequest
	lastTrigger externalreview.TriggerRequest
}

func (f *fakeExternalReviewsManager) Admit(_ context.Context, req externalreview.AdmitRequest) (externalreview.AdmitResult, error) {
	f.lastAdmit = req
	return f.admitRes, f.admitErr
}
func (f *fakeExternalReviewsManager) List(_ context.Context, _ domain.ProjectID) ([]externalreview.AdmissionStatus, error) {
	return f.listRes, f.listErr
}
func (f *fakeExternalReviewsManager) Get(_ context.Context, _ string, refresh bool) (externalreview.AdmissionStatus, error) {
	f.lastRefresh = refresh
	return f.getRes, f.getErr
}
func (f *fakeExternalReviewsManager) Trigger(_ context.Context, req externalreview.TriggerRequest) (externalreview.TriggerResult, error) {
	f.lastTrigger = req
	return f.trigRes, f.trigErr
}
func (f *fakeExternalReviewsManager) Submit(_ context.Context, _ externalreview.SubmitRequest) (domain.ExternalPRReviewRun, error) {
	return f.submitRes, f.submitErr
}
func (f *fakeExternalReviewsManager) ReplayPublication(_ context.Context, _ string) (domain.ExternalPRReviewRun, error) {
	return f.replayRes, f.replayErr
}
func (f *fakeExternalReviewsManager) AcknowledgeHandoff(_ context.Context, _ string) (domain.ExternalPRReviewRun, error) {
	return f.ackRes, f.ackErr
}

func TestExternalReviewsController_RoutesAndErrorMapping(t *testing.T) {
	fake := &fakeExternalReviewsManager{
		admitRes: externalreview.AdmitResult{
			Created: true,
			Admission: domain.ExternalPRAdmission{
				ID:       "extrev-1",
				Repo:     "wangyu0426/ao-eval-lab",
				PRNumber: 10,
			},
			Route: externalreview.PlannedRoute{Harness: domain.ReviewerCodex, QuotaAvailable: true},
		},
		listRes: []externalreview.AdmissionStatus{{EffectiveState: "ready"}},
		getRes:  externalreview.AdmissionStatus{EffectiveState: "approved", ApprovalStale: true},
		trigRes: externalreview.TriggerResult{
			Created: true,
			Run:     domain.ExternalPRReviewRun{ID: "extrun-1", Status: domain.ExternalReviewRunRunning},
		},
		submitRes: domain.ExternalPRReviewRun{ID: "extrun-1", Status: domain.ExternalReviewRunComplete, Verdict: domain.VerdictApproved},
		replayRes: domain.ExternalPRReviewRun{ID: "extrun-1", GithubReviewState: domain.GithubReviewStateApproved},
		ackRes:    domain.ExternalPRReviewRun{ID: "extrun-1", HandoffStatus: domain.ExternalHandoffAcknowledged},
	}

	r := chi.NewRouter()
	(&controllers.ExternalReviewsController{Svc: fake}).Register(r)

	// Admit -> 201
	body, _ := json.Marshal(controllers.AdmitExternalPRRequest{
		ProjectID:       "eval-lab",
		Repo:            "wangyu0426/ao-eval-lab",
		PRNumber:        10,
		ExpectedBaseSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ExpectedHeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		LinkedIssue:     "#10",
		AllowedActor:    "wangyu0426",
	})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/external-reviews/admit", bytes.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /external-reviews/admit status = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}

	// List -> 200
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/external-reviews?projectId=eval-lab", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /external-reviews status = %d, want 200", rec.Code)
	}

	// Get with refresh=true -> 200
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/external-reviews/extrev-1?refresh=true", nil))
	if rec.Code != http.StatusOK || !fake.lastRefresh {
		t.Fatalf("GET /external-reviews/extrev-1 status=%d refresh=%v", rec.Code, fake.lastRefresh)
	}

	// Trigger -> 201
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/external-reviews/extrev-1/trigger", bytes.NewReader([]byte(`{}`))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /trigger status = %d, want 201", rec.Code)
	}

	// Draft conflict -> 409 with EXTERNAL_PR_DRAFT
	fake.trigErr = externalreview.ErrPRDraft
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/external-reviews/extrev-1/trigger", bytes.NewReader([]byte(`{}`))))
	if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte("EXTERNAL_PR_DRAFT")) {
		t.Fatalf("draft trigger status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.trigErr = nil

	// Unauthorized actor -> 422
	fake.admitErr = externalreview.ErrUnauthorizedActor
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/external-reviews/admit", bytes.NewReader(body)))
	if rec.Code != http.StatusUnprocessableEntity || !bytes.Contains(rec.Body.Bytes(), []byte("EXTERNAL_REVIEW_UNAUTHORIZED_ACTOR")) {
		t.Fatalf("unauthorized actor status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.admitErr = nil

	// Submit, Replay, Acknowledge -> 200
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/external-reviews/extrev-1/submit", `{"runId":"extrun-1","verdict":"approved"}`},
		{"/external-reviews/runs/extrun-1/replay", `{}`},
		{"/external-reviews/runs/extrun-1/acknowledge", `{}`},
	} {
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader([]byte(tc.body))))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s status = %d, want 200 (%s)", tc.path, rec.Code, rec.Body.String())
		}
	}
}
