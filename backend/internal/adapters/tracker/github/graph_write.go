package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.GitHubDependencyGraphWriter = (*Tracker)(nil)

// AuthenticatedLogin resolves the human principal behind the configured
// tracker token. Installation tokens do not have a human principal; App mode
// uses its explicitly configured operator login at the service boundary.
func (t *Tracker) AuthenticatedLogin(ctx context.Context) (string, error) {
	body, err := t.do(ctx, http.MethodGet, "/user", nil)
	if err != nil {
		return "", err
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return "", fmt.Errorf("github tracker: decode authenticated identity: %w", err)
	}
	login := strings.TrimSpace(user.Login)
	if !validLogin(login) {
		return "", errors.New("github tracker: authenticated identity is unavailable")
	}
	return login, nil
}

// HasRepositoryWriteAccess asks GitHub for the selected user's effective
// repository permission. Unknown users and read/triage access fail closed.
func (t *Tracker) HasRepositoryWriteAccess(ctx context.Context, repo domain.TrackerRepo, login string) (bool, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return false, err
	}
	if !validLogin(login) {
		return false, errors.New("github tracker: invalid approval identity")
	}
	path := fmt.Sprintf("/repos/%s/%s/collaborators/%s/permission", owner, repoName, url.PathEscape(strings.TrimSpace(login)))
	body, err := t.do(ctx, http.MethodGet, path, nil)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var result struct {
		Permission string `json:"permission"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return false, fmt.Errorf("github tracker: decode repository permission: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(result.Permission)) {
	case "write", "maintain", "admin":
		return true, nil
	default:
		return false, nil
	}
}

// CreateDependencyIssue creates an unassigned issue. It accepts no labels,
// assignees, milestone, or repository selector from the caller.
func (t *Tracker) CreateDependencyIssue(ctx context.Context, repo domain.TrackerRepo, title, body string) (ports.GitHubDependencyIssue, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 200 {
		return ports.GitHubDependencyIssue{}, errors.New("github tracker: issue title must contain 1-200 characters")
	}
	if len(body) > domain.MaxTrackerDependencyIssueBodyBytes+4096 {
		return ports.GitHubDependencyIssue{}, errors.New("github tracker: issue body exceeds the bounded graph issue limit")
	}
	response, err := t.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues", owner, repoName), struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}{Title: title, Body: body})
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	var raw ghDependencyIssue
	if err := json.Unmarshal(response, &raw); err != nil {
		return ports.GitHubDependencyIssue{}, fmt.Errorf("github tracker: decode created issue: %w", err)
	}
	ref, refErr := dependencyRef(raw.Repository, raw.Number)
	if raw.Number <= 0 || raw.ID <= 0 || raw.PullRequest != nil || !strings.EqualFold(raw.State, "open") || len(raw.Assignees) != 0 || refErr != nil || !sameRepository(ref.Repository, owner+"/"+repoName) {
		return ports.GitHubDependencyIssue{}, errors.New("github tracker: create issue response did not confirm a new unassigned issue in the project repository")
	}
	return dependencyIssueFromGH(raw), nil
}

// FindDependencyIssuesByMarker reconciles issue creation after a lost or
// ambiguous provider response. Callers require exactly one exact body marker
// match and never blindly retry issue creation.
func (t *Tracker) FindDependencyIssuesByMarker(ctx context.Context, repo domain.TrackerRepo, marker string) ([]ports.GitHubDependencyIssue, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return nil, err
	}
	if marker == "" || len(marker) > 256 || strings.ContainsAny(marker, "\r\n") {
		return nil, errors.New("github tracker: invalid dependency operation marker")
	}
	query := url.Values{}
	query.Set("q", fmt.Sprintf("repo:%s/%s is:issue in:body %q", owner, repoName, marker))
	query.Set("per_page", "100")
	body, _, _, _, err := t.roundTrip(ctx, http.MethodGet, "/search/issues?"+query.Encode(), nil, "")
	if err != nil {
		return nil, err
	}
	var result struct {
		Incomplete bool                `json:"incomplete_results"`
		Items      []ghDependencyIssue `json:"items"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("github tracker: decode dependency issue search: %w", err)
	}
	if result.Incomplete {
		return nil, errors.New("github tracker: dependency issue marker search is incomplete")
	}
	out := make([]ports.GitHubDependencyIssue, 0, len(result.Items))
	for _, raw := range result.Items {
		if !strings.Contains(raw.Body, marker) {
			continue
		}
		ref, refErr := dependencyRef(raw.Repository, raw.Number)
		if raw.Number <= 0 || raw.ID <= 0 || raw.PullRequest != nil || refErr != nil || !sameRepository(ref.Repository, owner+"/"+repoName) {
			return nil, errors.New("github tracker: dependency marker matched an issue outside the expected repository")
		}
		out = append(out, dependencyIssueFromGH(raw))
	}
	return out, nil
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
	body, err := t.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/issues/%d/parent", owner, repoName, issue), nil)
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

// AddSubIssue adds a native GitHub parent edge without setting replace_parent.
func (t *Tracker) AddSubIssue(ctx context.Context, repo domain.TrackerRepo, parentIssue int, subIssueDatabaseID int64) error {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return err
	}
	if parentIssue <= 0 || subIssueDatabaseID <= 0 {
		return errors.New("github tracker: parent issue and sub-issue database id must be positive")
	}
	_, err = t.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/sub_issues", owner, repoName, parentIssue), struct {
		SubIssueID int64 `json:"sub_issue_id"`
	}{SubIssueID: subIssueDatabaseID})
	return err
}

// AddBlockedBy adds a native blocked-by edge using the GitHub issue database id.
func (t *Tracker) AddBlockedBy(ctx context.Context, repo domain.TrackerRepo, issue int, blockerDatabaseID int64) error {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return err
	}
	if issue <= 0 || blockerDatabaseID <= 0 {
		return errors.New("github tracker: issue and blocker database id must be positive")
	}
	_, err = t.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/dependencies/blocked_by", owner, repoName, issue), struct {
		IssueID int64 `json:"issue_id"`
	}{IssueID: blockerDatabaseID})
	return err
}

func validLogin(login string) bool {
	login = strings.TrimSpace(login)
	if login == "" || len(login) > 39 || strings.ContainsAny(login, " /\\\t\n\r") {
		return false
	}
	return true
}
