package controllers_test

import (
	"context"
	"crypto/sha256"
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
	preview        domain.TrackerDependencyGraphPreview
	result         domain.TrackerDependencyGraphOperationResult
	operation      domain.TrackerDependencyGraphOperation
	request        domain.TrackerDependencyGraphPlanRequest
	apply          domain.TrackerDependencyGraphApplyRequest
	recovery       domain.TrackerDependencyGraphRecoveryRequest
	approval       domain.TrackerDependencyManifestApprovalRequest
	register       domain.TrackerDependencyRootRegisterRequest
	registerRoot   int
	project        domain.ProjectID
	operationID    string
	idempotencyKey string
}

func (f *dependencyGraphPlannerFake) Preview(_ context.Context, project domain.ProjectID, request domain.TrackerDependencyGraphPlanRequest) (domain.TrackerDependencyGraphPreview, error) {
	f.project, f.request = project, request
	return f.preview, nil
}

func (f *dependencyGraphPlannerFake) Apply(_ context.Context, project domain.ProjectID, request domain.TrackerDependencyGraphApplyRequest) (domain.TrackerDependencyGraphOperationResult, error) {
	f.project, f.apply = project, request
	return f.result, nil
}

func (f *dependencyGraphPlannerFake) GetOperation(_ context.Context, project domain.ProjectID, operationID string) (domain.TrackerDependencyGraphOperation, error) {
	f.project, f.operationID = project, operationID
	return f.operation, nil
}

func (f *dependencyGraphPlannerFake) GetOperationByKey(_ context.Context, project domain.ProjectID, idempotencyKey string) (domain.TrackerDependencyGraphOperation, error) {
	f.project, f.idempotencyKey = project, idempotencyKey
	return f.operation, nil
}

func (f *dependencyGraphPlannerFake) Recover(_ context.Context, project domain.ProjectID, operationID string, request domain.TrackerDependencyGraphRecoveryRequest) (domain.TrackerDependencyGraphOperation, error) {
	f.project, f.operationID, f.recovery = project, operationID, request
	return f.operation, nil
}

func (f *dependencyGraphPlannerFake) PreviewManifestApproval(_ context.Context, project domain.ProjectID, request domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error) {
	f.project, f.approval = project, request
	return domain.TrackerDependencyManifestApproval{ProjectID: project, Root: request.Root, ManifestHash: strings.Repeat("a", 64), ApprovalToken: "token"}, nil
}

func (f *dependencyGraphPlannerFake) ApproveManifest(_ context.Context, project domain.ProjectID, request domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error) {
	f.project, f.approval = project, request
	return domain.TrackerDependencyManifestApproval{ProjectID: project, Root: request.Root, ManifestHash: request.ManifestHash, Approved: true}, nil
}

func (f *dependencyGraphPlannerFake) RegisterRootManifest(_ context.Context, project domain.ProjectID, root int, request domain.TrackerDependencyRootRegisterRequest) (domain.TrackerDependencyRootRegisterResult, error) {
	f.project, f.registerRoot, f.register = project, root, request
	return domain.TrackerDependencyRootRegisterResult{
		ProjectID:                    project,
		Root:                         root,
		PreviousApprovedManifestHash: request.ExpectedPreviousApprovedManifestHash,
		ApprovedManifestHash:         request.ExpectedManifestHash,
		Changed:                      !request.DryRun,
		DryRun:                       request.DryRun,
	}, nil
}

func (f *dependencyGraphPlannerFake) RemoveRoot(_ context.Context, project domain.ProjectID, root int) (domain.TrackerDependencyRootRemoveResult, error) {
	f.project, f.registerRoot = project, root
	return domain.TrackerDependencyRootRemoveResult{
		ProjectID:       project,
		Root:            root,
		Removed:         true,
		RemainingRoots:  15,
		RescanTriggered: true,
	}, nil
}

const ownerTestToken = "test-operator-token-not-a-real-secret"

// ownerGraphRouter serves the owner routes and sends the operator token with
// every request.
func ownerGraphRouter(svc controllers.DependencyGraphOwnerService) http.Handler {
	router := chi.NewRouter()
	(&controllers.OwnerDependencyGraphController{Svc: svc, Entry: controllers.OwnerEntry{
		Credential: func() ([32]byte, error) { return sha256.Sum256([]byte(ownerTestToken)), nil },
	}}).Register(router)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+ownerTestToken)
		router.ServeHTTP(w, r)
	})
}

