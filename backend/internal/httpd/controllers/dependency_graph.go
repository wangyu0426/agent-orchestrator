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

// DependencyGraphPlannerService is the narrow write-side use case. Preview is
// read-only; Apply requires an approval token bound to that preview.
type DependencyGraphPlannerService interface {
	Preview(context.Context, domain.ProjectID, domain.TrackerDependencyGraphPlanRequest) (domain.TrackerDependencyGraphPreview, error)
	Apply(context.Context, domain.ProjectID, domain.TrackerDependencyGraphApplyRequest) (domain.TrackerDependencyGraphOperationResult, error)
}
