package controllers

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/automerge"
)

const maxOwnerAutoMergeBody = 32 << 10

// AutoMergeService reads auto-merge status and applies the owner's policy.
type AutoMergeService interface {
	Status(context.Context, domain.ProjectID) (automerge.Status, error)
	SetPolicy(context.Context, domain.ProjectID, automerge.PolicyUpdate) (domain.AutoMergeConfig, error)
}

// AutoMergeController serves a project's auto-merge status, and the owner's
// opt-in and kill switch.
type AutoMergeController struct {
	Svc   AutoMergeService
	Entry OwnerEntry
}

// Register mounts the auto-merge routes on the supplied router.
func (c *AutoMergeController) Register(r chi.Router) {
	r.Get("/projects/{id}/auto-merge", c.status)
	r.Method(http.MethodPost, OwnerRoutePrefix+"/projects/{id}/auto-merge", c.Entry.Route(c.setPolicy))
}

func (c *AutoMergeController) status(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/auto-merge")
		return
	}
	status, err := c.Svc.Status(r.Context(), projectID(r))
	if err != nil {
		writeAutoMergeError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, status)
}

func (c *AutoMergeController) setPolicy(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/auto-merge")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerAutoMergeBody)
	var in automerge.PolicyUpdate
	if err := decodeSingleJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid, unknown-field, or oversized JSON body", nil)
		return
	}
	policy, err := c.Svc.SetPolicy(r.Context(), projectID(r), in)
	if err != nil {
		writeAutoMergeError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, policy)
}

func writeAutoMergeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, automerge.ErrProjectNotFound):
		err = apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	case errors.Is(err, automerge.ErrInvalidPolicy):
		err = apierr.Invalid("INVALID_AUTO_MERGE_POLICY", err.Error(), nil)
	case errors.Is(err, automerge.ErrSettingsChanged):
		err = apierr.Conflict("PROJECT_SETTINGS_CHANGED", err.Error(), nil)
	}
	envelope.WriteError(w, r, err)
}
