package daemon

import (
	"context"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// githubBrokerWorkerPermissionScope derives optional Actions and workflow
// permissions from the durable session/project/repository bindings. It
// deliberately ignores worktree state and caller-supplied config.
func githubBrokerWorkerPermissionScope(ctx context.Context, store *sqlite.Store, host string, sessionID domain.SessionID, grantProjectID domain.ProjectID, repository string, allowedBindings []config.WorkerWorkflowWriteBinding) (githubbroker.WorkerPermissionScope, error) {
	var scope githubbroker.WorkerPermissionScope
	if store == nil || sessionID == "" || grantProjectID == "" || strings.TrimSpace(repository) == "" {
		return scope, fmt.Errorf("%w: incomplete durable session repository binding", githubbroker.ErrForbiddenRepo)
	}
	rec, found, err := store.GetSession(ctx, sessionID)
	if err != nil {
		return scope, fmt.Errorf("read durable session binding: %w", err)
	}
	if !found || (rec.Kind != domain.KindWorker && rec.Kind != domain.KindOrchestrator) || rec.ProjectID == "" || rec.ProjectID != grantProjectID || rec.IsTerminated || rec.Activity.State == domain.ActivityExited {
		return scope, fmt.Errorf("%w: session project binding is unavailable", githubbroker.ErrForbiddenRepo)
	}
	project, found, err := store.GetProject(ctx, string(rec.ProjectID))
	if err != nil {
		return scope, fmt.Errorf("read durable project binding: %w", err)
	}
	if !found || project.ID != string(grantProjectID) || !project.ArchivedAt.IsZero() {
		return scope, fmt.Errorf("%w: registered project binding is unavailable", githubbroker.ErrForbiddenRepo)
	}

	matches := 0
	matchRepository := func(origin string) error {
		registered, isGitHub, parseErr := githubbroker.ParseOwnerRepoFromOriginURL(origin, host)
		if parseErr != nil {
			return parseErr
		}
		if isGitHub && strings.EqualFold(registered, repository) {
			matches++
		}
		return nil
	}
	if err := matchRepository(project.RepoOriginURL); err != nil {
		return scope, err
	}
	if project.Kind == domain.ProjectKindWorkspace {
		repos, listErr := store.ListWorkspaceRepos(ctx, project.ID)
		if listErr != nil {
			return scope, fmt.Errorf("read durable workspace repository bindings: %w", listErr)
		}
		for _, repo := range repos {
			if repo.ProjectID != domain.ProjectID(project.ID) {
				return scope, fmt.Errorf("%w: workspace repository binding belongs to another project", githubbroker.ErrForbiddenRepo)
			}
			if err := matchRepository(repo.RepoOriginURL); err != nil {
				return scope, err
			}
		}
	} else if project.Kind.WithDefault() != domain.ProjectKindSingleRepo {
		return scope, fmt.Errorf("%w: project kind has no worker repository binding", githubbroker.ErrForbiddenRepo)
	}
	if matches != 1 {
		return scope, fmt.Errorf("%w: repository does not have exactly one binding in the registered project", githubbroker.ErrForbiddenRepo)
	}
	if rec.Kind == domain.KindOrchestrator {
		return scope, nil
	}
	scope.ActionsRead = true
	for _, binding := range allowedBindings {
		if binding.ProjectID == string(rec.ProjectID) && strings.EqualFold(binding.Repository, repository) {
			scope.WorkflowsWrite = true
			break
		}
	}
	return scope, nil
}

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

// githubBrokerSessionPullRequest verifies that repository#number is a pull
// request durably owned (claimed or discovered) by an active worker session
// whose registered project binds that repository exactly once.
func githubBrokerSessionPullRequest(ctx context.Context, store *sqlite.Store, host string, sessionID domain.SessionID, grantProjectID domain.ProjectID, repository string, number int) error {
	if _, err := githubBrokerWorkerPermissionScope(ctx, store, host, sessionID, grantProjectID, repository, nil); err != nil {
		return err
	}
	rec, found, err := store.GetSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("read durable session binding: %w", err)
	}
	if !found || rec.Kind != domain.KindWorker {
		return fmt.Errorf("%w: only worker sessions may reply to review comments", githubbroker.ErrForbiddenReviewTarget)
	}
	prs, err := store.ListPRsBySession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("read durable session pull requests: %w", err)
	}
	matches := 0
	for _, pr := range prs {
		if pr.Number == number && strings.EqualFold(pr.Provider, "github") &&
			strings.EqualFold(pr.Host, host) && strings.EqualFold(pr.Repo, repository) {
			matches++
		}
	}
	if matches != 1 {
		return fmt.Errorf("%w: %s#%d is not associated with this session; attach it with `ao session claim-pr`", githubbroker.ErrForbiddenReviewTarget, repository, number)
	}
	return nil
}

