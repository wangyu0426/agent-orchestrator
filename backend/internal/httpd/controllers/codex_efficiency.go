package controllers

import (
	"context"
	"net/http"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
)

// CodexEfficiencyService reads local token analytics and separate account-level observations.
type CodexEfficiencyService interface {
	Efficiency(context.Context, time.Time, time.Time, domain.ProjectID) (domain.CodexEfficiencyReport, error)
	Snapshots(context.Context, time.Time, time.Time) ([]domain.CodexQuotaSnapshot, error)
}

// CodexEfficiencyWindowQuery bounds a local Codex analytics request.
type CodexEfficiencyWindowQuery struct {
	Since string `query:"since,omitempty" description:"Inclusive RFC3339 timestamp. Defaults to seven days before until."`
	Until string `query:"until,omitempty" description:"Exclusive RFC3339 timestamp. Defaults to the current time."`
}

// CodexEfficiencyQuery optionally filters the report to one project.
type CodexEfficiencyQuery struct {
	CodexEfficiencyWindowQuery
	ProjectID string `query:"projectId,omitempty" description:"Restrict results to this verified AO project. Omit to include unattributed samples."`
}

// CodexQuotaSnapshotsResponse contains account readings whose login could not be verified.
type CodexQuotaSnapshotsResponse struct {
	Since              time.Time                   `json:"since"`
	Until              time.Time                   `json:"until"`
	Scope              string                      `json:"scope" enum:"account"`
	AccountAttribution string                      `json:"accountAttribution" enum:"unknown"`
	Source             string                      `json:"source" enum:"codex_rollout"`
	Snapshots          []domain.CodexQuotaSnapshot `json:"snapshots"`
}

func codexEfficiencyWindow(w http.ResponseWriter, r *http.Request) (since, until time.Time, ok bool) {
	q := r.URL.Query()
	until = time.Now().UTC()
	var err error
	if q.Has("until") {
		until, err = time.Parse(time.RFC3339Nano, q.Get("until"))
		ok = err == nil
	} else {
		ok = true
	}
	since = until.Add(-7 * 24 * time.Hour)
	if ok && q.Has("since") {
		since, err = time.Parse(time.RFC3339Nano, q.Get("since"))
		ok = err == nil
	}
	ok = ok && until.After(since) && until.Sub(since) <= 31*24*time.Hour
	if !ok {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "validation", "INVALID_USAGE_WINDOW", "use RFC3339 timestamps spanning up to 31 days", nil)
	}
	return since.UTC(), until.UTC(), ok
}

func (c *UsageController) getCodexEfficiency(w http.ResponseWriter, r *http.Request) {
	if c.CodexEfficiency == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/usage/codex-efficiency")
		return
	}
	since, until, ok := codexEfficiencyWindow(w, r)
	if !ok {
		return
	}
	report, err := c.CodexEfficiency.Efficiency(r.Context(), since, until, domain.ProjectID(r.URL.Query().Get("projectId")))
	if err != nil {
		c.Log.WarnContext(r.Context(), "read Codex efficiency report failed", "error", err)
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, report)
}

func (c *UsageController) getCodexQuotaSnapshots(w http.ResponseWriter, r *http.Request) {
	if c.CodexEfficiency == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/usage/codex-efficiency/quota-snapshots")
		return
	}
	since, until, ok := codexEfficiencyWindow(w, r)
	if !ok {
		return
	}
	snapshots, err := c.CodexEfficiency.Snapshots(r.Context(), since, until)
	if err != nil {
		c.Log.WarnContext(r.Context(), "read Codex account snapshots failed", "error", err)
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, CodexQuotaSnapshotsResponse{
		Since: since, Until: until, Scope: "account", AccountAttribution: "unknown", Source: "codex_rollout", Snapshots: snapshots,
	})
}
