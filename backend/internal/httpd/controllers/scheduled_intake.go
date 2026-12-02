package controllers

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/requestscope"
	scheduledintakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
)

// ScheduledIntakeService manages one-shot scheduled tracker intakes.
type ScheduledIntakeService interface {
	Create(ctx context.Context, projectID domain.ProjectID, req scheduledintakesvc.CreateRequest) (domain.TrackerScheduledIntake, error)
	List(ctx context.Context, projectID domain.ProjectID, includeInactive bool) ([]domain.TrackerScheduledIntake, error)
	Cancel(ctx context.Context, projectID domain.ProjectID, scheduleID, reason string) (domain.TrackerScheduledIntake, error)
	Reconcile(ctx context.Context, projectID domain.ProjectID, scheduleID, reason string, sessionID domain.SessionID) (domain.TrackerScheduledIntake, error)
}

// authorizeScheduledIntakeMutation requires a separate operator capability.
// The loopback listener and a caller-session header are not authentication.
func (c *ProjectsController) authorizeScheduledIntakeMutation(w http.ResponseWriter, r *http.Request) bool {
	if requestscope.IsLAN(r.Context()) {
		envelope.WriteError(w, r, apierr.Forbidden("LOOPBACK_ONLY", "scheduled intake mutations are loopback-only"))
		return false
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	digest := sha256.Sum256([]byte(token))
	if !ok || token == "" || c.IntakeOwnerDigest == ([32]byte{}) ||
		subtle.ConstantTimeCompare(digest[:], c.IntakeOwnerDigest[:]) != 1 {
		envelope.WriteError(w, r, apierr.Forbidden("SCHEDULED_INTAKE_OWNER_REQUIRED", "scheduled intake mutations require the configured operator capability"))
		return false
	}
	return true
}

func (c *ProjectsController) createScheduledIntake(w http.ResponseWriter, r *http.Request) {
	if c.ScheduledIntakes == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/scheduled-intakes")
		return
	}
	if !c.authorizeScheduledIntakeMutation(w, r) {
		return
	}
	var req CreateScheduledIntakeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		envelope.WriteError(w, r, apierr.Invalid("INVALID_JSON", "invalid request body", nil))
		return
	}
	projectID := domain.ProjectID(chi.URLParam(r, "id"))
	entry, err := c.ScheduledIntakes.Create(r.Context(), projectID, scheduledintakesvc.CreateRequest{
		Issue:         req.Issue,
		NotBefore:     req.NotBefore,
		TimeZone:      req.TimeZone,
		Assign:        req.Assign,
		Harness:       req.Harness,
		Model:         req.Model,
		Effort:        req.Effort,
		AllowFallback: req.AllowFallback,
	})
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, entry)
}

func (c *ProjectsController) listProjectScheduledIntakes(w http.ResponseWriter, r *http.Request) {
	if c.ScheduledIntakes == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/scheduled-intakes")
		return
	}
	projectID := domain.ProjectID(chi.URLParam(r, "id"))
	c.writeScheduledIntakeList(w, r, projectID)
}

func (c *ProjectsController) listScheduledIntakes(w http.ResponseWriter, r *http.Request) {
	if c.ScheduledIntakes == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/scheduled-intakes")
		return
	}
	projectID := domain.ProjectID(r.URL.Query().Get("projectId"))
	c.writeScheduledIntakeList(w, r, projectID)
}

func (c *ProjectsController) writeScheduledIntakeList(w http.ResponseWriter, r *http.Request, projectID domain.ProjectID) {
	scheduleID := strings.TrimSpace(r.URL.Query().Get("scheduleId"))
	includeInactive := scheduleID != "" || r.URL.Query().Get("all") == "true" || r.URL.Query().Get("all") == "1"
	items, err := c.ScheduledIntakes.List(r.Context(), projectID, includeInactive)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	if scheduleID != "" {
		index := slices.IndexFunc(items, func(entry domain.TrackerScheduledIntake) bool { return entry.ID == scheduleID })
		if index < 0 {
			envelope.WriteError(w, r, apierr.NotFound("SCHEDULED_INTAKE_NOT_FOUND", "scheduled intake not found"))
			return
		}
		items = items[index : index+1]
	}
	envelope.WriteJSON(w, http.StatusOK, ScheduledIntakeListResponse{Items: items})
}

func (c *ProjectsController) cancelScheduledIntake(w http.ResponseWriter, r *http.Request) {
	if c.ScheduledIntakes == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/scheduled-intakes/{scheduleID}/cancel")
		return
	}
	if !c.authorizeScheduledIntakeMutation(w, r) {
		return
	}
	var req CancelScheduledIntakeRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			envelope.WriteError(w, r, apierr.Invalid("INVALID_JSON", "invalid request body", nil))
			return
		}
	}
	projectID := domain.ProjectID(chi.URLParam(r, "id"))
	scheduleID := chi.URLParam(r, "scheduleID")
	var entry domain.TrackerScheduledIntake
	var err error
	if req.ReconcileSessionID != nil {
		entry, err = c.ScheduledIntakes.Reconcile(r.Context(), projectID, scheduleID, req.Reason, *req.ReconcileSessionID)
	} else {
		entry, err = c.ScheduledIntakes.Cancel(r.Context(), projectID, scheduleID, req.Reason)
	}
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, entry)
}