func TestOwnerRemoveRootEndpoint(t *testing.T) {
	planner := &dependencyGraphPlannerFake{}
	router := ownerGraphRouter(planner)

	ok := httptest.NewRecorder()
	router.ServeHTTP(ok, httptest.NewRequest(http.MethodDelete, "/owner/projects/demo/dependency-graph/roots/177", nil))
	if ok.Code != http.StatusOK || planner.project != "demo" || planner.registerRoot != 177 {
		t.Fatalf("remove status=%d project=%q root=%d body=%s", ok.Code, planner.project, planner.registerRoot, ok.Body.String())
	}
	for _, root := range []string{"0", "-1", "01", "abc"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/owner/projects/demo/dependency-graph/roots/"+root, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("root=%s status=%d, want 400", root, rec.Code)
		}
	}
}

func TestOwnerRegisterRootEndpointIsStrict(t *testing.T) {
	planner := &dependencyGraphPlannerFake{}
	router := ownerGraphRouter(planner)
	hash := strings.Repeat("a", 64)
	prev := strings.Repeat("b", 64)

	ok := httptest.NewRecorder()
	router.ServeHTTP(ok, httptest.NewRequest(http.MethodPost, "/owner/projects/demo/dependency-graph/roots/737/register", strings.NewReader(`{"expectedManifestHash":"`+hash+`","expectedPreviousApprovedManifestHash":"`+prev+`","dryRun":true}`)))
	if ok.Code != http.StatusOK || planner.project != "demo" || planner.registerRoot != 737 || planner.register.ExpectedManifestHash != hash || planner.register.ExpectedPreviousApprovedManifestHash == nil || *planner.register.ExpectedPreviousApprovedManifestHash != prev || !planner.register.DryRun {
		t.Fatalf("register status=%d project=%q root=%d req=%#v body=%s", ok.Code, planner.project, planner.registerRoot, planner.register, ok.Body.String())
	}

	for _, body := range []string{
		`{"expectedManifestHash":"` + hash + `","manifest":"injected"}`,
		`{"expectedManifestHash":"` + hash + `","releaseAssignee":"bob"}`,
		`{"expectedManifestHash":"` + hash + `","nodes":{}}`,
		`{"expectedManifestHash":"invalid","expectedManifestHash":"` + hash + `"}`,
		`{"expectedManifestHash":"invalid","ExpectedManifestHash":"` + hash + `"}`,
		`{"expectedManifestHash":"` + hash + `","expectedPreviousApprovedManifestHash":"invalid","expectedPreviousApprovedManifestHash":"` + prev + `"}`,
		`{"expectedManifestHash":"` + hash + `","expectedPreviousApprovedManifestHash":"invalid","ExpectedPreviousApprovedManifestHash":"` + prev + `"}`,
		`{"expectedManifestHash":"` + hash + `"} {}`,
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/owner/projects/demo/dependency-graph/roots/737/register", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s status=%d, want 400", body, rec.Code)
		}
	}

	for _, root := range []string{"0", "-1", "01", "abc"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/owner/projects/demo/dependency-graph/roots/"+root+"/register", strings.NewReader(`{"expectedManifestHash":"`+hash+`"}`)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("root=%s status=%d, want 400", root, rec.Code)
		}
	}
}

