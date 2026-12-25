package sessionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

type stubBrokerMinter struct{}

func (stubBrokerMinter) MintScopedToken(_ context.Context, req githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error) {
	return githubapp.ScopedToken{
		Token:        "ghs_session_mgr_token_1234567890",
		ExpiresAt:    time.Now().Add(1 * time.Hour),
		Repositories: req.Repositories,
		FullNames:    []string{"wangyu0426/agent-orchestrator"},
		Permissions:  req.Permissions,
	}, nil
}

func (stubBrokerMinter) InvalidateScopedToken(_ githubapp.ScopedTokenRequest) {}

func TestManager_GitHubBrokerLifecycleWiring(t *testing.T) {
	broker, err := githubbroker.New(githubbroker.Config{
		Provider:     stubBrokerMinter{},
		AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}

	store := newFakeStore()
	store.projects["proj-1"] = domain.ProjectRecord{
		ID:            "proj-1",
		RepoOriginURL: "https://github.com/wangyu0426/agent-orchestrator.git",
	}
	store.sessions["sess-broker-1"] = domain.SessionRecord{ID: "sess-broker-1", ProjectID: "proj-1", Metadata: domain.SessionMetadata{
		Branch: "ao/sess-broker-1", DiffBaseRef: "refs/remotes/origin/main",
	}}
	store.worktrees["sess-broker-1"] = []domain.SessionWorktreeRecord{{
		SessionID: "sess-broker-1", RepoName: domain.RootWorkspaceRepoName,
		Branch: "ao/sess-broker-1", BaseRef: "refs/remotes/origin/main",
	}}
	dataDir := t.TempDir()
	mgr := &Manager{
		store:        store,
		dataDir:      dataDir,
		githubBroker: broker,
		executable:   func() (string, error) { return "/usr/local/bin/ao", nil },
	}

	env, _, err := mgr.launchRuntimeEnvForHarness(
		context.Background(),
		"sess-broker-1",
		"proj-1",
		"",
		map[string]string{"GH_TOKEN": "ghp_personal_should_be_scrubbed"},
		domain.AgentHarness("codex"),
	)
	if err != nil {
		t.Fatalf("launchRuntimeEnvForHarness: %v", err)
	}

	tok := env[githubbroker.EnvBrokerToken]
	if tok == "" {
		t.Fatalf("expected %s in worker env", githubbroker.EnvBrokerToken)
	}
	if env["GH_TOKEN"] != "" {
		t.Fatalf("expected GH_TOKEN to be scrubbed, got %q", env["GH_TOKEN"])
	}
	if !strings.Contains(env["GIT_CONFIG_VALUE_1"], "github-broker git-credential") {
		t.Fatalf("expected git credential helper in env, got %q", env["GIT_CONFIG_VALUE_1"])
	}
	shimDir := filepath.Join(dataDir, "runtime", "github-broker-bin", "sess-broker-1")
	if _, err := os.Stat(shimDir); err != nil {
		t.Fatalf("expected gh shim dir %s to exist: %v", shimDir, err)
	}

	// Broker should authorize this session for its registered repo and reject others.
	resp, err := broker.IssueToken(context.Background(), githubbroker.IssueRequest{
		SessionID:   "sess-broker-1",
		BrokerToken: tok,
		Repository:  "wangyu0426/agent-orchestrator",
	})
	if err != nil || resp.Token != "ghs_session_mgr_token_1234567890" {
		t.Fatalf("IssueToken failed: resp=%+v err=%v", resp, err)
	}
	if _, err := broker.IssueToken(context.Background(), githubbroker.IssueRequest{
		SessionID:   "sess-broker-1",
		BrokerToken: tok,
		Repository:  "other/repo",
	}); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for other repo, got %v", err)
	}

	// Teardown revokes the session credential and removes shim/config dirs.
	mgr.revokeGitHubBrokerSession("sess-broker-1")
	if _, err := broker.IssueToken(context.Background(), githubbroker.IssueRequest{
		SessionID:   "sess-broker-1",
		BrokerToken: tok,
		Repository:  "wangyu0426/agent-orchestrator",
	}); !errors.Is(err, githubbroker.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after revoke, got %v", err)
	}
	if _, err := os.Stat(shimDir); !os.IsNotExist(err) {
		t.Fatalf("expected gh shim dir to be removed on teardown, err=%v", err)
	}

	// Non-GitHub (GitLab / local-only) projects skip broker registration without error
	// but still sanitize GitHub credentials so unauthorized GitHub access fails closed.
	store.projects["proj-gitlab"] = domain.ProjectRecord{
		ID:            "proj-gitlab",
		RepoOriginURL: "https://gitlab.com/group/project.git",
	}
	glEnv, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-gitlab", "proj-gitlab", "", map[string]string{"GH_TOKEN": "ghp_personal_leak"}, domain.AgentHarness("codex"))
	if err != nil {
		t.Fatalf("expected non-GitHub project to launch without broker grant, got %v", err)
	}
	if glEnv[githubbroker.EnvBrokerToken] != "" {
		t.Fatalf("expected no broker token for non-GitHub project, got %q", glEnv[githubbroker.EnvBrokerToken])
	}
	if glEnv["GH_TOKEN"] != "" {
		t.Fatalf("expected GH_TOKEN to be scrubbed for non-GitHub project in broker mode, got %q", glEnv["GH_TOKEN"])
	}
	if glEnv["GIT_CONFIG_KEY_0"] != "credential.https://github.com.helper" || glEnv["GIT_CONFIG_VALUE_0"] != "" {
		t.Fatalf("expected GitHub-scoped credential helper override for non-GitHub project, got %q=%q", glEnv["GIT_CONFIG_KEY_0"], glEnv["GIT_CONFIG_VALUE_0"])
	}
	if glEnv["GIT_CONFIG_NOSYSTEM"] != "" {
		t.Fatalf("expected non-GitHub project not to disable global/system git config, got %q", glEnv["GIT_CONFIG_NOSYSTEM"])
	}

	// GitHub SSH URL with explicit port is recognized and brokered.
	store.projects["proj-ssh-port"] = domain.ProjectRecord{
		ID:            "proj-ssh-port",
		RepoOriginURL: "ssh://git@github.com:22/wangyu0426/agent-orchestrator.git",
	}
	sshEnv, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-ssh-port", "proj-ssh-port", "", nil, domain.AgentHarness("codex"))
	if err != nil {
		t.Fatalf("expected ssh://git@github.com:22 origin to be brokered, got %v", err)
	}
	if sshEnv[githubbroker.EnvBrokerToken] == "" {
		t.Fatalf("expected broker token for ssh://git@github.com:22 origin")
	}

	// Malformed GitHub origin fails closed instead of falling back to legacy credentials.
	store.projects["proj-bad-gh"] = domain.ProjectRecord{
		ID:            "proj-bad-gh",
		RepoOriginURL: "https://github.com/only-one-segment",
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-bad-gh", "proj-bad-gh", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for malformed GitHub origin, got %v", err)
	}

	// GitHub HTTPS origin with embedded userinfo fails closed.
	store.projects["proj-userinfo-gh"] = domain.ProjectRecord{
		ID:            "proj-userinfo-gh",
		RepoOriginURL: "https://x-access-token:ghp_secret123@github.com/wangyu0426/agent-orchestrator.git",
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-userinfo-gh", "proj-userinfo-gh", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for GitHub origin with embedded credentials, got %v", err)
	}

	// Workspace project with empty parent origin binds child GitHub repos.
	store.projects["proj-ws"] = domain.ProjectRecord{
		ID:   "proj-ws",
		Kind: domain.ProjectKindWorkspace,
	}
	store.workspaceRepo["proj-ws"] = []domain.WorkspaceRepoRecord{
		{ProjectID: "proj-ws", Name: "agent-orchestrator", RepoOriginURL: "https://github.com/wangyu0426/agent-orchestrator.git"},
	}
	wsEnv, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-ws", "proj-ws", "", nil, domain.AgentHarness("codex"))
	if err != nil {
		t.Fatalf("expected workspace project with allowlisted child GitHub repo to succeed, got %v", err)
	}
	if wsEnv[githubbroker.EnvBrokerToken] == "" {
		t.Fatalf("expected broker token for workspace project with child GitHub repo")
	}

	// Workspace project with an unlisted child GitHub repo fails closed.
	store.projects["proj-ws-unlisted"] = domain.ProjectRecord{
		ID:   "proj-ws-unlisted",
		Kind: domain.ProjectKindWorkspace,
	}
	store.workspaceRepo["proj-ws-unlisted"] = []domain.WorkspaceRepoRecord{
		{ProjectID: "proj-ws-unlisted", Name: "secret", RepoOriginURL: "https://github.com/other-org/secret.git"},
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-ws-unlisted", "proj-ws-unlisted", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for workspace project with unlisted child GitHub repo, got %v", err)
	}

	// GitHub SSH URL with unsupported non-22 port fails closed.
	store.projects["proj-ssh-2222"] = domain.ProjectRecord{
		ID:            "proj-ssh-2222",
		RepoOriginURL: "ssh://git@github.com:2222/wangyu0426/agent-orchestrator.git",
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-ssh-2222", "proj-ssh-2222", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for unsupported SSH port 2222, got %v", err)
	}

	// Noncanonical uppercase SSH host fails closed so Git's literal insteadOf cannot be bypassed.
	store.projects["proj-ssh-upper"] = domain.ProjectRecord{
		ID:            "proj-ssh-upper",
		RepoOriginURL: "git@GITHUB.COM:wangyu0426/agent-orchestrator.git",
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-ssh-upper", "proj-ssh-upper", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for noncanonical uppercase SSH host, got %v", err)
	}

	// Plaintext http:// GitHub origin fails closed.
	store.projects["proj-http-gh"] = domain.ProjectRecord{
		ID:            "proj-http-gh",
		RepoOriginURL: "http://github.com/wangyu0426/agent-orchestrator.git",
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-http-gh", "proj-http-gh", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for plaintext http GitHub origin, got %v", err)
	}

	// HTTPS GitHub origin with explicit port fails closed.
	store.projects["proj-https-port"] = domain.ProjectRecord{
		ID:            "proj-https-port",
		RepoOriginURL: "https://github.com:443/wangyu0426/agent-orchestrator.git",
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-https-port", "proj-https-port", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for https GitHub origin with explicit port, got %v", err)
	}

	// GitHub project outside allowlist still fails closed.
	store.projects["proj-unlisted"] = domain.ProjectRecord{
		ID:            "proj-unlisted",
		RepoOriginURL: "https://github.com/other-org/secret-repo.git",
	}
	if _, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-unlisted", "proj-unlisted", "", nil, domain.AgentHarness("codex")); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("expected ErrForbiddenRepo for unlisted GitHub repo, got %v", err)
	}
}