// githubBrokerSessionLocalCommit resolves the full 40-char commit SHA for
// refs/heads/<branch> in the session's registered worktree for repository.
// It deliberately never falls back to HEAD so an unrelated checked-out commit
// is never substituted.
func githubBrokerSessionLocalCommit(ctx context.Context, store *sqlite.Store, host string, id domain.SessionID, repository, branch string) (string, error) {
	if store == nil || id == "" || strings.TrimSpace(repository) == "" || strings.TrimSpace(branch) == "" {
		return "", nil
	}
	rec, found, err := store.GetSession(ctx, id)
	if err != nil || !found || rec.ProjectID == "" {
		return "", err
	}
	project, found, err := store.GetProject(ctx, string(rec.ProjectID))
	if err != nil || !found {
		return "", err
	}
	repoByName := make(map[string]string)
	if rootRepo, isGitHub, parseErr := githubbroker.ParseOwnerRepoFromOriginURL(project.RepoOriginURL, host); parseErr == nil && isGitHub {
		repoByName[domain.RootWorkspaceRepoName] = rootRepo
	}
	if project.Kind == domain.ProjectKindWorkspace {
		if repos, listErr := store.ListWorkspaceRepos(ctx, project.ID); listErr == nil {
			for _, child := range repos {
				if full, isGitHub, parseErr := githubbroker.ParseOwnerRepoFromOriginURL(child.RepoOriginURL, host); parseErr == nil && isGitHub {
					repoByName[child.Name] = full
				}
			}
		}
	}
	worktreePath := ""
	if worktrees, listErr := store.ListSessionWorktrees(ctx, id); listErr == nil {
		for _, wt := range worktrees {
			repoName := wt.RepoName
			if repoName == "" {
				repoName = domain.RootWorkspaceRepoName
			}
			if strings.EqualFold(repoByName[repoName], repository) && strings.TrimSpace(wt.WorktreePath) != "" {
				worktreePath = wt.WorktreePath
				break
			}
		}
	}
	if worktreePath == "" && strings.EqualFold(repoByName[domain.RootWorkspaceRepoName], repository) {
		worktreePath = strings.TrimSpace(rec.Metadata.WorkspacePath)
	}
	if worktreePath == "" {
		return "", nil
	}
	out, err := process.CommandContext(ctx, "git", "-C", worktreePath, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// githubBrokerAdoptionFacts reads the durable facts a replacement daemon uses
// to revalidate a persisted broker grant: session authority and liveness, the
// registered project, the repositories that project binds exactly once, and the
// session's registered worktree branches. Read errors are returned so the
// broker holds the grant instead of guessing.
func githubBrokerAdoptionFacts(ctx context.Context, store *sqlite.Store, host string, id domain.SessionID) (githubbroker.AdoptionFacts, error) {
	var facts githubbroker.AdoptionFacts
	if store == nil {
		return facts, fmt.Errorf("durable store unavailable")
	}
	rec, found, err := store.GetSession(ctx, id)
	if err != nil {
		return facts, fmt.Errorf("read durable session binding: %w", err)
	}
	if !found {
		return facts, nil
	}
	facts.Found = true
	facts.Authority = rec.Kind == domain.KindWorker || rec.Kind == domain.KindOrchestrator
	facts.Active = !rec.IsTerminated && rec.Activity.State != domain.ActivityExited
	facts.ProjectID = rec.ProjectID
	if rec.ProjectID == "" {
		return facts, nil
	}
	project, found, err := store.GetProject(ctx, string(rec.ProjectID))
	if err != nil {
		return facts, fmt.Errorf("read durable project binding: %w", err)
	}
	if !found || project.ID != string(rec.ProjectID) || !project.ArchivedAt.IsZero() {
		return facts, nil
	}
	facts.ProjectActive = true
	counts := map[string]int{}
	add := func(origin string) error {
		full, isGitHub, parseErr := githubbroker.ParseOwnerRepoFromOriginURL(origin, host)
		if parseErr != nil {
			return parseErr
		}
		if isGitHub {
			counts[strings.ToLower(full)]++
			facts.Repos = append(facts.Repos, full)
		}
		return nil
	}
	if err := add(project.RepoOriginURL); err != nil {
		return facts, err
	}
	if project.Kind == domain.ProjectKindWorkspace {
		repos, listErr := store.ListWorkspaceRepos(ctx, project.ID)
		if listErr != nil {
			return facts, fmt.Errorf("read durable workspace repository bindings: %w", listErr)
		}
		for _, repo := range repos {
			if err := add(repo.RepoOriginURL); err != nil {
				return facts, err
			}
		}
	}
	// A repository bound more than once is ambiguous and not honored.
	unique := facts.Repos[:0]
	for _, full := range facts.Repos {
		if counts[strings.ToLower(full)] == 1 {
			unique = append(unique, full)
		}
	}
	facts.Repos = unique
	facts.Branches, err = githubBrokerSessionBranches(ctx, store, host, id)
	if err != nil {
		return facts, fmt.Errorf("read durable session branches: %w", err)
	}
	return facts, nil
}
