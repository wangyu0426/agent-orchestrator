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

// DependencyGraphPlannerService is what agents may do with a plan or a manifest
// revision: preview it and read operations. The writes are in
// DependencyGraphOwnerService.
type DependencyGraphPlannerService interface {
	Preview(context.Context, domain.ProjectID, domain.TrackerDependencyGraphPlanRequest) (domain.TrackerDependencyGraphPreview, error)
	GetOperation(context.Context, domain.ProjectID, string) (domain.TrackerDependencyGraphOperation, error)
	GetOperationByKey(context.Context, domain.ProjectID, string) (domain.TrackerDependencyGraphOperation, error)
	PreviewManifestApproval(context.Context, domain.ProjectID, domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error)
}
