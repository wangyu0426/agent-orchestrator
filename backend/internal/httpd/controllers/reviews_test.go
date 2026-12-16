package controllers_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewreceipt"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type fakeReviewService struct {
	// triggeredHarness/config record the override the controller forwarded.
	triggeredHarness  domain.ReviewerHarness
	triggeredConfig   domain.AgentConfig
	triggeredMode     domain.ReviewerInterfaceMode
	triggeredRerun    bool
	triggerErr        error
	submitErr         error
	cancelErr         error
	trigger           reviewcore.TriggerResult
	cancel            reviewcore.CancelResult
	list              reviewcore.SessionReviews
	listCalls         int
	submitted         []reviewsvc.SubmittedReview
	activityID        string
	activitySignal    reviewsvc.ActivitySignal
	activityErr       error
	killed            bool
	teardown          bool
	restored          bool
	switchedHarness   domain.ReviewerHarness
	rereviewSession   domain.SessionID
	rereviewPRURL     string
	rereviewReviewer  string
	triggerRequest    reviewsvc.TriggerRequest
	autoInjectEnabled bool
	rereviewErr       error
	resolveSession    domain.SessionID
	resolvePRURL      string
	resolveCommentURL string
	resolveErr        error
	budgetAuthCalls   int
	budgetAuthSession domain.SessionID
	budgetAuthPRURL   string
	budgetAuthLimit   *int
	budgetAuthReason  string
	diagnostics       reviewsvc.ConvergenceDiagnosticsPage
	diagnosticsErr    error
	diagnosticsCalls  int
	diagnosticsWorker domain.SessionID
	diagnosticsPRURL  string
	diagnosticsCursor string
	diagnosticsLimit  int
	pilotSummary      domain.StrictPilotSummary
	pilotControl      reviewauthority.StrictPilotControl
	pilotStopCalls    int
	pilotResumeCalls  int
	pilotStopReason   string
	pilotResumeReason string
	pilotErr          error
	receiptRefs       []domain.StrictReceiptRef
	receiptSubmitRef  domain.StrictReceiptRef
	receiptReplay     bool
	receiptErr        error
	holdInspection    reviewsvc.HoldInspection
	holdDisposeRes    reviewsvc.DisposeHoldFindingResult
	holdRecoverRes    reviewsvc.RecoverHoldResult
	holdErr           error
}

func (*fakeReviewService) RecoverChatReviewers(context.Context) error { return nil }

func (f *fakeReviewService) runTrigger(
	_ context.Context,
	_ domain.SessionID,
	harness domain.ReviewerHarness,
	config domain.AgentConfig,
) (reviewcore.TriggerResult, error) {
	f.triggeredHarness = harness
	f.triggeredConfig = config
	if f.triggerErr != nil {
		return reviewcore.TriggerResult{}, f.triggerErr
	}
	if f.trigger.ReviewerHandleID != "" || f.trigger.Run.ID != "" || f.trigger.Reviews != nil || f.trigger.CreatedRuns != nil {
		return f.trigger, nil
	}
	return reviewcore.TriggerResult{Run: domain.ReviewRun{ID: "run-1"}, Created: true}, nil
}

func (f *fakeReviewService) TriggerRequested(ctx context.Context, workerID domain.SessionID, req reviewsvc.TriggerRequest) (reviewsvc.TriggerOutcome, error) {
	f.triggerRequest = req
	f.triggeredRerun = req.Rerun
	f.triggeredMode = req.InterfaceMode
	res, err := f.runTrigger(ctx, workerID, req.Harness, req.Config)
	if err != nil {
		return reviewsvc.TriggerOutcome{}, err
	}
	return reviewsvc.TriggerOutcome{TriggerResult: res, AutoInjectEnabled: req.EnableAutoInject && f.autoInjectEnabled}, nil
}

func (f *fakeReviewService) RequestRereview(_ context.Context, workerID domain.SessionID, prURL, reviewer string) error {
	f.rereviewSession = workerID
	f.rereviewPRURL = prURL
	f.rereviewReviewer = reviewer
	return f.rereviewErr
}

func (f *fakeReviewService) ResolveReviewComment(_ context.Context, workerID domain.SessionID, prURL, commentURL string) error {
	f.resolveSession = workerID
	f.resolvePRURL = prURL
	f.resolveCommentURL = commentURL
	return f.resolveErr
}

func (f *fakeReviewService) TriggerAuto(context.Context, domain.SessionID, domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	return reviewcore.TriggerResult{}, nil
}

func (f *fakeReviewService) Submit(context.Context, domain.SessionID, string, domain.ReviewVerdict, string, string) (domain.ReviewRun, error) {
	return domain.ReviewRun{}, nil
}

func (f *fakeReviewService) ApplyReviewActivitySignal(_ context.Context, reviewSessionID string, signal reviewsvc.ActivitySignal) error {
	f.activityID = reviewSessionID
	f.activitySignal = signal
	return f.activityErr
}

func (f *fakeReviewService) Cancel(context.Context, domain.SessionID) (reviewcore.CancelResult, error) {
	if f.cancelErr != nil {
		return reviewcore.CancelResult{}, f.cancelErr
	}
	return f.cancel, nil
}

func (f *fakeReviewService) TerminateReviewer(context.Context, domain.SessionID, string) error {
	f.killed = true
	f.list.ReviewerHandleID = ""
	return nil
}

func (f *fakeReviewService) ArchiveReviewer(ctx context.Context, id domain.SessionID) error {
	f.list.ReviewerSurface = domain.ReviewerSurface{}
	return f.TerminateReviewer(ctx, id, "")
}

func (f *fakeReviewService) TeardownReviewerTerminal(context.Context, domain.SessionID) error {
	f.teardown = true
	f.list.ReviewerHandleID = ""
	return nil
}

func (f *fakeReviewService) RestoreReviewer(context.Context, domain.SessionID) error {
	f.restored = true
	if f.list.ReviewerHandleID == "" {
		f.list.ReviewerHandleID = "review-mer-1"
	}
	return nil
}

func (f *fakeReviewService) SwitchReviewer(_ context.Context, _ domain.SessionID, harness domain.ReviewerHarness, _ domain.AgentConfig) (reviewcore.SessionReviews, error) {
	f.switchedHarness = harness
	f.list.ReviewerHarness = harness
	if f.list.Runs == nil {
		f.list.Runs = []domain.ReviewRun{}
	}
	if f.list.Reviews == nil {
		f.list.Reviews = []reviewcore.PRReviewState{}
	}
	return f.list, nil
}

