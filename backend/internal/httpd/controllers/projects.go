// Package controllers holds the HTTP-facing controllers for the /api/v1
// surface. Each controller groups one resource's routes, exposes a Register
// method, and depends on exactly one resource-level Manager interface — never
// directly on stores, lifecycle reducers, or adapters.
package controllers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	projectsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/project"
)

// ProjectsController owns the /projects routes. The controller depends only on
// projectsvc.Manager; nil keeps routes registered but returns OpenAPI-backed 501s.
type ProjectsController struct {
	Mgr                     projectsvc.Manager
	DependencyGraphs        DependencyGraphService
	OrderBook               OrderBookService
	DependencyGraphPlans    DependencyGraphPlannerService
	Roadmap                 RoadmapService
	ScheduledIntakes        ScheduledIntakeService
	IntakeOwnerDigest       [32]byte
	ReviewPolicies          *reviewauthority.Provider
	ReviewPolicyOwnerDigest [32]byte
}

// Register mounts the project routes on the supplied router.
func (c *ProjectsController) Register(r chi.Router) {
	r.Get("/projects", c.list)
	r.Post("/projects", c.add)
	r.Post("/projects/clone", c.clone)
	r.Post("/projects/bootstrap", c.bootstrap)
	r.Post("/projects/clone/prepare", c.prepareClone)
	r.Post("/projects/clone/prepare/stream", c.prepareCloneStream)
	r.Post("/projects/clone/check", c.checkCloneDestination)
	r.Post("/projects/clone/cleanup", c.cleanupPreparedClone)
	r.Post("/projects/initialize", c.initialize)
	r.Get("/projects/{id}/dependency-graph", c.dependencyGraph)
	r.Get("/projects/{id}/order-book", c.orderBook)
	r.Post("/projects/{id}/dependency-graph/preview", c.previewDependencyGraph)
	r.Post("/projects/{id}/dependency-graph/apply", c.applyDependencyGraph)
	r.Post("/projects/{id}/dependency-graph/manifest-approval/preview", c.previewManifestApproval)
	r.Post("/projects/{id}/dependency-graph/manifest-approval", c.approveManifest)
	r.Post("/projects/{id}/dependency-graph/roots/{root}/register", c.registerDependencyRoot)
	r.Delete("/projects/{id}/dependency-graph/roots/{root}", c.removeDependencyRoot)
	r.Get("/projects/{id}/review-authority/{sourceID}", c.inspectReviewAuthority)
	r.Put("/projects/{id}/review-authority/{sourceID}", c.registerReviewAuthority)
	r.Post("/projects/{id}/review-authority/{sourceID}/revoke", c.revokeReviewAuthority)
	r.Get("/projects/{id}/dependency-graph/operations/by-key/{idempotencyKey}", c.dependencyGraphOperationByKey)
	r.Get("/projects/{id}/dependency-graph/operations/{operationID}", c.dependencyGraphOperation)
	r.Post("/projects/{id}/dependency-graph/operations/{operationID}/recover", c.recoverDependencyGraphOperation)
	r.Get("/projects/{id}/roadmap", c.roadmap)
	r.Get("/projects/{id}/roadmap/issues/{number}", c.roadmapIssue)
	r.Get("/scheduled-intakes", c.listScheduledIntakes)
	r.Get("/projects/{id}/scheduled-intakes", c.listProjectScheduledIntakes)
	r.Post("/projects/{id}/scheduled-intakes", c.createScheduledIntake)
	r.Post("/projects/{id}/scheduled-intakes/{scheduleID}/cancel", c.cancelScheduledIntake)
	r.Get("/projects/{id}", c.get)
	r.Put("/projects/{id}", c.updateSettings)
	r.Put("/projects/{id}/config", c.setConfig)
	r.Patch("/projects/{id}/permissions", c.setPermissions)
	r.Delete("/projects/{id}/permissions", c.forgetPermissions)
	r.Delete("/projects/{id}", c.remove)
}

func (c *ProjectsController) previewDependencyGraph(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/dependency-graph/preview")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, domain.MaxTrackerDependencyPlanBytes)
	var in domain.TrackerDependencyGraphPlanRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid or oversized JSON body", nil)
		return
	}
	preview, err := c.DependencyGraphPlans.Preview(r.Context(), projectID(r), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, preview)
}

func (c *ProjectsController) previewManifestApproval(w http.ResponseWriter, r *http.Request) {
	c.manifestApproval(w, r, "/api/v1/projects/{id}/dependency-graph/manifest-approval/preview", func(in domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error) {
		return c.DependencyGraphPlans.PreviewManifestApproval(r.Context(), projectID(r), in)
	})
}

