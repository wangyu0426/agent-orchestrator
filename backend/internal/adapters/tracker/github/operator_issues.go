package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.GitHubOperatorIssues = (*Tracker)(nil)

// FindIssue reads one issue. An issue transferred out of the repository counts
// as absent.
func (t *Tracker) FindIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, bool, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return ports.GitHubDependencyIssue{}, false, err
	}
	raw, err := t.getDependencyIssue(ctx, owner, repoName, issue)
	if errors.Is(err, ErrNotFound) {
		return ports.GitHubDependencyIssue{}, false, nil
	}
	if err != nil {
		return ports.GitHubDependencyIssue{}, false, err
	}
	ref, err := dependencyRef(raw.Repository, raw.Number)
	if err != nil {
		return ports.GitHubDependencyIssue{}, false, fmt.Errorf("github tracker: read issue %d: %w", issue, err)
	}
	if raw.Number != issue || !sameRepository(ref.Repository, owner+"/"+repoName) {
		return ports.GitHubDependencyIssue{}, false, nil
	}
	return dependencyIssueFromGH(raw), true, nil
}

// CreateIssue sends exactly one create request and never retries it. The error
// wraps ports.ErrTrackerIssueNotCreated only when GitHub answered with a
// refusal.
func (t *Tracker) CreateIssue(ctx context.Context, repo domain.TrackerRepo, title, body string, labels []string) (ports.CreatedTrackerIssue, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return ports.CreatedTrackerIssue{}, fmt.Errorf("%w: %w", ports.ErrTrackerIssueNotCreated, err)
	}
	response, err := t.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues", owner, repoName), struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels,omitempty"`
	}{Title: title, Body: body, Labels: labels})
	if err != nil {
		if issueRefused(err) {
			err = fmt.Errorf("%w: %w", ports.ErrTrackerIssueNotCreated, err)
		}
		return ports.CreatedTrackerIssue{}, err
	}
	var created struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(response, &created); err != nil {
		return ports.CreatedTrackerIssue{}, fmt.Errorf("github tracker: decode created issue: %w", err)
	}
	if created.Number <= 0 || created.HTMLURL == "" {
		return ports.CreatedTrackerIssue{}, errors.New("github tracker: create issue response did not identify the issue")
	}
	return ports.CreatedTrackerIssue{Number: created.Number, URL: created.HTMLURL}, nil
}

// issueRefused reports whether GitHub answered with a client error.
func issueRefused(err error) bool {
	var status *statusError
	if errors.As(err, &status) {
		return status.code >= 400 && status.code < 500
	}
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrAuthFailed) ||
		errors.Is(err, ErrRateLimited) || errors.Is(err, ErrDependencyEndpointUnavailable)
}