func (f *fakeReviewService) SubmitMany(_ context.Context, _ domain.SessionID, reviews []reviewsvc.SubmittedReview) ([]domain.ReviewRun, error) {
	f.submitted = append([]reviewsvc.SubmittedReview(nil), reviews...)
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	runs := make([]domain.ReviewRun, 0, len(reviews))
	for _, review := range reviews {
		run := domain.ReviewRun{ID: review.RunID, Verdict: review.Verdict, Body: review.Body, GithubReviewID: review.GithubReviewID}
		if review.Assessment != nil {
			run.Status, run.Verdict, run.Assessment = domain.ReviewRunRunning, domain.VerdictNone, review.Assessment
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func (f *fakeReviewService) List(context.Context, domain.SessionID) (reviewcore.SessionReviews, error) {
	f.listCalls++
	return f.list, nil
}

func (f *fakeReviewService) ConvergenceDiagnostics(_ context.Context, workerID domain.SessionID, prURL, beforeRunID string, limit int) (reviewsvc.ConvergenceDiagnosticsPage, error) {
	f.diagnosticsCalls++
	f.diagnosticsWorker, f.diagnosticsPRURL, f.diagnosticsCursor, f.diagnosticsLimit = workerID, prURL, beforeRunID, limit
	return f.diagnostics, f.diagnosticsErr
}

func (f *fakeReviewService) AuthorizePRReviewRounds(_ context.Context, workerID domain.SessionID, prURL string, limit *int, reason string) (domain.AutoReviewRoundBudget, error) {
	f.budgetAuthCalls++
	f.budgetAuthSession = workerID
	f.budgetAuthPRURL = prURL
	f.budgetAuthLimit = limit
	f.budgetAuthReason = reason
	return domain.AutoReviewRoundBudget{EffectiveLimit: 5, LatestAuthorizationReason: reason}, nil
}

func (f *fakeReviewService) StrictPilotSummary(context.Context) (domain.StrictPilotSummary, error) {
	if f.pilotErr != nil {
		return domain.StrictPilotSummary{}, f.pilotErr
	}
	return f.pilotSummary, nil
}

func (f *fakeReviewService) StopStrictPilot(_ context.Context, reason string) (reviewauthority.StrictPilotControl, error) {
	f.pilotStopCalls++
	f.pilotStopReason = reason
	if f.pilotErr != nil {
		return reviewauthority.StrictPilotControl{}, f.pilotErr
	}
	if strings.TrimSpace(reason) == "" {
		return reviewauthority.StrictPilotControl{}, fmt.Errorf("%w: reason is required", reviewauthority.ErrInvalid)
	}
	f.pilotControl = reviewauthority.StrictPilotControl{EnrollmentPaused: true, Actor: "owner_capability", Reason: reason}
	return f.pilotControl, nil
}

func (f *fakeReviewService) ResumeStrictPilot(_ context.Context, reason string) (reviewauthority.StrictPilotControl, error) {
	f.pilotResumeCalls++
	f.pilotResumeReason = reason
	if f.pilotErr != nil {
		return reviewauthority.StrictPilotControl{}, f.pilotErr
	}
	if strings.TrimSpace(reason) == "" {
		return reviewauthority.StrictPilotControl{}, fmt.Errorf("%w: reason is required", reviewauthority.ErrInvalid)
	}
	f.pilotControl = reviewauthority.StrictPilotControl{EnrollmentPaused: false, Actor: "owner_capability", Reason: reason}
	return f.pilotControl, nil
}

func (f *fakeReviewService) RecordRunReceipt(context.Context, string, reviewreceipt.SignedReceipt) (domain.StrictReceiptRef, bool, error) {
	if f.receiptErr != nil {
		return domain.StrictReceiptRef{}, false, f.receiptErr
	}
	return f.receiptSubmitRef, f.receiptReplay, nil
}

func (f *fakeReviewService) ListRunReceipts(context.Context, domain.SessionID, string) ([]domain.StrictReceiptRef, error) {
	if f.receiptErr != nil {
		return nil, f.receiptErr
	}
	return f.receiptRefs, nil
}

func (f *fakeReviewService) InspectHold(context.Context, domain.SessionID, string) (reviewsvc.HoldInspection, error) {
	if f.holdErr != nil {
		return reviewsvc.HoldInspection{}, f.holdErr
	}
	return f.holdInspection, nil
}

func (f *fakeReviewService) DisposeHoldFinding(context.Context, domain.SessionID, reviewsvc.DisposeHoldFindingRequest) (reviewsvc.DisposeHoldFindingResult, error) {
	if f.holdErr != nil {
		return reviewsvc.DisposeHoldFindingResult{}, f.holdErr
	}
	return f.holdDisposeRes, nil
}

func (f *fakeReviewService) RecoverHold(context.Context, domain.SessionID, reviewsvc.RecoverHoldRequest) (reviewsvc.RecoverHoldResult, error) {
	if f.holdErr != nil {
		return reviewsvc.RecoverHoldResult{}, f.holdErr
	}
	return f.holdRecoverRes, nil
}

func newReviewTestServer(t *testing.T, svc reviewsvc.Manager) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{Reviews: svc}, httpd.ControlDeps{}))
	t.Cleanup(srv.Close)
	return srv
}

func TestReviewsTrigger_MissingReviewerBinaryReturns422WithCause(t *testing.T) {
	err := fmt.Errorf("launch reviewer: reviewer command: claude: %w", ports.ErrAgentBinaryNotFound)
	srv := newReviewTestServer(t, &fakeReviewService{triggerErr: err})

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/trigger", "")
	assertJSON(t, headers)
	assertErrorCode(t, body, status, http.StatusUnprocessableEntity, "REVIEWER_BINARY_NOT_FOUND")

	var got errorBody
	mustJSON(t, body, &got)
	if !strings.Contains(got.Message, "claude") || !strings.Contains(got.Message, ports.ErrAgentBinaryNotFound.Error()) {
		t.Fatalf("message = %q, want reviewer binary cause", got.Message)
	}
}

func TestReviewsTrigger_UnauthenticatedReviewerReturns409(t *testing.T) {
	srv := newReviewTestServer(t, &fakeReviewService{triggerErr: fmt.Errorf("reviewer harness %q: %w", "claude-code", ports.ErrChatAuthRequired)})

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/trigger", "")
	assertJSON(t, headers)
	assertErrorCode(t, body, status, http.StatusConflict, "REVIEWER_AUTH_REQUIRED")

	var got errorBody
	mustJSON(t, body, &got)
	if got.Message != "The reviewer agent is installed but not authenticated" {
		t.Fatalf("message = %q", got.Message)
	}
}

func TestReviewActivityPersistsReviewerNativeSessionID(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/reviews/review-1/activity", `{"event":"session-start","agentSessionId":"native-review-1","launchId":"launch-7"}`)
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if svc.activityID != "review-1" {
		t.Fatalf("activity id = %q, want review-1", svc.activityID)
	}
	if svc.activitySignal.Event != "session-start" || svc.activitySignal.AgentSessionID != "native-review-1" || svc.activitySignal.LaunchID != "launch-7" {
		t.Fatalf("activity signal = %+v", svc.activitySignal)
	}
}

func TestReviewActivityPersistsReviewerState(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/reviews/review-1/activity", `{"event":"stop","state":"idle"}`)
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if svc.activitySignal.State != domain.ActivityIdle {
		t.Fatalf("activity signal = %+v", svc.activitySignal)
	}
}

func TestReviewActivityIgnoresUnknownStateWithoutMetadata(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/reviews/review-1/activity", `{"state":"busy"}`)
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if svc.activityID != "" {
		t.Fatalf("activity should be ignored, got id=%q signal=%+v", svc.activityID, svc.activitySignal)
	}
}

