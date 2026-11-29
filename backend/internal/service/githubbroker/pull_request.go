package githubbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

const maxPRCreateBodyBytes = 64 << 10

type appActorResolver interface {
	AppActorLogin(context.Context) (string, error)
}

type githubPullRequest struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	User    struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

type githubPullRequestCreatePayload struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Draft bool   `json:"draft,omitempty"`
}

// CreatePullRequest is the broker's only worker PR-create operation. It binds
// the caller to the registered session, repo and worktree branch, uses a
// daemon-held Worker App token with pull_requests:write, recovers ambiguous
// creates by looking up the same head/base, and verifies the returned actor and
// repository facts before returning success.
func (b *Broker) CreatePullRequest(ctx context.Context, req PullRequestCreateRequest) (PullRequestCreateResponse, error) {
	result := "rejected"
	expectedActor, actualActor := "", ""
	if b == nil {
		return PullRequestCreateResponse{}, ErrDisabled
	}
	fullRepo, repoName, err := b.authorize(IssueRequest{
		SessionID: req.SessionID, BrokerToken: req.BrokerToken, Host: req.Host, Repository: req.Repository,
	})
	if err != nil {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, err
	}
	if !b.createPR {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, ErrDisabled
	}

	b.mu.RLock()
	grant := b.grants[req.SessionID]
	var binding RepositoryBranch
	if grant != nil {
		binding = grant.branches[strings.ToLower(fullRepo)]
	}
	checker := b.sessionActive
	b.mu.RUnlock()
	if checker != nil {
		active, checkErr := checker(ctx, req.SessionID)
		if checkErr != nil {
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			return PullRequestCreateResponse{}, fmt.Errorf("githubbroker: verify session state: %w", checkErr)
		}
		if !active {
			b.RevokeSession(req.SessionID)
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			return PullRequestCreateResponse{}, ErrUnauthorized
		}
	}
	if !validBranchName(binding.Head) {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, fmt.Errorf("%w: no branch is bound for %s", ErrForbiddenBranch, fullRepo)
	}
	head := binding.Head
	if requested := strings.TrimSpace(req.Head); requested != "" {
		requested = normalizeHeadSelector(requested, fullRepo)
		if requested != head {
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			return PullRequestCreateResponse{}, fmt.Errorf("%w: requested %q, expected %q", ErrForbiddenBranch, requested, head)
		}
	}
	base := strings.TrimSpace(req.Base)
	if base == "" {
		base = binding.Base
	}
	if !validBranchName(base) {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, fmt.Errorf("%w: base branch is required", ErrInvalidRequest)
	}
	title := strings.TrimSpace(req.Title)
	if title == "" || len(title) > 256 || strings.ContainsAny(title, "\r\n") || len(req.Body) > maxPRCreateBodyBytes {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, fmt.Errorf("%w: title is required (maximum 256 characters) and body must not exceed %d bytes", ErrInvalidRequest, maxPRCreateBodyBytes)
	}

	actorResolver, ok := b.provider.(appActorResolver)
	if !ok {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, errors.New("githubbroker: Worker App identity lookup is unavailable")
	}
	expectedActor, err = actorResolver.AppActorLogin(ctx)
	if err != nil || strings.TrimSpace(expectedActor) == "" {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		if err == nil {
			err = errors.New("empty Worker App actor")
		}
		return PullRequestCreateResponse{}, fmt.Errorf("githubbroker: resolve Worker App actor: %w", err)
	}

	b.createPRMu.Lock()
	defer b.createPRMu.Unlock()

	tokenReq := githubapp.ScopedTokenRequest{
		Repositories: []string{repoName},
		Permissions:  cloneMap(PullRequestCreatePermissions),
	}
	token, err := b.mintPRToken(ctx, tokenReq, fullRepo)
	if err != nil {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, err
	}
	prs, err := b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
	if isUnauthorizedAPI(err) {
		token, err = b.refreshPRToken(ctx, tokenReq, fullRepo)
		if err == nil {
			prs, err = b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
		}
	}
	if err != nil {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, err
	}
	if len(prs) > 0 {
		response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
		if verifyErr != nil {
			actualActor = pullRequestActor(prs)
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			return PullRequestCreateResponse{}, verifyErr
		}
		if !strings.EqualFold(response.State, "open") {
			result = "existing_non_open"
			b.logPRCreate(req, fullRepo, expectedActor, response.Author, result)
			return PullRequestCreateResponse{}, fmt.Errorf("%w: %s", ErrPullRequestConflict, response.State)
		}
		result = "existing"
		b.logPRCreate(req, fullRepo, expectedActor, response.Author, result)
		return response, nil
	}

	payload := githubPullRequestCreatePayload{Title: title, Body: req.Body, Head: head, Base: base, Draft: req.Draft}
	status, body, postErr := b.workerAPI(ctx, token, http.MethodPost, githubRepoPath(fullRepo)+"/pulls", payload)
	if postErr == nil && status == http.StatusUnauthorized {
		token, err = b.refreshPRToken(ctx, tokenReq, fullRepo)
		if err != nil {
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			return PullRequestCreateResponse{}, err
		}
		prs, err = b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
		if err == nil && len(prs) > 0 {
			response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
			if verifyErr == nil && strings.EqualFold(response.State, "open") {
				result = "recovered_after_auth_refresh"
				b.logPRCreate(req, fullRepo, expectedActor, response.Author, result)
				return response, nil
			}
			actualActor = pullRequestActor(prs)
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			if verifyErr != nil {
				return PullRequestCreateResponse{}, verifyErr
			}
			return PullRequestCreateResponse{}, fmt.Errorf("%w: %s", ErrPullRequestConflict, response.State)
		}
		if err != nil {
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			return PullRequestCreateResponse{}, err
		}
		status, body, postErr = b.workerAPI(ctx, token, http.MethodPost, githubRepoPath(fullRepo)+"/pulls", payload)
	}
	if postErr != nil || status != http.StatusCreated {
		// POST delivery can be ambiguous. Search before returning; never blindly
		// repeat a create after a timeout or server error.
		prs, lookupErr := b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
		if lookupErr == nil && len(prs) > 0 {
			response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
			if verifyErr != nil {
				actualActor = pullRequestActor(prs)
				b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
				return PullRequestCreateResponse{}, verifyErr
			}
			if strings.EqualFold(response.State, "open") {
				result = "recovered"
				b.logPRCreate(req, fullRepo, expectedActor, response.Author, result)
				return response, nil
			}
		}
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		if postErr != nil {
			return PullRequestCreateResponse{}, fmt.Errorf("githubbroker: create pull request request failed; recovery lookup did not find a matching PR: %w", postErr)
		}
		if lookupErr != nil {
			return PullRequestCreateResponse{}, fmt.Errorf("githubbroker: create pull request returned HTTP %d and recovery lookup failed: %w", status, lookupErr)
		}
		return PullRequestCreateResponse{}, fmt.Errorf("githubbroker: create pull request returned HTTP %d: %s", status, githubapp.Redact(githubErrorMessage(body)))
	}

	var created githubPullRequest
	if err := json.Unmarshal(body, &created); err != nil {
		// Treat a malformed success response as ambiguous and recover by lookup.
		prs, lookupErr := b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
		if lookupErr == nil && len(prs) > 0 {
			response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
			if verifyErr == nil && strings.EqualFold(response.State, "open") {
				result = "recovered"
				b.logPRCreate(req, fullRepo, expectedActor, response.Author, result)
				return response, nil
			}
			actualActor = pullRequestActor(prs)
			b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
			if verifyErr != nil {
				return PullRequestCreateResponse{}, verifyErr
			}
		}
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, fmt.Errorf("githubbroker: decode create pull request response: %w", err)
	}
	response, err := b.verifyPR([]githubPullRequest{created}, fullRepo, head, base, expectedActor, false)
	actualActor = created.User.Login
	if err != nil {
		b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
		return PullRequestCreateResponse{}, err
	}
	result = "created"
	b.logPRCreate(req, fullRepo, expectedActor, actualActor, result)
	return response, nil
}

