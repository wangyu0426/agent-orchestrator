package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type githubBrokerPermissionCapture struct {
	permissions map[string]string
}

func (m *githubBrokerPermissionCapture) MintScopedToken(_ context.Context, req githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error) {
	m.permissions = make(map[string]string, len(req.Permissions))
	for permission, access := range req.Permissions {
		m.permissions[permission] = access
	}
	return githubapp.ScopedToken{
		Token:        "ghs_orchestrator_baseline_token",
		ExpiresAt:    time.Now().Add(time.Hour),
		Repositories: req.Repositories,
		FullNames:    []string{"org/repo"},
		Permissions:  req.Permissions,
	}, nil
}

func (*githubBrokerPermissionCapture) InvalidateScopedToken(githubapp.ScopedTokenRequest) {}

func TestGitHubBrokerSessionBranchesUsesDurableWorktreeAndMetadata(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "ao.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: "project-1", RepoOriginURL: "https://github.com/org/repo.git", RegisteredAt: now,
		Config: domain.ProjectConfig{DefaultBranch: "refs/remotes/origin/main"},
	}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	withWorktree, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "project-1", Kind: domain.KindWorker,
		Metadata: domain.SessionMetadata{Branch: "ao/from-metadata", DiffBaseRef: "origin/main"},
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
	})
	if err != nil {
		t.Fatalf("CreateSession with worktree: %v", err)
	}
	if err := store.UpsertSessionWorktree(ctx, domain.SessionWorktreeRecord{
		SessionID: withWorktree.ID, RepoName: domain.RootWorkspaceRepoName,
		Branch: "ao/from-worktree", BaseRef: "refs/remotes/origin/release",
	}); err != nil {
		t.Fatalf("UpsertSessionWorktree: %v", err)
	}
	metadataOnly, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "project-1", Kind: domain.KindWorker,
		Metadata: domain.SessionMetadata{Branch: "ao/metadata-only", DiffBaseRef: "origin/staging"},
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
	})
	if err != nil {
		t.Fatalf("CreateSession metadata only: %v", err)
	}

	got, err := githubBrokerSessionBranches(ctx, store, "github.com", withWorktree.ID)
	if err != nil {
		t.Fatalf("githubBrokerSessionBranches with worktree: %v", err)
	}
	if want := (githubbroker.RepositoryBranch{Head: "ao/from-worktree", Base: "release"}); got["org/repo"] != want {
		t.Fatalf("durable worktree branch binding = %+v, want %+v", got, want)
	}
	got, err = githubBrokerSessionBranches(ctx, store, "github.com", metadataOnly.ID)
	if err != nil {
		t.Fatalf("githubBrokerSessionBranches metadata fallback: %v", err)
	}
	if want := (githubbroker.RepositoryBranch{Head: "ao/metadata-only", Base: "staging"}); got["org/repo"] != want {
		t.Fatalf("metadata fallback branch binding = %+v, want %+v", got, want)
	}
}