func TestProjectsManifestApprovalEndpointsAreProjectScopedAndStrict(t *testing.T) {
	planner := &dependencyGraphPlannerFake{}
	router := chi.NewRouter()
	(&controllers.ProjectsController{DependencyGraphPlans: planner}).Register(router)
	owner := ownerGraphRouter(planner)
	preview := httptest.NewRecorder()
	router.ServeHTTP(preview, httptest.NewRequest(http.MethodPost, "/projects/demo/dependency-graph/manifest-approval/preview", strings.NewReader(`{"root":100}`)))
	if preview.Code != http.StatusOK || planner.project != "demo" || planner.approval.Root != 100 {
		t.Fatalf("preview status=%d project=%q request=%#v body=%s", preview.Code, planner.project, planner.approval, preview.Body.String())
	}
	hash := strings.Repeat("b", 64)
	approve := httptest.NewRecorder()
	owner.ServeHTTP(approve, httptest.NewRequest(http.MethodPost, "/owner/projects/demo/dependency-graph/manifest-approval", strings.NewReader(`{"root":100,"manifestHash":"`+hash+`","approvedIdentity":"alice","approvalToken":"token"}`)))
	if approve.Code != http.StatusOK || planner.approval.ManifestHash != hash || planner.approval.ApprovedIdentity != "alice" {
		t.Fatalf("approve status=%d request=%#v body=%s", approve.Code, planner.approval, approve.Body.String())
	}
	unknown := httptest.NewRecorder()
	owner.ServeHTTP(unknown, httptest.NewRequest(http.MethodPost, "/owner/projects/demo/dependency-graph/manifest-approval", strings.NewReader(`{"root":100,"arbitrary":true}`)))
	if unknown.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d body=%s", unknown.Code, unknown.Body.String())
	}
}

func TestProjectsDependencyGraphPreviewAndApplyAreProjectScoped(t *testing.T) {
	planner := &dependencyGraphPlannerFake{
		preview: domain.TrackerDependencyGraphPreview{ProjectID: "demo", PlanHash: "hash", ApprovalToken: "token"},
		result:  domain.TrackerDependencyGraphOperationResult{ProjectID: "demo", State: "applying"},
	}
	router := chi.NewRouter()
	(&controllers.ProjectsController{DependencyGraphPlans: planner}).Register(router)
	owner := ownerGraphRouter(planner)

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
	owner.ServeHTTP(apply, httptest.NewRequest(http.MethodPost, "/owner/projects/demo/dependency-graph/apply", strings.NewReader(applyBody)))
	if apply.Code != http.StatusAccepted || planner.project != "demo" || planner.apply.ApprovedPlanHash != "hash" || planner.apply.IdempotencyKey != "dag-key-00000001" {
		t.Fatalf("apply status=%d project=%q request=%#v body=%s", apply.Code, planner.project, planner.apply, apply.Body.String())
	}
}

func TestProjectsDependencyGraphOperationInspectionAndRecoveryAreExact(t *testing.T) {
	planner := &dependencyGraphPlannerFake{operation: domain.TrackerDependencyGraphOperation{ID: "op-1", ProjectID: "demo", State: "quarantined"}}
	router := chi.NewRouter()
	(&controllers.ProjectsController{DependencyGraphPlans: planner}).Register(router)
	owner := ownerGraphRouter(planner)

	byKey := httptest.NewRecorder()
	router.ServeHTTP(byKey, httptest.NewRequest(http.MethodGet, "/projects/demo/dependency-graph/operations/by-key/dag-key-00000001", nil))
	if byKey.Code != http.StatusOK || planner.project != "demo" || planner.idempotencyKey != "dag-key-00000001" {
		t.Fatalf("by-key status=%d project=%q key=%q body=%s", byKey.Code, planner.project, planner.idempotencyKey, byKey.Body.String())
	}

	byID := httptest.NewRecorder()
	router.ServeHTTP(byID, httptest.NewRequest(http.MethodGet, "/projects/demo/dependency-graph/operations/op-1", nil))
	if byID.Code != http.StatusOK || planner.operationID != "op-1" {
		t.Fatalf("by-id status=%d id=%q body=%s", byID.Code, planner.operationID, byID.Body.String())
	}

	recoveryResponse := httptest.NewRecorder()
	owner.ServeHTTP(recoveryResponse, httptest.NewRequest(http.MethodPost, "/owner/projects/demo/dependency-graph/operations/op-1/recover", strings.NewReader(`{"action":"confirm_no_writes","confirmNoWrites":true,"expectedPlanHash":"hash","idempotencyKey":"dag-key-00000001","reason":"verified no issue or edge writes"}`)))
	if recoveryResponse.Code != http.StatusOK || planner.project != "demo" || planner.operationID != "op-1" || planner.recovery.Action != domain.TrackerDependencyGraphRecoveryConfirmNoWrites || !planner.recovery.ConfirmNoWrites {
		t.Fatalf("recover status=%d project=%q id=%q request=%#v body=%s", recoveryResponse.Code, planner.project, planner.operationID, planner.recovery, recoveryResponse.Body.String())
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
