package controllers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
)

type dependencyGraphServiceFake struct {
	view  domain.TrackerDependencyGraphView
	calls int
	id    domain.ProjectID
}

func (f *dependencyGraphServiceFake) Get(_ context.Context, id domain.ProjectID) (domain.TrackerDependencyGraphView, error) {
	f.calls++
	f.id = id
	return f.view, nil
}

func TestProjectsDependencyGraphGETIsReadOnlyAndProjectScoped(t *testing.T) {
	service := &dependencyGraphServiceFake{view: domain.TrackerDependencyGraphView{
		ProjectID: "demo", Freshness: domain.TrackerDependencyGraphAbsent, Issues: []domain.TrackerDependencyGraphIssue{}, Edges: []domain.TrackerDependencyGraphEdge{},
	}}
	router := chi.NewRouter()
	(&controllers.ProjectsController{DependencyGraphs: service}).Register(router)

	get := httptest.NewRecorder()
	router.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/projects/demo/dependency-graph", nil))
	if get.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", get.Code, get.Body.String())
	}
	var response domain.TrackerDependencyGraphView
	if err := json.Unmarshal(get.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode GET response: %v", err)
	}
	if service.calls != 1 || service.id != "demo" || response.ProjectID != "demo" || response.Freshness != domain.TrackerDependencyGraphAbsent {
		t.Fatalf("service calls=%d id=%q response=%#v", service.calls, service.id, response)
	}

	post := httptest.NewRecorder()
	router.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/projects/demo/dependency-graph", nil))
	if post.Code != http.StatusMethodNotAllowed || service.calls != 1 {
		t.Fatalf("POST status=%d calls=%d, want method rejected without another service call", post.Code, service.calls)
	}
}

type dependencyGraphPlannerFake struct {
	preview domain.TrackerDependencyGraphPreview
	result  domain.TrackerDependencyGraphOperationResult
	request domain.TrackerDependencyGraphPlanRequest
	apply   domain.TrackerDependencyGraphApplyRequest
	project domain.ProjectID
}

func (f *dependencyGraphPlannerFake) Preview(_ context.Context, project domain.ProjectID, request domain.TrackerDependencyGraphPlanRequest) (domain.TrackerDependencyGraphPreview, error) {
	f.project, f.request = project, request
	return f.preview, nil
}

func (f *dependencyGraphPlannerFake) Apply(_ context.Context, project domain.ProjectID, request domain.TrackerDependencyGraphApplyRequest) (domain.TrackerDependencyGraphOperationResult, error) {
	f.project, f.apply = project, request
	return f.result, nil
}

func TestProjectsDependencyGraphPreviewAndApplyAreProjectScoped(t *testing.T) {
	planner := &dependencyGraphPlannerFake{
		preview: domain.TrackerDependencyGraphPreview{ProjectID: "demo", PlanHash: "hash", ApprovalToken: "token"},
		result:  domain.TrackerDependencyGraphOperationResult{ProjectID: "demo", State: "applying"},
	}
	router := chi.NewRouter()
	(&controllers.ProjectsController{DependencyGraphPlans: planner}).Register(router)

	planBody := `{"rootKey":"root","releaseAssignee":"alice","nodes":[{"key":"root","issue":"#100"}]}`
	preview := httptest.NewRecorder()
	router.ServeHTTP(preview, httptest.NewRequest(http.MethodPost, "/projects/demo/dependency-graph/preview", strings.NewReader(planBody)))
	if preview.Code != http.StatusOK || planner.project != "demo" || planner.request.RootKey != "root" {
		t.Fatalf("preview status=%d project=%q request=%#v body=%s", preview.Code, planner.project, planner.request, preview.Body.String())
	}
	var previewResponse domain.TrackerDependencyGraphPreview
	if err := json.Unmarshal(preview.Body.Bytes(), &previewResponse); err != nil || previewResponse.PlanHash != "hash" {
		t.Fatalf("preview response=%#v err=%v", previewResponse, err)
	}

	applyBody := `{"plan":{"rootKey":"root","releaseAssignee":"alice","nodes":[{"key":"root","issue":"#100"}]},"approvedProjectId":"demo","approvedIdentity":"alice","approvedPlanHash":"hash","approvalToken":"token","idempotencyKey":"dag-key-00000001"}`
	apply := httptest.NewRecorder()
	router.ServeHTTP(apply, httptest.NewRequest(http.MethodPost, "/projects/demo/dependency-graph/apply", strings.NewReader(applyBody)))
	if apply.Code != http.StatusAccepted || planner.project != "demo" || planner.apply.ApprovedPlanHash != "hash" || planner.apply.IdempotencyKey != "dag-key-00000001" {
		t.Fatalf("apply status=%d project=%q request=%#v body=%s", apply.Code, planner.project, planner.apply, apply.Body.String())
	}
}

func TestProjectsDependencyGraphWriteEndpointsRejectUnknownFieldsAndOversizedBodies(t *testing.T) {
	planner := &dependencyGraphPlannerFake{}
	router := chi.NewRouter()
	(&controllers.ProjectsController{DependencyGraphPlans: planner}).Register(router)
	unknown := httptest.NewRecorder()
	router.ServeHTTP(unknown, httptest.NewRequest(http.MethodPost, "/projects/demo/dependency-graph/preview", strings.NewReader(`{"rootKey":"root","releaseAssignee":"alice","nodes":[],"arbitraryRepository":"acme/other"}`)))
	if unknown.Code != http.StatusBadRequest {
		t.Fatalf("unknown field preview status=%d body=%s", unknown.Code, unknown.Body.String())
	}
	oversized := httptest.NewRecorder()
	body := `{"padding":"` + strings.Repeat("x", domain.MaxTrackerDependencyPlanBytes) + `"}`
	router.ServeHTTP(oversized, httptest.NewRequest(http.MethodPost, "/projects/demo/dependency-graph/preview", strings.NewReader(body)))
	if oversized.Code != http.StatusBadRequest {
		t.Fatalf("oversized preview status=%d body=%s", oversized.Code, oversized.Body.String())
	}
}