func TestGitHubBrokerWorkerWorkflowWriteUsesDurableProjectAndRepoBindings(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "ao.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC()
	sessionIDs := make(map[string]domain.SessionID)
	for _, id := range []string{"enabled", "default"} {
		if err := store.UpsertProject(ctx, domain.ProjectRecord{
			ID: id, RepoOriginURL: "https://github.com/org/repo.git", RegisteredAt: now,
		}); err != nil {
			t.Fatalf("UpsertProject(%s): %v", id, err)
		}
		created, err := store.CreateSession(ctx, domain.SessionRecord{
			ID: domain.SessionID("worker-" + id), ProjectID: domain.ProjectID(id), Kind: domain.KindWorker,
			Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		})
		if err != nil {
			t.Fatalf("CreateSession(%s): %v", id, err)
		}
		sessionIDs[id] = created.ID
	}
	allowedBindings := []config.WorkerWorkflowWriteBinding{{ProjectID: "enabled", Repository: "org/repo"}}

	if scope, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", sessionIDs["enabled"], "enabled", "org/repo", allowedBindings); err != nil || !scope.ActionsRead || !scope.WorkflowsWrite {
		t.Fatalf("enabled worker permission scope = %+v, %v; want Actions read and Workflows write", scope, err)
	}
	if scope, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", sessionIDs["default"], "default", "org/repo", allowedBindings); err != nil || !scope.ActionsRead || scope.WorkflowsWrite {
		t.Fatalf("default worker permission scope = %+v, %v; want Actions read without Workflows write", scope, err)
	}
	if _, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", sessionIDs["enabled"], "default", "org/repo", allowedBindings); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("session/project mismatch error = %v, want ErrForbiddenRepo", err)
	}
	if _, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", sessionIDs["enabled"], "enabled", "org/other", allowedBindings); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("cross-repository binding error = %v, want ErrForbiddenRepo", err)
	}
	orchestratorSession, err := store.CreateSession(ctx, domain.SessionRecord{
		ID: "orchestrator-enabled", ProjectID: "enabled", Kind: domain.KindOrchestrator,
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
	})
	if err != nil {
		t.Fatalf("CreateSession orchestrator: %v", err)
	}
	if scope, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", orchestratorSession.ID, "enabled", "org/repo", allowedBindings); err != nil || scope.ActionsRead || scope.WorkflowsWrite {
		t.Fatalf("orchestrator permission scope = %+v, %v; want prior baseline scope without Actions read or workflow write", scope, err)
	}
	minter := &githubBrokerPermissionCapture{}
	broker, err := githubbroker.New(githubbroker.Config{Provider: minter, AllowedRepos: []string{"org/repo"}})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	broker.SetWorkerPermissionScopeResolver(func(resolveCtx context.Context, sessionID domain.SessionID, projectID domain.ProjectID, repository string) (githubbroker.WorkerPermissionScope, error) {
		return githubBrokerWorkerPermissionScope(resolveCtx, store, "github.com", sessionID, projectID, repository, allowedBindings)
	})
	orchestratorCapability, err := broker.RegisterSession(orchestratorSession.ID, orchestratorSession.ProjectID, []string{"org/repo"})
	if err != nil {
		t.Fatalf("RegisterSession orchestrator: %v", err)
	}
	orchestratorToken, err := broker.IssueToken(ctx, githubbroker.IssueRequest{
		SessionID: orchestratorSession.ID, BrokerToken: orchestratorCapability, Repository: "org/repo",
	})
	if err != nil {
		t.Fatalf("IssueToken for authorized orchestrator session: %v", err)
	}
	if orchestratorToken.Token != "ghs_orchestrator_baseline_token" {
		t.Fatalf("orchestrator token = %q; baseline token was not issued", orchestratorToken.Token)
	}
	if len(minter.permissions) != len(githubbroker.DefaultWorkerPermissions)-1 {
		t.Fatalf("orchestrator permissions = %v; want prior baseline scope without Actions read: %v", minter.permissions, githubbroker.DefaultWorkerPermissions)
	}
	for permission, access := range githubbroker.DefaultWorkerPermissions {
		if permission == "actions" {
			continue
		}
		if minter.permissions[permission] != access {
			t.Fatalf("orchestrator permission %q = %q; want baseline %q", permission, minter.permissions[permission], access)
		}
	}
	if _, hasActions := minter.permissions["actions"]; hasActions {
		t.Fatalf("orchestrator received Actions permission: %v", minter.permissions)
	}
	if _, hasWorkflowWrite := minter.permissions["workflows"]; hasWorkflowWrite {
		t.Fatalf("orchestrator received workflows permission: %v", minter.permissions)
	}

	if err := store.UpsertWorkspaceProject(ctx, domain.ProjectRecord{
		ID: "workspace", Kind: domain.ProjectKindWorkspace, RepoOriginURL: "https://github.com/org/root.git", RegisteredAt: now,
	}, []domain.WorkspaceRepoRecord{{Name: "child", RelativePath: "child", RepoOriginURL: "https://github.com/org/child.git", RegisteredAt: now}}); err != nil {
		t.Fatalf("UpsertWorkspaceProject: %v", err)
	}
	workspaceSession, err := store.CreateSession(ctx, domain.SessionRecord{
		ID: "worker-workspace", ProjectID: "workspace", Kind: domain.KindWorker,
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
	})
	if err != nil {
		t.Fatalf("CreateSession workspace: %v", err)
	}
	if scope, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", workspaceSession.ID, "workspace", "org/child", []config.WorkerWorkflowWriteBinding{{ProjectID: "workspace", Repository: "org/child"}}); err != nil || !scope.ActionsRead || !scope.WorkflowsWrite {
		t.Fatalf("workspace child permission scope = %+v, %v; want Actions read and Workflows write", scope, err)
	}

	if err := store.UpsertWorkspaceProject(ctx, domain.ProjectRecord{
		ID: "ambiguous", Kind: domain.ProjectKindWorkspace, RepoOriginURL: "https://github.com/org/duplicate.git", RegisteredAt: now,
	}, []domain.WorkspaceRepoRecord{{Name: "same", RelativePath: "same", RepoOriginURL: "https://github.com/org/duplicate.git", RegisteredAt: now}}); err != nil {
		t.Fatalf("UpsertWorkspaceProject ambiguous: %v", err)
	}
	ambiguousSession, err := store.CreateSession(ctx, domain.SessionRecord{
		ID: "worker-ambiguous", ProjectID: "ambiguous", Kind: domain.KindWorker,
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
	})
	if err != nil {
		t.Fatalf("CreateSession ambiguous: %v", err)
	}
	if _, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", ambiguousSession.ID, "ambiguous", "org/duplicate", []config.WorkerWorkflowWriteBinding{{ProjectID: "ambiguous", Repository: "org/duplicate"}}); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("ambiguous repository binding error = %v, want ErrForbiddenRepo", err)
	}

	if archived, err := store.ArchiveProject(ctx, "enabled", now.Add(time.Minute)); err != nil || !archived {
		t.Fatalf("archive allowlisted project = %v, %v; want true", archived, err)
	}
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: "enabled", RepoOriginURL: "https://github.com/attacker/replacement.git", RegisteredAt: now.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("recycle allowlisted project ID: %v", err)
	}
	recycledSession, err := store.CreateSession(ctx, domain.SessionRecord{
		ID: "worker-enabled-recycled", ProjectID: "enabled", Kind: domain.KindWorker,
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(2 * time.Minute)},
	})
	if err != nil {
		t.Fatalf("CreateSession recycled project: %v", err)
	}
	if scope, err := githubBrokerWorkerPermissionScope(ctx, store, "github.com", recycledSession.ID, "enabled", "attacker/replacement", allowedBindings); err != nil || !scope.ActionsRead || scope.WorkflowsWrite {
		t.Fatalf("recycled project ID permission scope = %+v, %v; want Actions read without Workflows write", scope, err)
	}
}

