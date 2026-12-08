// Package multi provides a composite tracker that dispatches ports.Tracker
// calls to per-provider sub-trackers based on TrackerID.Provider (for Get)
// or TrackerRepo.Provider (for List). This mirrors the multi.Provider
// dispatch pattern used for SCM observation, allowing the session service to
// resolve issues from both GitHub and GitLab through a single ports.Tracker.
package multi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ErrUnknownProvider is returned when no sub-tracker is registered for the
// requested provider. It is wrapped via %w so callers can use errors.Is.
var ErrUnknownProvider = errors.New("tracker multi: unknown provider")

// NamedTracker pairs a routing key with a tracker. The Key must match the
// domain.TrackerProvider string that the tracker owns (e.g. "github",
// "gitlab").
type NamedTracker struct {
	Key     string
	Tracker ports.Tracker
}

// Tracker routes Get and List calls to the correct sub-tracker based on
// TrackerID.Provider / TrackerRepo.Provider. Preflight is called against
// every registered sub-tracker; a failure from one does not suppress the
// others — the first error is returned but all trackers are still probed.
type Tracker struct {
	byName map[string]ports.Tracker
}

// New creates a Tracker from one or more named sub-trackers.
func New(trackers ...NamedTracker) *Tracker {
	m := &Tracker{
		byName: make(map[string]ports.Tracker, len(trackers)),
	}
	for _, nt := range trackers {
		m.byName[nt.Key] = nt.Tracker
	}
	return m
}

func (m *Tracker) resolve(key string) (ports.Tracker, error) {
	if t, ok := m.byName[key]; ok {
		return t, nil
	}
	return nil, fmt.Errorf("%w: provider=%q", ErrUnknownProvider, key)
}

// Get delegates to the sub-tracker matching id.Provider.
func (m *Tracker) Get(ctx context.Context, id domain.TrackerID) (domain.Issue, error) {
	t, err := m.resolve(string(id.Provider))
	if err != nil {
		return domain.Issue{}, err
	}
	return t.Get(ctx, id)
}

// List delegates to the sub-tracker matching repo.Provider.
func (m *Tracker) List(ctx context.Context, repo domain.TrackerRepo, filter domain.ListFilter) ([]domain.Issue, error) {
	t, err := m.resolve(string(repo.Provider))
	if err != nil {
		return nil, err
	}
	return t.List(ctx, repo, filter)
}

// Preflight probes every registered sub-tracker. The first error is
// returned, but all trackers are probed so a transient failure from one
// does not mask a successful verification from another. When no
// sub-trackers are registered, Preflight returns nil (the daemon's
// degrade-gracefully pattern handles the nil-tracker case at the wiring
// layer).
func (m *Tracker) Preflight(ctx context.Context) error {
	var firstErr error
	for _, t := range m.byName {
		if err := t.Preflight(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *Tracker) githubDependencies() (ports.GitHubDependencyTracker, error) {
	t, err := m.resolve(string(domain.TrackerProviderGitHub))
	if err != nil {
		return nil, err
	}
	dependencies, ok := t.(ports.GitHubDependencyTracker)
	if !ok {
		return nil, errors.New("tracker multi: GitHub tracker does not support dependency resolution")
	}
	return dependencies, nil
}

func (m *Tracker) githubGraphWriter() (ports.GitHubDependencyGraphWriter, error) {
	t, err := m.resolve(string(domain.TrackerProviderGitHub))
	if err != nil {
		return nil, err
	}
	writer, ok := t.(ports.GitHubDependencyGraphWriter)
	if !ok {
		return nil, errors.New("tracker multi: GitHub tracker does not support dependency graph publication")
	}
	return writer, nil
}

// AuthenticatedLogin delegates the GitHub graph planner identity lookup.
func (m *Tracker) AuthenticatedLogin(ctx context.Context) (string, error) {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return "", err
	}
	return writer.AuthenticatedLogin(ctx)
}

// HasRepositoryWriteAccess delegates the GitHub repository permission check.
func (m *Tracker) HasRepositoryWriteAccess(ctx context.Context, repo domain.TrackerRepo, login string) (bool, error) {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return false, err
	}
	return writer.HasRepositoryWriteAccess(ctx, repo, login)
}

// CreateDependencyIssue delegates safe unassigned issue creation to GitHub.
func (m *Tracker) CreateDependencyIssue(ctx context.Context, repo domain.TrackerRepo, title, body string) (ports.GitHubDependencyIssue, error) {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return writer.CreateDependencyIssue(ctx, repo, title, body)
}

