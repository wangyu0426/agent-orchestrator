package controllers

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/caller"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
)

const maxOwnerReviewPolicyBytes = 1 << 20

func (c *ProjectsController) authorizeReviewPolicyOwner(w http.ResponseWriter, r *http.Request) bool {
	return authorizeReviewOwnerCapability(w, r, c.ReviewPolicyOwnerDigest, "review policy configuration")
}

func authorizeReviewOwnerCapability(w http.ResponseWriter, r *http.Request, expectedDigest [32]byte, scope string) bool {
	if requestscope.IsLAN(r.Context()) {
		envelope.WriteError(w, r, apierr.Forbidden("LOOPBACK_ONLY", scope+" is loopback-only"))
		return false
	}
	if caller.From(r.Context()) != "" {
		envelope.WriteError(w, r, apierr.Forbidden("REVIEW_POLICY_OWNER_REQUIRED", scope+" requires a local owner shell"))
		return false
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	digest := sha256.Sum256([]byte(token))
	if !ok || token == "" || expectedDigest == ([32]byte{}) ||
		subtle.ConstantTimeCompare(digest[:], expectedDigest[:]) != 1 {
		envelope.WriteError(w, r, apierr.Forbidden("REVIEW_POLICY_OWNER_REQUIRED", scope+" requires the configured owner capability"))
		return false
	}
	return true
}

func (c *ProjectsController) inspectReviewAuthority(w http.ResponseWriter, r *http.Request) {
	if c.ReviewPolicies == nil {
		apispec.NotImplemented(w, r, http.MethodGet, "/api/v1/projects/{id}/review-authority/{sourceID}")
		return
	}
	if !c.authorizeReviewPolicyOwner(w, r) {
		return
	}
	revision, err := c.ReviewPolicies.Inspect(r.Context(), string(projectID(r)), chi.URLParam(r, "sourceID"))
	if err != nil {
		writeReviewAuthorityError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, OwnerReviewPolicyResponse{Revision: revision})
}

func (c *ProjectsController) registerReviewAuthority(w http.ResponseWriter, r *http.Request) {
	if c.ReviewPolicies == nil {
		apispec.NotImplemented(w, r, http.MethodPut, "/api/v1/projects/{id}/review-authority/{sourceID}")
		return
	}
	if !c.authorizeReviewPolicyOwner(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOwnerReviewPolicyBytes)
	var in RegisterOwnerReviewPolicyRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid or oversized JSON body", nil)
		return
	}
	revision, err := c.ReviewPolicies.RegisterOwnerPolicy(r.Context(), string(projectID(r)), chi.URLParam(r, "sourceID"),
		in.Policy, in.ExpectedPreviousDigest, in.AuthorizationReason)
	if err != nil {
		writeReviewAuthorityError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, OwnerReviewPolicyResponse{Revision: revision})
}

func (c *ProjectsController) revokeReviewAuthority(w http.ResponseWriter, r *http.Request) {
	if c.ReviewPolicies == nil {
		apispec.NotImplemented(w, r, http.MethodPost, "/api/v1/projects/{id}/review-authority/{sourceID}/revoke")
		return
	}
	if !c.authorizeReviewPolicyOwner(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	var in RevokeOwnerReviewPolicyRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	revision, err := c.ReviewPolicies.RevokeOwnerPolicy(r.Context(), string(projectID(r)), chi.URLParam(r, "sourceID"), in.AuthorizationReason)
	if err != nil {
		writeReviewAuthorityError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, OwnerReviewPolicyResponse{Revision: revision})
}

func writeReviewAuthorityError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, reviewauthority.ErrMissing):
		envelope.WriteError(w, r, apierr.NotFound("REVIEW_POLICY_NOT_FOUND", "owner review policy source was not found"))
	case errors.Is(err, reviewauthority.ErrConflict):
		envelope.WriteError(w, r, apierr.Conflict("REVIEW_POLICY_REVISION_CONFLICT", "owner review policy changed; inspect the current revision and retry", nil))
	case errors.Is(err, reviewauthority.ErrStale):
		envelope.WriteError(w, r, apierr.Conflict("REVIEW_POLICY_STALE", "owner review policy source or digest is stale", nil))
	case errors.Is(err, reviewauthority.ErrRevoked):
		envelope.WriteError(w, r, apierr.Conflict("REVIEW_POLICY_REVOKED", "owner review policy source is revoked", nil))
	case errors.Is(err, reviewauthority.ErrInvalid):
		envelope.WriteError(w, r, apierr.Invalid("INVALID_REVIEW_POLICY", "owner review policy is invalid", nil))
	default:
		envelope.WriteError(w, r, apierr.Internal("REVIEW_POLICY_FAILED", "Failed to read or persist owner review policy"))
	}
}
