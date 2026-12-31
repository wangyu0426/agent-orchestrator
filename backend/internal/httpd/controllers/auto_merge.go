package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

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
	SetSwitch(ctx context.Context, id domain.ProjectID, actor string, update automerge.SwitchUpdate) (domain.AutoMergeState, error)
	SetConfig(ctx context.Context, id domain.ProjectID, actor string, update automerge.ConfigUpdate) (domain.AutoMergeState, error)
}

// AutoMergeController serves a project's auto-merge status, the owner's switch
// and the owner's config boot default.
type AutoMergeController struct {
	Svc   AutoMergeService
	Entry OwnerEntry
}

// Register mounts the auto-merge routes on the supplied router.
func (c *AutoMergeController) Register(r chi.Router) {
	r.Get("/projects/{id}/auto-merge", c.status)
	r.Method(http.MethodPost, OwnerRoutePrefix+"/projects/{id}/auto-merge", c.Entry.Route(c.setSwitch))
	r.Method(http.MethodPost, OwnerRoutePrefix+"/projects/{id}/auto-merge/config", c.Entry.Route(c.setConfig))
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

func (c *AutoMergeController) setSwitch(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/auto-merge")
		return
	}
	var in automerge.SwitchUpdate
	if !decodeAutoMergeBody(w, r, &in) {
		return
	}
	state, err := c.Svc.SetSwitch(r.Context(), projectID(r), autoMergeActor(r), in)
	if err != nil {
		writeAutoMergeError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, state)
}

func (c *AutoMergeController) setConfig(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/owner/projects/{id}/auto-merge/config")
		return
	}
	var in automerge.ConfigUpdate
	if !decodeAutoMergeBody(w, r, &in) {
		return
	}
	state, err := c.Svc.SetConfig(r.Context(), projectID(r), autoMergeActor(r), in)
	if err != nil {
		writeAutoMergeError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, state)
}

func decodeAutoMergeBody(w http.ResponseWriter, r *http.Request, into any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerAutoMergeBody)
	if err := decodeSingleJSONStrict(r, into); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid, unknown-field, or oversized JSON body", nil)
		return false
	}
	return true
}

// autoMergeActor names who made an owner write without recording the token:
// the same short hash prefix the operator gateway audits.
func autoMergeActor(r *http.Request) string {
	_, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	sum := sha256.Sum256([]byte(token))
	return "operator:" + hex.EncodeToString(sum[:])[:12]
}

func writeAutoMergeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, automerge.ErrWritesDisabled):
		err = apierr.Forbidden("AUTO_MERGE_POLICY_WRITES_DISABLED",
			"only disabling or pausing auto-merge is allowed; the owner enables other policy writes with "+automerge.WriteSwitchFile+" in the daemon's data dir")
	case errors.Is(err, automerge.ErrProjectNotFound):
		err = apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	case errors.Is(err, automerge.ErrInvalidPolicy):
		err = apierr.Invalid("INVALID_AUTO_MERGE_POLICY", err.Error(), nil)
	case errors.Is(err, automerge.ErrSettingsChanged):
		err = apierr.Conflict("PROJECT_SETTINGS_CHANGED", err.Error(), nil)
	}
	envelope.WriteError(w, r, err)
}