func TestManager_GitHubBrokerRebindsCodexAGYResumeAndFailoverLaunches(t *testing.T) {
	grantsPath := filepath.Join(t.TempDir(), "grants.json")
	broker, err := githubbroker.New(githubbroker.Config{
		Provider:     stubBrokerMinter{},
		AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
		GrantsPath:   grantsPath,
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	store := newFakeStore()
	store.projects["proj-1"] = domain.ProjectRecord{
		ID: "proj-1", RepoOriginURL: "https://github.com/wangyu0426/agent-orchestrator.git",
	}
	store.sessions["sess-replace"] = domain.SessionRecord{ID: "sess-replace", ProjectID: "proj-1", Metadata: domain.SessionMetadata{
		Branch: "ao/original", DiffBaseRef: "refs/remotes/origin/main",
	}}
	store.worktrees["sess-replace"] = []domain.SessionWorktreeRecord{{
		SessionID: "sess-replace", RepoName: domain.RootWorkspaceRepoName,
		Branch: "ao/original", BaseRef: "refs/remotes/origin/main",
	}}
	mgr := &Manager{
		store: store, dataDir: t.TempDir(), githubBroker: broker,
		executable: func() (string, error) { return "/usr/local/bin/ao", nil },
	}

	var previousToken string
	for _, harness := range []domain.AgentHarness{"codex", "agy", "codex"} {
		env, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), "sess-replace", "proj-1", "", map[string]string{}, harness)
		if err != nil {
			t.Fatalf("launch %s: %v", harness, err)
		}
		currentToken := env[githubbroker.EnvBrokerToken]
		if currentToken == "" || currentToken == previousToken {
			t.Fatalf("launch %s broker token = %q, previous=%q", harness, currentToken, previousToken)
		}
		if previousToken != "" {
			if _, err := broker.IssueToken(context.Background(), githubbroker.IssueRequest{
				SessionID: "sess-replace", BrokerToken: previousToken, Repository: "wangyu0426/agent-orchestrator",
			}); !errors.Is(err, githubbroker.ErrUnauthorized) {
				t.Fatalf("prior token after %s replacement error = %v, want ErrUnauthorized", harness, err)
			}
		}
		if _, err := broker.IssueToken(context.Background(), githubbroker.IssueRequest{
			SessionID: "sess-replace", BrokerToken: currentToken, Repository: "wangyu0426/agent-orchestrator",
		}); err != nil {
			t.Fatalf("current token after %s launch: %v", harness, err)
		}
		previousToken = currentToken
	}
	var persisted []struct {
		Branches map[string]githubbroker.RepositoryBranch `json:"branches"`
	}
	data, err := os.ReadFile(grantsPath)
	if err != nil {
		t.Fatalf("read persisted grants: %v", err)
	}
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("decode persisted grants: %v", err)
	}
	if len(persisted) != 1 || persisted[0].Branches["wangyu0426/agent-orchestrator"] != (githubbroker.RepositoryBranch{Head: "ao/original", Base: "main"}) {
		t.Fatalf("persisted branch binding = %+v", persisted)
	}
}

