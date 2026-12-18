package cli

// dto_drift_e2e_test.go is the DTO-drift guard for CLI commands that maintain
// their own copies of daemon HTTP DTOs instead of importing controller packages:
// `ao spawn`, `ao project add`, `ao automation`, and `ao intake`.
// Nothing else verifies the two sides agree on JSON field names — a renamed
// `json:"..."` tag on either side compiles fine but silently breaks at runtime.
//
// This test stands up the REAL daemon HTTP router + REAL controllers (with fakes
// only BELOW the controller, at the service layer) and drives the actual CLI
// commands through the actual HTTP client helpers over a real loopback HTTP
// round trip. If the CLI's JSON field names diverge from what the controllers
// encode/decode, the captured values or decoded CLI JSON are wrong/empty and
// the subtests fail.
//
// Intentionally omitted server-only fields vs CLI mirrors (documented here and
// asserted in the tests below; no production wire contract changes):
//   - Automation create/update requests (`automationCreateDTO`,
//     `automationUpdateDTO`): omit optional `model`, `mode`, `effort` (not
//     exposed as CLI flags).
//   - Automation response (`automationDTO`): omits `createdAt`, `updatedAt`.
//   - Automation run summary (`automationRunSummaryDTO`): omits `startedAt`,
//     `finishedAt`.
//   - Automation run response (`automationRunDTO`): omits `claimedAt`,
//     `leaseExpiresAt`, `createdAt`, `updatedAt`.
//   - Scheduled intake response (`scheduledIntakeDTO`): mirrors all 18 JSON
//     fields of `domain.TrackerScheduledIntake`, flattening typed IDs/enums
//     and RFC3339 timestamps to `string`.
//   - Scheduled intake cancel request (`cancelScheduledIntakeDTO`): sends
//     `reconcileSessionId` as `string` with `omitempty` (server decodes into
//     `*domain.SessionID` and dispatches Cancel when nil, Reconcile when set).
//
// (This lives in a separate file from the build-tagged e2e_test.go so it runs in
// the normal `go test ./...` lane — it binds no extra ports beyond httptest and
// spawns no processes.)

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
	agentsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/agent"
	automationsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/automation"
	projectsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/project"
	scheduledintakesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
)

// fakeSessionService captures the ports.SpawnConfig the controller decodes from
// the CLI's request body. Its embedded interface keeps unrelated controller
// methods outside this DTO-drift test's fixture surface.
type fakeSessionService struct {
	controllers.SessionService
	spawned ports.SpawnConfig
}

func (f *fakeSessionService) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	f.spawned = cfg
	return domain.Session{
		SessionRecord: domain.SessionRecord{ID: domain.SessionID(string(cfg.ProjectID) + "-1")},
		Status:        domain.StatusIdle,
	}, len(cfg.Prompt), 0, nil
}

type fakeAgentCatalog struct{}

var _ controllers.AgentCatalog = (*fakeAgentCatalog)(nil)

func (f *fakeAgentCatalog) CachedReadiness(context.Context) (agentsvc.Readiness, error) {
	return f.readiness(), nil
}

func (f *fakeAgentCatalog) EnsureReadiness(context.Context, []string, domain.AgentReadinessPurpose) (agentsvc.Readiness, error) {
	return f.readiness(), nil
}

func (f *fakeAgentCatalog) readiness() agentsvc.Readiness {
	return agentsvc.Readiness{Agents: []domain.AgentReadinessSnapshot{{
		ID: "codex", Label: "Codex",
		Installation:       domain.AgentInstallationObservation{State: domain.AgentInstallationInstalled, Freshness: domain.AgentReadinessFresh},
		Authentication:     domain.AgentAuthenticationObservation{State: domain.AgentAuthenticationAuthorized, Freshness: domain.AgentReadinessFresh},
		EffectiveReadiness: domain.AgentReadinessReady,
	}}}
}

func (f *fakeAgentCatalog) List(context.Context) (agentsvc.Inventory, error) {
	return authorizedCodexInventory(), nil
}

func (f *fakeAgentCatalog) Refresh(context.Context) (agentsvc.Inventory, error) {
	return authorizedCodexInventory(), nil
}

func (f *fakeAgentCatalog) Probe(_ context.Context, agentID string) (agentsvc.ProbeResult, error) {
	info := agentsvc.Info{ID: agentID, Label: agentID, AuthStatus: "authorized"}
	return agentsvc.ProbeResult{Agent: info, Supported: true, Installed: true}, nil
}

func (f *fakeAgentCatalog) Models(_ context.Context, agentID, _ string, _ bool) (ports.AgentModelCatalog, error) {
	return ports.AgentModelCatalog{
		AgentID:          agentID,
		SelectionMode:    ports.ModelSelectionText,
		Models:           []ports.AgentModelInfo{},
		CustomModelEntry: ports.CustomModelEntryDirect,
		AllowCustom:      true,
		Source:           "test",
	}, nil
}

func (f *fakeAgentCatalog) ModelCatalog(ctx context.Context, agentID, projectID string, refresh bool) (ports.AgentModelCatalog, error) {
	return f.Models(ctx, agentID, projectID, refresh)
}

