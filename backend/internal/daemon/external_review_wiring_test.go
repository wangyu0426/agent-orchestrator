package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewer"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	externalreviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/externalreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	"github.com/aoagents/agent-orchestrator/backend/internal/structuredreview"
)

type stubAppProvider struct {
	actor string
}

func (s *stubAppProvider) AppActorLogin(context.Context) (string, error) { return s.actor, nil }
func (s *stubAppProvider) MintScopedToken(_ context.Context, req githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error) {
	full := make([]string, 0, len(req.Repositories))
	for _, r := range req.Repositories {
		full = append(full, "wangyu0426/"+r)
	}
	return githubapp.ScopedToken{Token: "ghs_wired_test_token", FullNames: full}, nil
}
func (s *stubAppProvider) InvalidateScopedToken(githubapp.ScopedTokenRequest) {}

type stubReadinessProvider struct {
	ports.AgentReadinessProvider
	installState domain.AgentInstallationState
	authState    domain.AgentAuthenticationState
}

func (s *stubReadinessProvider) InvalidateAgentAuthentication(string) {}

func (s *stubReadinessProvider) EnsureAgentReadiness(_ context.Context, _ string, _ domain.AgentReadinessPurpose) (domain.AgentReadinessSnapshot, error) {
	return domain.AgentReadinessSnapshot{
		Installation: domain.AgentInstallationObservation{State: s.installState},
		Authentication: domain.AgentAuthenticationObservation{
			State:     s.authState,
			Freshness: domain.AgentReadinessFresh,
		},
	}, nil
}

