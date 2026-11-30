package controllers

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// DependencyGraphService is the read-only project graph use case exposed by
// GET /projects/{id}/dependency-graph.
type DependencyGraphService interface {
	Get(context.Context, domain.ProjectID) (domain.TrackerDependencyGraphView, error)
}
