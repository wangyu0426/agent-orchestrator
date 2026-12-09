package daemon

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	scmgithub "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	scmmulti "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/multi"
	trackergithub "github.com/aoagents/agent-orchestrator/backend/internal/adapters/tracker/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	scmobserve "github.com/aoagents/agent-orchestrator/backend/internal/observe/scm"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func writeTempAppKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	path := filepath.Join(t.TempDir(), "github-app.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write temp key: %v", err)
	}
	return path
}

func TestGitHubAppWiring_FailClosedNoFallbackToPersonalCredentials(t *testing.T) {
	t.Setenv("AO_GITHUB_TOKEN", "ghp_personal_should_never_be_used")
	t.Setenv("GITHUB_TOKEN", "ghp_personal_fallback_should_never_be_used")

	// Enabled with missing/invalid key path must fail closed.
	auth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled:        true,
		AppID:          101,
		InstallationID: 202,
		PrivateKeyPath: filepath.Join(t.TempDir(), "does-not-exist.pem"),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		t.Fatal("expected error for missing private key in app mode, got nil")
	}

	// Even if someone passes the failed githubAuthWiring to SCM or Tracker,
	// neither may fall back to AO_GITHUB_TOKEN or GITHUB_TOKEN.
	if _, scmErr := newGitHubSCMProviderWithAuth(auth, slog.New(slog.NewTextHandler(io.Discard, nil))); scmErr == nil {
		t.Fatal("expected SCM provider to fail closed in app mode without token source")
	}
	if _, trackerErr := newGitHubTrackerWithAuth(auth); trackerErr == nil {
		t.Fatal("expected Tracker to fail closed in app mode without token source")
	}
}

func TestConfig_ScrubGitHubAppEnv(t *testing.T) {
	keyPath := writeTempAppKey(t)
	t.Setenv("AO_GITHUB_APP_ENABLED", "on")
	t.Setenv("AO_GITHUB_APP_ID", "12345")
	t.Setenv("AO_GITHUB_APP_INSTALLATION_ID", "67890")
	t.Setenv("AO_GITHUB_APP_PRIVATE_KEY_PATH", keyPath)
	t.Setenv("AO_GITHUB_APP_REPOSITORIES", "agent-orchestrator,dev-rag-service")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if !cfg.GitHubApp.Enabled || cfg.GitHubApp.AppID != 12345 || cfg.GitHubApp.InstallationID != 67890 {
		t.Fatalf("unexpected GitHubApp config: %+v", cfg.GitHubApp)
	}
	if !filepath.IsAbs(cfg.GitHubApp.PrivateKeyPath) {
		t.Fatalf("expected absolute PrivateKeyPath, got %q", cfg.GitHubApp.PrivateKeyPath)
	}
	if len(cfg.GitHubApp.Repositories) != 2 {
		t.Fatalf("unexpected repositories: %v", cfg.GitHubApp.Repositories)
	}

	config.ScrubGitHubAppEnv()
	for _, k := range []string{
		"AO_GITHUB_APP_ENABLED",
		"AO_GITHUB_APP_ID",
		"AO_GITHUB_APP_INSTALLATION_ID",
		"AO_GITHUB_APP_PRIVATE_KEY_PATH",
		"AO_GITHUB_APP_REPOSITORIES",
	} {
		if v := os.Getenv(k); v != "" {
			t.Fatalf("env %s was not scrubbed: %q", k, v)
		}
	}
}

