package controllers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	roadmapsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/roadmap"
)

type fakeRoadmap struct {
	query roadmapsvc.SnapshotQuery
	issue int
}

func (f *fakeRoadmap) Snapshot(_ context.Context, id domain.ProjectID, q roadmapsvc.SnapshotQuery) (domain.RoadmapSnapshot, error) {
	f.query = q
	return domain.RoadmapSnapshot{Version: domain.RoadmapContractVersion, ProjectID: id}, nil
}

func (f *fakeRoadmap) Issue(_ context.Context, _ domain.ProjectID, n int) (domain.RoadmapIssueDetail, error) {
	f.issue = n
	if n == 404 {
		return domain.RoadmapIssueDetail{}, apierr.NotFound("ROADMAP_ISSUE_NOT_FOUND", "no")
	}
	return domain.RoadmapIssueDetail{Version: domain.RoadmapContractVersion}, nil
}

func TestRoadmapRoutes(t *testing.T) {
	svc := &fakeRoadmap{}
	r := chi.NewRouter()
	(&controllers.ProjectsController{Roadmap: svc}).Register(r)
	do := func(method, target string) int {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec.Code
	}
	if got := do(http.MethodGet, "/projects/demo/roadmap?root=7&limit=20"); got != http.StatusOK || svc.query.Root != 7 || svc.query.Limit != 20 {
		t.Fatalf("snapshot: %d %+v", got, svc.query)
	}
	for _, bad := range []string{"?limit=abc", "?root=0", "?limit=-1"} {
		if got := do(http.MethodGet, "/projects/demo/roadmap"+bad); got != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, got)
		}
	}
	if got := do(http.MethodGet, "/projects/demo/roadmap/issues/12"); got != http.StatusOK || svc.issue != 12 {
		t.Fatalf("issue: %d %d", got, svc.issue)
	}
	if got := do(http.MethodGet, "/projects/demo/roadmap/issues/404"); got != http.StatusNotFound {
		t.Fatalf("missing issue: %d", got)
	}
	if got := do(http.MethodGet, "/projects/demo/roadmap/issues/x"); got != http.StatusBadRequest {
		t.Fatalf("bad number: %d", got)
	}
	// Read-only: no mutating method is routed.
	if got := do(http.MethodPost, "/projects/demo/roadmap"); got == http.StatusOK {
		t.Fatalf("POST must not succeed: %d", got)
	}
}
