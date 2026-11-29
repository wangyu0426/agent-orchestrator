package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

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