func TestLaunchRuntimeEnvCodexAndAGYScrubAlternateGitHubTokensAndIsolateGH(t *testing.T) {
	broker, err := githubbroker.New(githubbroker.Config{
		Provider:     stubBrokerMinter{},
		AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	store := newFakeStore()
	store.projects["proj-1"] = domain.ProjectRecord{
		ID:            "proj-1",
		RepoOriginURL: "https://github.com/wangyu0426/agent-orchestrator.git",
	}
	dataDir := t.TempDir()
	mgr := &Manager{
		store: store, dataDir: dataDir, githubBroker: broker,
		executable: func() (string, error) { return "/usr/local/bin/ao", nil },
	}

	projectEnv := map[string]string{
		"GH_TOKEN":                     "ghp_personal",
		"GITHUB_TOKEN":                 "ghp_personal_2",
		"AO_GITHUB_TOKEN":              "ghp_ao",
		"GITHUB_PERSONAL_ACCESS_TOKEN": "ghp_mcp",
		"GITHUB_PAT":                   "ghp_pat",
		"GH_ENTERPRISE_TOKEN":          "ghp_ghe",
		"GITHUB_ENTERPRISE_TOKEN":      "ghp_ghe_2",
		"UNRELATED_MCP_TOKEN":          "keep-me",
	}

	for _, harness := range []domain.AgentHarness{"codex", "agy"} {
		sessID := domain.SessionID("sess-" + string(harness))
		env, _, err := mgr.launchRuntimeEnvForHarness(context.Background(), sessID, "proj-1", "", projectEnv, harness)
		if err != nil {
			t.Fatalf("launchRuntimeEnvForHarness(%s): %v", harness, err)
		}
		for _, key := range []string{
			"GH_TOKEN", "GITHUB_TOKEN", "AO_GITHUB_TOKEN",
			"GITHUB_PERSONAL_ACCESS_TOKEN", "GITHUB_PAT",
			"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
		} {
			if env[key] != "" {
				t.Fatalf("%s: expected %s to be scrubbed, got %q", harness, key, env[key])
			}
		}
		if env["UNRELATED_MCP_TOKEN"] != "keep-me" {
			t.Fatalf("%s: expected unrelated MCP env to be preserved, got %q", harness, env["UNRELATED_MCP_TOKEN"])
		}
		wantShimDir := filepath.Join(dataDir, "runtime", "github-broker-bin", string(sessID))
		if !strings.HasPrefix(env["PATH"], wantShimDir+string(os.PathListSeparator)) && env["PATH"] != wantShimDir {
			t.Fatalf("%s: expected PATH to start with %q, got %q", harness, wantShimDir, env["PATH"])
		}
		wantGHConfigDir := filepath.Join(dataDir, "runtime", "github-broker-gh", string(sessID))
		if env["GH_CONFIG_DIR"] != wantGHConfigDir {
			t.Fatalf("%s: expected GH_CONFIG_DIR=%q, got %q", harness, wantGHConfigDir, env["GH_CONFIG_DIR"])
		}
	}
}

// persistentHostBrokerLauncher mirrors persistenthost.Connect semantics for
// AGY (ACP) and Codex (codexappserver): live reconnect adopts the existing host
// without calling PrepareControllerEnv; cold launch invokes PrepareControllerEnv
// to rotate launch-only credentials for the new process.
type persistentHostBrokerLauncher struct {
	recordingLauncher
	liveReconnect bool
	startErr      error
	prepareCalls  int
	lastStart     ChatStart
	lastLaunchEnv map[string]string
}

func (l *persistentHostBrokerLauncher) StartChat(ctx context.Context, cfg ChatStart) (ChatStarted, error) {
	l.lastStart = cfg
	l.lastLaunchEnv = nil
	if l.startErr != nil {
		return ChatStarted{}, l.startErr
	}
	if !l.liveReconnect && cfg.PrepareControllerEnv != nil {
		l.prepareCalls++
		env, err := cfg.PrepareControllerEnv(ctx, cfg.ExpectedControllerOwner)
		if err != nil {
			return ChatStarted{}, err
		}
		l.lastLaunchEnv = env
	}
	started := ChatStarted{
		LiveReconnect:          l.liveReconnect,
		ProviderConversationID: cfg.ProviderConversationID,
		ControllerGeneration:   cfg.ControllerGeneration,
	}
	if started.ProviderConversationID == "" {
		started.ProviderConversationID = "conv-1"
	}
	if started.ControllerGeneration == "" {
		started.ControllerGeneration = "gen-1"
	}
	if cfg.ControllerReady != nil {
		if _, err := cfg.ControllerReady(started); err != nil {
			return ChatStarted{}, err
		}
	}
	return started, nil
}
func (l *persistentHostBrokerLauncher) HasLiveChatController(domain.SessionID) bool { return false }

func readPersistedBrokerVerifier(t *testing.T, grantsPath string, sessionID domain.SessionID) string {
	t.Helper()
	data, err := os.ReadFile(grantsPath)
	if err != nil {
		t.Fatalf("read grants file %s: %v", grantsPath, err)
	}
	var records []struct {
		SessionID domain.SessionID `json:"session_id"`
		Verifier  string           `json:"verifier"`
	}
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatalf("decode grants file: %v", err)
	}
	for _, rec := range records {
		if rec.SessionID == sessionID {
			return rec.Verifier
		}
	}
	t.Fatalf("no persisted grant found for session %s", sessionID)
	return ""
}

func newBrokerChatTestManager(store *fakeStore, chat ChatLauncher, dataDir string, broker *githubbroker.Broker) *Manager {
	m := New(Deps{
		Runtime:      &fakeRuntime{},
		Agents:       fakeAgents{},
		Workspace:    &fakeWorkspace{},
		Store:        store,
		Messenger:    &fakeMessenger{},
		Chat:         chat,
		Lifecycle:    &fakeLCM{store: store},
		DataDir:      dataDir,
		LookPath:     func(string) (string, error) { return "/bin/true", nil },
		GitHubBroker: broker,
	})
	m.executable = func() (string, error) { return "/usr/local/bin/ao", nil }
	return m
}

func TestResumeChatController_LiveReconnectPreservesGitHubBrokerGrantAcrossDaemonRestarts(t *testing.T) {
	for _, harness := range []domain.AgentHarness{domain.HarnessAgy, domain.HarnessCodex} {
		t.Run(string(harness), func(t *testing.T) {
			ctx := context.Background()
			dataDir := t.TempDir()
			grantsPath := filepath.Join(dataDir, "github-broker-grants.json")
			wsPath := filepath.Join(dataDir, "worktree")
			if err := os.MkdirAll(wsPath, 0o700); err != nil {
				t.Fatalf("mkdir worktree: %v", err)
			}

			newBroker := func() *githubbroker.Broker {
				t.Helper()
				b, err := githubbroker.New(githubbroker.Config{
					Provider:     stubBrokerMinter{},
					AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
					GrantsPath:   grantsPath,
				})
				if err != nil {
					t.Fatalf("githubbroker.New: %v", err)
				}
				return b
			}

			sessID := domain.SessionID("sess-restart-" + string(harness))
			projectID := domain.ProjectID("proj-1")
			project := domain.ProjectRecord{
				ID:            string(projectID),
				RepoOriginURL: "https://github.com/wangyu0426/agent-orchestrator.git",
				Config: domain.ProjectConfig{
					Env: map[string]string{"GH_TOKEN": "ghp_personal_must_be_scrubbed"},
				},
			}
			rec := domain.SessionRecord{
				ID:             sessID,
				ProjectID:      projectID,
				Kind:           domain.KindWorker,
				Mode:           domain.SessionModeChat,
				Harness:        harness,
				ProvisionState: domain.SessionProvisionReady,
				Metadata: domain.SessionMetadata{
					WorkspacePath:          wsPath,
					Branch:                 "ao/restart-test",
					DiffBaseRef:            "refs/remotes/origin/main",
					ProviderConversationID: "conv-restart-1",
					ControllerGeneration:   "gen-initial",
				},
			}

			store := newFakeStore()
			store.projects[project.ID] = project
			store.sessions[sessID] = rec
			store.worktrees[sessID] = []domain.SessionWorktreeRecord{{
				SessionID: sessID,
				RepoName:  domain.RootWorkspaceRepoName,
				Branch:    "ao/restart-test",
				BaseRef:   "refs/remotes/origin/main",
			}}

			// 1. Initial cold launch issues a broker token via PrepareControllerEnv.
			broker1 := newBroker()
			launcher1 := &persistentHostBrokerLauncher{liveReconnect: false}
			mgr1 := newBrokerChatTestManager(store, launcher1, dataDir, broker1)

			ws := ports.WorkspaceInfo{Path: wsPath, Branch: "ao/restart-test"}
			if _, err := mgr1.resumeChatController(ctx, "initial launch", rec, project, ws, false, false, "gen-initial", domain.SessionInterfaceTransitionHistoryStrict); err != nil {
				t.Fatalf("initial cold launch: %v", err)
			}
			if launcher1.prepareCalls != 1 {
				t.Fatalf("expected 1 PrepareControllerEnv call on cold launch, got %d", launcher1.prepareCalls)
			}
			if launcher1.lastStart.Env[githubbroker.EnvBrokerToken] != "" {
				t.Fatalf("base ChatStart.Env must not eagerly contain broker token")
			}
			origToken := launcher1.lastLaunchEnv[githubbroker.EnvBrokerToken]
			if origToken == "" {
				t.Fatalf("expected cold launch env to contain %s", githubbroker.EnvBrokerToken)
			}
			if launcher1.lastLaunchEnv["GH_TOKEN"] != "" {
				t.Fatalf("expected GH_TOKEN scrubbed in cold launch env, got %q", launcher1.lastLaunchEnv["GH_TOKEN"])
			}
			origVerifier := readPersistedBrokerVerifier(t, grantsPath, sessID)

			// Register a foreign session to verify cross-session isolation across restarts.
			foreignToken, err := broker1.RegisterSession("sess-foreign", projectID, []string{"wangyu0426/agent-orchestrator"})
			if err != nil {
				t.Fatalf("RegisterSession foreign: %v", err)
			}

			// 2. Repeated daemon restarts with live persistent host reconnect (both
			// startup health reconnectOnly=true and ordinary resume reconnectOnly=false)
			// must NEVER rotate the verifier or invalidate the surviving worker's token.
			for restartIdx, reconnectOnly := range []bool{true, false, true} {
				restartedBroker := newBroker()
				reconnectLauncher := &persistentHostBrokerLauncher{liveReconnect: true}
				restartedMgr := newBrokerChatTestManager(store, reconnectLauncher, dataDir, restartedBroker)

				if _, err := restartedMgr.resumeChatController(ctx, "daemon restart reconnect", rec, project, ws, false, reconnectOnly, "", domain.SessionInterfaceTransitionHistoryStrict); err != nil {
					t.Fatalf("restart %d (reconnectOnly=%v): %v", restartIdx+1, reconnectOnly, err)
				}
				if reconnectLauncher.prepareCalls != 0 {
					t.Fatalf("restart %d: live reconnect must not invoke PrepareControllerEnv, got %d", restartIdx+1, reconnectLauncher.prepareCalls)
				}
				if reconnectLauncher.lastStart.Env[githubbroker.EnvBrokerToken] != "" {
					t.Fatalf("restart %d: base env must not contain broker token", restartIdx+1)
				}
				if gotVerifier := readPersistedBrokerVerifier(t, grantsPath, sessID); gotVerifier != origVerifier {
					t.Fatalf("restart %d: persisted verifier rotated during live reconnect", restartIdx+1)
				}
				resp, err := restartedBroker.IssueToken(ctx, githubbroker.IssueRequest{
					SessionID:   sessID,
					BrokerToken: origToken,
					Repository:  "wangyu0426/agent-orchestrator",
				})
				if err != nil || resp.Token != "ghs_session_mgr_token_1234567890" {
					t.Fatalf("restart %d: surviving worker token rejected after reconnect: resp=%+v err=%v", restartIdx+1, resp, err)
				}
				if _, err := restartedBroker.IssueToken(ctx, githubbroker.IssueRequest{
					SessionID:   sessID,
					BrokerToken: foreignToken,
					Repository:  "wangyu0426/agent-orchestrator",
				}); !errors.Is(err, githubbroker.ErrUnauthorized) {
					t.Fatalf("restart %d: foreign token must remain rejected, got %v", restartIdx+1, err)
				}
				if _, err := restartedBroker.IssueToken(ctx, githubbroker.IssueRequest{
					SessionID:   sessID,
					BrokerToken: origToken,
					Repository:  "other/repo",
				}); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
					t.Fatalf("restart %d: out-of-scope repo must remain rejected, got %v", restartIdx+1, err)
				}
			}

			// 3. Inconclusive/failed reconnect must NOT invalidate the surviving host's grant.
			brokerAfterInconclusive := newBroker()
			inconclusiveLauncher := &persistentHostBrokerLauncher{
				startErr: ports.ErrChatRecoveryInconclusive,
			}
			inconclusiveMgr := newBrokerChatTestManager(store, inconclusiveLauncher, dataDir, brokerAfterInconclusive)
			if _, err := inconclusiveMgr.resumeChatController(ctx, "inconclusive reconnect", rec, project, ws, false, false, "", domain.SessionInterfaceTransitionHistoryStrict); err == nil {
				t.Fatalf("expected inconclusive reconnect to return error")
			}
			if gotVerifier := readPersistedBrokerVerifier(t, grantsPath, sessID); gotVerifier != origVerifier {
				t.Fatalf("inconclusive reconnect rotated persisted verifier")
			}
			if _, err := brokerAfterInconclusive.IssueToken(ctx, githubbroker.IssueRequest{
				SessionID:   sessID,
				BrokerToken: origToken,
				Repository:  "wangyu0426/agent-orchestrator",
			}); err != nil {
				t.Fatalf("surviving worker token rejected after inconclusive reconnect: %v", err)
			}

			// 4. Stale controller-ownership CAS failure inside prepareChatControllerEnv
			// must fail BEFORE rotating the surviving host's broker grant.
			inconclusiveMgr.browserCapabilities = fixedBrowserCapability("cap-stale-cas")
			staleOwner := domain.SessionControllerOwner{
				Harness:                harness,
				ProviderConversationID: "conv-stale",
				ControllerGeneration:   "gen-stale",
			}
			if _, _, err := inconclusiveMgr.prepareChatControllerEnv(ctx, rec, project.Config.Env, staleOwner); err == nil {
				t.Fatalf("expected prepareChatControllerEnv with stale owner to fail")
			}
			if gotVerifier := readPersistedBrokerVerifier(t, grantsPath, sessID); gotVerifier != origVerifier {
				t.Fatalf("stale controller CAS failure rotated persisted verifier")
			}
			if _, err := brokerAfterInconclusive.IssueToken(ctx, githubbroker.IssueRequest{
				SessionID:   sessID,
				BrokerToken: origToken,
				Repository:  "wangyu0426/agent-orchestrator",
			}); err != nil {
				t.Fatalf("surviving worker token rejected after stale CAS failure: %v", err)
			}

			// 5. Cold resume / failover launches a fresh host, injects a fresh token,
			// and revokes the old capability immediately.
			coldBroker := newBroker()
			coldLauncher := &persistentHostBrokerLauncher{liveReconnect: false}
			rec = store.sessions[rec.ID] // the reconnects above rotated its generation
			coldMgr := newBrokerChatTestManager(store, coldLauncher, dataDir, coldBroker)
			if _, err := coldMgr.resumeChatController(ctx, "cold resume", rec, project, ws, false, false, "gen-cold-2", domain.SessionInterfaceTransitionHistoryStrict); err != nil {
				t.Fatalf("cold resume: %v", err)
			}
			if coldLauncher.prepareCalls != 1 {
				t.Fatalf("expected 1 PrepareControllerEnv call on cold resume, got %d", coldLauncher.prepareCalls)
			}
			newToken := coldLauncher.lastLaunchEnv[githubbroker.EnvBrokerToken]
			if newToken == "" || newToken == origToken {
				t.Fatalf("cold resume must issue a fresh broker token; got %q", newToken)
			}
			if coldLauncher.lastLaunchEnv["GH_TOKEN"] != "" {
				t.Fatalf("cold resume must scrub GH_TOKEN; got %q", coldLauncher.lastLaunchEnv["GH_TOKEN"])
			}
			if _, err := coldBroker.IssueToken(ctx, githubbroker.IssueRequest{
				SessionID:   sessID,
				BrokerToken: newToken,
				Repository:  "wangyu0426/agent-orchestrator",
			}); err != nil {
				t.Fatalf("fresh cold-resume token rejected: %v", err)
			}
			var authErr *githubbroker.AuthRejectionError
			if _, err := coldBroker.IssueToken(ctx, githubbroker.IssueRequest{
				SessionID:   sessID,
				BrokerToken: origToken,
				Repository:  "wangyu0426/agent-orchestrator",
			}); !errors.Is(err, githubbroker.ErrUnauthorized) || !errors.As(err, &authErr) || authErr.Reason != githubbroker.AuthRejectReasonVerifierMismatch {
				t.Fatalf("old token after cold replacement must fail with verifier_mismatch, got %v", err)
			}
		})
	}
}