func (c *ProjectsController) approveManifest(w http.ResponseWriter, r *http.Request) {
	c.manifestApproval(w, r, "/api/v1/projects/{id}/dependency-graph/manifest-approval", func(in domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error) {
		return c.DependencyGraphPlans.ApproveManifest(r.Context(), projectID(r), in)
	})
}

func (c *ProjectsController) manifestApproval(w http.ResponseWriter, r *http.Request, path string, do func(domain.TrackerDependencyManifestApprovalRequest) (domain.TrackerDependencyManifestApproval, error)) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "POST", path)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	var in domain.TrackerDependencyManifestApprovalRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid or oversized JSON body", nil)
		return
	}
	out, err := do(in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *ProjectsController) registerDependencyRoot(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/dependency-graph/roots/{root}/register")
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
	out, err := c.DependencyGraphPlans.RegisterRootManifest(r.Context(), projectID(r), root, in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *ProjectsController) removeDependencyRoot(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "DELETE", "/api/v1/projects/{id}/dependency-graph/roots/{root}")
		return
	}
	rootRaw := chi.URLParam(r, "root")
	root, ok := parseDependencyRootIssueParam(rootRaw)
	if !ok {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_ROOT_ISSUE", "Root issue number must be a positive integer without leading zeros", nil)
		return
	}
	out, err := c.DependencyGraphPlans.RemoveRoot(r.Context(), projectID(r), root)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func parseDependencyRootIssueParam(raw string) (int, bool) {
	if raw == "" || len(raw) > 10 || raw[0] < '1' || raw[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n >= dagmanifest.MaxIssueNumber {
		return 0, false
	}
	return n, true
}

func decodeSingleJSONStrict(r *http.Request, out any) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON data")
	}
	return nil
}

func rejectDuplicateJSONKeys(raw []byte) error {
	return rejectDuplicateJSONValue(json.NewDecoder(bytes.NewReader(raw)))
}

func rejectDuplicateJSONValue(dec *json.Decoder) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("JSON object key is not a string")
			}
			if _, exists := seen[key]; exists {
				return fmt.Errorf("duplicate JSON object key %q", key)
			}
			for existing := range seen {
				if strings.EqualFold(existing, key) {
					return fmt.Errorf("case-insensitive duplicate JSON object key %q", key)
				}
			}
			seen[key] = struct{}{}
			if err := rejectDuplicateJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	case '[':
		for dec.More() {
			if err := rejectDuplicateJSONValue(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

func (c *ProjectsController) applyDependencyGraph(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/dependency-graph/apply")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, domain.MaxTrackerDependencyPlanBytes+4096)
	var in domain.TrackerDependencyGraphApplyRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid or oversized JSON body", nil)
		return
	}
	result, err := c.DependencyGraphPlans.Apply(r.Context(), projectID(r), in)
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

func (c *ProjectsController) dependencyGraphOperation(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/dependency-graph/operations/{operationID}")
		return
	}
	operation, err := c.DependencyGraphPlans.GetOperation(r.Context(), projectID(r), chi.URLParam(r, "operationID"))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, operation)
}

func (c *ProjectsController) dependencyGraphOperationByKey(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/dependency-graph/operations/by-key/{idempotencyKey}")
		return
	}
	operation, err := c.DependencyGraphPlans.GetOperationByKey(r.Context(), projectID(r), chi.URLParam(r, "idempotencyKey"))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, operation)
}

func (c *ProjectsController) recoverDependencyGraphOperation(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphPlans == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/{id}/dependency-graph/operations/{operationID}/recover")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	var in domain.TrackerDependencyGraphRecoveryRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid or oversized JSON body", nil)
		return
	}
	operation, err := c.DependencyGraphPlans.Recover(r.Context(), projectID(r), chi.URLParam(r, "operationID"), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, operation)
}

func (c *ProjectsController) dependencyGraph(w http.ResponseWriter, r *http.Request) {
	if c.DependencyGraphs == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}/dependency-graph")
		return
	}
	view, err := c.DependencyGraphs.Get(r.Context(), projectID(r))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, view)
}

func (c *ProjectsController) checkCloneDestination(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/clone/check")
		return
	}
	var in projectsvc.CloneInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	result, err := c.Mgr.CheckCloneDestination(r.Context(), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, result)
}

func (c *ProjectsController) prepareClone(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/clone/prepare")
		return
	}
	var in projectsvc.CloneInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	result, err := c.Mgr.PrepareClone(r.Context(), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, result)
}