// FindDependencyIssuesByMarker reconciles an ambiguous GitHub issue create.
func (m *Tracker) FindDependencyIssuesByMarker(ctx context.Context, repo domain.TrackerRepo, marker string) ([]ports.GitHubDependencyIssue, error) {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return nil, err
	}
	return writer.FindDependencyIssuesByMarker(ctx, repo, marker)
}

// GetParentIssue delegates native GitHub sub-issue parent reads.
func (m *Tracker) GetParentIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (*ports.GitHubIssueReference, error) {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return nil, err
	}
	return writer.GetParentIssue(ctx, repo, issue)
}

// ListNativeBlockedBy delegates native GitHub prerequisite reads.
func (m *Tracker) ListNativeBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int) ([]ports.GitHubIssueReference, error) {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return nil, err
	}
	return writer.ListNativeBlockedBy(ctx, repo, issue)
}

// AddSubIssue delegates a non-replacing native GitHub parent edge.
func (m *Tracker) AddSubIssue(ctx context.Context, repo domain.TrackerRepo, parentIssue int, subIssueDatabaseID int64) error {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return err
	}
	return writer.AddSubIssue(ctx, repo, parentIssue, subIssueDatabaseID)
}

// AddBlockedBy delegates an additive native GitHub prerequisite edge.
func (m *Tracker) AddBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int, blockerDatabaseID int64) error {
	writer, err := m.githubGraphWriter()
	if err != nil {
		return err
	}
	return writer.AddBlockedBy(ctx, repo, issue, blockerDatabaseID)
}

// ListSubIssues delegates native GitHub child listing when the GitHub tracker is configured.
func (m *Tracker) ListSubIssues(ctx context.Context, repo domain.TrackerRepo, parentIssue int) ([]ports.GitHubIssueReference, error) {
	dependencies, err := m.githubDependencies()
	if err != nil {
		return nil, err
	}
	return dependencies.ListSubIssues(ctx, repo, parentIssue)
}

// GetDependencyIssue delegates a GitHub issue read when the GitHub tracker is configured.
func (m *Tracker) GetDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, error) {
	dependencies, err := m.githubDependencies()
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return dependencies.GetDependencyIssue(ctx, repo, issue)
}

// ObserveDependencyIssue delegates a GitHub dependency and completion observation.
func (m *Tracker) ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int, expectedBase string) (ports.GitHubDependencyObservation, error) {
	dependencies, err := m.githubDependencies()
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	return dependencies.ObserveDependencyIssue(ctx, repo, issue, expectedBase)
}

// DefaultBranch delegates a GitHub repository default-branch lookup.
func (m *Tracker) DefaultBranch(ctx context.Context, repo domain.TrackerRepo) (string, error) {
	dependencies, err := m.githubDependencies()
	if err != nil {
		return "", err
	}
	return dependencies.DefaultBranch(ctx, repo)
}

// ValidateAssignee delegates a GitHub repository assignment-permission check.
func (m *Tracker) ValidateAssignee(ctx context.Context, repo domain.TrackerRepo, login string) error {
	dependencies, err := m.githubDependencies()
	if err != nil {
		return err
	}
	return dependencies.ValidateAssignee(ctx, repo, login)
}

// AddAssignee delegates the additive GitHub issue-assignment operation.
func (m *Tracker) AddAssignee(ctx context.Context, repo domain.TrackerRepo, issue int, login string) (ports.GitHubDependencyIssue, error) {
	dependencies, err := m.githubDependencies()
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return dependencies.AddAssignee(ctx, repo, issue, login)
}

// ListIssueChangesSince delegates the GitHub repository change feed when the
// configured GitHub tracker supports it.
func (m *Tracker) ListIssueChangesSince(ctx context.Context, repo domain.TrackerRepo, since time.Time) ([]ports.GitHubIssueChange, error) {
	t, err := m.resolve(string(domain.TrackerProviderGitHub))
	if err != nil {
		return nil, err
	}
	feed, ok := t.(ports.GitHubIssueChangeFeed)
	if !ok {
		return nil, ports.ErrIssueChangeFeedUnsupported
	}
	return feed.ListIssueChangesSince(ctx, repo, since)
}

// Statically assert Tracker satisfies the port.
var _ ports.Tracker = (*Tracker)(nil)
var _ ports.GitHubDependencyTracker = (*Tracker)(nil)
var _ ports.GitHubDependencyGraphWriter = (*Tracker)(nil)
