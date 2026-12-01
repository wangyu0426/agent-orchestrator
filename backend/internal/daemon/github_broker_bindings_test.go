package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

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

	if enabled, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", sessionIDs["enabled"], "enabled", "org/repo", allowedBindings); err != nil || !enabled {
		t.Fatalf("enabled project's workflow policy = %v, %v; want true", enabled, err)
	}
	if enabled, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", sessionIDs["default"], "default", "org/repo", allowedBindings); err != nil || enabled {
		t.Fatalf("default project's workflow policy = %v, %v; want false", enabled, err)
	}
	if _, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", sessionIDs["enabled"], "default", "org/repo", allowedBindings); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("session/project mismatch error = %v, want ErrForbiddenRepo", err)
	}
	if _, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", sessionIDs["enabled"], "enabled", "org/other", allowedBindings); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
		t.Fatalf("cross-repository binding error = %v, want ErrForbiddenRepo", err)
	}
	orchestratorSession, err := store.CreateSession(ctx, domain.SessionRecord{
		ID: "orchestrator-enabled", ProjectID: "enabled", Kind: domain.KindOrchestrator,
		Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
	})
	if err != nil {
		t.Fatalf("CreateSession orchestrator: %v", err)
	}
	if enabled, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", orchestratorSession.ID, "enabled", "org/repo", allowedBindings); !errors.Is(err, githubbroker.ErrForbiddenRepo) || enabled {
		t.Fatalf("orchestrator workflow policy = %v, %v; want false and ErrForbiddenRepo", enabled, err)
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
	if enabled, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", workspaceSession.ID, "workspace", "org/child", []config.WorkerWorkflowWriteBinding{{ProjectID: "workspace", Repository: "org/child"}}); err != nil || !enabled {
		t.Fatalf("workspace child workflow policy = %v, %v; want true", enabled, err)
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
	if _, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", ambiguousSession.ID, "ambiguous", "org/duplicate", []config.WorkerWorkflowWriteBinding{{ProjectID: "ambiguous", Repository: "org/duplicate"}}); !errors.Is(err, githubbroker.ErrForbiddenRepo) {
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
	if enabled, err := githubBrokerWorkerWorkflowWrite(ctx, store, "github.com", recycledSession.ID, "enabled", "attacker/replacement", allowedBindings); err != nil || enabled {
		t.Fatalf("recycled project ID workflow policy = %v, %v; want false", enabled, err)
	}
}
