package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	scheduledintakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
)

// ScheduledIntakeService manages one-shot scheduled tracker intakes.
type ScheduledIntakeService interface {
	Create(ctx context.Context, projectID domain.ProjectID, req scheduledintakesvc.CreateRequest) (domain.TrackerScheduledIntake, error)
	List(ctx context.Context, projectID domain.ProjectID, includeInactive bool) ([]domain.TrackerScheduledIntake, error)
	Cancel(ctx context.Context, projectID domain.ProjectID, scheduleID, reason string) (domain.TrackerScheduledIntake, error)
}

func (c *ProjectsController) createScheduledIntake(w http.ResponseWriter, r *http.Request) {
	if c.ScheduledIntakes == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/scheduled-intakes")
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
	includeInactive := r.URL.Query().Get("all") == "true" || r.URL.Query().Get("all") == "1"
	items, err := c.ScheduledIntakes.List(r.Context(), projectID, includeInactive)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ScheduledIntakeListResponse{Items: items})
}

func (c *ProjectsController) listScheduledIntakes(w http.ResponseWriter, r *http.Request) {
	if c.ScheduledIntakes == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/scheduled-intakes")
		return
	}
	projectID := domain.ProjectID(r.URL.Query().Get("projectId"))
	includeInactive := r.URL.Query().Get("all") == "true" || r.URL.Query().Get("all") == "1"
	items, err := c.ScheduledIntakes.List(r.Context(), projectID, includeInactive)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ScheduledIntakeListResponse{Items: items})
}

func (c *ProjectsController) cancelScheduledIntake(w http.ResponseWriter, r *http.Request) {
	if c.ScheduledIntakes == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/scheduled-intakes/{scheduleID}/cancel")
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
	entry, err := c.ScheduledIntakes.Cancel(r.Context(), projectID, scheduleID, req.Reason)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, entry)
}