func TestReviewsListIncludesReviewStates(t *testing.T) {
	srv := newReviewTestServer(t, &fakeReviewService{list: reviewcore.SessionReviews{
		ReviewerHandleID:      "review-mer-1",
		ReviewerHarness:       domain.ReviewerCodex,
		ReviewerActivityState: domain.ActivityIdle,
		Runs: []domain.ReviewRun{{ID: "run-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", AutoInjectReview: false,
			ReviewPlan: &domain.ReviewPlan{Version: 1, Mode: domain.ReviewPlanModeFullFallback,
				BaselineRunID: "baseline-run", BaselineSHA: "sha0", BaseSHA: "base-sha", MergeBaseSHA: "merge-base-sha",
				TargetSHA: "sha1", PolicyHash: "policy-hash", FallbackReason: "incremental_selection_disabled",
				CoverageOutcome: domain.ReviewPlanCoveragePending}}},
		Reviews: []reviewcore.PRReviewState{{PRURL: "https://github.com/o/r/pull/1", PRNumber: 1, TargetSHA: "sha1", Status: reviewcore.ReviewStateUpToDate}},
	}})

	body, status, headers := doRequest(t, srv, "GET", "/api/v1/sessions/mer-1/reviews", "")
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if !strings.Contains(string(body), `"reviews"`) || !strings.Contains(string(body), `"up_to_date"`) || !strings.Contains(string(body), `"reviewerHandleId":"review-mer-1"`) || !strings.Contains(string(body), `"reviewerHarness":"codex"`) || !strings.Contains(string(body), `"reviewerActivityState":"idle"`) {
		t.Fatalf("body missing review states/handle: %s", body)
	}
	if !strings.Contains(string(body), `"autoInjectReview":false`) {
		t.Fatalf("body missing stored AO injection decision: %s", body)
	}
	for _, want := range []string{`"reviewPlan"`, `"mode":"full_fallback"`, `"fallbackReason":"incremental_selection_disabled"`, `"coverageOutcome":"pending"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body missing durable review plan field %s: %s", want, body)
		}
	}
	if strings.Contains(string(body), `"items"`) || strings.Contains(string(body), `"reviewItems"`) || strings.Contains(string(body), `"reviewRuns"`) {
		t.Fatalf("body contains deprecated review item aliases: %s", body)
	}
}

func TestReviewsConvergenceDiagnosticsAreReadOnlyAndBounded(t *testing.T) {
	svc := &fakeReviewService{diagnostics: reviewsvc.ConvergenceDiagnosticsPage{
		PullRequestURL: "https://github.com/o/r/pull/1", NextBeforeRunID: "run-1",
		Items: []domain.ReviewRunDiagnostics{{Version: 1, RunID: "run-1", PlanState: "missing", PlanMissingReason: "no_server_selected_plan",
			AssessmentState: "missing", AssessmentReason: "no_persisted_assessment", UsageEvidence: domain.ReviewUsageEvidence{State: "missing", MissingReason: "run_level_usage_not_attributed"}}},
		HasMore: true,
	}}
	srv := newReviewTestServer(t, svc)
	body, status, _ := doRequest(t, srv, "GET", "/api/v1/sessions/mer-1/reviews/convergence?prUrl=https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1&limit=5&beforeRunId=run-2", "")
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	for _, want := range []string{`"runId":"run-1"`, `"hasMore":true`, `"nextBeforeRunId":"run-1"`, `"assessmentMissingReason":"no_persisted_assessment"`, `"state":"missing"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("response missing %s: %s", want, body)
		}
	}
	if svc.diagnosticsCalls != 1 || svc.listCalls != 0 || svc.diagnosticsWorker != "mer-1" || svc.diagnosticsPRURL != "https://github.com/o/r/pull/1" ||
		svc.diagnosticsCursor != "run-2" || svc.diagnosticsLimit != 5 {
		t.Fatalf("diagnostic request = diag calls %d list calls %d worker %q pr %q cursor %q limit %d", svc.diagnosticsCalls, svc.listCalls, svc.diagnosticsWorker, svc.diagnosticsPRURL, svc.diagnosticsCursor, svc.diagnosticsLimit)
	}

	body, status, _ = doRequest(t, srv, "GET", "/api/v1/sessions/mer-1/reviews", "")
	if status != http.StatusOK || strings.Contains(string(body), `"runId"`) || svc.diagnosticsCalls != 1 || svc.listCalls != 1 {
		t.Fatalf("default list changed: status=%d diagCalls=%d listCalls=%d body=%s", status, svc.diagnosticsCalls, svc.listCalls, body)
	}
}

func TestReviewsDiagnosticsRequirePRAndRejectOutOfBoundsLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "missing pull request", path: "/api/v1/sessions/mer-1/reviews/convergence"},
		{name: "limit too large", path: "/api/v1/sessions/mer-1/reviews/convergence?prUrl=https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1&limit=51"},
		{name: "cursor too long", path: "/api/v1/sessions/mer-1/reviews/convergence?prUrl=https%3A%2F%2Fgithub.com%2Fo%2Fr%2Fpull%2F1&beforeRunId=" + strings.Repeat("x", 129)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeReviewService{}
			srv := newReviewTestServer(t, svc)
			body, status, _ := doRequest(t, srv, "GET", tc.path, "")
			if status != http.StatusBadRequest || svc.diagnosticsCalls != 0 {
				t.Fatalf("status=%d calls=%d body=%s", status, svc.diagnosticsCalls, body)
			}
		})
	}
}

func TestReviewRoundBudgetRequiresOwnerCapabilityAndRejectsManagedCaller(t *testing.T) {
	const token = "test-review-round-owner-capability-123456"
	svc := &fakeReviewService{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{
		Reviews: svc, ReviewOwnerDigest: sha256.Sum256([]byte(token)),
	}, httpd.ControlDeps{})

	for _, tc := range []struct {
		name       string
		authority  string
		caller     string
		lan        bool
		wantStatus int
	}{
		{name: "missing capability", wantStatus: http.StatusForbidden},
		{name: "wrong capability", authority: "Bearer wrong", wantStatus: http.StatusForbidden},
		{name: "managed caller", authority: "Bearer " + token, caller: "worker-1", wantStatus: http.StatusForbidden},
		{name: "LAN request", authority: "Bearer " + token, lan: true, wantStatus: http.StatusForbidden},
		{name: "owner capability", authority: "Bearer " + token, wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/api/v1/sessions/mer-1/reviews/round-budget",
				strings.NewReader(`{"pullRequestUrl":"https://github.com/o/r/pull/1","limit":5,"reason":"owner approved"}`))
			if tc.authority != "" {
				req.Header.Set("Authorization", tc.authority)
			}
			if tc.caller != "" {
				req.Header.Set("X-AO-Caller-Session", tc.caller)
			}
			if tc.lan {
				req = req.WithContext(requestscope.WithLAN(req.Context()))
			}
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != tc.wantStatus {
				t.Fatalf("status=%d body=%s, want %d", res.Code, res.Body.String(), tc.wantStatus)
			}
		})
	}
	if svc.budgetAuthCalls != 1 || svc.budgetAuthSession != "mer-1" || svc.budgetAuthPRURL != "https://github.com/o/r/pull/1" || svc.budgetAuthLimit == nil || *svc.budgetAuthLimit != 5 || svc.budgetAuthReason != "owner approved" {
		t.Fatalf("authorized calls=%d session=%q pr=%q limit=%v reason=%q", svc.budgetAuthCalls, svc.budgetAuthSession, svc.budgetAuthPRURL, svc.budgetAuthLimit, svc.budgetAuthReason)
	}
}

