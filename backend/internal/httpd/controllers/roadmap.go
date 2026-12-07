package controllers

import (
	"context"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	roadmapsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/roadmap"
)

// RoadmapService is the read-only roadmap use case behind
// GET /projects/{id}/roadmap and GET /projects/{id}/roadmap/issues/{number}.
type RoadmapService interface {
	Snapshot(context.Context, domain.ProjectID, roadmapsvc.SnapshotQuery) (domain.RoadmapSnapshot, error)
	Issue(context.Context, domain.ProjectID, int) (domain.RoadmapIssueDetail, error)
}

// RoadmapQuery selects a bounded roadmap snapshot.
type RoadmapQuery struct {
	Root  int `query:"root,omitempty" minimum:"1" description:"Restrict to this issue and everything reachable from it through parent and blocked_by edges."`
	Limit int `query:"limit,omitempty" minimum:"1" maximum:"200" description:"Maximum issues returned (default 100)."`
}

// RoadmapIssueNumberParam is the {number} path parameter of the issue detail route.
type RoadmapIssueNumberParam struct {
	Number int `path:"number" minimum:"1" description:"GitHub issue number present in the stored dependency graph."`
}

func (c *ProjectsController) roadmap(w http.ResponseWriter, r *http.Request) {
	if c.Roadmap == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/roadmap")
		return
	}
	q := roadmapsvc.SnapshotQuery{}
	var err error
	if q.Root, err = optionalPositiveInt(r, "root"); err == nil {
		q.Limit, err = optionalPositiveInt(r, "limit")
	}
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	out, err := c.Roadmap.Snapshot(r.Context(), projectID(r), q)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *ProjectsController) roadmapIssue(w http.ResponseWriter, r *http.Request) {
	if c.Roadmap == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/roadmap/issues/{number}")
		return
	}
	number, err := strconv.Atoi(chi.URLParam(r, "number"))
	if err != nil || number < 1 {
		envelope.WriteError(w, r, apierr.Invalid("INVALID_ROADMAP_QUERY", "issue number must be a positive integer", nil))
		return
	}
	out, err := c.Roadmap.Issue(r.Context(), projectID(r), number)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func optionalPositiveInt(r *http.Request, name string) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, apierr.Invalid("INVALID_ROADMAP_QUERY", name+" must be a positive integer", nil)
	}
	return n, nil
}