// prepareCloneStream runs the same clone as prepareClone and reports each git
// step as a server-sent event while it runs, so a long clone can show what it
// is doing. The final event carries the result or the error envelope.
func (c *ProjectsController) prepareCloneStream(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/clone/prepare/stream")
		return
	}
	var in projectsvc.CloneInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		envelope.WriteAPIError(w, r, http.StatusInternalServerError, "internal", "SSE_UNSUPPORTED", "Streaming is not supported by this server", nil)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// Progress is reported from git's stderr reader; the lock keeps a late
	// report from interleaving with, or following, the final event.
	var mu sync.Mutex
	done := false
	send := func(event ClonePrepareStreamEvent, final bool) {
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		done = final
		data, err := json.Marshal(event)
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		flusher.Flush()
	}
	result, err := c.Mgr.PrepareCloneWithProgress(r.Context(), in, func(progress projectsvc.CloneProgress) {
		send(ClonePrepareStreamEvent{Progress: &progress}, false)
	})
	if err != nil {
		apiErr := envelope.StreamError(r, err)
		send(ClonePrepareStreamEvent{Error: &apiErr}, true)
		return
	}
	send(ClonePrepareStreamEvent{Result: &result}, true)
}

func (c *ProjectsController) cleanupPreparedClone(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/clone/cleanup")
		return
	}
	var in projectsvc.ClonePreparationCleanupInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	if err := c.Mgr.CleanupPreparedClone(r.Context(), in); err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *ProjectsController) clone(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/clone")
		return
	}
	var in projectsvc.CloneInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	p, err := c.Mgr.Clone(r.Context(), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, ProjectResponse{Project: p})
}

func (c *ProjectsController) bootstrap(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/bootstrap")
		return
	}
	var in projectsvc.BootstrapInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	res, err := c.Mgr.Bootstrap(r.Context(), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	status := http.StatusCreated
	if res.Action == projectsvc.BootstrapActionReusedProject {
		status = http.StatusOK
	}
	envelope.WriteJSON(w, status, res)
}

func (c *ProjectsController) list(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects")
		return
	}
	projects, err := c.Mgr.List(r.Context())
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	if projects == nil {
		projects = []projectsvc.Summary{}
	}
	envelope.WriteJSON(w, http.StatusOK, ListProjectsResponse{Projects: projects})
}

func (c *ProjectsController) add(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects")
		return
	}
	var in projectsvc.AddInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	p, err := c.Mgr.Add(r.Context(), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, ProjectResponse{Project: p})
}

func (c *ProjectsController) initialize(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/projects/initialize")
		return
	}
	var in projectsvc.InitializeRepositoryInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	result, err := c.Mgr.InitializeRepository(r.Context(), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, result)
}
func (c *ProjectsController) get(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/projects/{id}")
		return
	}
	got, err := c.Mgr.Get(r.Context(), projectID(r))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	resp, err := newGetProjectResponse(got)
	if err != nil {
		envelope.WriteAPIError(w, r, http.StatusInternalServerError, "internal", "INTERNAL_ERROR", "Internal server error", nil)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, resp)
}

func (c *ProjectsController) updateSettings(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "PUT", "/api/v1/projects/{id}")
		return
	}
	var in projectsvc.UpdateSettingsInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	p, err := c.Mgr.UpdateSettings(r.Context(), projectID(r), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ProjectResponse{Project: p})
}

func (c *ProjectsController) setConfig(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "PUT", "/api/v1/projects/{id}/config")
		return
	}
	var in projectsvc.SetConfigInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	p, err := c.Mgr.SetConfig(r.Context(), projectID(r), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ProjectResponse{Project: p})
}

func (c *ProjectsController) remove(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "DELETE", "/api/v1/projects/{id}")
		return
	}
	result, err := c.Mgr.Remove(r.Context(), projectID(r))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, result)
}

func projectID(r *http.Request) domain.ProjectID {
	return domain.ProjectID(chi.URLParam(r, "id"))
}

func decodeJSON(r *http.Request, out any) error {
	return json.NewDecoder(r.Body).Decode(out)
}

// decodeJSONStrict rejects request bodies that include keys outside the target
// type. It is used where misspelled or retired fields must surface as a 400
// instead of being silently dropped.
func decodeJSONStrict(r *http.Request, out any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

func (c *ProjectsController) setPermissions(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "PATCH", "/api/v1/projects/{id}/permissions")
		return
	}
	var in projectsvc.SetPermissionsInput
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	p, err := c.Mgr.SetPermissions(r.Context(), projectID(r), in)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ProjectResponse{Project: p})
}

func (c *ProjectsController) forgetPermissions(w http.ResponseWriter, r *http.Request) {
	if c.Mgr == nil {
		apispec.NotImplemented(w, r, "DELETE", "/api/v1/projects/{id}/permissions")
		return
	}
	p, err := c.Mgr.ForgetPermissions(r.Context(), projectID(r))
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ProjectResponse{Project: p})
}