func TestReviewsTriggerIncludesBatchFields(t *testing.T) {
	run1 := domain.ReviewRun{ID: "run-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1"}
	run2 := domain.ReviewRun{ID: "run-2", PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2"}
	srv := newReviewTestServer(t, &fakeReviewService{trigger: reviewcore.TriggerResult{
		Run:              run1,
		ReviewerHandleID: "review-mer-1",
		Created:          true,
		CreatedRuns:      []domain.ReviewRun{run1, run2},
		Runs:             []domain.ReviewRun{run1, run2},
		Reviews: []reviewcore.PRReviewState{
			{PRURL: run1.PRURL, PRNumber: 1, TargetSHA: run1.TargetSHA, Status: reviewcore.ReviewStateRunning, LatestRun: &run1},
			{PRURL: run2.PRURL, PRNumber: 2, TargetSHA: run2.TargetSHA, Status: reviewcore.ReviewStateRunning, LatestRun: &run2},
		},
	}})

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/trigger", "")
	assertJSON(t, headers)
	if status != http.StatusCreated {
		t.Fatalf("status = %d body=%s", status, body)
	}
	for _, want := range []string{`"reviews"`, `"runs"`, `"running"`, `"run-1"`, `"run-2"`, `"reviewerHandleId":"review-mer-1"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
	for _, unwanted := range []string{`"reviewItems"`, `"items"`, `"createdReviews"`, `"createdRuns"`, `"reviewRuns"`, `"review":`} {
		if strings.Contains(string(body), unwanted) {
			t.Fatalf("body contains deprecated field %s: %s", unwanted, body)
		}
	}
}

func TestReviewsTriggerForwardsRequestedInterfaceMode(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)
	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/trigger", `{"harness":"codex","interfaceMode":"tui"}`)
	if status != http.StatusCreated {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if svc.triggeredHarness != domain.ReviewerCodex || svc.triggeredMode != domain.ReviewerInterfaceTUI {
		t.Fatalf("triggered harness=%q mode=%q", svc.triggeredHarness, svc.triggeredMode)
	}
}

func TestReviewsResolveCommentForwardsPRAndComment(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/comments/resolve", `{"pullRequestUrl":"https://github.com/o/r/pull/1","commentUrl":"https://github.com/o/r/pull/1#discussion_r1"}`)
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if svc.resolveSession != "mer-1" || svc.resolvePRURL != "https://github.com/o/r/pull/1" || svc.resolveCommentURL != "https://github.com/o/r/pull/1#discussion_r1" {
		t.Fatalf("request = session %q pr %q comment %q", svc.resolveSession, svc.resolvePRURL, svc.resolveCommentURL)
	}
	if !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("body missing ok: %s", body)
	}
}

func TestReviewsRerequestForwardsReviewerAndPR(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/rerequest", `{"reviewerId":"prateek","pullRequestUrl":"https://github.com/o/r/pull/1"}`)
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if svc.rereviewSession != "mer-1" || svc.rereviewReviewer != "prateek" || svc.rereviewPRURL != "https://github.com/o/r/pull/1" {
		t.Fatalf("request = session %q reviewer %q pr %q", svc.rereviewSession, svc.rereviewReviewer, svc.rereviewPRURL)
	}
	if !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("body missing ok: %s", body)
	}
}

func TestReviewsRerequestInvalidJSON(t *testing.T) {
	srv := newReviewTestServer(t, &fakeReviewService{})

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/rerequest", `{`)
	assertJSON(t, headers)
	assertErrorCode(t, body, status, http.StatusBadRequest, "INVALID_JSON")
}

func TestReviewsCancelIncludesReviewStates(t *testing.T) {
	srv := newReviewTestServer(t, &fakeReviewService{cancel: reviewcore.CancelResult{
		ReviewerHandleID: "review-mer-1",
		Reviews: []reviewcore.PRReviewState{
			{PRURL: "https://github.com/o/r/pull/1", PRNumber: 1, TargetSHA: "sha1", Status: reviewcore.ReviewStateNeedsReview},
		},
	}})

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/cancel", "")
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	for _, want := range []string{`"reviews"`, `"needs_review"`, `"reviewerHandleId":"review-mer-1"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
}

func TestReviewsCancelMapsNativeSubmissionConflictTo409(t *testing.T) {
	srv := newReviewTestServer(t, &fakeReviewService{cancelErr: fmt.Errorf("native review submission in progress: %w", reviewsvc.ErrConflict)})

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/cancel", "")
	assertJSON(t, headers)
	assertErrorCode(t, body, status, http.StatusConflict, "REVIEW_CONFLICT")
}

func TestReviewsKillArchivesReviewerSurface(t *testing.T) {
	svc := &fakeReviewService{list: reviewcore.SessionReviews{
		ReviewerHandleID: "review-mer-1",
		ReviewerHarness:  domain.ReviewerCodex,
		ReviewerSurface:  domain.ReviewerSurface{Mode: domain.ReviewerInterfaceChat, ReviewID: "review-1", Harness: domain.ReviewerCodex},
		Reviews:          []reviewcore.PRReviewState{{PRURL: "https://github.com/o/r/pull/1", PRNumber: 1, TargetSHA: "sha1", Status: reviewcore.ReviewStateNeedsReview}},
		Runs:             []domain.ReviewRun{{ID: "run-1", SessionID: "mer-1", Harness: domain.ReviewerCodex}},
	}}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/kill", "")
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if !svc.killed {
		t.Fatal("ArchiveReviewer was not called")
	}
	for _, want := range []string{`"reviewerHandleId":""`, `"reviews"`, `"runs"`, `"run-1"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}

	refreshed, status, _ := doRequest(t, srv, "GET", "/api/v1/sessions/mer-1/reviews", "")
	if status != http.StatusOK || strings.Contains(string(refreshed), `"reviewerSurface"`) || !strings.Contains(string(refreshed), `"run-1"`) {
		t.Fatalf("archived refresh: %d %s", status, refreshed)
	}
}

func TestReviewsRestoreReturnsReviewerHandle(t *testing.T) {
	svc := &fakeReviewService{list: reviewcore.SessionReviews{
		ReviewerHarness: domain.ReviewerCodex,
		Reviews:         []reviewcore.PRReviewState{{PRURL: "https://github.com/o/r/pull/1", PRNumber: 1, TargetSHA: "sha1", Status: reviewcore.ReviewStateNeedsReview}},
		Runs:            []domain.ReviewRun{{ID: "run-1", SessionID: "mer-1", Harness: domain.ReviewerCodex}},
	}}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/restore", "")
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if !svc.restored {
		t.Fatal("RestoreReviewer was not called")
	}
	for _, want := range []string{`"reviewerHandleId":"review-mer-1"`, `"reviews"`, `"runs"`, `"run-1"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
}

func TestReviewsSwitchReturnsAuthoritativeReviewState(t *testing.T) {
	svc := &fakeReviewService{list: reviewcore.SessionReviews{
		ReviewerHandleID: "review-mer-2",
		Reviews:          []reviewcore.PRReviewState{{PRURL: "https://github.com/o/r/pull/1", PRNumber: 1, TargetSHA: "sha1", Status: reviewcore.ReviewStateNeedsReview}},
		Runs:             []domain.ReviewRun{{ID: "run-1", SessionID: "mer-1", Harness: domain.ReviewerClaudeCode}},
	}}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/switch", `{"harness":"claude-code"}`)
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if svc.switchedHarness != domain.ReviewerClaudeCode {
		t.Fatalf("switched harness = %q, want claude-code", svc.switchedHarness)
	}
	for _, want := range []string{`"reviewerHandleId":"review-mer-2"`, `"reviewerHarness":"claude-code"`, `"reviews"`, `"runs"`, `"run-1"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
}

func TestReviewsSubmitAcceptsBatchedReviews(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/submit", `{"reviews":[{"runId":"run-1","verdict":"changes_requested","event":"REQUEST_CHANGES","body":"fix auth","comments":[{"path":"auth.go","line":12,"side":"RIGHT","body":"Check this value."}]},{"runId":"run-2","verdict":"approved"}]}`)
	assertJSON(t, headers)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	if len(svc.submitted) != 2 || svc.submitted[0].RunID != "run-1" || svc.submitted[1].Verdict != domain.VerdictApproved {
		t.Fatalf("submitted = %+v", svc.submitted)
	}
	if svc.submitted[0].Event != "REQUEST_CHANGES" || len(svc.submitted[0].Comments) != 1 || svc.submitted[0].Comments[0].Side != "RIGHT" {
		t.Fatalf("native review fields were not forwarded: %+v", svc.submitted[0])
	}
	for _, want := range []string{`"reviews"`, `"run-1"`, `"run-2"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("body missing %s: %s", want, body)
		}
	}
}

func TestReviewsSubmitRoundTripsTypedAssessmentForSingleAndBatch(t *testing.T) {
	assessment := `{"version":1,"runId":"run-1","targetSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","policy":{"ownerId":"owner","revision":"r1","sourceKind":"owner_config","sourceId":"settings","digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"acceptance":[],"acceptanceDigest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","planDigest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","completion":"complete","consistency":"checked","coverage":[],"evidence":[],"prior":[],"findings":[]}`
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "single", body: `{"runId":"run-1","verdict":"approved","assessment":` + assessment + `}`},
		{name: "batch", body: `{"reviews":[{"runId":"run-1","verdict":"approved","assessment":` + assessment + `}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeReviewService{}
			srv := newReviewTestServer(t, svc)
			body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/submit", tc.body)
			assertJSON(t, headers)
			if status != http.StatusOK || len(svc.submitted) != 1 {
				t.Fatalf("submit: status=%d submitted=%+v body=%s", status, svc.submitted, body)
			}
			if got := svc.submitted[0].Assessment; got == nil || got.RunID != "run-1" || got.TargetSHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || got.Policy.Digest == "" {
				t.Fatalf("forwarded assessment = %+v", got)
			}
			if !strings.Contains(string(body), `"assessmentAccepted":true`) {
				t.Fatalf("response did not confirm pending assessment ingress: %s", body)
			}
		})
	}
}

func TestReviewsSubmitRejectsUnknownAssessmentFieldsAndMixedBatchEnvelope(t *testing.T) {
	srv := newReviewTestServer(t, &fakeReviewService{})
	assessment := `{"version":1,"runId":"run-1","targetSha":"head","unknownClaim":"approved"}`
	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/submit", `{"runId":"run-1","verdict":"approved","assessment":`+assessment+`}`)
	assertJSON(t, headers)
	if status != http.StatusBadRequest {
		t.Fatalf("unknown nested assessment field status=%d body=%s", status, body)
	}

	assessment = `{"version":1,"runId":"run-1","targetSha":"head","policy":{"ownerId":"owner","unknownPolicyField":true}}`
	body, status, headers = doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/submit", `{"runId":"run-1","verdict":"approved","assessment":`+assessment+`}`)
	assertJSON(t, headers)
	if status != http.StatusBadRequest {
		t.Fatalf("unknown nested policy field status=%d body=%s", status, body)
	}

	body, status, headers = doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/submit", `{"runId":"run-1","reviews":[{"runId":"run-2","verdict":"approved"}]}`)
	assertJSON(t, headers)
	assertErrorCode(t, body, status, http.StatusUnprocessableEntity, "REVIEW_INVALID")
}

func TestReviewsSubmitMapsInvalidRequestTo422(t *testing.T) {
	svc := &fakeReviewService{submitErr: fmt.Errorf("native review request: %w", reviewsvc.ErrInvalid)}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/submit", `{"runId":"run-1","verdict":"approved","event":"COMMENT"}`)
	assertJSON(t, headers)
	assertErrorCode(t, body, status, http.StatusUnprocessableEntity, "REVIEW_INVALID")
}

func TestReviewsSubmitStrictVerdictOnlyAndMalformedAssessmentFailClosed(t *testing.T) {
	store, sessionID, runID, service, native := strictControllerSubmissionFixture(t)
	srv := newReviewTestServer(t, service)
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "verdict-only bypass", body: `{"runId":"` + runID + `","verdict":"approved","body":"reviewer says approve"}`},
		{name: "malformed typed assessment", body: `{"runId":"` + runID + `","verdict":"approved","assessment":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/"+string(sessionID)+"/reviews/submit", tc.body)
			assertJSON(t, headers)
			assertErrorCode(t, body, status, http.StatusUnprocessableEntity, "REVIEW_INVALID")
			run, found, err := store.GetReviewRun(context.Background(), runID)
			if err != nil || !found || run.Status != domain.ReviewRunRunning || run.Verdict != domain.VerdictNone {
				t.Fatalf("invalid strict request changed run: run=%+v found=%v err=%v", run, found, err)
			}
			if _, found, err := store.GetReviewRunAssessment(context.Background(), runID); err != nil || found {
				t.Fatalf("invalid strict request persisted assessment: found=%v err=%v", found, err)
			}
			budget, err := store.GetStoredAutoReviewRoundBudget(context.Background(), run.PRURL, run.TargetSHA)
			if err != nil || budget.RoundsUsed != 0 || native.validations != 0 || native.submissions != 0 {
				t.Fatalf("invalid strict request effects: budget=%+v provider=%+v err=%v", budget, native, err)
			}
		})
	}
}

type strictControllerEvidence struct{}

func (strictControllerEvidence) Capture(context.Context, reviewcore.EvidenceRequest) (domain.ReviewEvidencePlan, error) {
	return domain.ReviewEvidencePlan{}, fmt.Errorf("capture is not used by submission")
}

func (strictControllerEvidence) Resolve(context.Context, domain.ReviewEvidencePlan) (reviewcore.EvidenceView, error) {
	return reviewcore.EvidenceView{WorkspacePath: "/ao/pinned-review/snapshot", PatchPath: "/ao/pinned-review/patch.diff"}, nil
}

type strictControllerNativeReviewer struct{ validations, submissions int }

func (n *strictControllerNativeReviewer) Validate(context.Context, githubreview.Request) (githubreview.Target, error) {
	n.validations++
	return githubreview.Target{Author: "worker[bot]", Reviewer: "reviewer[bot]"}, nil
}

func (n *strictControllerNativeReviewer) Submit(context.Context, githubreview.Request) (githubreview.Result, error) {
	n.submissions++
	return githubreview.Result{}, nil
}

func strictControllerSubmissionFixture(t *testing.T) (*sqlite.Store, domain.SessionID, string, *reviewsvc.Service, *strictControllerNativeReviewer) {
	t.Helper()
	ctx := context.Background()
	store := sqlitetest.MustOpen(t)
	t.Cleanup(func() { _ = store.Close() })
	const projectID = "strict-http-project"
	const prURL = "https://github.com/test/strict-http/pull/1"
	const runID = "strict-http-run"
	baseSHA, headSHA := strings.Repeat("b", 40), strings.Repeat("a", 40)
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Path: t.TempDir(), RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	session, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: projectID, Kind: domain.KindWorker, Harness: domain.HarnessFake,
		Metadata: domain.SessionMetadata{WorkspacePath: t.TempDir()}, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	const reviewID = "strict-http-review"
	if err := store.UpsertReview(ctx, domain.Review{ID: reviewID, SessionID: session.ID, ProjectID: session.ProjectID,
		Harness: domain.ReviewerCodex, PRURL: prURL, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	pr := domain.PullRequest{URL: prURL, SessionID: session.ID, Number: 1, Provider: "github", Host: "github.com",
		Repo: "test/strict-http", HeadRepo: "test/strict-http", BaseSHA: baseSHA, HeadSHA: headSHA, Author: "worker[bot]"}
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	policy := strictControllerPolicy()
	owner := reviewauthority.NewProvider(store, nil)
	if _, err := owner.RegisterOwnerPolicy(ctx, projectID, policy.SourceID, policy, "", "owner approved strict route test policy"); err != nil {
		t.Fatal(err)
	}
	plan := domain.ReviewEvidencePlan{Version: 1, RunID: runID, RunPRURL: prURL, PRURL: prURL, Provider: "github", Host: "github.com",
		Repository: "test/strict-http", PRNumber: 1, BaseSHA: baseSHA, MergeBaseSHA: baseSHA, HeadRepository: "test/strict-http",
		WorkspaceRepositoryPath: ".", TargetSHA: headSHA, TargetTreeSHA: strings.Repeat("c", 40),
		ArchiveSHA256: strings.Repeat("d", 64), SnapshotSHA256: strings.Repeat("e", 64), PatchSHA256: strings.Repeat("f", 64), EvidenceID: "strict-http-evidence"}
	authority := reviewcontract.RunAuthority{Mode: reviewcontract.RunModeStrict, RunID: runID, TargetSHA: headSHA,
		Policy: policy, Acceptance: append([]reviewcontract.AcceptanceClause(nil), policy.Acceptance...), RequiredCoverage: []string{"acceptance:AC-1"}}
	run := domain.ReviewRun{ID: runID, ReviewID: reviewID, SessionID: session.ID, Harness: domain.ReviewerCodex,
		TriggerSource: domain.ReviewTriggerAuto, PRURL: prURL, TargetSHA: headSHA, EvidencePlan: &plan,
		Status: domain.ReviewRunRunning, Verdict: domain.VerdictNone, CreatedAt: now}
	ledger, _, err := store.GetReviewFindingLedger(ctx, prURL)
	if err != nil {
		t.Fatal(err)
	}
	authority.PlanDigest = reviewledger.FullPlanDigest(reviewledger.CommitInput{Run: run, Authority: authority,
		ExpectedRevision: ledger.Revision, CoverageRevision: ledger.CoverageRevision + 1})
	run.StrictPlanDigest, run.AssessmentAuthority = authority.PlanDigest, &authority
	if _, admitted, reason, err := store.TryInsertAutomaticReviewRun(ctx, run, 3, "strict-http-test"); err != nil || !admitted {
		t.Fatalf("admit strict route test run: admitted=%v reason=%q err=%v", admitted, reason, err)
	}
	if _, err := owner.PinRun(ctx, runID, projectID, policy.SourceID); err != nil {
		t.Fatalf("pin strict route authority: %v", err)
	}
	native := &strictControllerNativeReviewer{}
	service := reviewsvc.New(nil, store, reviewsvc.WithReviewEvidenceStore(strictControllerEvidence{}),
		reviewsvc.WithReviewPolicyRunProvider(owner), reviewsvc.WithNativeReviewSubmitter(native))
	return store, session.ID, runID, service, native
}

func strictControllerPolicy() reviewcontract.Policy {
	text := "The owner-required behavior is enforced."
	acceptance := reviewcontract.AcceptanceClause{ID: "AC-1", Text: text, TextSHA256: reviewcontract.TextDigest(text)}
	rules := make([]reviewcontract.RuleDefinition, 0, 7)
	for _, id := range []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation, reviewcontract.RuleCorrectness,
		reviewcontract.RuleRegression, reviewcontract.RuleSecurityIntegrity, reviewcontract.RuleAPIArchitecture,
		reviewcontract.RuleEssentialTests, reviewcontract.RuleMandatoryProject} {
		rules = append(rules, reviewcontract.RuleDefinition{ID: id, Description: "Owner-selected " + string(id)})
	}
	return reviewcontract.Policy{Version: reviewcontract.Version, OwnerID: "project-owner", Revision: "strict-http-v1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig, SourceID: "project-settings/strict-http", TaskClass: "backend",
		Rules: rules, Acceptance: []reviewcontract.AcceptanceClause{acceptance}}
}

func TestReviewsSubmitMapsConflictTo409(t *testing.T) {
	svc := &fakeReviewService{submitErr: fmt.Errorf("native review retry: %w", reviewsvc.ErrConflict)}
	srv := newReviewTestServer(t, svc)

	body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/submit", `{"runId":"run-1","verdict":"changes_requested"}`)
	assertJSON(t, headers)
	assertErrorCode(t, body, status, http.StatusConflict, "REVIEW_CONFLICT")
}

func TestReviewsTriggerForwardsExplicitRerun(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)
	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/trigger", `{"rerun":true,"harness":"codex","interfaceMode":"chat","agentConfig":{"model":"test-model"}}`)
	if status != http.StatusCreated || !svc.triggeredRerun || svc.triggeredHarness != domain.ReviewerCodex || svc.triggeredMode != domain.ReviewerInterfaceChat || svc.triggeredConfig.Model != "test-model" {
		t.Fatalf("forwarding: status=%d service=%+v body=%s", status, svc, body)
	}
}

func TestReviewsTriggerIgnoresClientSourceAndKeepsHumanManualRequest(t *testing.T) {
	svc := &fakeReviewService{autoInjectEnabled: true}
	srv := newReviewTestServer(t, svc)

	body, status, _ := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/trigger", `{"harness":"codex","agentConfig":{"model":"gpt-5.5"},"source":"agent","rejectReviewedHead":true,"enableAutoInject":true,"prUrl":"https://github.com/o/r/pull/3"}`)
	if status != http.StatusCreated {
		t.Fatalf("status = %d body=%s", status, body)
	}
	req := svc.triggerRequest
	if req.Harness != domain.ReviewerCodex || req.Config.Model != "gpt-5.5" || req.Source != domain.ReviewTriggerManual || !req.RejectReviewedHead || req.Rerun || !req.EnableAutoInject || req.PRURL != "https://github.com/o/r/pull/3" {
		t.Fatalf("forwarded request = %+v", req)
	}
	var got controllers.TriggerReviewResponse
	mustJSON(t, body, &got)
	if !got.Created || !got.AutoInjectEnabled {
		t.Fatalf("response = %+v, want created with auto-inject enabled", got)
	}
}

func TestReviewsTriggerDerivesAgentSourceFromCallerContext(t *testing.T) {
	svc := &fakeReviewService{}
	srv := newReviewTestServer(t, svc)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/sessions/mer-1/reviews/trigger", strings.NewReader(`{"source":"manual"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(caller.Header, "worker-9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if svc.triggerRequest.Source != domain.ReviewTriggerAgent {
		t.Fatalf("trigger source = %q, want agent from the daemon caller context", svc.triggerRequest.Source)
	}
}

func TestReviewsTriggerMapsSameCommitConflictsTo409(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{fmt.Errorf("%w: codex is already reviewing PR #1 head abc", reviewcore.ErrReviewAlreadyRunning), "REVIEW_ALREADY_RUNNING"},
		{fmt.Errorf("%w: PR #1 head abc was already reviewed (approved); push new commits, or pass --rerun", reviewcore.ErrHeadAlreadyReviewed), "REVIEW_HEAD_ALREADY_REVIEWED"},
		{fmt.Errorf("%w: PR #1 head abc belongs to active session mer-2", reviewcore.ErrPROwnedElsewhere), "REVIEW_PR_OWNED_BY_OTHER_SESSION"},
	} {
		srv := newReviewTestServer(t, &fakeReviewService{triggerErr: tc.err})
		body, status, headers := doRequest(t, srv, "POST", "/api/v1/sessions/mer-1/reviews/trigger", `{"rejectReviewedHead":true}`)
		assertJSON(t, headers)
		assertErrorCode(t, body, status, http.StatusConflict, tc.code)
		var got errorBody
		mustJSON(t, body, &got)
		if !strings.Contains(got.Message, "PR #1 head abc") {
			t.Fatalf("message = %q, want the actionable explanation", got.Message)
		}
	}
}