func (b *Broker) mintPRToken(ctx context.Context, req githubapp.ScopedTokenRequest, fullRepo string) (string, error) {
	scoped, err := b.provider.MintScopedToken(ctx, req)
	if err != nil {
		return "", fmt.Errorf("githubbroker: mint Worker App PR token: %w", errors.New(githubapp.Redact(err.Error())))
	}
	if scoped.Token == "" || len(scoped.FullNames) != 1 || !strings.EqualFold(scoped.FullNames[0], fullRepo) {
		b.provider.InvalidateScopedToken(req)
		return "", fmt.Errorf("%w: Worker App token scope does not match repository %q", ErrForbiddenRepo, fullRepo)
	}
	return scoped.Token, nil
}

func (b *Broker) refreshPRToken(ctx context.Context, req githubapp.ScopedTokenRequest, fullRepo string) (string, error) {
	b.provider.InvalidateScopedToken(req)
	return b.mintPRToken(ctx, req, fullRepo)
}

func (b *Broker) findMatchingPullRequests(ctx context.Context, token, fullRepo, head, base string) ([]githubPullRequest, error) {
	owner := strings.SplitN(fullRepo, "/", 2)[0]
	query := url.Values{"state": []string{"all"}, "head": []string{owner + ":" + head}}
	if base != "" {
		query.Set("base", base)
	}
	status, body, err := b.workerAPI(ctx, token, http.MethodGet, githubRepoPath(fullRepo)+"/pulls?"+query.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("githubbroker: look up existing pull request: %w", err)
	}
	if status != http.StatusOK {
		return nil, apiStatusError("look up existing pull request", status, body)
	}
	var prs []githubPullRequest
	if err := json.Unmarshal(body, &prs); err != nil {
		return nil, fmt.Errorf("githubbroker: decode existing pull requests: %w", err)
	}
	matching := make([]githubPullRequest, 0, len(prs))
	for _, pr := range prs {
		if strings.EqualFold(pr.Head.Ref, head) && strings.EqualFold(pr.Base.Ref, base) {
			matching = append(matching, pr)
		}
	}
	if len(matching) > 1 {
		return nil, fmt.Errorf("%w: multiple pull requests match %s:%s to %s", ErrPullRequestMismatch, owner, head, base)
	}
	return matching, nil
}