func TestGitHubAppWiring_RoutesWorkerBrokerThroughDistinctWorkerApp(t *testing.T) {
	reviewerKey := writeTempAppKey(t)
	workerKey := writeTempAppKey(t)
	var installPath string
	var permissions map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/app" {
			parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
			if len(parts) != 3 {
				t.Error("expected an App JWT for actor lookup")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			payload, err := base64.RawURLEncoding.DecodeString(parts[1])
			var claims struct {
				Issuer string `json:"iss"`
			}
			if err != nil || json.Unmarshal(payload, &claims) != nil || claims.Issuer != "303" {
				t.Error("actor lookup did not use the Worker App identity")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"slug":"yu-ao-worker"}`)
			return
		}
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		installPath = r.URL.Path
		var payload struct {
			Permissions map[string]string `json:"permissions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode token request: %v", err)
		}
		permissions = payload.Permissions
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":        "ghs_worker_app_token_1234567890",
			"expires_at":   time.Now().Add(time.Hour).Format(time.RFC3339),
			"repositories": []map[string]string{{"full_name": "org/repo"}},
		})
	}))
	defer srv.Close()

	auth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled: true, AppID: 101, InstallationID: 202, PrivateKeyPath: reviewerKey,
		APIBaseURL: srv.URL, GitHubHost: "github.com", Repositories: []string{"repo"},
		InstallationOwner: "org", WorkerBrokerEnabled: true, WorkerIsolationMode: "unsafe-same-uid",
		WorkerAppEnabled: true, WorkerAppID: 303, WorkerInstallationID: 404, WorkerPrivateKeyPath: workerKey,
		WorkerAPIBaseURL: srv.URL, GrantsPath: filepath.Join(t.TempDir(), "grants.json"),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubAuthWiring: %v", err)
	}
	if auth.appProvider == auth.workerAppProvider || auth.workerBroker == nil || auth.nativeReviewer == nil {
		t.Fatalf("auth wiring did not retain separate worker and reviewer paths: %+v", auth)
	}
	for _, tc := range []struct {
		provider, host, owner, name, want string
	}{
		{"github", "github.com", "Org", "Repo", "yu-ao-worker[bot]"},
		{"gitlab", "github.com", "org", "repo", ""},
		{"github", "github.example.com", "org", "repo", ""},
		{"github", "github.com", "other", "repo", ""},
		{"github", "github.com", "org", "other", ""},
	} {
		repo := ports.SCMRepo{Provider: tc.provider, Host: tc.host, Owner: tc.owner, Name: tc.name}
		if actor, err := auth.workerAppActor(context.Background(), repo); err != nil || actor != tc.want {
			t.Errorf("workerAppActor(%+v) = %q, %v, want %q", repo, actor, err, tc.want)
		}
	}
	capability, err := auth.workerBroker.RegisterSession("worker-session", "project", []string{"org/repo"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	issued, err := auth.workerBroker.IssueToken(context.Background(), githubbroker.IssueRequest{
		SessionID: "worker-session", BrokerToken: capability, Host: "github.com", Repository: "org/repo",
	})
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	if issued.Token != "ghs_worker_app_token_1234567890" || installPath != "/app/installations/404/access_tokens" {
		t.Fatalf("worker token route token=%q path=%q, want Worker installation 404", issued.Token, installPath)
	}
	if permissions["contents"] != "write" || permissions["pull_requests"] != "read" {
		t.Fatalf("Worker App permissions = %v, want broker worker permissions", permissions)
	}
}

func TestGitHubAppWiring_RequiresDistinctWorkerAppForBroker(t *testing.T) {
	keyPath := writeTempAppKey(t)
	_, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled: true, AppID: 101, InstallationID: 202, PrivateKeyPath: keyPath,
		Repositories: []string{"repo"}, InstallationOwner: "org", WorkerBrokerEnabled: true,
		WorkerIsolationMode: "unsafe-same-uid", GrantsPath: filepath.Join(t.TempDir(), "grants.json"),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "distinct Worker App") {
		t.Fatalf("broker without a distinct Worker App error = %v", err)
	}
}

func TestGitHubAppWiring_PreservesLegacyModeWhenBrokerDisabled(t *testing.T) {
	keyPath := writeTempAppKey(t)
	auth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled: true, AppID: 101, InstallationID: 202, PrivateKeyPath: keyPath,
		Repositories: []string{"repo"}, InstallationOwner: "org",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubAuthWiring: %v", err)
	}
	if auth.workerBroker != nil || auth.workerAppProvider != nil {
		t.Fatalf("broker-disabled legacy mode unexpectedly created Worker App services: %+v", auth)
	}
}