func TestReviewsListIncludesEveryActiveReviewer(t *testing.T) {
	svc := &fakeReviewService{list: reviewcore.SessionReviews{
		ActiveReviewers: []domain.ReviewerSurface{
			{Mode: domain.ReviewerInterfaceTUI, ReviewID: "rev-claude", Harness: domain.ReviewerClaudeCode, HandleID: "claude-pane"},
			{Mode: domain.ReviewerInterfaceTUI, ReviewID: "rev-codex", Harness: domain.ReviewerCodex, HandleID: "codex-pane"},
		},
	}}
	srv := newReviewTestServer(t, svc)

	body, status, _ := doRequest(t, srv, "GET", "/api/v1/sessions/mer-1/reviews", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	var got controllers.ListReviewsResponse
	mustJSON(t, body, &got)
	if len(got.ActiveReviewers) != 2 || got.ActiveReviewers[1].HandleID != "codex-pane" {
		t.Fatalf("activeReviewers = %+v, want both reviewers", got.ActiveReviewers)
	}

	empty := newReviewTestServer(t, &fakeReviewService{})
	body, _, _ = doRequest(t, empty, "GET", "/api/v1/sessions/mer-1/reviews", "")
	if !strings.Contains(string(body), `"activeReviewers":[]`) {
		t.Fatalf("body = %s, want an empty activeReviewers array, never null", body)
	}
}

func TestReviewsStrictPilotEndpointsEnforceOwnerBoundaryAndReturnStatus(t *testing.T) {
	const ownerToken = "strict-pilot-owner-capability-token-32ch"
	svc := &fakeReviewService{
		pilotSummary: domain.StrictPilotSummary{
			Enabled:              true,
			NativeTransportReady: true,
			TrustedReceiptReady:  false,
			QualificationNote:    "no authenticated trusted receipt producer is wired",
			Cohort: []domain.StrictPilotCohortStatus{{
				ProjectID:      "proj-1",
				PRURL:          "https://github.com/acme/app/pull/10",
				SourceID:       "owner-v1",
				AuthorityState: "active",
				PolicyRevision: "rev-1",
			}},
		},
	}
	digest := sha256.Sum256([]byte(ownerToken))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{
		Reviews:                 svc,
		ReviewPolicyOwnerDigest: digest,
	}, httpd.ControlDeps{})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	doOwnerReq := func(method, path, body, token, callerID string) ([]byte, int) {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if callerID != "" {
			req.Header.Set(caller.Header, callerID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return raw, resp.StatusCode
	}

	// Missing, wrong, and worker-caller requests must all fail closed.
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
		token  string
		caller string
		code   string
		status int
	}{
		{"missing token get", http.MethodGet, "/api/v1/reviews/strict-pilot", "", "", "", "REVIEW_POLICY_OWNER_REQUIRED", http.StatusForbidden},
		{"wrong token stop", http.MethodPost, "/api/v1/reviews/strict-pilot/stop", `{"authorizationReason":"pause"}`, "wrong", "", "REVIEW_POLICY_OWNER_REQUIRED", http.StatusForbidden},
		{"managed caller stop", http.MethodPost, "/api/v1/reviews/strict-pilot/stop", `{"authorizationReason":"pause"}`, ownerToken, "worker-1", "REVIEW_POLICY_OWNER_REQUIRED", http.StatusForbidden},
		{"blank reason stop", http.MethodPost, "/api/v1/reviews/strict-pilot/stop", `{"authorizationReason":" "}`, ownerToken, "", "INVALID_REVIEW_POLICY", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, status := doOwnerReq(tc.method, tc.path, tc.body, tc.token, tc.caller)
			assertErrorCode(t, body, status, tc.status, tc.code)
		})
	}

	// LAN scope must be rejected even with a valid token.
	lanReq := httptest.NewRequest(http.MethodPost, "/api/v1/reviews/strict-pilot/stop", strings.NewReader(`{"authorizationReason":"pause"}`))
	lanReq.Header.Set("Authorization", "Bearer "+ownerToken)
	lanReq.Header.Set("Content-Type", "application/json")
	lanReq = lanReq.WithContext(requestscope.WithLAN(lanReq.Context()))
	lanRec := httptest.NewRecorder()
	router.ServeHTTP(lanRec, lanReq)
	assertErrorCode(t, lanRec.Body.Bytes(), lanRec.Code, http.StatusForbidden, "LOOPBACK_ONLY")

	// Authorized owner GET status, POST stop, POST resume.
	raw, status := doOwnerReq(http.MethodGet, "/api/v1/reviews/strict-pilot", "", ownerToken, "")
	if status != http.StatusOK {
		t.Fatalf("GET strict-pilot status = %d body=%s", status, raw)
	}
	var gotStatus controllers.StrictPilotStatusResponse
	mustJSON(t, raw, &gotStatus)
	if !gotStatus.Pilot.Enabled || gotStatus.Pilot.IncrementalEnabled || len(gotStatus.Pilot.Cohort) != 1 || gotStatus.Pilot.Cohort[0].SourceID != "owner-v1" {
		t.Fatalf("strict pilot status = %+v", gotStatus)
	}

	raw, status = doOwnerReq(http.MethodPost, "/api/v1/reviews/strict-pilot/stop", `{"authorizationReason":"eval pause"}`, ownerToken, "")
	if status != http.StatusOK {
		t.Fatalf("POST strict-pilot/stop status = %d body=%s", status, raw)
	}
	var gotCtrl controllers.StrictPilotControlResponse
	mustJSON(t, raw, &gotCtrl)
	if !gotCtrl.Control.EnrollmentPaused || svc.pilotStopCalls != 2 || svc.pilotStopReason != "eval pause" {
		t.Fatalf("stop control = %+v svc calls=%d", gotCtrl, svc.pilotStopCalls)
	}

	raw, status = doOwnerReq(http.MethodPost, "/api/v1/reviews/strict-pilot/resume", `{"authorizationReason":"eval resume"}`, ownerToken, "")
	if status != http.StatusOK {
		t.Fatalf("POST strict-pilot/resume status = %d body=%s", status, raw)
	}
	mustJSON(t, raw, &gotCtrl)
	if gotCtrl.Control.EnrollmentPaused || svc.pilotResumeCalls != 1 || svc.pilotResumeReason != "eval resume" {
		t.Fatalf("resume control = %+v svc calls=%d", gotCtrl, svc.pilotResumeCalls)
	}
}

