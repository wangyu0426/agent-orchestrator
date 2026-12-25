package controllers

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
)

// DependencyGraphOwnerService holds the five dependency graph writes. Only
// OwnerDependencyGraphController depends on it, so no shared route can reach
// one of them.
type DependencyGraphOwnerService interface {
	RegisterRootManifest(context.Context, domain.ProjectID, int, domain.TrackerDependencyRootRegisterRequest) (domain.TrackerDependencyRootRegisterResult, error)
	RemoveRoot(context.Context, domain.ProjectID, int) (domain.TrackerDependencyRootRemoveResult, error)
	ApproveManifest(context.Context, domain.ProjectID, domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error)
	Apply(context.Context, domain.ProjectID, domain.TrackerDependencyGraphApplyRequest) (domain.TrackerDependencyGraphOperationResult, error)
	Recover(context.Context, domain.ProjectID, string, domain.TrackerDependencyGraphRecoveryRequest) (domain.TrackerDependencyGraphOperation, error)
}

// OwnerDependencyGraphController serves the owner's dependency graph writes. The
// operator gateway is its only supported client.
type OwnerDependencyGraphController struct {
	Svc   DependencyGraphOwnerService
	Entry OwnerEntry
}

// Register mounts the owner dependency graph routes on the supplied router.
func (c *OwnerDependencyGraphController) Register(r chi.Router) {
	const graph = OwnerRoutePrefix + "/projects/{id}/dependency-graph"
	r.Method(http.MethodPost, graph+"/roots/{root}/register", c.Entry.Route(c.registerDependencyRoot))
	r.Method(http.MethodDelete, graph+"/roots/{root}", c.Entry.Route(c.removeDependencyRoot))
	r.Method(http.MethodPost, graph+"/manifest-approval", c.Entry.Route(c.approveManifest))
	r.Method(http.MethodPost, graph+"/apply", c.Entry.Route(c.applyDependencyGraph))
	r.Method(http.MethodPost, graph+"/operations/{operationID}/recover", c.Entry.Route(c.recoverDependencyGraphOperation))
}

func (c *OwnerDependencyGraphController) registerDependencyRoot(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/dependency-graph/roots/{root}/register")
		return
	}
	rootRaw := chi.URLParam(r, "root")
	root, ok := parseDependencyRootIssueParam(rootRaw)
	if !ok {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_ROOT_ISSUE", "Root issue number must be a positive integer without leading zeros", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var in domain.TrackerDependencyRootRegisterRequest
	if err := decodeSingleJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid, unknown-field, or oversized JSON body", nil)
		return
	}
	out, err := c.Svc.RegisterRootManifest(r.Context(), projectID(r), root, in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *OwnerDependencyGraphController) removeDependencyRoot(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "DELETE", "/api/v1/owner/projects/{id}/dependency-graph/roots/{root}")
		return
	}
	rootRaw := chi.URLParam(r, "root")
	root, ok := parseDependencyRootIssueParam(rootRaw)
	if !ok {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_ROOT_ISSUE", "Root issue number must be a positive integer without leading zeros", nil)
		return
	}
	out, err := c.Svc.RemoveRoot(r.Context(), projectID(r), root)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *OwnerDependencyGraphController) approveManifest(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/dependency-graph/manifest-approval")
		return
	}
	in, ok := decodeManifestApproval(w, r)
	if !ok {
		return
	}
	out, err := c.Svc.ApproveManifest(r.Context(), projectID(r), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *OwnerDependencyGraphController) applyDependencyGraph(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/dependency-graph/apply")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, domain.MaxTrackerDependencyPlanBytes+4096)
	var in domain.TrackerDependencyGraphApplyRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid or oversized JSON body", nil)
		return
	}
	result, err := c.Svc.Apply(r.Context(), projectID(r), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	status := http.StatusOK
	if result.State == "applying" {
		status = http.StatusAccepted
	}
	envelope.WriteJSON(w, status, result)
}

func (c *OwnerDependencyGraphController) recoverDependencyGraphOperation(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/dependency-graph/operations/{operationID}/recover")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	var in domain.TrackerDependencyGraphRecoveryRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid or oversized JSON body", nil)
		return
	}
	operation, err := c.Svc.Recover(r.Context(), projectID(r), chi.URLParam(r, "operationID"), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, operation)
}