func TestGitHubApp_SCMAndTrackerIntegration(t *testing.T) {
	keyPath := writeTempAppKey(t)
	var userCalls atomic.Int32
	var installRepoCalls atomic.Int32
	var tokenExchanges atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/777/access_tokens":
			n := tokenExchanges.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      fmt.Sprintf("ghs_app_integration_token_%d", n),
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			userCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/installation/repositories":
			installRepoCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"total_count":1,"repositories":[{"full_name":"wangyu0426/agent-orchestrator"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/wangyu0426/agent-orchestrator/issues/59":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"number":59,"title":"GitHub App auth","state":"open","html_url":"https://github.com/wangyu0426/agent-orchestrator/issues/59"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/wangyu0426/agent-orchestrator/issues/8/comments":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"node_id":"IC_kwDO1","body":"AO status update","html_url":"https://github.com/wangyu0426/agent-orchestrator/pull/8#issuecomment-1","created_at":"2026-11-27T06:00:00Z","user":{"login":"ao-daemon[bot]","type":"Bot"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/wangyu0426/agent-orchestrator/pulls/8":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ghs_app_integration_token_") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"number":8,"state":"open","draft":false,"merged":false,"html_url":"https://github.com/wangyu0426/agent-orchestrator/pull/8","head":{"ref":"feat/test","sha":"abc123"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ghs_app_integration_token_") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"data": {
					"repository": {
						"pullRequest": {
							"reviewDecision": "CHANGES_REQUESTED",
							"mergeable": "MERGEABLE",
							"mergeStateStatus": "CLEAN",
							"isDraft": false,
							"state": "OPEN",
							"commits": {"nodes": [{"commit": {"oid": "abc123", "statusCheckRollup": null}}]},
							"reviewThreads": {
								"nodes": [
									{
										"id": "T_human",
										"isResolved": false,
										"path": "main.go",
										"line": 10,
										"comments": {
											"nodes": [{
												"id": "C_human",
												"body": "Please fix this before merge",
												"path": "main.go",
												"line": 10,
												"url": "https://github.com/wangyu0426/agent-orchestrator/pull/8#discussion_r1",
												"createdAt": "2026-11-27T06:01:00Z",
												"author": {"__typename": "User", "login": "wangyu0426"}
											}]
										}
									},
									{
										"id": "T_bot",
										"isResolved": false,
										"path": "",
										"line": 0,
										"comments": {
											"nodes": [{
												"id": "C_bot",
												"body": "AO status update",
												"path": "",
												"line": 0,
												"url": "https://github.com/wangyu0426/agent-orchestrator/pull/8#discussion_r2",
												"createdAt": "2026-11-27T06:02:00Z",
												"author": {"__typename": "Bot", "login": "ao-daemon[bot]"}
											}]
										}
									}
								]
							}
						}
					}
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	appProvider, err := githubapp.NewProvider(githubapp.Config{
		AppID:          555,
		InstallationID: 777,
		PrivateKeyPath: keyPath,
		BaseURL:        srv.URL,
	})
	if err != nil {
		t.Fatalf("githubapp.NewProvider: %v", err)
	}
	appTokens := appProvider.TokenSource("agent-orchestrator")

	// 1. Tracker Preflight and Get work with installation token (no /user call).
	tracker, err := trackergithub.New(trackergithub.Options{
		Token:   appTokens,
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("trackergithub.New: %v", err)
	}
	if err := tracker.Preflight(context.Background()); err != nil {
		t.Fatalf("tracker.Preflight: %v", err)
	}
	issue, err := tracker.Get(context.Background(), domain.TrackerID{
		Provider: domain.TrackerProviderGitHub,
		Native:   "wangyu0426/agent-orchestrator#59",
	})
	if err != nil {
		t.Fatalf("tracker.Get: %v", err)
	}
	if issue.Title != "GitHub App auth" {
		t.Fatalf("issue.Title = %q, want GitHub App auth", issue.Title)
	}

	// 2. SCM AuthenticatedIdentity returns Human=false without calling /user.
	scmProv, err := scmgithub.NewProvider(scmgithub.ProviderOptions{
		Token:              appTokens,
		RESTBase:           srv.URL,
		GraphQLURL:         srv.URL + "/graphql",
		SkipTokenPreflight: true,
	})
	if err != nil {
		t.Fatalf("scmgithub.NewProvider: %v", err)
	}
	ident, err := scmProv.AuthenticatedIdentity(context.Background())
	if err != nil {
		t.Fatalf("AuthenticatedIdentity: %v", err)
	}
	if ident.Human {
		t.Fatalf("expected Human=false for GitHub App installation identity, got %+v", ident)
	}

	// 3. Posting a status comment returns IsBot=true (own bot comment does not trigger human feedback loop),
	// while a human comment (IsBot=false) remains actionable.
	posted, err := scmProv.PostComment(context.Background(), ports.SCMCommentRequest{
		PR:   ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Owner: "wangyu0426", Name: "agent-orchestrator"}, Number: 8},
		Body: "AO status update",
	})
	if err != nil {
		t.Fatalf("PostPRComment: %v", err)
	}
	if !posted.IsBot {
		t.Fatalf("expected bot-authored status comment IsBot=true, got %+v", posted)
	}

	// 4. Exercise App-authenticated REST + GraphQL PR observation through scmProv.Observe:
	// human CHANGES_REQUESTED review and unresolved human comment are observed,
	// while the App's own bot status comment is filtered out of pending review comments.
	obs, err := scmProv.Observe(context.Background(), "https://github.com/wangyu0426/agent-orchestrator/pull/8")
	if err != nil {
		t.Fatalf("scmProv.Observe: %v", err)
	}
	if !obs.Fetched {
		t.Fatal("expected obs.Fetched=true")
	}
	if obs.Review != domain.ReviewChangesRequest {
		t.Fatalf("obs.Review = %q, want %q", obs.Review, domain.ReviewChangesRequest)
	}
	if len(obs.Comments) != 1 || obs.Comments[0].Author != "wangyu0426" {
		t.Fatalf("obs.Comments = %+v, want only the 1 human change-request comment (bot status comment filtered)", obs.Comments)
	}

	if userCalls.Load() != 0 {
		t.Fatalf("expected 0 GET /user calls in GitHub App mode, got %d", userCalls.Load())
	}
	if installRepoCalls.Load() != 1 {
		t.Fatalf("expected 1 GET /installation/repositories preflight call, got %d", installRepoCalls.Load())
	}
}

func TestGitHubAppWiring_ThreadsAPIBaseURLAndGraphQL(t *testing.T) {
	if got := deriveGitHubGraphQLURL("https://github.example.com/api/v3"); got != "https://github.example.com/api/graphql" {
		t.Fatalf("GHES graphql = %q, want https://github.example.com/api/graphql", got)
	}
	if got := deriveGitHubGraphQLURL("https://api.github.com/"); got != "https://api.github.com/graphql" {
		t.Fatalf("default graphql = %q, want https://api.github.com/graphql", got)
	}

	keyPath := writeTempAppKey(t)
	var hitTracker, hitSCM atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/888/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "ghs_enterprise_token_123456",
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/installation/repositories":
			hitTracker.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"total_count":0,"repositories":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/repo/issues/1/comments":
			hitSCM.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"node_id":"IC_1","body":"ok","html_url":"https://example.com/1","created_at":"2026-11-27T06:00:00Z","user":{"login":"ao[bot]","type":"Bot"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Enabled with missing repository scope must fail closed even with a valid key.
	if _, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled:        true,
		AppID:          111,
		InstallationID: 888,
		PrivateKeyPath: keyPath,
		APIBaseURL:     srv.URL,
	}, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("expected error when Repositories is omitted in App mode, got nil")
	}

	auth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled:        true,
		AppID:          111,
		InstallationID: 888,
		PrivateKeyPath: keyPath,
		APIBaseURL:     srv.URL,
		Repositories:   []string{"repo"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubAuthWiring: %v", err)
	}

	tracker, err := newGitHubTrackerWithAuth(auth)
	if err != nil {
		t.Fatalf("newGitHubTrackerWithAuth: %v", err)
	}
	if err := tracker.Preflight(context.Background()); err != nil {
		t.Fatalf("tracker.Preflight against custom APIBaseURL: %v", err)
	}

	scmProv, err := newGitHubSCMProviderWithAuth(auth, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubSCMProviderWithAuth: %v", err)
	}
	if _, err := scmProv.PostComment(context.Background(), ports.SCMCommentRequest{
		PR:   ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Owner: "org", Name: "repo"}, Number: 1},
		Body: "ok",
	}); err != nil {
		t.Fatalf("scmProv.PostComment against custom APIBaseURL: %v", err)
	}

	if hitTracker.Load() != 1 || hitSCM.Load() != 1 {
		t.Fatalf("expected custom APIBaseURL to be hit by both tracker (%d) and scm (%d)", hitTracker.Load(), hitSCM.Load())
	}

	// Operator attribution identity is kept separate from AuthenticatedIdentity:
	// scmProv.AuthenticatedIdentity stays Human=false, while attributionResolver
	// supplies the configured operator login for PR discovery and branch claiming.
	authWithOp, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled:        true,
		AppID:          111,
		InstallationID: 888,
		PrivateKeyPath: keyPath,
		APIBaseURL:     srv.URL,
		Repositories:   []string{"repo"},
		OperatorLogin:  "@wangyu0426",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubAuthWiring with OperatorLogin: %v", err)
	}
	scmOp, err := newGitHubSCMProviderWithAuth(authWithOp, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubSCMProviderWithAuth: %v", err)
	}
	appIdent, err := scmOp.AuthenticatedIdentity(context.Background())
	if err != nil || appIdent.Human {
		t.Fatalf("AuthenticatedIdentity = (%+v, %v), want Human=false", appIdent, err)
	}
	attrIdent, err := authWithOp.attributionResolver(nil).AuthenticatedIdentityForProvider(context.Background(), "github", "")
	if err != nil || !attrIdent.Human || attrIdent.Login != "wangyu0426" {
		t.Fatalf("attributionResolver = (%+v, %v), want {Login:wangyu0426 Human:true}", attrIdent, err)
	}
}

