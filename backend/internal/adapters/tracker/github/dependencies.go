package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const (
	dependencyPageSize = 100
	maxDependencyPages = 5
)

var (
	// ErrDependencyEndpointUnavailable indicates GitHub does not expose its native blocked-by endpoint for this repository.
	ErrDependencyEndpointUnavailable = errors.New("github tracker: native dependency endpoint unavailable")
	dependsOnLine                    = regexp.MustCompile(`(?im)^[ \t]*Depends[ \t]+on[ \t]+((?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?#[0-9]+)[ \t]*$`)
	dependsOnPrefix                  = regexp.MustCompile(`(?im)^[ \t]*Depends[ \t]+on\b`)
	closingIssueRef                  = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:es|ed)?|resolve[sd]?)\s+((?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?#[0-9]+)\b`)
)

type ghDependencyIssue struct {
	ID          int64            `json:"id"`
	Number      int              `json:"number"`
	Title       string           `json:"title"`
	Body        string           `json:"body"`
	State       string           `json:"state"`
	StateReason string           `json:"state_reason"`
	Repository  string           `json:"repository_url"`
	Assignees   []ghUser         `json:"assignees"`
	PullRequest *json.RawMessage `json:"pull_request,omitempty"`
	UpdatedAt   time.Time        `json:"updated_at"`
}

type ghTimelineEvent struct {
	Event  string `json:"event"`
	Source struct {
		Issue ghDependencyIssue `json:"issue"`
	} `json:"source"`
}

type ghPullRequest struct {
	Number         int    `json:"number"`
	State          string `json:"state"`
	Body           string `json:"body"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Base           struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

type ghRepository struct {
	DefaultBranch string `json:"default_branch"`
}

type ghPullRequestReference struct {
	repository string
	number     int
	linked     bool
}

var (
	_ ports.GitHubDependencyTracker = (*Tracker)(nil)
	_ ports.GitHubIssueChangeFeed   = (*Tracker)(nil)
)

// ListIssueChangesSince pages GitHub's repository issue list (issues and pull
// requests, oldest update first) from since. More than maxDependencyPages
// pages returns ports.ErrIssueChangeFeedOverflow rather than a partial feed.
func (t *Tracker) ListIssueChangesSince(ctx context.Context, repo domain.TrackerRepo, since time.Time) ([]ports.GitHubIssueChange, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("state", "all")
	query.Set("sort", "updated")
	query.Set("direction", "asc")
	query.Set("per_page", strconv.Itoa(dependencyPageSize))
	query.Set("since", since.UTC().Format(time.RFC3339))
	path := fmt.Sprintf("/repos/%s/%s/issues?%s", owner, repoName, query.Encode())
	repository := owner + "/" + repoName
	var out []ports.GitHubIssueChange
	for page := 0; path != ""; page++ {
		if page >= maxDependencyPages {
			return nil, ports.ErrIssueChangeFeedOverflow
		}
		body, next, notModified, err := t.dependencyGET(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("github tracker: list issue changes for %s: %w", repository, err)
		}
		if notModified {
			return nil, fmt.Errorf("github tracker: unexpected 304 for uncached issue change feed")
		}
		var raw []ghDependencyIssue
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("github tracker: decode issue change feed: %w", err)
		}
		for _, item := range raw {
			if item.Number <= 0 {
				return nil, fmt.Errorf("github tracker: issue change feed returned an incomplete item")
			}
			change := ports.GitHubIssueChange{Number: item.Number, IsPullRequest: item.PullRequest != nil, UpdatedAt: item.UpdatedAt}
			if change.IsPullRequest {
				change.ClosesIssues = closingIssueNumbersInRepo(item.Body, repository)
			}
			out = append(out, change)
		}
		path = next
	}
	return out, nil
}

// closingIssueNumbersInRepo returns same-repository issues a pull request body
// references with a closing keyword.
func closingIssueNumbersInRepo(body, repository string) []int {
	seen := make(map[int]bool)
	var out []int
	for _, match := range closingIssueRef.FindAllStringSubmatch(body, -1) {
		repoPart, numberPart, _ := strings.Cut(match[1], "#")
		if repoPart != "" && !sameRepository(repoPart, repository) {
			continue
		}
		number, err := strconv.Atoi(numberPart)
		if err == nil && number > 0 && !seen[number] {
			seen[number] = true
			out = append(out, number)
		}
	}
	sort.Ints(out)
	return out
}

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

// GetDependencyIssue fetches one issue's current state and repository identity.
func (t *Tracker) GetDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int) (ports.GitHubDependencyIssue, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	raw, err := t.getDependencyIssue(ctx, owner, repoName, issue)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	return dependencyIssueFromGH(raw), nil
}

func (t *Tracker) getDependencyIssue(ctx context.Context, owner, repo string, issue int) (ghDependencyIssue, error) {
	if issue <= 0 {
		return ghDependencyIssue{}, fmt.Errorf("github tracker: issue number must be positive")
	}
	body, _, _, err := t.dependencyGET(ctx, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, repo, issue))
	if err != nil {
		return ghDependencyIssue{}, err
	}
	var raw ghDependencyIssue
	if err := json.Unmarshal(body, &raw); err != nil {
		return ghDependencyIssue{}, fmt.Errorf("github tracker: decode dependency issue: %w", err)
	}
	if raw.Number != issue {
		return ghDependencyIssue{}, fmt.Errorf("github tracker: issue response number %d does not match requested issue %d", raw.Number, issue)
	}
	ref, err := dependencyRef(raw.Repository, raw.Number)
	if err != nil || !sameRepository(ref.Repository, owner+"/"+repo) {
		return ghDependencyIssue{}, fmt.Errorf("github tracker: issue %s/%s#%d returned an unexpected or incomplete repository", owner, repo, issue)
	}
	return raw, nil
}

// ObserveDependencyIssue fetches the issue, native blocked-by links, and
// current completion evidence. A successful native dependency response is
// authoritative, including an empty list. The explicit "Depends on #N" body
// syntax is used only when GitHub reports the native endpoint as Gone (410).
func (t *Tracker) ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int, expectedBase string) (ports.GitHubDependencyObservation, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	raw, err := t.getDependencyIssue(ctx, owner, repoName, issue)
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	blockedBy, err := t.listBlockedBy(ctx, owner, repoName, issue)
	if errors.Is(err, ErrDependencyEndpointUnavailable) {
		blockedBy, err = parseBodyDependencies(owner+"/"+repoName, raw.Body)
	}
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	if expectedBase == "" {
		expectedBase, err = t.DefaultBranch(ctx, repo)
		if err != nil {
			return ports.GitHubDependencyObservation{}, err
		}
	}
	completion, err := t.completionEvidence(ctx, owner, repoName, issue, raw, expectedBase)
	if err != nil {
		return ports.GitHubDependencyObservation{}, err
	}
	return ports.GitHubDependencyObservation{
		Issue:      dependencyIssueFromGH(raw),
		BlockedBy:  dedupeDependencyRefs(blockedBy),
		Completion: completion,
	}, nil
}

// dependencyGET performs one idempotent dependency read. A gateway failure
// (502/503/504) or connection error is retried exactly once after
// transientRetryDelay. Rate limits, auth and permission failures, 404/410,
// and context cancellation or expiry are never retried, so the request
// stream stays bounded and the caller's budget is respected.
func (t *Tracker) dependencyGET(ctx context.Context, path string) ([]byte, string, bool, error) {
	body, _, next, notModified, err := t.roundTrip(ctx, http.MethodGet, path, nil, "")
	if err == nil || !isTransientDependencyError(err) || ctx.Err() != nil {
		return body, next, notModified, err
	}
	if t.transientRetryDelay > 0 {
		timer := time.NewTimer(t.transientRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, "", false, err
		case <-timer.C:
		}
	}
	body, _, next, notModified, err = t.roundTrip(ctx, http.MethodGet, path, nil, "")
	return body, next, notModified, err
}

func isTransientDependencyError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var status *statusError
	if errors.As(err, &status) {
		return status.code == http.StatusBadGateway || status.code == http.StatusServiceUnavailable || status.code == http.StatusGatewayTimeout
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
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

// DefaultBranch returns the repository's configured default branch.
func (t *Tracker) DefaultBranch(ctx context.Context, repo domain.TrackerRepo) (string, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return "", err
	}
	body, err := t.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, repoName), nil)
	if err != nil {
		return "", err
	}
	var raw ghRepository
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", fmt.Errorf("github tracker: decode repository default branch: %w", err)
	}
	branch := strings.TrimSpace(raw.DefaultBranch)
	if branch == "" || strings.ContainsAny(branch, " \t\n\r") {
		return "", fmt.Errorf("github tracker: repository %s/%s has no valid default branch", owner, repoName)
	}
	return branch, nil
}

// ValidateAssignee confirms GitHub permits the login to be assigned in the repository.
func (t *Tracker) ValidateAssignee(ctx context.Context, repo domain.TrackerRepo, login string) error {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return err
	}
	login = strings.TrimSpace(login)
	if login == "" || strings.ContainsAny(login, " /\\\t\n\r") {
		return fmt.Errorf("github tracker: invalid release assignee login")
	}
	path := fmt.Sprintf("/repos/%s/%s/assignees/%s", owner, repoName, url.PathEscape(login))
	if _, err := t.do(ctx, http.MethodGet, path, nil); err != nil {
		return fmt.Errorf("github tracker: release assignee %q is not assignable in %s/%s: %w", login, owner, repoName, err)
	}
	return nil
}

// AddAssignee uses GitHub's additive assignees endpoint and returns the
// server-confirmed assignee set. It never replaces existing assignees.
func (t *Tracker) AddAssignee(ctx context.Context, repo domain.TrackerRepo, issue int, login string) (ports.GitHubDependencyIssue, error) {
	owner, repoName, err := trackerRepoParts(repo)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	login = strings.TrimSpace(login)
	if issue <= 0 || login == "" || strings.ContainsAny(login, " /\\\t\n\r") {
		return ports.GitHubDependencyIssue{}, fmt.Errorf("github tracker: invalid issue number or assignee")
	}
	body, err := t.do(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/%s/issues/%d/assignees", owner, repoName, issue),
		struct {
			Assignees []string `json:"assignees"`
		}{Assignees: []string{login}},
	)
	if err != nil {
		return ports.GitHubDependencyIssue{}, err
	}
	var raw ghDependencyIssue
	if err := json.Unmarshal(body, &raw); err != nil {
		return ports.GitHubDependencyIssue{}, fmt.Errorf("github tracker: decode assignment response: %w", err)
	}
	if raw.Number != issue || !containsLogin(raw.Assignees, login) {
		return ports.GitHubDependencyIssue{}, fmt.Errorf("github tracker: assignment response did not confirm %q on issue %d", login, issue)
	}
	return dependencyIssueFromGH(raw), nil
}

func (t *Tracker) completionEvidence(ctx context.Context, owner, repo string, issue int, raw ghDependencyIssue, expectedBase string) (ports.GitHubCompletionEvidence, error) {
	if strings.TrimSpace(expectedBase) == "" {
		return ports.GitHubCompletionEvidence{}, fmt.Errorf("github tracker: expected target branch is unknown")
	}
	refs, err := t.pullRequestReferences(ctx, owner, repo, issue)
	if err != nil {
		return ports.GitHubCompletionEvidence{}, err
	}
	if len(refs) == 0 {
		return noPRCompletionEvidence(raw), nil
	}

	var closing []ghPullRequest
	hadDisconnectedClosingReference := false
	for _, reference := range refs {
		prOwner, prRepo, err := parseGitHubRepo(reference.repository)
		if err != nil {
			return ports.GitHubCompletionEvidence{}, fmt.Errorf("github tracker: invalid pull request reference repository %q: %w", reference.repository, err)
		}
		body, _, _, err := t.dependencyGET(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d", prOwner, prRepo, reference.number))
		if err != nil {
			return ports.GitHubCompletionEvidence{}, fmt.Errorf("github tracker: read referenced pull request %s/%s#%d: %w", prOwner, prRepo, reference.number, err)
		}
		var pr ghPullRequest
		if err := json.Unmarshal(body, &pr); err != nil {
			return ports.GitHubCompletionEvidence{}, fmt.Errorf("github tracker: decode referenced pull request: %w", err)
		}
		if pr.Number != reference.number {
			return ports.GitHubCompletionEvidence{}, fmt.Errorf("github tracker: pull request response number does not match %d", reference.number)
		}
		targetRepository := owner + "/" + repo
		defaultRepository := strings.TrimSpace(pr.Base.Repo.FullName)
		if defaultRepository == "" {
			// Preserve fail-closed behavior for a PR with a missing base when its
			// body purports to close this issue; the base is validated below.
			defaultRepository = targetRepository
		}
		if !closesIssueReferenceInRepo(pr.Body, targetRepository, defaultRepository, issue) {
			continue
		}
		if !reference.linked {
			hadDisconnectedClosingReference = true
			continue
		}
		closing = append(closing, pr)
	}
	if len(closing) != 1 {
		if hadDisconnectedClosingReference && len(closing) == 0 {
			return ports.GitHubCompletionEvidence{Error: "issue has no current linked pull request but has pull request reference history"}, nil
		}
		if len(closing) > 1 {
			return ports.GitHubCompletionEvidence{Error: "multiple pull requests claim to close this issue"}, nil
		}
		return noPRCompletionEvidence(raw), nil
	}
	pr := closing[0]
	if !sameRepository(pr.Base.Repo.FullName, owner+"/"+repo) {
		return ports.GitHubCompletionEvidence{Error: "linked pull request targets a different repository"}, nil
	}
	if pr.Base.Ref != expectedBase {
		return ports.GitHubCompletionEvidence{Error: fmt.Sprintf("linked pull request targets %q, expected %q", pr.Base.Ref, expectedBase), PRNumber: pr.Number}, nil
	}
	if pr.Merged {
		if !validCommitSHA(pr.MergeCommitSHA) {
			return ports.GitHubCompletionEvidence{Error: "merged linked pull request has no valid merge commit SHA", PRNumber: pr.Number}, nil
		}
		if !strings.EqualFold(raw.State, "closed") {
			return ports.GitHubCompletionEvidence{Error: "issue is currently open after its linked pull request merged; completion was invalidated or the evidence is inconsistent", PRNumber: pr.Number}, nil
		}
		if raw.StateReason != "" && !strings.EqualFold(raw.StateReason, "completed") {
			return ports.GitHubCompletionEvidence{Error: fmt.Sprintf("issue is closed with reason %q despite a merged linked pull request", raw.StateReason), PRNumber: pr.Number}, nil
		}
		return ports.GitHubCompletionEvidence{Completed: true, Reason: "linked pull request merged into expected base", PRNumber: pr.Number, MergeCommitSHA: strings.ToLower(pr.MergeCommitSHA)}, nil
	}
	if strings.EqualFold(pr.State, "open") {
		return ports.GitHubCompletionEvidence{Running: true, Reason: "linked pull request is still open", PRNumber: pr.Number}, nil
	}
	return ports.GitHubCompletionEvidence{Error: "linked pull request closed without merging", PRNumber: pr.Number}, nil
}

func (t *Tracker) pullRequestReferences(ctx context.Context, owner, repo string, issue int) ([]ghPullRequestReference, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/timeline?per_page=%d", owner, repo, issue, dependencyPageSize)
	refs := make(map[string]ghPullRequestReference)
	for page := 0; path != ""; page++ {
		if page >= maxDependencyPages {
			return nil, fmt.Errorf("github tracker: issue timeline pagination exceeded %d pages", maxDependencyPages)
		}
		body, next, notModified, err := t.dependencyGET(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("github tracker: list timeline for %s/%s#%d: %w", owner, repo, issue, err)
		}
		if notModified {
			return nil, fmt.Errorf("github tracker: unexpected 304 for uncached issue timeline")
		}
		var events []ghTimelineEvent
		if err := json.Unmarshal(body, &events); err != nil {
			return nil, fmt.Errorf("github tracker: decode issue timeline: %w", err)
		}
		for _, event := range events {
			if event.Event != "cross-referenced" && event.Event != "disconnected" {
				continue
			}
			source := event.Source.Issue
			if source.PullRequest == nil || source.Number <= 0 {
				continue
			}
			ref, err := dependencyRef(source.Repository, source.Number)
			if err != nil {
				return nil, fmt.Errorf("github tracker: incomplete pull request reference for %s/%s#%d: %w", owner, repo, issue, err)
			}
			key := strings.ToLower(ref.Repository) + "#" + strconv.Itoa(ref.Number)
			reference := ghPullRequestReference{repository: ref.Repository, number: ref.Number}
			if event.Event == "disconnected" {
				refs[key] = reference
			} else {
				reference.linked = true
				refs[key] = reference
			}
		}
		path = next
	}
	out := make([]ghPullRequestReference, 0, len(refs))
	for _, reference := range refs {
		out = append(out, reference)
	}
	sort.Slice(out, func(i, j int) bool {
		if !strings.EqualFold(out[i].repository, out[j].repository) {
			return strings.ToLower(out[i].repository) < strings.ToLower(out[j].repository)
		}
		return out[i].number < out[j].number
	})
	return out, nil
}

func parseBodyDependencies(repository, body string) ([]ports.GitHubIssueReference, error) {
	repoOwner, repoName, err := parseGitHubRepo(repository)
	if err != nil {
		return nil, err
	}
	defaultRepo := repoOwner + "/" + repoName
	refs := make([]ports.GitHubIssueReference, 0)
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !dependsOnPrefix.MatchString(line) {
			continue
		}
		match := dependsOnLine.FindStringSubmatch(line)
		if len(match) != 2 {
			return nil, fmt.Errorf("github tracker: malformed Depends on relationship %q", strings.TrimSpace(line))
		}
		repoPart, numberPart, _ := strings.Cut(match[1], "#")
		if repoPart == "" {
			repoPart = defaultRepo
		} else {
			owner, name, err := parseGitHubRepo(repoPart)
			if err != nil {
				return nil, fmt.Errorf("github tracker: malformed Depends on reference %q: %w", match[1], err)
			}
			repoPart = owner + "/" + name
		}
		number, err := strconv.Atoi(numberPart)
		if err != nil || number <= 0 {
			return nil, fmt.Errorf("github tracker: malformed Depends on issue number %q", numberPart)
		}
		refs = append(refs, ports.GitHubIssueReference{Repository: repoPart, Number: number})
	}
	return dedupeDependencyRefs(refs), nil
}

func closesIssueReferenceInRepo(body, issueRepository, defaultRepository string, issue int) bool {
	for _, match := range closingIssueRef.FindAllStringSubmatch(body, -1) {
		repoPart, numberPart, _ := strings.Cut(match[1], "#")
		if repoPart == "" {
			repoPart = defaultRepository
		} else {
			owner, repo, err := parseGitHubRepo(repoPart)
			if err != nil {
				continue
			}
			repoPart = owner + "/" + repo
		}
		if !sameRepository(repoPart, issueRepository) {
			continue
		}
		number, err := strconv.Atoi(numberPart)
		if err == nil && number == issue {
			return true
		}
	}
	return false
}

func noPRCompletionEvidence(raw ghDependencyIssue) ports.GitHubCompletionEvidence {
	switch {
	case strings.EqualFold(raw.State, "open"):
		return ports.GitHubCompletionEvidence{Reason: "issue is open with no linked implementation PR"}
	case strings.EqualFold(raw.State, "closed") && strings.EqualFold(raw.StateReason, "completed"):
		return ports.GitHubCompletionEvidence{Completed: true, Reason: "issue closed as completed without a linked PR"}
	case strings.EqualFold(raw.State, "closed") && strings.EqualFold(raw.StateReason, "not_planned"):
		return ports.GitHubCompletionEvidence{Error: "issue closed as not planned"}
	default:
		return ports.GitHubCompletionEvidence{Error: "issue has an unknown state or completion reason"}
	}
}

func dependencyRef(repositoryURL string, number int) (ports.GitHubIssueReference, error) {
	if number <= 0 {
		return ports.GitHubIssueReference{}, fmt.Errorf("issue number must be positive")
	}
	u, err := url.Parse(strings.TrimSpace(repositoryURL))
	if err != nil || u.Path == "" {
		return ports.GitHubIssueReference{}, fmt.Errorf("repository URL is missing or malformed")
	}
	path := strings.Trim(u.Path, "/")
	if index := strings.Index(path, "/repos/"); index >= 0 {
		path = path[index+len("/repos/"):]
	} else {
		path = strings.TrimPrefix(path, "repos/")
	}
	owner, repo, err := parseGitHubRepo(path)
	if err != nil {
		return ports.GitHubIssueReference{}, fmt.Errorf("invalid repository URL: %w", err)
	}
	return ports.GitHubIssueReference{Repository: owner + "/" + repo, Number: number}, nil
}

func dependencyIssueFromGH(raw ghDependencyIssue) ports.GitHubDependencyIssue {
	assignees := make([]string, 0, len(raw.Assignees))
	for _, assignee := range raw.Assignees {
		if login := strings.TrimSpace(assignee.Login); login != "" {
			assignees = append(assignees, login)
		}
	}
	return ports.GitHubDependencyIssue{Number: raw.Number, DatabaseID: raw.ID, Title: raw.Title, Body: raw.Body, State: raw.State, StateReason: raw.StateReason, Assignees: assignees, IsPullRequest: raw.PullRequest != nil, UpdatedAt: raw.UpdatedAt}
}

func trackerRepoParts(repo domain.TrackerRepo) (string, string, error) {
	if repo.Provider != domain.TrackerProviderGitHub {
		return "", "", fmt.Errorf("%w: provider=%q", ErrWrongProvider, repo.Provider)
	}
	return parseGitHubRepo(repo.Native)
}

func sameRepository(a, b string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(a), "/"), strings.Trim(strings.TrimSpace(b), "/"))
}

func dedupeDependencyRefs(refs []ports.GitHubIssueReference) []ports.GitHubIssueReference {
	seen := make(map[string]bool, len(refs))
	out := make([]ports.GitHubIssueReference, 0, len(refs))
	for _, ref := range refs {
		key := strings.ToLower(ref.Repository) + "#" + strconv.Itoa(ref.Number)
		if !seen[key] {
			seen[key] = true
			out = append(out, ref)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !strings.EqualFold(out[i].Repository, out[j].Repository) {
			return strings.ToLower(out[i].Repository) < strings.ToLower(out[j].Repository)
		}
		return out[i].Number < out[j].Number
	})
	return out
}

func containsLogin(users []ghUser, login string) bool {
	for _, user := range users {
		if strings.EqualFold(strings.TrimSpace(user.Login), login) {
			return true
		}
	}
	return false
}

func validCommitSHA(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, r := range value {
		isHex := r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F'
		if !isHex {
			return false
		}
	}
	return true
}