func TestReviewsListIncludesStrictReviewStatus(t *testing.T) {
	svc := &fakeReviewService{
		list: reviewcore.SessionReviews{
			Reviews: []reviewcore.PRReviewState{{
				PRURL:     "https://github.com/acme/app/pull/10",
				PRNumber:  10,
				TargetSHA: "abc",
				Status:    reviewcore.ReviewStateNeedsReview,
				StrictReview: &domain.StrictReviewStatus{
					Enrolled:                  true,
					EnrollmentState:           "enrolled",
					EffectiveMode:             "strict_full",
					SourceID:                  "owner-v1",
					PolicyRevision:            "rev-1",
					TrustedReceiptSourceReady: false,
					IncrementalEnabled:        false,
				},
			}},
		},
	}
	srv := newReviewTestServer(t, svc)
	body, status, _ := doRequest(t, srv, http.MethodGet, "/api/v1/sessions/mer-1/reviews", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, body)
	}
	var got controllers.ListReviewsResponse
	mustJSON(t, body, &got)
	if len(got.Reviews) != 1 || got.Reviews[0].StrictReview == nil || got.Reviews[0].StrictReview.EffectiveMode != "strict_full" {
		t.Fatalf("reviews strict status = %+v", got.Reviews)
	}
}

func TestReviewsHoldAndReceiptEndpointsEnforceOwnerBoundary(t *testing.T) {
	const ownerToken = "strict-hold-owner-capability-token-32ch"
	ownerDigest := sha256.Sum256([]byte(ownerToken))
	svc := &fakeReviewService{
		receiptSubmitRef: domain.StrictReceiptRef{
			ProducerID:    "ext-1",
			ProducerKind:  "attestor",
			ReceiptSHA256: "sha256:" + strings.Repeat("a", 64),
			SubjectSHA256: "sha256:" + strings.Repeat("b", 64),
		},
		receiptRefs: []domain.StrictReceiptRef{{
			ProducerID:    "gh-checks",
			ProducerKind:  "github-checks",
			ReceiptSHA256: "sha256:" + strings.Repeat("c", 64),
			SubjectSHA256: "sha256:" + strings.Repeat("d", 64),
		}},
		holdInspection: reviewsvc.HoldInspection{
			PullRequestURL: "https://github.com/acme/app/pull/10",
			LedgerExists:   true,
			HoldActive:     true,
			HoldReason:     "trusted_receipt_unavailable",
			Revision:       3,
		},
		holdDisposeRes: reviewsvc.DisposeHoldFindingResult{
			PullRequestURL: "https://github.com/acme/app/pull/10",
			LedgerRevision: 5,
			HoldActive:     true,
			HeldFindings:   0,
			Disposition: reviewledger.OwnerDisposition{
				ID:             "disp-1",
				FindingID:      "f-1",
				Disposition:    "confirmed",
				LedgerRevision: 5,
			},
		},
		holdRecoverRes: reviewsvc.RecoverHoldResult{
			PullRequestURL: "https://github.com/acme/app/pull/10",
			HoldActive:     false,
			Adjudication: reviewledger.HoldAdjudication{
				ID:             "adj-1",
				LedgerRevision: 6,
				Action:         reviewledger.ActionRecoverForRereview,
			},
		},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{
		Reviews:                 svc,
		ReviewPolicyOwnerDigest: ownerDigest,
	}, httpd.ControlDeps{})

	doReq := func(method, path, body, token, sessionCaller string, lan bool) ([]byte, int) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if sessionCaller != "" {
			req.Header.Set(caller.Header, sessionCaller)
		}
		if lan {
			req = req.WithContext(requestscope.WithLAN(req.Context()))
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Body.Bytes(), rec.Code
	}

	for _, endpoint := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/sessions/mer-1/reviews/hold", ""},
		{http.MethodPost, "/api/v1/sessions/mer-1/reviews/hold/dispose", `{}`},
		{http.MethodPost, "/api/v1/sessions/mer-1/reviews/hold/recover", `{}`},
		{http.MethodGet, "/api/v1/sessions/mer-1/reviews/runs/run-1/receipts", ""},
		{http.MethodPost, "/api/v1/reviews/runs/run-1/receipts", `{}`},
	} {
		b, st := doReq(endpoint.method, endpoint.path, endpoint.body, "", "", false)
		assertErrorCode(t, b, st, http.StatusForbidden, "REVIEW_POLICY_OWNER_REQUIRED")

		b, st = doReq(endpoint.method, endpoint.path, endpoint.body, "wrong-token", "", false)
		assertErrorCode(t, b, st, http.StatusForbidden, "REVIEW_POLICY_OWNER_REQUIRED")

		b, st = doReq(endpoint.method, endpoint.path, endpoint.body, ownerToken, "mer-1", false)
		assertErrorCode(t, b, st, http.StatusForbidden, "REVIEW_POLICY_OWNER_REQUIRED")

		b, st = doReq(endpoint.method, endpoint.path, endpoint.body, ownerToken, "", true)
		assertErrorCode(t, b, st, http.StatusForbidden, "LOOPBACK_ONLY")
	}

	// Authorized loopback owner calls succeed.
	validReceipt := `{"payload":{"version":1,"producerId":"ext-1","producerKind":"attestor","runId":"run-1","prUrl":"https://github.com/acme/app/pull/10","baseSha":"` + strings.Repeat("b", 40) + `","targetSha":"` + strings.Repeat("a", 40) + `","planDigest":"sha256:` + strings.Repeat("1", 64) + `","policyDigest":"sha256:` + strings.Repeat("2", 64) + `","evidencePlanId":"ev-1","subjectSha256":"sha256:` + strings.Repeat("b", 64) + `","issuedAt":"2026-12-15T00:00:00Z"},"keyId":"k1","signatureAlg":"ed25519","signature":"AAAA"}`
	if b, st := doReq(http.MethodPost, "/api/v1/reviews/runs/run-1/receipts", validReceipt, ownerToken, "", false); st != http.StatusCreated {
		t.Fatalf("POST receipts = %d body=%s", st, b)
	}
	if b, st := doReq(http.MethodGet, "/api/v1/sessions/mer-1/reviews/runs/run-1/receipts", "", ownerToken, "", false); st != http.StatusOK || !strings.Contains(string(b), "gh-checks") {
		t.Fatalf("GET receipts = %d body=%s", st, b)
	}
	if b, st := doReq(http.MethodGet, "/api/v1/sessions/mer-1/reviews/hold", "", ownerToken, "", false); st != http.StatusOK || !strings.Contains(string(b), "trusted_receipt_unavailable") {
		t.Fatalf("GET hold = %d body=%s", st, b)
	}
	if b, st := doReq(http.MethodPost, "/api/v1/sessions/mer-1/reviews/hold/dispose", `{"dispositionId":"disp-1","findingId":"f-1","disposition":"confirmed","expectedRevision":3,"targetSha":"abc","evidence":[],"reason":"ok"}`, ownerToken, "", false); st != http.StatusOK || !strings.Contains(string(b), `"heldFindings":0`) {
		t.Fatalf("POST hold/dispose = %d body=%s", st, b)
	}
	if b, st := doReq(http.MethodPost, "/api/v1/sessions/mer-1/reviews/hold/recover", `{"adjudicationId":"adj-1","expectedRevision":5,"targetSha":"abc","currentHeadSha":"abc","evidence":[],"reason":"re-review"}`, ownerToken, "", false); st != http.StatusOK || !strings.Contains(string(b), `"holdActive":false`) {
		t.Fatalf("POST hold/recover = %d body=%s", st, b)
	}

	// Conflict error from service maps cleanly to 409 REVIEW_CONFLICT.
	svc.holdErr = fmt.Errorf("%w: stale revision", reviewsvc.ErrConflict)
	b, st := doReq(http.MethodPost, "/api/v1/sessions/mer-1/reviews/hold/recover", `{"adjudicationId":"adj-1","expectedRevision":1,"targetSha":"abc","currentHeadSha":"abc","evidence":[],"reason":"stale"}`, ownerToken, "", false)
	assertErrorCode(t, b, st, http.StatusConflict, "REVIEW_CONFLICT")
}