func TestGitHubAppTrackerDependencyOperationsUseScopedAppToken(t *testing.T) {
	t.Setenv("AO_GITHUB_TOKEN", "ghp_personal_must_not_be_used")
	t.Setenv("GITHUB_TOKEN", "ghp_personal_fallback_must_not_be_used")
	keyPath := writeTempAppKey(t)
	var exchangeCalls, dependencyCalls, denied atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/app/installations/888/access_tokens" {
			exchangeCalls.Add(1)
			var req struct {
				Repositories []string `json:"repositories"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode scoped token request: %v", err)
			}
			if len(req.Repositories) != 1 || req.Repositories[0] != "repo" {
				t.Errorf("App repository scope = %v, want [repo]", req.Repositories)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_dependency_app_token", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
			return
		}
		if r.Header.Get("Authorization") != "Bearer ghs_dependency_app_token" {
			t.Errorf("GitHub dependency request auth = %q, want scoped App token", r.Header.Get("Authorization"))
			http.Error(w, "wrong token", http.StatusUnauthorized)
			return
		}
		dependencyCalls.Add(1)
		if denied.Load() != 0 {
			http.Error(w, "Resource not accessible by integration", http.StatusForbidden)
			return
		}
		writeIssue := func(assignees ...string) {
			users := make([]map[string]string, 0, len(assignees))
			for _, login := range assignees {
				users = append(users, map[string]string{"login": login})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 12, "repository_url": "https://api.github.com/repos/acme/repo", "state": "open", "body": "", "assignees": users})
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/issues/100":
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 100, "repository_url": "https://api.github.com/repos/acme/repo", "state": "open", "body": "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  12: [5]\nexternal: [5]\n```\n<!-- ao-dag:end -->\n"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/issues/12":
			writeIssue()
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/issues/12/timeline":
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/assignees/alice":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/issues/12/assignees":
			var req struct {
				Assignees []string `json:"assignees"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode assignment request: %v", err)
			}
			if len(req.Assignees) != 1 || req.Assignees[0] != "alice" {
				t.Errorf("assignment request = %v, want additive alice", req.Assignees)
			}
			writeIssue("alice")
		default:
			http.Error(w, "unexpected route", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	auth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled: true, AppID: 111, InstallationID: 888, PrivateKeyPath: keyPath,
		APIBaseURL: srv.URL, Repositories: []string{"repo"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubAuthWiring: %v", err)
	}
	tracker := newMultiTrackerWithAuth(auth, config.GitLabConfig{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	dependencies, ok := tracker.(ports.GitHubDependencyTracker)
	if !ok {
		t.Fatalf("multi tracker %T does not expose dependency operations", tracker)
	}
	repo := domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/repo"}
	root, err := dependencies.GetDependencyIssue(context.Background(), repo, 100)
	if err != nil || !strings.Contains(root.Body, "ao-dag/v1") {
		t.Fatalf("GetDependencyIssue(root) = %+v, %v; want the manifest body", root, err)
	}
	observation, err := dependencies.ObserveDependencyIssue(context.Background(), repo, 12, "main")
	if err != nil {
		t.Fatalf("ObserveDependencyIssue: %v", err)
	}
	if len(observation.BlockedBy) != 0 {
		t.Fatalf("observation = %+v, want no tracker-reported prerequisites", observation.BlockedBy)
	}
	if err := dependencies.ValidateAssignee(context.Background(), repo, "alice"); err != nil {
		t.Fatalf("ValidateAssignee: %v", err)
	}
	updated, err := dependencies.AddAssignee(context.Background(), repo, 12, "alice")
	if err != nil || len(updated.Assignees) != 1 || updated.Assignees[0] != "alice" {
		t.Fatalf("AddAssignee = %+v, %v", updated, err)
	}

	denied.Store(1)
	if _, err := dependencies.ObserveDependencyIssue(context.Background(), repo, 12, "main"); err == nil {
		t.Fatal("dependency read unexpectedly succeeded after App permission denial")
	}
	if got := exchangeCalls.Load(); got != 1 {
		t.Fatalf("App token exchanges = %d, want one scoped token and no personal fallback", got)
	}
	if dependencyCalls.Load() < 6 {
		t.Fatalf("App-authenticated dependency calls = %d, want all read/write operations", dependencyCalls.Load())
	}
}

func TestGitHubApp_SCM403PreservesTokenAnd401Refreshes(t *testing.T) {
	keyPath := writeTempAppKey(t)
	var exchanges atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusForbidden)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
			n := exchanges.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      fmt.Sprintf("ghs_cache_test_token_%d", n),
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/org/repo/issues/1/comments":
			code := int(status.Load())
			w.WriteHeader(code)
			if code == http.StatusCreated {
				_, _ = w.Write([]byte(`{"node_id":"IC_1","body":"ok","html_url":"https://example.com/1","created_at":"2026-11-27T06:00:00Z","user":{"login":"ao[bot]","type":"Bot"}}`))
			} else {
				_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
			}
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/repo/pulls":
			code := int(status.Load())
			w.WriteHeader(code)
			if code == http.StatusOK {
				_, _ = w.Write([]byte(`[]`))
			} else {
				_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
			}
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/repo/pulls/1":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"number":1,"state":"open","draft":false,"merged":false,"html_url":"https://github.com/org/repo/pull/1","head":{"ref":"feat/x","sha":"abc"},"base":{"ref":"main"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			code := int(status.Load())
			w.WriteHeader(code)
			if code == http.StatusOK {
				_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewDecision":"APPROVED","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","isDraft":false,"state":"OPEN","commits":{"nodes":[]},"reviewThreads":{"nodes":[]}}}}}`))
			} else {
				_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	auth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled:        true,
		AppID:          111,
		InstallationID: 999,
		PrivateKeyPath: keyPath,
		APIBaseURL:     srv.URL,
		Repositories:   []string{"repo"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubAuthWiring: %v", err)
	}
	scmProv, err := newGitHubSCMProviderWithAuth(auth, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubSCMProviderWithAuth: %v", err)
	}

	req := ports.SCMCommentRequest{
		PR:   ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Owner: "org", Name: "repo"}, Number: 1},
		Body: "ok",
	}

	// Permission-only 403 across REST, ETag (ListPRsByRepo), and GraphQL (Observe)
	// must not evict the cached installation token.
	if _, err := scmProv.PostComment(context.Background(), req); err == nil {
		t.Fatal("expected error on REST 403")
	}
	if _, err := scmProv.ListPRsByRepo(context.Background(), ports.SCMRepo{Provider: "github", Owner: "org", Name: "repo"}, time.Time{}); err == nil {
		t.Fatal("expected error on ETag 403")
	}
	if _, err := scmProv.Observe(context.Background(), "https://github.com/org/repo/pull/1"); err == nil {
		t.Fatal("expected error on GraphQL 403")
	}
	if got := exchanges.Load(); got != 1 {
		t.Fatalf("exchanges after REST+ETag+GraphQL 403s = %d, want 1 (token must not be evicted on 403)", got)
	}

	// Confirmed 401 must evict the cached token so the next request re-mints.
	status.Store(http.StatusUnauthorized)
	if _, err := scmProv.PostComment(context.Background(), req); err == nil {
		t.Fatal("expected error on 401")
	}
	status.Store(http.StatusCreated)
	if _, err := scmProv.PostComment(context.Background(), req); err != nil {
		t.Fatalf("expected recovery after 401 refresh, got %v", err)
	}
	if got := exchanges.Load(); got != 2 {
		t.Fatalf("exchanges after 401 refresh = %d, want 2", got)
	}
}

