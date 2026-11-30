package ports

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// GitHubIssueReference identifies one issue in a repository. Repository is
// the canonical "owner/repo" name returned by GitHub.
type GitHubIssueReference struct {
	Repository string
	Number     int
}

// GitHubDependencyIssue is the current issue state needed by dependency
// reconciliation. State is the provider value (open or closed), and
// StateReason is GitHub's closed reason (completed or not_planned).
type GitHubDependencyIssue struct {
	Number        int
	DatabaseID    int64
	Title         string
	Body          string
	State         string
	StateReason   string
	Assignees     []string
	IsPullRequest bool
}

// GitHubCompletionEvidence is conservative evidence for whether an issue can
// release its dependents. Error contains a semantic ambiguity that should be
// surfaced as ERROR; transport/permission failures are returned as Go errors.
type GitHubCompletionEvidence struct {
	Completed      bool
	Running        bool
	Error          string
	Reason         string
	PRNumber       int
	MergeCommitSHA string
}

// GitHubDependencyObservation is one complete read of a child issue, its
// blocked-by links, and current completion evidence.
type GitHubDependencyObservation struct {
	Issue      GitHubDependencyIssue
	BlockedBy  []GitHubIssueReference
	Completion GitHubCompletionEvidence
}

// GitHubDependencyTracker is an optional capability implemented by the
// GitHub tracker adapter. Keeping it separate from Tracker leaves GitLab and
// ordinary read-only intake behavior unchanged.
type GitHubDependencyTracker interface {
	ListSubIssues(ctx context.Context, repo domain.TrackerRepo, parentIssue int) ([]GitHubIssueReference, error)
	GetDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (GitHubDependencyIssue, error)
	ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int, expectedBase string) (GitHubDependencyObservation, error)
	DefaultBranch(ctx context.Context, repo domain.TrackerRepo) (string, error)
	ValidateAssignee(ctx context.Context, repo domain.TrackerRepo, login string) error
	AddAssignee(ctx context.Context, repo domain.TrackerRepo, issue int, login string) (GitHubDependencyIssue, error)
}

// GitHubDependencyGraphWriter is the deliberately narrow write capability
// needed to materialize an approved project-scoped dependency plan. It is
// separate from GitHubDependencyTracker so resolver and admission callers do
// not gain issue-creation or graph-mutation authority.
type GitHubDependencyGraphWriter interface {
	GitHubDependencyTracker
	AuthenticatedLogin(ctx context.Context) (string, error)
	HasRepositoryWriteAccess(ctx context.Context, repo domain.TrackerRepo, login string) (bool, error)
	CreateDependencyIssue(ctx context.Context, repo domain.TrackerRepo, title, body string) (GitHubDependencyIssue, error)
	FindDependencyIssuesByMarker(ctx context.Context, repo domain.TrackerRepo, marker string) ([]GitHubDependencyIssue, error)
	GetParentIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (*GitHubIssueReference, error)
	ListNativeBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int) ([]GitHubIssueReference, error)
	AddSubIssue(ctx context.Context, repo domain.TrackerRepo, parentIssue int, subIssueDatabaseID int64) error
	AddBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int, blockerDatabaseID int64) error
}