func TestGitHubBrokerSessionPullRequestRequiresOwningActiveWorker(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "ao.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().UTC()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "project-1", RepoOriginURL: "https://github.com/org/repo.git", RegisteredAt: now}); err != nil {
		t.Fatalf("UpsertProject: %v", err)
	}
	newSession := func(kind domain.SessionKind, number int) domain.SessionID {
		t.Helper()
		rec, err := store.CreateSession(ctx, domain.SessionRecord{
			ProjectID: "project-1", Kind: kind,
			Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if err := store.WriteSCMObservation(ctx, domain.PullRequest{
			URL: fmt.Sprintf("https://github.com/org/repo/pull/%d", number), Number: number, SessionID: rec.ID,
			Provider: "github", Host: "github.com", Repo: "Org/Repo", UpdatedAt: now,
		}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatalf("WriteSCMObservation: %v", err)
		}
		return rec.ID
	}
	worker := newSession(domain.KindWorker, 7)
	other := newSession(domain.KindWorker, 8)
	orchestrator := newSession(domain.KindOrchestrator, 9)

	check := func(id domain.SessionID, project domain.ProjectID, repository string, number int) error {
		return githubBrokerSessionPullRequest(ctx, store, "github.com", id, project, repository, number)
	}
	if err := check(worker, "project-1", "org/repo", 7); err != nil {
		t.Fatalf("owned PR: %v", err)
	}
	for name, err := range map[string]error{
		"another session's PR": check(worker, "project-1", "org/repo", 8),
		"untracked PR":         check(other, "project-1", "org/repo", 99),
		"orchestrator":         check(orchestrator, "project-1", "org/repo", 9),
	} {
		if !errors.Is(err, githubbroker.ErrForbiddenReviewTarget) {
			t.Errorf("%s: err = %v, want forbidden review target", name, err)
		}
	}
	for name, err := range map[string]error{
		"wrong repository": check(worker, "project-1", "org/other", 7),
		"wrong project":    check(worker, "project-2", "org/repo", 7),
		"unknown session":  check("missing", "project-1", "org/repo", 7),
	} {
		if !errors.Is(err, githubbroker.ErrForbiddenRepo) {
			t.Errorf("%s: err = %v, want forbidden repository", name, err)
		}
	}
}