type deliveredFeedback struct {
	sessionID domain.SessionID
	message   string
}

type appFeedbackMessenger struct {
	mu       sync.Mutex
	messages []deliveredFeedback
}

func (m *appFeedbackMessenger) Send(_ context.Context, sessionID domain.SessionID, msg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, deliveredFeedback{sessionID: sessionID, message: msg})
	return nil
}

func TestGitHubApp_ObserverRoutesHumanChangeRequestAndIgnoresOwnBotStatusComment(t *testing.T) {
	keyPath := writeTempAppKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/777/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "ghs_observer_e2e_token_1234",
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/wangyu0426/agent-orchestrator/pulls":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			if r.Header.Get("Authorization") != "Bearer ghs_observer_e2e_token_1234" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			prNode := `{
				"number": 8,
				"title": "Test PR",
				"url": "https://github.com/wangyu0426/agent-orchestrator/pull/8",
				"state": "OPEN",
				"isDraft": false,
				"mergeable": "MERGEABLE",
				"mergeStateStatus": "CLEAN",
				"reviewDecision": "CHANGES_REQUESTED",
				"baseRefName": "main",
				"headRefName": "feat/test",
				"headRefOid": "abc123",
				"author": {"__typename": "User", "login": "wangyu0426"},
				"comments": {
					"nodes": [{
						"id": "IC_bot_status",
						"body": "AO status update",
						"url": "https://github.com/wangyu0426/agent-orchestrator/pull/8#issuecomment-1",
						"createdAt": "2026-11-27T06:00:00Z",
						"author": {"__typename": "Bot", "login": "ao-daemon[bot]"}
					}]
				},
				"reviewSummaries": {
					"nodes": [{
						"id": "PRR_human",
						"state": "CHANGES_REQUESTED",
						"body": "Please fix this",
						"submittedAt": "2026-11-27T06:01:00Z",
						"commit": {"oid": "abc123"},
						"author": {"__typename": "User", "login": "reviewer-alice"}
					}]
				},
				"reviewThreads": {
					"nodes": [{
						"id": "T_human",
						"isResolved": false,
						"path": "main.go",
						"line": 10,
						"comments": {
							"nodes": [{
								"id": "C_human",
								"body": "Please fix this before merge",
								"url": "https://github.com/wangyu0426/agent-orchestrator/pull/8#discussion_r1",
								"createdAt": "2026-11-27T06:01:00Z",
								"author": {"__typename": "User", "login": "reviewer-alice"}
							}]
						}
					}]
				},
				"commits": {"nodes": [{"commit": {"oid": "abc123", "statusCheckRollup": null}}]}
			}`
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"data":{"pr0":{"pullRequest":%s},"repo":{"pullRequest":%s}}}`, prNode, prNode)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	now := time.Now().UTC()
	if err := store.UpsertProject(context.Background(), domain.ProjectRecord{
		ID:            "proj-1",
		Path:          t.TempDir(),
		RepoOriginURL: "https://github.com/wangyu0426/agent-orchestrator.git",
		RegisteredAt:  now,
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	rec, err := store.CreateSession(context.Background(), domain.SessionRecord{
		ProjectID:        "proj-1",
		Kind:             domain.KindWorker,
		Metadata:         domain.SessionMetadata{Branch: "feat/test"},
		Activity:         domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		AutoInjectReview: true,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := store.ClaimPR(context.Background(), domain.PullRequest{
		URL:       "https://github.com/wangyu0426/agent-orchestrator/pull/8",
		SessionID: rec.ID,
		Number:    8,
		Provider:  "github",
		Host:      "github.com",
		Repo:      "wangyu0426/agent-orchestrator",
		UpdatedAt: now,
	}, nil, nil, nil, nil, ports.ReviewWriteReplace, true); err != nil {
		t.Fatalf("ClaimPR: %v", err)
	}

	auth, err := newGitHubAuthWiring(config.GitHubAppConfig{
		Enabled:        true,
		AppID:          555,
		InstallationID: 777,
		PrivateKeyPath: keyPath,
		APIBaseURL:     srv.URL,
		Repositories:   []string{"agent-orchestrator"},
		OperatorLogin:  "wangyu0426",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubAuthWiring: %v", err)
	}
	scmProv, err := newGitHubSCMProviderWithAuth(auth, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newGitHubSCMProviderWithAuth: %v", err)
	}

	messenger := &appFeedbackMessenger{}
	lcm := lifecycle.New(store, messenger)
	multi := scmmulti.New(scmmulti.NamedProvider{Key: "github", Provider: scmProv})
	obs := scmobserve.New(multi, store, lcm, scmobserve.Config{
		Logger:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		ScopedIdentityResolver: auth.attributionResolver(multi),
	})

	if err := obs.Poll(context.Background()); err != nil {
		t.Fatalf("obs.Poll: %v", err)
	}

	prURL := "https://github.com/wangyu0426/agent-orchestrator/pull/8"
	reviews, err := store.ListPRReviews(context.Background(), prURL)
	if err != nil {
		t.Fatalf("ListPRReviews: %v", err)
	}
	if len(reviews) != 1 || reviews[0].Author != "reviewer-alice" || reviews[0].State != domain.ReviewChangesRequest || reviews[0].IsBot {
		t.Fatalf("persisted reviews = %+v, want 1 human CHANGES_REQUESTED review", reviews)
	}

	comments, err := store.ListPRComments(context.Background(), prURL)
	if err != nil {
		t.Fatalf("ListPRComments: %v", err)
	}
	if len(comments) != 1 || comments[0].Author != "reviewer-alice" || comments[0].IsBot {
		t.Fatalf("persisted comments = %+v, want only the 1 human review comment (own bot status comment must not be persisted as review feedback)", comments)
	}

	messenger.mu.Lock()
	msgs := append([]deliveredFeedback(nil), messenger.messages...)
	messenger.mu.Unlock()
	if len(msgs) == 0 {
		t.Fatal("expected at least one human change-request feedback message to be delivered to session messenger, got 0")
	}
	var sawHumanFeedback bool
	for _, m := range msgs {
		if m.sessionID != rec.ID {
			t.Fatalf("delivered feedback to session %q, want %q", m.sessionID, rec.ID)
		}
		if strings.Contains(m.message, "AO status update") {
			t.Fatalf("own bot status comment must not be routed as feedback: %q", m.message)
		}
		if strings.Contains(m.message, "Please fix this before merge") || strings.Contains(m.message, "reviewer-alice") {
			sawHumanFeedback = true
		}
	}
	if !sawHumanFeedback {
		t.Fatalf("expected delivered feedback to contain human change-request content, got %+v", msgs)
	}
}