func (f *fakeAgentCatalog) RevalidateModels(ctx context.Context, agentID, projectID string) (ports.AgentModelCatalog, error) {
	return f.Models(ctx, agentID, projectID, false)
}

func authorizedCodexInventory() agentsvc.Inventory {
	info := agentsvc.Info{ID: "codex", Label: "Codex", AuthStatus: "authorized"}
	return agentsvc.Inventory{
		Supported:  []agentsvc.Info{info},
		Installed:  []agentsvc.Info{info},
		Authorized: []agentsvc.Info{info},
	}
}

// fakeProjectManager captures the project.AddInput the controller decodes from
// the CLI's request body. Every other method is a no-op so it satisfies the
// projectsvc.Manager interface.
type fakeProjectManager struct {
	added projectsvc.AddInput
}

var _ projectsvc.Manager = (*fakeProjectManager)(nil)

func (f *fakeProjectManager) List(context.Context) ([]projectsvc.Summary, error) {
	return nil, nil
}

func (f *fakeProjectManager) Get(_ context.Context, id domain.ProjectID) (projectsvc.GetResult, error) {
	project := projectsvc.Project{ID: id, Path: "/repo/" + string(id)}
	return projectsvc.GetResult{Status: "ok", Project: &project}, nil
}

func (f *fakeProjectManager) Add(_ context.Context, in projectsvc.AddInput) (projectsvc.Project, error) {
	f.added = in
	id := domain.ProjectID("demo")
	if in.ProjectID != nil {
		id = domain.ProjectID(*in.ProjectID)
	}
	return projectsvc.Project{ID: id, Path: in.Path}, nil
}

func (f *fakeProjectManager) Clone(_ context.Context, in projectsvc.CloneInput) (projectsvc.Project, error) {
	return projectsvc.Project{ID: "cloned", Repo: in.RemoteURL}, nil
}

func (f *fakeProjectManager) Bootstrap(_ context.Context, in projectsvc.BootstrapInput) (projectsvc.BootstrapResult, error) {
	return projectsvc.BootstrapResult{Action: projectsvc.BootstrapActionClonedAndRegistered, Project: projectsvc.Project{ID: "bootstrapped", Repo: in.RemoteURL}}, nil
}

func (f *fakeProjectManager) PrepareClone(_ context.Context, in projectsvc.CloneInput) (projectsvc.ClonePreparationResult, error) {
	return projectsvc.ClonePreparationResult{Path: "/tmp/" + in.RemoteURL, RemoteURL: in.RemoteURL}, nil
}

func (f *fakeProjectManager) PrepareCloneWithProgress(ctx context.Context, in projectsvc.CloneInput, _ func(projectsvc.CloneProgress)) (projectsvc.ClonePreparationResult, error) {
	return f.PrepareClone(ctx, in)
}

func (f *fakeProjectManager) CheckCloneDestination(_ context.Context, in projectsvc.CloneInput) (projectsvc.CloneDestination, error) {
	return projectsvc.CloneDestination{RemoteURL: in.RemoteURL}, nil
}

func (f *fakeProjectManager) CleanupPreparedClone(context.Context, projectsvc.ClonePreparationCleanupInput) error {
	return nil
}

func (f *fakeProjectManager) InitializeRepository(_ context.Context, in projectsvc.InitializeRepositoryInput) (projectsvc.InitializeRepositoryResult, error) {
	return projectsvc.InitializeRepositoryResult{Path: in.Path}, nil
}

func (f *fakeProjectManager) UpdateSettings(_ context.Context, id domain.ProjectID, in projectsvc.UpdateSettingsInput) (projectsvc.Project, error) {
	cfg := in.Config
	return projectsvc.Project{ID: id, Name: in.DisplayName, Config: &cfg}, nil
}

func (f *fakeProjectManager) SetConfig(_ context.Context, id domain.ProjectID, in projectsvc.SetConfigInput) (projectsvc.Project, error) {
	cfg := in.Config
	return projectsvc.Project{ID: id, Config: &cfg}, nil
}

func (f *fakeProjectManager) Remove(context.Context, domain.ProjectID) (projectsvc.RemoveResult, error) {
	return projectsvc.RemoveResult{}, nil
}

// startDriftTestDaemon stands up the real router+controllers backed by the
// supplied fakes and points the CLI's run-file at it. The CLI discovers the
// server purely via AO_RUN_FILE + the run-file port, so this is a genuine
// loopback round trip through the CLI HTTP helpers.
func startDriftTestDaemon(t *testing.T, sessions controllers.SessionService, projects projectsvc.Manager) {
	t.Helper()
	startDriftTestDaemonWithDeps(t, httpd.APIDeps{
		Agents:   &fakeAgentCatalog{},
		Sessions: sessions,
		Projects: projects,
	})
}

func startDriftTestDaemonWithDeps(t *testing.T, deps httpd.APIDeps) {
	t.Helper()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := httpd.NewRouterWithControl(config.Config{}, log, nil, deps, httpd.ControlDeps{})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	port := srv.Listener.Addr().(*net.TCPAddr).Port

	rfPath := filepath.Join(t.TempDir(), "running.json")
	t.Setenv("AO_RUN_FILE", rfPath)
	if err := runfile.Write(rfPath, runfile.Info{PID: os.Getpid(), Port: port, StartedAt: time.Now()}); err != nil {
		t.Fatalf("write run-file: %v", err)
	}
}