func (b *Broker) verifyPR(prs []githubPullRequest, fullRepo, head, base, expectedActor string, existing bool) (PullRequestCreateResponse, error) {
	if len(prs) != 1 {
		return PullRequestCreateResponse{}, fmt.Errorf("%w: expected one PR, found %d", ErrPullRequestMismatch, len(prs))
	}
	pr := prs[0]
	actualActor := strings.TrimSpace(pr.User.Login)
	if !strings.EqualFold(actualActor, expectedActor) {
		return PullRequestCreateResponse{}, fmt.Errorf("%w: expected %q, got %q", ErrActorMismatch, expectedActor, actualActor)
	}
	baseRepo, headRepo := "", ""
	if pr.Base.Repo != nil {
		baseRepo = pr.Base.Repo.FullName
	}
	if pr.Head.Repo != nil {
		headRepo = pr.Head.Repo.FullName
	}
	if !strings.EqualFold(baseRepo, fullRepo) || !strings.EqualFold(headRepo, fullRepo) ||
		!strings.EqualFold(pr.Head.Ref, head) || !strings.EqualFold(pr.Base.Ref, base) || pr.Number <= 0 || strings.TrimSpace(pr.HTMLURL) == "" {
		return PullRequestCreateResponse{}, fmt.Errorf("%w: expected %s %s -> %s", ErrPullRequestMismatch, fullRepo, head, base)
	}
	return PullRequestCreateResponse{
		URL:        pr.HTMLURL,
		Number:     pr.Number,
		Repository: fullRepo,
		Head:       pr.Head.Ref,
		Base:       pr.Base.Ref,
		Author:     actualActor,
		State:      strings.ToLower(pr.State),
		Draft:      pr.Draft,
		Existing:   existing,
	}, nil
}

