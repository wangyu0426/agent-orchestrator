package daemon

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

func githubBrokerSessionBranches(ctx context.Context, store *sqlite.Store, host string, id domain.SessionID) (map[string]githubbroker.RepositoryBranch, error) {
	rec, found, err := store.GetSession(ctx, id)
	if err != nil || !found || rec.ProjectID == "" {
		return nil, err
	}
	project, found, err := store.GetProject(ctx, string(rec.ProjectID))
	if err != nil || !found {
		return nil, err
	}
	repoByName := make(map[string]string)
	baseByName := make(map[string]string)
	rootRepo, isGitHub, err := githubbroker.ParseOwnerRepoFromOriginURL(project.RepoOriginURL, host)
	if err != nil {
		return nil, err
	}
	if isGitHub {
		repoByName[domain.RootWorkspaceRepoName] = rootRepo
		baseByName[domain.RootWorkspaceRepoName] = githubbroker.NormalizeBaseBranchRef(project.Config.DefaultBranch)
	}
	if project.Kind == domain.ProjectKindWorkspace {
		repos, listErr := store.ListWorkspaceRepos(ctx, project.ID)
		if listErr != nil {
			return nil, listErr
		}
		for _, child := range repos {
			full, github, parseErr := githubbroker.ParseOwnerRepoFromOriginURL(child.RepoOriginURL, host)
			if parseErr != nil {
				return nil, parseErr
			}
			if github {
				repoByName[child.Name] = full
				baseByName[child.Name] = githubbroker.NormalizeBaseBranchRef(child.DefaultBranch)
			}
		}
	}
	worktrees, err := store.ListSessionWorktrees(ctx, id)
	if err != nil {
		return nil, err
	}
	branches := make(map[string]githubbroker.RepositoryBranch, len(worktrees)+1)
	for _, worktree := range worktrees {
		repoName := worktree.RepoName
		if repoName == "" {
			repoName = domain.RootWorkspaceRepoName
		}
		full := repoByName[repoName]
		if full == "" || worktree.Branch == "" {
			continue
		}
		base := githubbroker.NormalizeBaseBranchRef(worktree.BaseRef)
		if base == "" {
			base = baseByName[repoName]
		}
		branches[full] = githubbroker.RepositoryBranch{Head: worktree.Branch, Base: base}
	}
	if full := repoByName[domain.RootWorkspaceRepoName]; full != "" {
		if _, exists := branches[full]; !exists && rec.Metadata.Branch != "" {
			base := githubbroker.NormalizeBaseBranchRef(rec.Metadata.DiffBaseRef)
			if base == "" {
				base = baseByName[domain.RootWorkspaceRepoName]
			}
			branches[full] = githubbroker.RepositoryBranch{Head: rec.Metadata.Branch, Base: base}
		}
	}
	return branches, nil
}