func TestDaemonStartSession_ExternalReviewProductionWiring(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := sqlitetest.Open(dataDir)
	if err != nil {
		t.Fatalf("sqlitetest.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	const (
		baseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		repo    = "wangyu0426/ao-eval-lab"
	)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "eval-lab",
		DisplayName:   "ao-eval-lab",
		Path:          t.TempDir(),
		RepoOriginURL: "https://github.com/" + repo + ".git",
		RegisteredAt:  now,
		Config: domain.ProjectConfig{
			Reviewers: []domain.ReviewerConfig{
				{Harness: domain.ReviewerCodex, AgentConfig: domain.AgentConfig{Model: "codex-luna-max", Effort: "high"}},
			},
		},
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/" + repo + "/pulls/10":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 9010, "number": 10, "state": "open", "draft": false, "merged": false,
				"html_url": "https://github.com/" + repo + "/pull/10",
				"head":     map[string]any{"sha": headSHA, "ref": "ext/feature"},
				"base":     map[string]any{"sha": baseSHA, "ref": "main", "repo": map[string]any{"full_name": repo}},
				"user":     map[string]any{"login": "wangyu0426", "type": "User", "id": 5265574},
			})
		case "/repos/" + repo + "/issues/10":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 10, "title": "Real issue"})
		case "/repos/" + repo + "/issues/11":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 11, "title": "PR masquerade", "pull_request": map[string]any{"url": "https://api.github.com/repos/" + repo + "/pulls/11"}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
		}
	}))
	t.Cleanup(ghSrv.Close)

	sub, err := githubreview.New(githubreview.Config{
		ReviewerApp:  &stubAppProvider{actor: "yu-ao-bot[bot]"},
		WorkerApp:    &stubAppProvider{actor: "yu-ao-worker[bot]"},
		APIBaseURL:   ghSrv.URL,
		GitHubHost:   "github.com",
		Repositories: []string{repo},
		HTTPClient:   ghSrv.Client(),
	})
	if err != nil {
		t.Fatalf("githubreview.New: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	agents, err := buildAgentResolver(config.DefaultAgent, logger)
	if err != nil {
		t.Fatalf("buildAgentResolver: %v", err)
	}
	reviewers, err := reviewer.NewResolver()
	if err != nil {
		t.Fatalf("reviewer.NewResolver: %v", err)
	}
	rt := runtimeselect.New(logger, "")
	lcCtx, lcCancel := context.WithCancel(ctx)
	t.Cleanup(lcCancel)
	lcStack := startLifecycle(lcCtx, dataDir, structuredreview.Policy{}, st, rt, newModeAwareMessenger(), nil, nil, agents, logger)
	t.Cleanup(func() {
		lcCancel()
		lcStack.Stop()
	})

	readiness := &stubReadinessProvider{
		installState: domain.AgentInstallationNotInstalled,
		authState:    domain.AgentAuthenticationAuthorized,
	}
	cfg := config.Config{DataDir: dataDir}
	_, reviewSvc, _, err := startSession(
		lcCtx, cfg, githubAuthWiring{nativeReviewer: sub}, rt, st, lcStack.LCM, lcStack.ArtifactVersions,
		newModeAwareMessenger(), nil, nil, agents, readiness, nil, nil, nil, nil, nil,
		nil, nil, nil, reviewers, nil, logger,
	)
	if err != nil {
		t.Fatalf("startSession: %v", err)
	}

	extSvc, ok := reviewsvc.ExternalReviewsOf(reviewSvc).(*externalreviewsvc.Service)
	if !ok || extSvc == nil {
		t.Fatalf("expected startSession to attach *externalreview.Service")
	}

	// 1. Production wiring MUST reject nonexistent same-repo issue on dry-run (0 rows persisted).
	if _, err := extSvc.Admit(ctx, externalreviewsvc.AdmitRequest{
		ProjectID:       "eval-lab",
		Repo:            repo,
		PRNumber:        10,
		ExpectedBaseSHA: baseSHA,
		ExpectedHeadSHA: headSHA,
		LinkedIssue:     "#999",
		AllowedActor:    "wangyu0426",
		DryRun:          true,
	}); !errors.Is(err, externalreviewsvc.ErrIssueMismatch) {
		t.Fatalf("production Admit(#999, dry-run) err = %v, want ErrIssueMismatch", err)
	}
	if list, _ := extSvc.List(ctx, ""); len(list) != 0 {
		t.Fatalf("dry-run must write nothing, got %d rows", len(list))
	}

	// 2. Production wiring MUST reject PR masquerading as issue (#11).
	if _, err := extSvc.Admit(ctx, externalreviewsvc.AdmitRequest{
		ProjectID:       "eval-lab",
		Repo:            repo,
		PRNumber:        10,
		ExpectedBaseSHA: baseSHA,
		ExpectedHeadSHA: headSHA,
		LinkedIssue:     "#11",
		AllowedActor:    "wangyu0426",
		DryRun:          true,
	}); !errors.Is(err, externalreviewsvc.ErrIssueMismatch) {
		t.Fatalf("production Admit(#11 PR masquerade) err = %v, want ErrIssueMismatch", err)
	}

	// 3. Production wiring MUST enforce RouteReady (installed=false -> route unavailable).
	dryOK, err := extSvc.Admit(ctx, externalreviewsvc.AdmitRequest{
		ProjectID:       "eval-lab",
		Repo:            repo,
		PRNumber:        10,
		ExpectedBaseSHA: baseSHA,
		ExpectedHeadSHA: headSHA,
		LinkedIssue:     "#10",
		AllowedActor:    "wangyu0426",
		DryRun:          true,
	})
	if err != nil {
		t.Fatalf("production Admit(#10, dry-run): %v", err)
	}
	if dryOK.Route.QuotaAvailable || !strings.Contains(dryOK.Route.DeferralReason, "unavailable") {
		t.Fatalf("expected RouteReady to mark uninstalled reviewer unavailable, got %+v", dryOK.Route)
	}
	if list, _ := extSvc.List(ctx, ""); len(list) != 0 {
		t.Fatalf("dry-run must persist nothing, got %d rows", len(list))
	}

	// 4. Production startNativeReviewRecovery reaps an orphaned running external review run on startup.
	admitted, err := extSvc.Admit(ctx, externalreviewsvc.AdmitRequest{
		ProjectID:       "eval-lab",
		Repo:            repo,
		PRNumber:        10,
		ExpectedBaseSHA: baseSHA,
		ExpectedHeadSHA: headSHA,
		LinkedIssue:     "#10",
		AllowedActor:    "wangyu0426",
	})
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	orphan := domain.ExternalPRReviewRun{
		ID:            "extrun-daemon-orphan",
		AdmissionID:   admitted.Admission.ID,
		ProjectID:     admitted.Admission.ProjectID,
		PRURL:         admitted.Admission.PRURL,
		TargetHeadSHA: admitted.Admission.ExpectedHeadSHA,
		TargetBaseSHA: admitted.Admission.ExpectedBaseSHA,
		Harness:       domain.ReviewerCodex,
		InterfaceMode: domain.ReviewerInterfaceTUI,
		TriggerSource: domain.ExternalReviewTriggerManual,
		ReviewIntent:  domain.ExternalPRReviewIntentInitial,
		Status:        domain.ExternalReviewRunRunning,
		FindingsJSON:  "[]",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := st.InsertExternalPRReviewRun(ctx, orphan); err != nil {
		t.Fatalf("InsertExternalPRReviewRun: %v", err)
	}

	ready := make(chan struct{})
	close(ready)
	recCtx, recCancel := context.WithCancel(ctx)
	done := startNativeReviewRecovery(recCtx, reviewSvc, ready, logger)
	deadline := time.Now().Add(5 * time.Second)
	for {
		cur, found, err := st.GetExternalPRReviewRun(ctx, orphan.ID)
		if err == nil && found && cur.Status == domain.ExternalReviewRunFailed {
			break
		}
		if time.Now().After(deadline) {
			recCancel()
			<-done
			t.Fatalf("timed out waiting for startNativeReviewRecovery to reap orphaned run; status=%v", cur.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	recCancel()
	<-done

	// Verify zero Worker sessions were fabricated during the entire flow.
	sessions, err := st.ListAllSessions(ctx)
	if err != nil || len(sessions) != 0 {
		t.Fatalf("expected 0 fabricated worker sessions, got %d (%v)", len(sessions), err)
	}
}
