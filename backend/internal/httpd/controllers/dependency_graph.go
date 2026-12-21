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
	GetOperation(context.Context, domain.ProjectID, string) (domain.TrackerDependencyGraphOperation, error)
	GetOperationByKey(context.Context, domain.ProjectID, string) (domain.TrackerDependencyGraphOperation, error)
	Recover(context.Context, domain.ProjectID, string, domain.TrackerDependencyGraphRecoveryRequest) (domain.TrackerDependencyGraphOperation, error)
	PreviewManifestApproval(context.Context, domain.ProjectID, domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error)
	ApproveManifest(context.Context, domain.ProjectID, domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error)
	RegisterRootManifest(context.Context, domain.ProjectID, int, domain.TrackerDependencyRootRegisterRequest) (domain.TrackerDependencyRootRegisterResult, error)
	RemoveRoot(context.Context, domain.ProjectID, int) (domain.TrackerDependencyRootRemoveResult, error)
}