func (b *Broker) workerAPI(ctx context.Context, token, method, apiPath string, payload any) (int, []byte, error) {
	var body io.Reader = http.NoBody
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(encoded)
	}
	endpoint := strings.TrimRight(b.apiBaseURL, "/") + "/" + strings.TrimLeft(apiPath, "/")
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ao-agent-orchestrator/github-worker-pr")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("GitHub API request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read GitHub API response: %w", err)
	}
	return resp.StatusCode, responseBody, nil
}

func (b *Broker) logPRCreate(req PullRequestCreateRequest, repository, expectedActor, actualActor, result string) {
	if repository == "" {
		repository = "unresolved"
	}
	b.logger.Info("github worker pull request operation",
		"session", req.SessionID,
		"repository", repository,
		"operation", "create_pr",
		"credential_route", "worker_app_installation",
		"expected_actor", expectedActor,
		"actual_actor", actualActor,
		"result", result,
	)
}

func normalizeHeadSelector(raw, fullRepo string) string {
	owner := strings.SplitN(fullRepo, "/", 2)[0]
	if prefix, branch, ok := strings.Cut(strings.TrimSpace(raw), ":"); ok && strings.EqualFold(prefix, owner) {
		return branch
	}
	return strings.TrimSpace(raw)
}

func pullRequestActor(prs []githubPullRequest) string {
	if len(prs) == 1 {
		return strings.TrimSpace(prs[0].User.Login)
	}
	return ""
}

func githubRepoPath(fullRepo string) string {
	parts := strings.SplitN(fullRepo, "/", 2)
	return "repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1])
}

func isUnauthorizedAPI(err error) bool {
	var statusErr apiStatusErrorType
	return errors.As(err, &statusErr) && statusErr.status == http.StatusUnauthorized
}

type apiStatusErrorType struct {
	status  int
	message string
}

func (e apiStatusErrorType) Error() string { return e.message }

func apiStatusError(operation string, status int, body []byte) error {
	return apiStatusErrorType{status: status, message: fmt.Sprintf("githubbroker: %s returned HTTP %d: %s", operation, status, githubapp.Redact(githubErrorMessage(body)))}
}

func githubErrorMessage(body []byte) string {
	var response struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &response) == nil && strings.TrimSpace(response.Message) != "" {
		return strings.TrimSpace(response.Message)
	}
	return "GitHub API error"
}

func validBranchName(branch string) bool {
	if branch == "" || strings.TrimSpace(branch) != branch || strings.HasPrefix(branch, "-") || strings.HasSuffix(branch, ".") ||
		strings.ContainsAny(branch, "\x00\r\n\t ~^:?*[\\") || strings.Contains(branch, "..") || strings.Contains(branch, "//") || strings.Contains(branch, "@{") {
		return false
	}
	for _, component := range strings.Split(branch, "/") {
		if component == "" || component == "." || component == ".." || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return true
}

// NormalizeBaseBranchRef turns a stored Git ref into the short branch name a
// GitHub PR API request expects. "auto" means AO did not pin a base branch.
func NormalizeBaseBranchRef(raw string) string {
	base := strings.TrimSpace(raw)
	if base == "" || strings.EqualFold(base, domain.DefaultBranchAuto) {
		return ""
	}
	if strings.HasPrefix(base, "refs/remotes/") {
		parts := strings.SplitN(strings.TrimPrefix(base, "refs/remotes/"), "/", 2)
		if len(parts) == 2 {
			return parts[1]
		}
	}
	for _, prefix := range []string{"refs/heads/", "origin/"} {
		base = strings.TrimPrefix(base, prefix)
	}
	return base
}

func validateAPIBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("expected an absolute API origin")
	}
	for _, escaped := range strings.Split(strings.Trim(u.EscapedPath(), "/"), "/") {
		if escaped == "" {
			continue
		}
		component, err := url.PathUnescape(escaped)
		if err != nil || component == "." || component == ".." || strings.Contains(component, "/") || strings.Contains(component, "\\") {
			return errors.New("API base URL contains an unsafe path component")
		}
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		host := strings.ToLower(u.Hostname())
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return errors.New("HTTPS is required except for loopback test/development servers")
}
