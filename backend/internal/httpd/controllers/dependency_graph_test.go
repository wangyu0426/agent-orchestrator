package controllers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
