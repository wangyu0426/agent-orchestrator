package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// This file holds the read-only native GitHub graph reads. They exist only for
// the one-time migration export/audit utility (ports.GitHubNativeGraphReader).
// The scheduler, release, intake and publication paths never call them: the
// scheduling graph is the root issue's ao-dag manifest.

var _ ports.GitHubNativeGraphReader = (*Tracker)(nil)

// ListSubIssues follows every page of GitHub's native sub-issue endpoint. A
// page cap is an error rather than a partial tree because an incomplete tree
// must never be used for assignment.
func (t *Tracker) ListSubIssues(ctx context.Context, repo domain.TrackerRepo, parentIssue int) ([]ports.GitHubIssueReference, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return nil, err
	}
	if parentIssue <= 0 {
		return nil, fmt.Errorf("github tracker: parent issue number must be positive")
	}
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/sub_issues?per_page=%d", owner, repoName, parentIssue, dependencyPageSize)
	var out []ports.GitHubIssueReference
	for page := 0; path != ""; page++ {
		if page >= maxDependencyPages {
			return nil, fmt.Errorf("github tracker: sub-issue pagination exceeded %d pages", maxDependencyPages)
		}
		body, next, notModified, err := t.dependencyGET(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("github tracker: list sub-issues for %s/%s#%d: %w", owner, repoName, parentIssue, err)
		}
		if notModified {
			return nil, fmt.Errorf("github tracker: unexpected 304 for uncached sub-issue list")
		}
		var raw []ghDependencyIssue
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("github tracker: decode sub-issues: %w", err)
		}
		for _, child := range raw {
			ref, err := dependencyRef(child.Repository, child.Number)
			if err != nil {
				return nil, fmt.Errorf("github tracker: incomplete sub-issue from %s/%s#%d: %w", owner, repoName, parentIssue, err)
			}
			out = append(out, ref)
		}
		path = next
	}
	return dedupeDependencyRefs(out), nil
}

func (t *Tracker) listBlockedBy(ctx context.Context, owner, repo string, issue int) ([]ports.GitHubIssueReference, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/dependencies/blocked_by?per_page=%d", owner, repo, issue, dependencyPageSize)
	var out []ports.GitHubIssueReference
	for page := 0; path != ""; page++ {
		if page >= maxDependencyPages {
			return nil, fmt.Errorf("github tracker: blocked-by pagination exceeded %d pages", maxDependencyPages)
		}
		body, next, notModified, err := t.dependencyGET(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("github tracker: list blocked-by issues for %s/%s#%d: %w", owner, repo, issue, err)
		}
		if notModified {
			return nil, fmt.Errorf("github tracker: unexpected 304 for uncached blocked-by list")
		}
		var raw []ghDependencyIssue
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("github tracker: decode blocked-by issues: %w", err)
		}
		for _, blocker := range raw {
			ref, err := dependencyRef(blocker.Repository, blocker.Number)
			if err != nil {
				return nil, fmt.Errorf("github tracker: incomplete blocked-by issue for %s/%s#%d: %w", owner, repo, issue, err)
			}
			out = append(out, ref)
		}
		path = next
	}
	return dedupeDependencyRefs(out), nil
}

// GetParentIssue returns the native GitHub parent edge, if one exists.
func (t *Tracker) GetParentIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (*ports.GitHubIssueReference, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return nil, err
	}
	if issue <= 0 {
		return nil, errors.New("github tracker: issue number must be positive")
	}
	body, _, _, err := t.dependencyGET(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d/parent", owner, repoName, issue))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var raw ghDependencyIssue
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("github tracker: decode parent issue: %w", err)
	}
	ref, err := dependencyRef(raw.Repository, raw.Number)
	if err != nil || !sameRepository(ref.Repository, owner+"/"+repoName) {
		return nil, errors.New("github tracker: parent response has an unexpected or incomplete repository")
	}
	return &ref, nil
}

// ListNativeBlockedBy reads only GitHub's native dependency endpoint. Unlike
// ObserveDependencyIssue it never falls back to body syntax, because an apply
// operation must verify native graph publication.
func (t *Tracker) ListNativeBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int) ([]ports.GitHubIssueReference, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return nil, err
	}
	if issue <= 0 {
		return nil, errors.New("github tracker: issue number must be positive")
	}
	return t.listBlockedBy(ctx, owner, repoName, issue)
}