func TestE2E_SpawnAndProjectAddDTORoundTrip(t *testing.T) {
	t.Run("spawn", func(t *testing.T) {
		sessions := &fakeSessionService{}
		startDriftTestDaemon(t, sessions, &fakeProjectManager{})

		var out bytes.Buffer
		root := NewRootCommand(Deps{
			Out:          &out,
			Err:          &out,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		root.SetArgs([]string{
			"spawn",
			"--project", "mer",
			"--harness", "codex",
			"--branch", "feat/x",
			"--prompt", "hi",
			"--issue", "ISS-1",
			"--name", "my worker",
			"--model", "gpt-5.6-sol",
			"--account", "acct-work",
			"--output", "artifact",
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("spawn execute: %v\noutput: %s", err, out.String())
		}

		got := sessions.spawned
		if got.ProjectID != "mer" {
			t.Errorf("ProjectID = %q, want %q (CLI json:\"projectId\" vs SpawnSessionRequest)", got.ProjectID, "mer")
		}
		if got.Harness != "codex" {
			t.Errorf("Harness = %q, want %q", got.Harness, "codex")
		}
		if got.Branch != "feat/x" {
			t.Errorf("Branch = %q, want %q", got.Branch, "feat/x")
		}
		if got.Prompt != "hi" {
			t.Errorf("Prompt = %q, want %q", got.Prompt, "hi")
		}
		if got.IssueID != "ISS-1" {
			t.Errorf("IssueID = %q, want %q", got.IssueID, "ISS-1")
		}
		if got.DisplayName != "my worker" {
			t.Errorf("DisplayName = %q, want %q (CLI json:\"displayName\" vs SpawnSessionRequest)", got.DisplayName, "my worker")
		}
		if got.AgentConfig.Model != "gpt-5.6-sol" {
			t.Errorf("AgentConfig.Model = %q, want %q (CLI json:\"model\" vs SpawnSessionRequest)", got.AgentConfig.Model, "gpt-5.6-sol")
		}
		if got.AgentAccountID != "acct-work" {
			t.Errorf("AgentAccountID = %q, want %q (CLI json:\"accountId\" vs SpawnSessionRequest)", got.AgentAccountID, "acct-work")
		}
		if got.RequestedOutput != "artifact" {
			t.Errorf("RequestedOutput = %q, want %q (CLI json:\"requestedOutput\" vs SpawnSessionRequest)", got.RequestedOutput, "artifact")
		}
		if !bytes.Contains(out.Bytes(), []byte("spawned session")) {
			t.Errorf("output missing %q; got: %s", "spawned session", out.String())
		}
	})

	t.Run("project add", func(t *testing.T) {
		projects := &fakeProjectManager{}
		startDriftTestDaemon(t, &fakeSessionService{}, projects)

		var out bytes.Buffer
		root := NewRootCommand(Deps{
			Out:          &out,
			Err:          &out,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		root.SetArgs([]string{
			"project", "add",
			"--path", "/repo/mer",
			"--id", "demo",
			"--name", "Demo",
			"--worker-agent", "codex",
			"--orchestrator-agent", "claude-code",
			"--as-workspace",
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("project add execute: %v\noutput: %s", err, out.String())
		}

		got := projects.added
		if got.Path != "/repo/mer" {
			t.Errorf("Path = %q, want %q", got.Path, "/repo/mer")
		}
		if got.ProjectID == nil || *got.ProjectID != "demo" {
			t.Errorf("ProjectID = %v, want %q (CLI json:\"projectId\" vs AddInput)", got.ProjectID, "demo")
		}
		if got.Name == nil || *got.Name != "Demo" {
			t.Errorf("Name = %v, want %q", got.Name, "Demo")
		}
		if got.Config == nil {
			t.Fatal("Config = nil, want role agent config")
		}
		if got.Config.Worker.Harness != domain.HarnessCodex {
			t.Errorf("Config.Worker.Harness = %q, want codex", got.Config.Worker.Harness)
		}
		if got.Config.Orchestrator.Harness != domain.HarnessClaudeCode {
			t.Errorf("Config.Orchestrator.Harness = %q, want claude-code", got.Config.Orchestrator.Harness)
		}
		if !got.AsWorkspace {
			t.Errorf("AsWorkspace = false, want true (CLI json:\"asWorkspace\" vs AddInput)")
		}
		if !bytes.Contains(out.Bytes(), []byte("registered project")) {
			t.Errorf("output missing %q; got: %s", "registered project", out.String())
		}
	})
}

// fakeAutomationService captures controller-decoded automation requests and
// returns non-zero domain records with server-only timestamps populated so
// drift tests catch mismatched JSON tags in both directions.
type fakeAutomationService struct {
	created   automationsvc.CreateInput
	updatedID domain.AutomationID
	updated   automationsvc.UpdateInput
	listQuery domain.AutomationFilter
	runsQuery domain.AutomationRunFilter
	record    domain.Automation
	run       domain.AutomationRun
}

var _ controllers.AutomationService = (*fakeAutomationService)(nil)

func (f *fakeAutomationService) Create(_ context.Context, in automationsvc.CreateInput) (domain.Automation, error) {
	f.created = in
	return f.record, nil
}

func (f *fakeAutomationService) Get(_ context.Context, id domain.AutomationID) (domain.Automation, error) {
	rec := f.record
	rec.ID = id
	return rec, nil
}

func (f *fakeAutomationService) List(_ context.Context, filter domain.AutomationFilter) (domain.AutomationPage, error) {
	f.listQuery = filter
	return domain.AutomationPage{Items: []domain.Automation{f.record}, Total: 1}, nil
}

func (f *fakeAutomationService) Update(_ context.Context, id domain.AutomationID, in automationsvc.UpdateInput) (domain.Automation, error) {
	f.updatedID = id
	f.updated = in
	rec := f.record
	rec.ID = id
	return rec, nil
}

func (f *fakeAutomationService) Delete(context.Context, domain.AutomationID) error {
	return nil
}

func (f *fakeAutomationService) Runs(_ context.Context, filter domain.AutomationRunFilter) (domain.AutomationRunPage, error) {
	f.runsQuery = filter
	return domain.AutomationRunPage{Items: []domain.AutomationRun{f.run}, Total: 2}, nil
}

func TestE2E_AutomationDTORoundTrip(t *testing.T) {
	nextRunAt := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	lastRunAt := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	scheduledFor := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	claimedAt := time.Date(2026, 12, 19, 9, 0, 5, 0, time.UTC)
	leaseExpiresAt := time.Date(2026, 12, 19, 9, 5, 5, 0, time.UTC)
	startedAt := time.Date(2026, 12, 19, 9, 0, 10, 0, time.UTC)
	finishedAt := time.Date(2026, 12, 19, 9, 12, 0, 0, time.UTC)
	createdAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 12, 19, 9, 12, 1, 0, time.UTC)
	runSessionID := domain.SessionID("mer-42")

	run := domain.AutomationRun{
		ID:             "run-7",
		AutomationID:   "auto-1",
		ScheduledFor:   scheduledFor,
		SessionID:      &runSessionID,
		Status:         domain.AutomationRunCompleted,
		AttemptCount:   3,
		ClaimedAt:      &claimedAt,
		LeaseExpiresAt: &leaseExpiresAt,
		StartedAt:      &startedAt,
		FinishedAt:     &finishedAt,
		ErrorMessage:   "transient retry recovered",
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}
	rec := domain.Automation{
		ID:          "auto-1",
		ProjectID:   "mer",
		DisplayName: "Daily PR Review",
		Prompt:      "Review open PRs",
		TemplateID:  "daily_pr_review_v1",
		UseCase:     "pr_review",
		Kind:        domain.KindWorker,
		Harness:     domain.HarnessCodex,
		Model:       "gpt-5.6-sol",
		Mode:        "default",
		Effort:      "high",
		RRuleText:   "FREQ=DAILY;BYHOUR=9;BYMINUTE=0",
		Timezone:    "Australia/Sydney",
		Enabled:     true,
		NextRunAt:   nextRunAt,
		LastRunAt:   &lastRunAt,
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
		LatestRun:   &run,
	}

	assertAutomation := func(t *testing.T, got automationDTO) {
		t.Helper()
		if got.ID != "auto-1" || got.ProjectID != "mer" || got.DisplayName != "Daily PR Review" || got.Prompt != "Review open PRs" {
			t.Errorf("core identity mismatch: %+v", got)
		}
		if got.UseCase != "pr_review" || got.TemplateID != "daily_pr_review_v1" || got.Kind != "worker" || got.Harness != "codex" {
			t.Errorf("classification mismatch: %+v", got)
		}
		if got.Model != "gpt-5.6-sol" || got.Mode != "default" || got.Effort != "high" {
			t.Errorf("agent config mismatch: model=%q mode=%q effort=%q", got.Model, got.Mode, got.Effort)
		}
		if got.RRule != "FREQ=DAILY;BYHOUR=9;BYMINUTE=0" {
			t.Errorf("RRule = %q, want %q (CLI json:\"rrule\" vs AutomationResponse)", got.RRule, "FREQ=DAILY;BYHOUR=9;BYMINUTE=0")
		}
		if got.Timezone != "Australia/Sydney" || !got.Enabled {
			t.Errorf("schedule metadata mismatch: timezone=%q enabled=%v", got.Timezone, got.Enabled)
		}
		if !got.NextRunAt.Equal(nextRunAt) {
			t.Errorf("NextRunAt = %v, want %v", got.NextRunAt, nextRunAt)
		}
		if got.LastRunAt == nil || !got.LastRunAt.Equal(lastRunAt) {
			t.Errorf("LastRunAt = %v, want %v", got.LastRunAt, lastRunAt)
		}
		if got.LatestRun == nil {
			t.Fatal("LatestRun = nil, want populated run summary")
		}
		if got.LatestRun.ID != "run-7" || got.LatestRun.Status != "completed" || got.LatestRun.SessionID != "mer-42" ||
			got.LatestRun.ErrorMessage != "transient retry recovered" || !got.LatestRun.ScheduledFor.Equal(scheduledFor) {
			t.Errorf("LatestRun mismatch: %+v", got.LatestRun)
		}
	}

	t.Run("create", func(t *testing.T) {
		svc := &fakeAutomationService{record: rec}
		startDriftTestDaemonWithDeps(t, httpd.APIDeps{Automations: svc})

		var out bytes.Buffer
		root := NewRootCommand(Deps{
			Out:          &out,
			Err:          &out,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		root.SetArgs([]string{
			"automation", "create",
			"--project", "mer",
			"--name", "Daily PR Review",
			"--prompt", "Review open PRs",
			"--use-case", "pr_review",
			"--template-id", "daily_pr_review_v1",
			"--kind", "worker",
			"--harness", "codex",
			"--rrule", "FREQ=DAILY;BYHOUR=9;BYMINUTE=0",
			"--timezone", "Australia/Sydney",
			"--disabled",
			"--json",
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("automation create execute: %v\noutput: %s", err, out.String())
		}

		in := svc.created
		if in.ProjectID != "mer" || in.DisplayName != "Daily PR Review" || in.Prompt != "Review open PRs" {
			t.Errorf("created core mismatch: %+v", in)
		}
		if in.UseCase != "pr_review" || in.TemplateID != "daily_pr_review_v1" || in.Kind != domain.KindWorker || in.Harness != domain.HarnessCodex {
			t.Errorf("created metadata mismatch: %+v", in)
		}
		if in.RRule != "FREQ=DAILY;BYHOUR=9;BYMINUTE=0" {
			t.Errorf("created RRule = %q, want %q (CLI json:\"rrule\" vs CreateAutomationRequest)", in.RRule, "FREQ=DAILY;BYHOUR=9;BYMINUTE=0")
		}
		if in.Timezone != "Australia/Sydney" || in.Enabled == nil || *in.Enabled {
			t.Errorf("created schedule mismatch: timezone=%q enabled=%v", in.Timezone, in.Enabled)
		}

		var env automationEnvelopeDTO
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal automation create json: %v\noutput: %s", err, out.String())
		}
		assertAutomation(t, env.Automation)
	})

	t.Run("list and get", func(t *testing.T) {
		svc := &fakeAutomationService{record: rec}
		startDriftTestDaemonWithDeps(t, httpd.APIDeps{Automations: svc})

		var listOut bytes.Buffer
		listRoot := NewRootCommand(Deps{
			Out:          &listOut,
			Err:          &listOut,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		listRoot.SetArgs([]string{"automation", "list", "--project", "mer", "--enabled=true", "--json"})
		if err := listRoot.Execute(); err != nil {
			t.Fatalf("automation list execute: %v\noutput: %s", err, listOut.String())
		}
		if svc.listQuery.ProjectID == nil || *svc.listQuery.ProjectID != "mer" || svc.listQuery.Enabled == nil || !*svc.listQuery.Enabled {
			t.Errorf("list query mismatch: %+v", svc.listQuery)
		}
		var listEnv automationListDTO
		if err := json.Unmarshal(listOut.Bytes(), &listEnv); err != nil {
			t.Fatalf("unmarshal automation list json: %v\noutput: %s", err, listOut.String())
		}
		if len(listEnv.Automations) != 1 {
			t.Fatalf("len(Automations) = %d, want 1", len(listEnv.Automations))
		}
		assertAutomation(t, listEnv.Automations[0])

		var getOut bytes.Buffer
		getRoot := NewRootCommand(Deps{
			Out:          &getOut,
			Err:          &getOut,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		getRoot.SetArgs([]string{"automation", "get", "auto-1", "--json"})
		if err := getRoot.Execute(); err != nil {
			t.Fatalf("automation get execute: %v\noutput: %s", err, getOut.String())
		}
		var getEnv automationEnvelopeDTO
		if err := json.Unmarshal(getOut.Bytes(), &getEnv); err != nil {
			t.Fatalf("unmarshal automation get json: %v\noutput: %s", err, getOut.String())
		}
		assertAutomation(t, getEnv.Automation)
	})

	t.Run("update", func(t *testing.T) {
		svc := &fakeAutomationService{record: rec}
		startDriftTestDaemonWithDeps(t, httpd.APIDeps{Automations: svc})

		var out bytes.Buffer
		root := NewRootCommand(Deps{
			Out:          &out,
			Err:          &out,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		root.SetArgs([]string{
			"automation", "update", "auto-1",
			"--name", "Updated Review",
			"--prompt", "Updated prompt",
			"--use-case", "ci_triage",
			"--kind", "orchestrator",
			"--harness", "claude-code",
			"--rrule", "FREQ=WEEKLY;BYDAY=MO;BYHOUR=8",
			"--timezone", "UTC",
			"--enabled=false",
			"--json",
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("automation update execute: %v\noutput: %s", err, out.String())
		}

		if svc.updatedID != "auto-1" {
			t.Errorf("updatedID = %q, want auto-1", svc.updatedID)
		}
		u := svc.updated
		if u.DisplayName == nil || *u.DisplayName != "Updated Review" {
			t.Errorf("DisplayName = %v, want %q", u.DisplayName, "Updated Review")
		}
		if u.Prompt == nil || *u.Prompt != "Updated prompt" {
			t.Errorf("Prompt = %v, want %q", u.Prompt, "Updated prompt")
		}
		if u.UseCase == nil || *u.UseCase != "ci_triage" {
			t.Errorf("UseCase = %v, want %q", u.UseCase, "ci_triage")
		}
		if u.Kind == nil || *u.Kind != domain.KindOrchestrator {
			t.Errorf("Kind = %v, want orchestrator", u.Kind)
		}
		if u.Harness == nil || *u.Harness != domain.HarnessClaudeCode {
			t.Errorf("Harness = %v, want claude-code", u.Harness)
		}
		if u.RRule == nil || *u.RRule != "FREQ=WEEKLY;BYDAY=MO;BYHOUR=8" {
			t.Errorf("RRule = %v, want weekly rrule (CLI json:\"rrule\" vs UpdateAutomationRequest)", u.RRule)
		}
		if u.Timezone == nil || *u.Timezone != "UTC" {
			t.Errorf("Timezone = %v, want UTC", u.Timezone)
		}
		if u.Enabled == nil || *u.Enabled {
			t.Errorf("Enabled = %v, want false", u.Enabled)
		}

		var env automationEnvelopeDTO
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal automation update json: %v\noutput: %s", err, out.String())
		}
		assertAutomation(t, env.Automation)
	})

	t.Run("runs", func(t *testing.T) {
		svc := &fakeAutomationService{record: rec, run: run}
		startDriftTestDaemonWithDeps(t, httpd.APIDeps{Automations: svc})

		var out bytes.Buffer
		root := NewRootCommand(Deps{
			Out:          &out,
			Err:          &out,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		root.SetArgs([]string{"automation", "runs", "auto-1", "--limit", "1", "--json"})
		if err := root.Execute(); err != nil {
			t.Fatalf("automation runs execute: %v\noutput: %s", err, out.String())
		}

		if svc.runsQuery.AutomationID != "auto-1" || svc.runsQuery.Limit != 1 {
			t.Errorf("runsQuery mismatch: %+v", svc.runsQuery)
		}
		var page automationRunsDTO
		if err := json.Unmarshal(out.Bytes(), &page); err != nil {
			t.Fatalf("unmarshal automation runs json: %v\noutput: %s", err, out.String())
		}
		if page.NextCursor == "" {
			t.Errorf("NextCursor = empty, want non-empty cursor for Total=2, Limit=1")
		}
		if len(page.Runs) != 1 {
			t.Fatalf("len(Runs) = %d, want 1", len(page.Runs))
		}
		got := page.Runs[0]
		if got.ID != "run-7" || got.AutomationID != "auto-1" || got.SessionID != "mer-42" ||
			got.Status != "completed" || got.ErrorMessage != "transient retry recovered" || got.AttemptCount != 3 {
			t.Errorf("run mismatch: %+v", got)
		}
		if !got.ScheduledFor.Equal(scheduledFor) {
			t.Errorf("ScheduledFor = %v, want %v", got.ScheduledFor, scheduledFor)
		}
		if got.StartedAt == nil || !got.StartedAt.Equal(startedAt) {
			t.Errorf("StartedAt = %v, want %v", got.StartedAt, startedAt)
		}
		if got.FinishedAt == nil || !got.FinishedAt.Equal(finishedAt) {
			t.Errorf("FinishedAt = %v, want %v", got.FinishedAt, finishedAt)
		}
	})
}

// fakeScheduledIntakeService captures controller-decoded scheduled intake
// requests and returns fully populated domain.TrackerScheduledIntake values so
// flattened string fields and RFC3339 timestamps are checked over loopback HTTP.
type fakeScheduledIntakeService struct {
	createProject domain.ProjectID
	created       scheduledintakesvc.CreateRequest
	listProject   domain.ProjectID
	listAll       bool
	cancelProject domain.ProjectID
	cancelID      string
	cancelReason  string
	reconcileID   string
	reconcileSess domain.SessionID
	entry         domain.TrackerScheduledIntake
}

var _ controllers.ScheduledIntakeService = (*fakeScheduledIntakeService)(nil)

func (f *fakeScheduledIntakeService) Create(_ context.Context, projectID domain.ProjectID, req scheduledintakesvc.CreateRequest) (domain.TrackerScheduledIntake, error) {
	f.createProject = projectID
	f.created = req
	return f.entry, nil
}

func (f *fakeScheduledIntakeService) List(_ context.Context, projectID domain.ProjectID, includeInactive bool) ([]domain.TrackerScheduledIntake, error) {
	f.listProject = projectID
	f.listAll = includeInactive
	return []domain.TrackerScheduledIntake{f.entry}, nil
}

func (f *fakeScheduledIntakeService) Cancel(_ context.Context, projectID domain.ProjectID, scheduleID, reason string) (domain.TrackerScheduledIntake, error) {
	f.cancelProject = projectID
	f.cancelID = scheduleID
	f.cancelReason = reason
	out := f.entry
	out.ID = scheduleID
	out.Status = domain.TrackerScheduledIntakeCancelled
	out.StatusReason = reason
	return out, nil
}

func (f *fakeScheduledIntakeService) Reconcile(_ context.Context, projectID domain.ProjectID, scheduleID, reason string, sessionID domain.SessionID) (domain.TrackerScheduledIntake, error) {
	f.cancelProject = projectID
	f.reconcileID = scheduleID
	f.cancelReason = reason
	f.reconcileSess = sessionID
	out := f.entry
	out.ID = scheduleID
	out.SessionID = sessionID
	out.Status = domain.TrackerScheduledIntakeCancelled
	out.StatusReason = reason
	return out, nil
}

func TestE2E_ScheduledIntakeDTORoundTrip(t *testing.T) {
	ownerToken := "dto-drift-owner-token-0123456789abcd"
	ownerDigest := sha256.Sum256([]byte(ownerToken))
	t.Setenv(config.ScheduledIntakeOwnerTokenEnv, ownerToken)

	notBefore := time.Date(2026, 12, 20, 22, 0, 0, 0, time.UTC)
	createdAt := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 12, 18, 10, 5, 0, 0, time.UTC)
	lastEvaluatedAt := time.Date(2026, 12, 18, 10, 6, 0, 0, time.UTC)
	dispatchedAt := time.Date(2026, 12, 20, 22, 0, 30, 0, time.UTC)
	cancelledAt := time.Date(2026, 12, 20, 22, 5, 0, 0, time.UTC)

	entry := domain.TrackerScheduledIntake{
		ID:                  "sched-140",
		ProjectID:           "mer",
		IssueID:             "github:owner/repo#140",
		NotBefore:           notBefore,
		Harness:             domain.HarnessCodex,
		Model:               "gpt-5.6-sol",
		Effort:              "high",
		AllowFallback:       true,
		Status:              domain.TrackerScheduledIntakeScheduled,
		StatusReason:        "waiting for notBefore",
		SessionID:           "mer-99",
		CreatedAt:           createdAt,
		UpdatedAt:           updatedAt,
		LastEvaluatedAt:     lastEvaluatedAt,
		DispatchedAt:        dispatchedAt,
		CancelledAt:         cancelledAt,
		AssignmentAssignee:  "ao-bot",
		AssignmentConfirmed: true,
	}

	assertTime := func(t *testing.T, field, got string, want time.Time) {
		t.Helper()
		parsed, err := time.Parse(time.RFC3339, got)
		if err != nil {
			t.Errorf("%s = %q, failed RFC3339 parse: %v", field, got, err)
			return
		}
		if !parsed.Equal(want) {
			t.Errorf("%s = %v, want %v", field, parsed, want)
		}
	}

	assertEntry := func(t *testing.T, got scheduledIntakeDTO, wantStatus, wantReason string) {
		t.Helper()
		if got.ID != "sched-140" || got.ProjectID != "mer" || got.IssueID != "github:owner/repo#140" {
			t.Errorf("core mismatch: %+v", got)
		}
		if got.Harness != "codex" || got.Model != "gpt-5.6-sol" || got.Effort != "high" || !got.AllowFallback {
			t.Errorf("route mismatch: %+v", got)
		}
		if got.Status != wantStatus || got.StatusReason != wantReason || got.SessionID != "mer-99" {
			t.Errorf("status mismatch: status=%q reason=%q sessionId=%q", got.Status, got.StatusReason, got.SessionID)
		}
		if got.AssignmentAssignee != "ao-bot" || !got.AssignmentConfirmed {
			t.Errorf("assignment mismatch: assignee=%q confirmed=%v", got.AssignmentAssignee, got.AssignmentConfirmed)
		}
		assertTime(t, "notBefore", got.NotBefore, notBefore)
		assertTime(t, "createdAt", got.CreatedAt, createdAt)
		assertTime(t, "updatedAt", got.UpdatedAt, updatedAt)
		assertTime(t, "lastEvaluatedAt", got.LastEvaluatedAt, lastEvaluatedAt)
		assertTime(t, "dispatchedAt", got.DispatchedAt, dispatchedAt)
		assertTime(t, "cancelledAt", got.CancelledAt, cancelledAt)
	}

	t.Run("schedule", func(t *testing.T) {
		svc := &fakeScheduledIntakeService{entry: entry}
		startDriftTestDaemonWithDeps(t, httpd.APIDeps{
			Projects:          &fakeProjectManager{},
			ScheduledIntakes:  svc,
			IntakeOwnerDigest: ownerDigest,
		})

		var out bytes.Buffer
		root := NewRootCommand(Deps{
			Out:          &out,
			Err:          &out,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		root.SetArgs([]string{
			"intake", "schedule",
			"--project", "mer",
			"--issue", "owner/repo#140",
			"--not-before", "2026-12-21T09:00:00",
			"--timezone", "Australia/Sydney",
			"--harness", "codex",
			"--model", "gpt-5.6-sol",
			"--effort", "high",
			"--allow-fallback",
			"--assign",
			"--json",
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("intake schedule execute: %v\noutput: %s", err, out.String())
		}

		if svc.createProject != "mer" {
			t.Errorf("createProject = %q, want mer", svc.createProject)
		}
		req := svc.created
		if req.Issue != "owner/repo#140" || req.NotBefore != "2026-12-21T09:00:00" || req.TimeZone != "Australia/Sydney" {
			t.Errorf("create request schedule mismatch: %+v", req)
		}
		if req.Harness != domain.HarnessCodex || req.Model != "gpt-5.6-sol" || req.Effort != "high" || !req.AllowFallback || !req.Assign {
			t.Errorf("create request route/assign mismatch: %+v", req)
		}

		var got scheduledIntakeDTO
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal intake schedule json: %v\noutput: %s", err, out.String())
		}
		assertEntry(t, got, "scheduled", "waiting for notBefore")
	})

	t.Run("list", func(t *testing.T) {
		svc := &fakeScheduledIntakeService{entry: entry}
		startDriftTestDaemonWithDeps(t, httpd.APIDeps{
			Projects:          &fakeProjectManager{},
			ScheduledIntakes:  svc,
			IntakeOwnerDigest: ownerDigest,
		})

		var out bytes.Buffer
		root := NewRootCommand(Deps{
			Out:          &out,
			Err:          &out,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		root.SetArgs([]string{"intake", "list", "--project", "mer", "--all", "--json"})
		if err := root.Execute(); err != nil {
			t.Fatalf("intake list execute: %v\noutput: %s", err, out.String())
		}
		if svc.listProject != "mer" || !svc.listAll {
			t.Errorf("list query mismatch: project=%q all=%v", svc.listProject, svc.listAll)
		}
		var resp scheduledIntakeListDTO
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal intake list json: %v\noutput: %s", err, out.String())
		}
		if len(resp.Items) != 1 {
			t.Fatalf("len(Items) = %d, want 1", len(resp.Items))
		}
		assertEntry(t, resp.Items[0], "scheduled", "waiting for notBefore")
	})

	t.Run("cancel and reconcile", func(t *testing.T) {
		svc := &fakeScheduledIntakeService{entry: entry}
		startDriftTestDaemonWithDeps(t, httpd.APIDeps{
			Projects:          &fakeProjectManager{},
			ScheduledIntakes:  svc,
			IntakeOwnerDigest: ownerDigest,
		})

		var cancelOut bytes.Buffer
		cancelRoot := NewRootCommand(Deps{
			Out:          &cancelOut,
			Err:          &cancelOut,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		cancelRoot.SetArgs([]string{"intake", "cancel", "sched-140", "--project", "mer", "--reason", "operator hold", "--json"})
		if err := cancelRoot.Execute(); err != nil {
			t.Fatalf("intake cancel execute: %v\noutput: %s", err, cancelOut.String())
		}
		if svc.cancelProject != "mer" || svc.cancelID != "sched-140" || svc.cancelReason != "operator hold" {
			t.Errorf("cancel args mismatch: project=%q id=%q reason=%q", svc.cancelProject, svc.cancelID, svc.cancelReason)
		}
		var cancelled scheduledIntakeDTO
		if err := json.Unmarshal(cancelOut.Bytes(), &cancelled); err != nil {
			t.Fatalf("unmarshal intake cancel json: %v\noutput: %s", err, cancelOut.String())
		}
		assertEntry(t, cancelled, "cancelled", "operator hold")

		var recOut bytes.Buffer
		recRoot := NewRootCommand(Deps{
			Out:          &recOut,
			Err:          &recOut,
			HTTPClient:   &http.Client{},
			ProcessAlive: func(int) bool { return true },
		})
		recRoot.SetArgs([]string{"intake", "cancel", "sched-140", "--project", "mer", "--reason", "ack ambiguity", "--reconcile-session", "mer-99", "--json"})
		if err := recRoot.Execute(); err != nil {
			t.Fatalf("intake reconcile execute: %v\noutput: %s", err, recOut.String())
		}
		if svc.reconcileID != "sched-140" || svc.reconcileSess != "mer-99" || svc.cancelReason != "ack ambiguity" {
			t.Errorf("reconcile args mismatch: id=%q sess=%q reason=%q", svc.reconcileID, svc.reconcileSess, svc.cancelReason)
		}
		var reconciled scheduledIntakeDTO
		if err := json.Unmarshal(recOut.Bytes(), &reconciled); err != nil {
			t.Fatalf("unmarshal intake reconcile json: %v\noutput: %s", err, recOut.String())
		}
		assertEntry(t, reconciled, "cancelled", "ack ambiguity")
	})
}

func (f *fakeProjectManager) SetPermissions(_ context.Context, id domain.ProjectID, in projectsvc.SetPermissionsInput) (projectsvc.Project, error) {
	return projectsvc.Project{ID: id, Config: &domain.ProjectConfig{AgentConfig: domain.AgentConfig{Permissions: in.Permissions}}}, nil
}

func (f *fakeProjectManager) ForgetPermissions(_ context.Context, id domain.ProjectID) (projectsvc.Project, error) {
	return projectsvc.Project{ID: id, Config: &domain.ProjectConfig{}}, nil
}
