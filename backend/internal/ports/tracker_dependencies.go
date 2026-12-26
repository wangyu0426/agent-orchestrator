package ports

import (
	"context"
	"errors"
	"time"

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
	// UpdatedAt is GitHub's last-modified time for the issue. It is
	// informational: dependency edges and linked pull requests can change
	// without advancing it, so it is never a consistency guarantee.
	UpdatedAt time.Time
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

// GitHubDependencyObservation is one complete read of an issue and its current
// completion evidence. BlockedBy is never populated by a tracker: topology comes
// only from the root issue's ao-dag manifest, and the resolver attaches each
// node's manifest prerequisites to the observation.
type GitHubDependencyObservation struct {
	Issue      GitHubDependencyIssue
	BlockedBy  []GitHubIssueReference
	Completion GitHubCompletionEvidence
}

// GitHubDependencyTracker is an optional capability implemented by the
// GitHub tracker adapter. Keeping it separate from Tracker leaves GitLab and
// ordinary read-only intake behavior unchanged.
//
// It deliberately has no native sub-issue or blocked-by read: the scheduling
// graph is the root issue's ao-dag manifest.
type GitHubDependencyTracker interface {
	GetDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (GitHubDependencyIssue, error)
	ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int, expectedBase string) (GitHubDependencyObservation, error)
	DefaultBranch(ctx context.Context, repo domain.TrackerRepo) (string, error)
	ValidateAssignee(ctx context.Context, repo domain.TrackerRepo, login string) error
	AddAssignee(ctx context.Context, repo domain.TrackerRepo, issue int, login string) (GitHubDependencyIssue, error)
}

// GitHubIssueChange is one issue or pull request reported by the repository
// change feed. ClosesIssues lists same-repository issues a pull request body
// references with a closing keyword.
type GitHubIssueChange struct {
	Number        int
	IsPullRequest bool
	UpdatedAt     time.Time
	ClosesIssues  []int
}

var (
	// ErrIssueChangeFeedOverflow means more changes exist than the feed's page
	// bound; callers must treat every cached observation as stale.
	ErrIssueChangeFeedOverflow = errors.New("github tracker: issue change feed exceeded its page bound")
	// ErrIssueChangeFeedUnsupported means the configured tracker has no feed.
	ErrIssueChangeFeedUnsupported = errors.New("github tracker: issue change feed is unavailable")
)

// GitHubIssueChangeFeed is an optional capability listing repository issues
// and pull requests updated since a time. It is an invalidation hint for
// cached observations only, never evidence that something did not change.
type GitHubIssueChangeFeed interface {
	ListIssueChangesSince(ctx context.Context, repo domain.TrackerRepo, since time.Time) ([]GitHubIssueChange, error)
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
}

// ErrTrackerIssueNotCreated marks an issue creation that the provider refused,
// so no issue exists. Any other creation error leaves the outcome unknown.
var ErrTrackerIssueNotCreated = errors.New("tracker did not create the issue")

// GitHubOperatorIssues is the GitHub capability behind the operator's issue
// routes. It can read one issue and create one unassigned issue.
type GitHubOperatorIssues interface {
	// FindIssue reports false when the repository has no such issue or pull
	// request number.
	FindIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (GitHubDependencyIssue, bool, error)
	CreateIssue(ctx context.Context, repo domain.TrackerRepo, title, body string, labels []string) (CreatedTrackerIssue, error)
}

// CreatedTrackerIssue identifies an issue the provider confirmed it created.
type CreatedTrackerIssue struct {
	Number int
	URL    string
}

// GitHubNativeGraphReader exposes GitHub's native sub-issue and blocked-by
// relationships read-only. It exists solely for the one-time migration
// export/audit utility; the scheduler, release, intake and publication paths
// never use it and the daemon wiring does not provide it.
type GitHubNativeGraphReader interface {
	ListSubIssues(ctx context.Context, repo domain.TrackerRepo, parentIssue int) ([]GitHubIssueReference, error)
	ListNativeBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int) ([]GitHubIssueReference, error)
	GetParentIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (*GitHubIssueReference, error)
}