func TestTerminalResumesNatively_DoesNotRotateGitHubBrokerGrant(t *testing.T) {
	ctx := context.Background()
	broker, err := githubbroker.New(githubbroker.Config{
		Provider:     stubBrokerMinter{},
		AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	store := newFakeStore()
	projectID := domain.ProjectID("proj-1")
	project := domain.ProjectRecord{
		ID:            string(projectID),
		RepoOriginURL: "https://github.com/wangyu0426/agent-orchestrator.git",
	}
	rec := domain.SessionRecord{
		ID:        "sess-term-probe",
		ProjectID: projectID,
		Harness:   domain.HarnessCodex,
		Mode:      domain.SessionModeTUI,
		Metadata: domain.SessionMetadata{
			WorkspacePath:  t.TempDir(),
			AgentSessionID: "native-1",
		},
	}
	store.projects[project.ID] = project
	store.sessions[rec.ID] = rec

	origToken, err := broker.RegisterSession(rec.ID, projectID, []string{"wangyu0426/agent-orchestrator"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	mgr := newBrokerChatTestManager(store, nil, t.TempDir(), broker)

	_ = mgr.terminalResumesNatively(ctx, rec)

	if _, err := broker.IssueToken(ctx, githubbroker.IssueRequest{
		SessionID:   rec.ID,
		BrokerToken: origToken,
		Repository:  "wangyu0426/agent-orchestrator",
	}); err != nil {
		t.Fatalf("terminalResumesNatively probe rotated live broker grant: %v", err)
	}
}
