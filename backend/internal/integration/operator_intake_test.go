package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/operatorintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/scheduledintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type fakeOperatorIssues struct {
	createErr error
	created   []string
}

func (f *fakeOperatorIssues) FindIssue(_ context.Context, repo domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, bool, error) {
	if repo.Native != "acme/demo" {
		return ports.GitHubDependencyIssue{}, false, fmt.Errorf("unexpected repository %q", repo.Native)
	}
	// 7 is an issue, 8 a pull request, everything else is absent.
	return ports.GitHubDependencyIssue{Number: issue, State: "open", IsPullRequest: issue == 8}, issue == 7 || issue == 8, nil
}

func (f *fakeOperatorIssues) CreateIssue(_ context.Context, repo domain.TrackerRepo, title, body string, labels []string) (ports.CreatedTrackerIssue, error) {
	f.created = append(f.created, repo.Native+"|"+title+"|"+body+"|"+strings.Join(labels, ","))
	if f.createErr != nil {
		return ports.CreatedTrackerIssue{}, f.createErr
	}
	return ports.CreatedTrackerIssue{Number: 9, URL: "https://github.com/acme/demo/issues/9"}, nil
}

// The real gateway process, router, services and SQLite. Only GitHub is fake.
func TestOperatorIntakeWritesEndToEndThroughTheGateway(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	if err := store.UpsertProject(context.Background(), domain.ProjectRecord{
		ID: "demo", Path: t.TempDir(), RepoOriginURL: "https://github.com/acme/demo.git", DisplayName: "Demo", RegisteredAt: time.Now().UTC(),
		Config: domain.ProjectConfig{TrackerIntake: domain.TrackerIntakeConfig{Enabled: true, Provider: domain.TrackerProviderGitHub, Assignee: "alice"}},
	}); err != nil {
		t.Fatal(err)
	}
	github := &fakeOperatorIssues{}
	scheduled := scheduledintake.New(store, domain.ProjectDefaults{}, nil)
	cred := filepath.Join(t.TempDir(), "merge.json")
	t.Setenv(config.OperatorCredentialFileEnv, cred)
	(&graphDaemon{cred: cred}).configureToken(t, graphTestToken)
	daemon := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, httpd.APIDeps{
		ScheduledIntakes: scheduled,
		OperatorIntake:   operatorintake.New(store, domain.ProjectDefaults{}, scheduled, github),
		OwnerCredential:  config.OperatorTokenDigest,
	}, httpd.ControlDeps{}))
	t.Cleanup(daemon.Close)
	gateway, _ := startOperatorGateway(t, daemon.URL, cred)

	post := func(base, path, body, token string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req = bearer(token)(req)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		out := map[string]any{}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out
	}
	const schedules = "/api/v1/scheduled-intakes"
	const issues = "/api/v1/projects/demo/issues"
	body := func(project string, issue int, harness, extra string) string {
		return fmt.Sprintf(`{"projectId":%q,"issue":%d,"notBefore":"2099-01-01T07:00:00","timeZone":"Australia/Sydney","harness":%q,"model":"gpt-5.4","effort":"high"%s}`, project, issue, harness, extra)
	}

	// The daemon's owner routes check the token themselves.
	for _, path := range []string{"/api/v1/owner/scheduled-intakes", "/api/v1/owner/projects/demo/issues"} {
		if status, out := post(daemon.URL, path, `{}`, ""); status != http.StatusForbidden {
			t.Errorf("anonymous daemon %s = %d %v", path, status, out)
		}
	}
	// The gateway schema and the daemon schema both reject unknown fields.
	for _, path := range []string{"/api/v1/owner/scheduled-intakes", "/api/v1/owner/projects/demo/issues"} {
		if status, out := post(daemon.URL, path, `{"extra":true}`, graphTestToken); status != http.StatusBadRequest {
			t.Errorf("unknown field on %s = %d %v", path, status, out)
		}
	}

	for name, tc := range map[string]struct {
		body   string
		status int
		code   string
	}{
		"unknown project": {body("nope", 7, "codex", ""), http.StatusNotFound, "PROJECT_NOT_FOUND"},
		"absent issue":    {body("demo", 99, "codex", ""), http.StatusNotFound, "ISSUE_NOT_FOUND"},
		"pull request":    {body("demo", 8, "codex", ""), http.StatusNotFound, "ISSUE_NOT_FOUND"},
		"unknown harness": {body("demo", 7, "nope", ""), http.StatusBadRequest, "INVALID_HARNESS"},
	} {
		if status, out := post(gateway, schedules, tc.body, graphTestToken); status != tc.status || out["code"] != tc.code {
			t.Errorf("%s = %d %v, want %d %s", name, status, out, tc.status, tc.code)
		}
	}

	status, first := post(gateway, schedules, body("demo", 7, "codex", ""), graphTestToken)
	if status != http.StatusCreated || first["status"] != "scheduled" || first["allowFallback"] != false || first["issueId"] != "github:acme/demo#7" {
		t.Fatalf("schedule = %d %v", status, first)
	}
	if status, again := post(gateway, schedules, body("demo", 7, "codex", `,"noFallback":null`), graphTestToken); status != http.StatusCreated || again["id"] != first["id"] {
		t.Errorf("identical repeat = %d %v, want schedule %v", status, again, first["id"])
	}
	if status, out := post(gateway, schedules, body("demo", 7, "codex", `,"noFallback":false`), graphTestToken); status != http.StatusConflict || out["code"] != "SCHEDULED_INTAKE_CONFLICT" {
		t.Errorf("different request for a scheduled issue = %d %v", status, out)
	}
	entries, err := scheduled.List(context.Background(), "demo", true)
	if err != nil || len(entries) != 1 {
		t.Fatalf("schedules = %v, %v; want one", entries, err)
	}

	status, out := post(gateway, issues, `{"title":" New card ","body":"text","labels":["bug"]}`, graphTestToken)
	if status != http.StatusCreated || out["number"] != float64(9) || out["url"] != "https://github.com/acme/demo/issues/9" {
		t.Fatalf("create issue = %d %v", status, out)
	}
	if want := []string{"acme/demo|New card|text|bug"}; !slices.Equal(github.created, want) {
		t.Fatalf("created = %q, want %q", github.created, want)
	}

	// A maximum-length body passes both raw caps with every rune escaped.
	escaped := strings.Repeat(`\ud83d\ude00`, operatorintake.MaxBodyRunes)
	if status, out := post(gateway, issues, `{"title":"wide","body":"`+escaped+`"}`, graphTestToken); status != http.StatusCreated {
		t.Fatalf("maximum escaped body = %d %v", status, out)
	}
	github.created = github.created[:1]

	github.createErr = fmt.Errorf("%w: validation failed", ports.ErrTrackerIssueNotCreated)
	if status, out := post(gateway, issues, `{"title":"t","body":""}`, graphTestToken); status != http.StatusBadRequest || out["code"] != "ISSUE_NOT_CREATED" {
		t.Errorf("refused create = %d %v", status, out)
	}
	github.createErr = errors.New("connection reset")
	if status, out := post(gateway, issues, `{"title":"t","body":""}`, graphTestToken); status != http.StatusBadGateway || out["error"] != "outcome_unknown" {
		t.Errorf("ambiguous create = %d %v", status, out)
	}
	if len(github.created) != 3 {
		t.Errorf("create calls = %d, want one per accepted request", len(github.created))
	}
}