func TestReviewsControllerSurfacesEvidenceCaptureStateAndBlocked422(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	svc := &fakeReviewService{
		triggerErr: fmt.Errorf("%w: git submodule \"private/ao-cloud\" changed", reviewsvc.ErrEvidenceBlocked),
		list: reviewcore.SessionReviews{
			Reviews: []reviewcore.PRReviewState{{
				PRURL:     "https://github.com/acme/app/pull/10",
				PRNumber:  10,
				TargetSHA: "abc",
				Status:    reviewcore.ReviewStateNeedsReview,
				EvidenceCapture: &domain.ReviewEvidenceCaptureState{
					SessionID:      "mer-1",
					PRURL:          "https://github.com/acme/app/pull/10",
					TargetSHA:      "abc",
					BaseSHA:        "base",
					Classification: domain.EvidenceCaptureDeterministic,
					ReasonCode:     "gitlink_changed",
					Reason:         "git submodule \"private/ao-cloud\" changed",
					Blocked:        true,
					AttemptCount:   1,
					LastFailedAt:   now,
					UpdatedAt:      now,
				},
			}},
		},
	}
	srv := newReviewTestServer(t, svc)

	body, status, _ := doRequest(t, srv, http.MethodGet, "/api/v1/sessions/mer-1/reviews", "")
	if status != http.StatusOK {
		t.Fatalf("GET reviews status = %d body=%s", status, body)
	}
	var got controllers.ListReviewsResponse
	mustJSON(t, body, &got)
	if len(got.Reviews) != 1 || got.Reviews[0].EvidenceCapture == nil ||
		!got.Reviews[0].EvidenceCapture.Blocked || got.Reviews[0].EvidenceCapture.ReasonCode != "gitlink_changed" {
		t.Fatalf("reviews evidenceCapture = %+v", got.Reviews)
	}

	trigBody, trigStatus, _ := doRequest(t, srv, http.MethodPost, "/api/v1/sessions/mer-1/reviews/trigger", `{}`)
	assertErrorCode(t, trigBody, trigStatus, http.StatusUnprocessableEntity, "REVIEW_EVIDENCE_BLOCKED")
}
