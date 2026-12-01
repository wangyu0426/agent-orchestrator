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

// PRCreateError carries structured, redacted rejection metadata so HTTP and CLI
// layers can distinguish local branch/session rejections from token mint and
// upstream GitHub API failures without leaking secrets.
type PRCreateError struct {
	Stage          string
	Code           string
	AuthorizedHead string
	RequestedHead  string
	Err            error
}

func (e *PRCreateError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *PRCreateError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type prCreateLogFields struct {
	sessionID      domain.SessionID
	repository     string
	stage          string
	code           string
	reason         string
	authorizedHead string
	requestedHead  string
	base           string
	expectedActor  string
	actualActor    string
	result         string
}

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
	if b == nil {
		return PullRequestCreateResponse{}, ErrDisabled
	}
	logFields := prCreateLogFields{
		sessionID:     req.SessionID,
		requestedHead: strings.TrimSpace(req.Head),
		base:          strings.TrimSpace(req.Base),
		result:        "rejected",
	}
	reject := func(stage, code string, err error) (PullRequestCreateResponse, error) {
		logFields.stage = stage
		logFields.code = code
		if err != nil {
			logFields.reason = githubapp.Redact(err.Error())
		}
		b.logPRCreate(logFields)
		return PullRequestCreateResponse{}, &PRCreateError{
			Stage:          stage,
			Code:           code,
			AuthorizedHead: logFields.authorizedHead,
			RequestedHead:  logFields.requestedHead,
			Err:            err,
		}
	}

	b.createPRMu.Lock()
	defer b.createPRMu.Unlock()

	_, fullRepo, repoName, err := b.authorize(IssueRequest{
		SessionID: req.SessionID, BrokerToken: req.BrokerToken, Host: req.Host, Repository: req.Repository,
	})
	logFields.repository = fullRepo
	if err != nil {
		return reject("auth", authErrorCode(err), err)
	}
	if !b.createPR {
		return reject("auth", "GITHUB_BROKER_DISABLED", ErrDisabled)
	}

	repoKey := strings.ToLower(fullRepo)
	binding, checker, branchResolver := b.snapshotPRBinding(req.SessionID, repoKey)
	if checker != nil {
		active, checkErr := checker(ctx, req.SessionID)
		if checkErr != nil {
			return reject("session_state", "GITHUB_BROKER_SESSION_LOOKUP_FAILED", fmt.Errorf("githubbroker: verify session state: %w", checkErr))
		}
		if !active {
			b.RevokeSession(req.SessionID)
			return reject("session_state", "GITHUB_BROKER_UNAUTHORIZED", ErrUnauthorized)
		}
	}

	// Always validate against the current durable branch binding when a resolver
	// is configured so stale grant snapshots can never authorize publication.
	if branchResolver != nil {
		if syncErr := b.SyncSessionBranches(ctx, req.SessionID); syncErr != nil {
			return reject("branch_binding", "GITHUB_BROKER_BRANCH_FORBIDDEN", fmt.Errorf("%w: refresh durable branch binding for %s: %v", ErrForbiddenBranch, fullRepo, githubapp.Redact(syncErr.Error())))
		}
		binding, _, _ = b.snapshotPRBinding(req.SessionID, repoKey)
	}
	logFields.authorizedHead = binding.Head
	if !validBranchName(binding.Head) {
		return reject("branch_binding", "GITHUB_BROKER_BRANCH_BINDING_MISSING", fmt.Errorf("%w: no branch is bound for %s; ensure the session worktree branch is persisted before publishing", ErrForbiddenBranch, fullRepo))
	}

	head := binding.Head
	if requested := strings.TrimSpace(req.Head); requested != "" {
		requested = normalizeHeadSelector(requested, fullRepo)
		logFields.requestedHead = requested
		if requested != head {
			return reject("branch_binding", "GITHUB_BROKER_BRANCH_FORBIDDEN", fmt.Errorf("%w: requested %q, expected %q", ErrForbiddenBranch, requested, head))
		}
	}

	base := strings.TrimSpace(req.Base)
	if base == "" {
		base = binding.Base
	} else if binding.Base == "" {
		logFields.base = base
		return reject("branch_binding", "GITHUB_BROKER_BASE_FORBIDDEN", fmt.Errorf("%w: explicit base %q is not allowed when no durable base branch is pinned for %s", ErrForbiddenBranch, base, fullRepo))
	} else if base != binding.Base {
		logFields.base = base
		return reject("branch_binding", "GITHUB_BROKER_BASE_FORBIDDEN", fmt.Errorf("%w: requested base %q does not match pinned base %q", ErrForbiddenBranch, base, binding.Base))
	}
	logFields.base = base
	if !validBranchName(base) {
		return reject("request_validation", "GITHUB_BROKER_INVALID_REQUEST", fmt.Errorf("%w: base branch is required", ErrInvalidRequest))
	}
	title := strings.TrimSpace(req.Title)
	if title == "" || len(title) > 256 || strings.ContainsAny(title, "\r\n") || len(req.Body) > maxPRCreateBodyBytes {
		return reject("request_validation", "GITHUB_BROKER_INVALID_REQUEST", fmt.Errorf("%w: title is required (maximum 256 characters) and body must not exceed %d bytes", ErrInvalidRequest, maxPRCreateBodyBytes))
	}

	actorResolver, ok := b.provider.(appActorResolver)
	if !ok {
		return reject("actor_resolution", "GITHUB_BROKER_ACTOR_RESOLUTION_FAILED", errors.New("githubbroker: Worker App identity lookup is unavailable"))
	}
	expectedActor, err := actorResolver.AppActorLogin(ctx)
	logFields.expectedActor = expectedActor
	if err != nil || strings.TrimSpace(expectedActor) == "" {
		if err == nil {
			err = errors.New("empty Worker App actor")
		}
		return reject("actor_resolution", "GITHUB_BROKER_ACTOR_RESOLUTION_FAILED", fmt.Errorf("githubbroker: resolve Worker App actor: %w", err))
	}

	tokenReq := githubapp.ScopedTokenRequest{
		Repositories: []string{repoName},
		Permissions:  cloneMap(PullRequestCreatePermissions),
	}
	token, err := b.mintPRToken(ctx, tokenReq, fullRepo)
	if err != nil {
		return reject("token_mint", tokenMintErrorCode(err), err)
	}
	prs, err := b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
	if isUnauthorizedAPI(err) {
		token, err = b.refreshPRToken(ctx, tokenReq, fullRepo)
		if err != nil {
			return reject("token_mint", tokenMintErrorCode(err), err)
		}
		prs, err = b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
	}
	if err != nil {
		return reject("github_api", githubAPIErrorCode(err), err)
	}
	if len(prs) > 0 {
		response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
		if verifyErr != nil {
			logFields.actualActor = pullRequestActor(prs)
			return reject("pr_verification", prVerifyErrorCode(verifyErr), verifyErr)
		}
		if !strings.EqualFold(response.State, "open") {
			logFields.result = "existing_non_open"
			logFields.actualActor = response.Author
			return reject("pr_verification", "GITHUB_BROKER_PULL_REQUEST_CONFLICT", fmt.Errorf("%w: %s", ErrPullRequestConflict, response.State))
		}
		logFields.stage = "complete"
		logFields.result = "existing"
		logFields.actualActor = response.Author
		b.logPRCreate(logFields)
		return response, nil
	}

	// Revalidate current capability, session liveness, and durable branch binding
	// immediately before POST so concurrent revocation, replacement, or rename
	// during upstream lookup cannot authorize a stale PR creation.
	if stage, code, revalErr := b.revalidatePRAuthorization(ctx, req, fullRepo, head, base); revalErr != nil {
		return reject(stage, code, revalErr)
	}

	payload := githubPullRequestCreatePayload{Title: title, Body: req.Body, Head: head, Base: base, Draft: req.Draft}
	status, body, postErr := b.workerAPI(ctx, token, http.MethodPost, githubRepoPath(fullRepo)+"/pulls", payload)
	if postErr == nil && status == http.StatusUnauthorized {
		if stage, code, revalErr := b.revalidatePRAuthorization(ctx, req, fullRepo, head, base); revalErr != nil {
			return reject(stage, code, revalErr)
		}
		token, err = b.refreshPRToken(ctx, tokenReq, fullRepo)
		if err != nil {
			return reject("token_mint", tokenMintErrorCode(err), err)
		}
		prs, err = b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
		if err == nil && len(prs) > 0 {
			response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
			if verifyErr == nil && strings.EqualFold(response.State, "open") {
				logFields.stage = "complete"
				logFields.result = "recovered_after_auth_refresh"
				logFields.actualActor = response.Author
				b.logPRCreate(logFields)
				return response, nil
			}
			logFields.actualActor = pullRequestActor(prs)
			if verifyErr != nil {
				return reject("pr_verification", prVerifyErrorCode(verifyErr), verifyErr)
			}
			return reject("pr_verification", "GITHUB_BROKER_PULL_REQUEST_CONFLICT", fmt.Errorf("%w: %s", ErrPullRequestConflict, response.State))
		}
		if err != nil {
			return reject("github_api", githubAPIErrorCode(err), err)
		}
		if stage, code, revalErr := b.revalidatePRAuthorization(ctx, req, fullRepo, head, base); revalErr != nil {
			return reject(stage, code, revalErr)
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
				logFields.actualActor = pullRequestActor(prs)
				return reject("pr_verification", prVerifyErrorCode(verifyErr), verifyErr)
			}
			if strings.EqualFold(response.State, "open") {
				logFields.stage = "complete"
				logFields.result = "recovered"
				logFields.actualActor = response.Author
				b.logPRCreate(logFields)
				return response, nil
			}
		}
		if postErr != nil {
			return reject("github_api", "GITHUB_BROKER_GITHUB_API_FAILED", fmt.Errorf("githubbroker: create pull request request failed; recovery lookup did not find a matching PR: %w", postErr))
		}
		if lookupErr != nil {
			return reject("github_api", "GITHUB_BROKER_GITHUB_API_FAILED", fmt.Errorf("githubbroker: create pull request returned HTTP %d and recovery lookup failed: %w", status, lookupErr))
		}
		return reject("github_api", "GITHUB_BROKER_GITHUB_API_FAILED", fmt.Errorf("githubbroker: create pull request returned HTTP %d: %s", status, githubapp.Redact(githubErrorMessage(body))))
	}

	var created githubPullRequest
	if err := json.Unmarshal(body, &created); err != nil {
		// Treat a malformed success response as ambiguous and recover by lookup.
		prs, lookupErr := b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
		if lookupErr == nil && len(prs) > 0 {
			response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
			if verifyErr == nil && strings.EqualFold(response.State, "open") {
				logFields.stage = "complete"
				logFields.result = "recovered"
				logFields.actualActor = response.Author
				b.logPRCreate(logFields)
				return response, nil
			}
			logFields.actualActor = pullRequestActor(prs)
			if verifyErr != nil {
				return reject("pr_verification", prVerifyErrorCode(verifyErr), verifyErr)
			}
		}
		return reject("github_api", "GITHUB_BROKER_GITHUB_API_FAILED", fmt.Errorf("githubbroker: decode create pull request response: %w", err))
	}
	response, err := b.verifyPR([]githubPullRequest{created}, fullRepo, head, base, expectedActor, false)
	logFields.actualActor = created.User.Login
	if err != nil {
		return reject("pr_verification", prVerifyErrorCode(err), err)
	}
	logFields.stage = "complete"
	logFields.result = "created"
	b.logPRCreate(logFields)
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
		if pr.Head.Ref == head && pr.Base.Ref == base {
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
		pr.Head.Ref != head || pr.Base.Ref != base || pr.Number <= 0 || strings.TrimSpace(pr.HTMLURL) == "" {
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

func (b *Broker) revalidatePRAuthorization(ctx context.Context, req PullRequestCreateRequest, fullRepo, head, base string) (stage, code string, err error) {
	if _, _, _, err = b.authorize(IssueRequest{
		SessionID: req.SessionID, BrokerToken: req.BrokerToken, Host: req.Host, Repository: fullRepo,
	}); err != nil {
		return "auth", authErrorCode(err), err
	}
	repoKey := strings.ToLower(fullRepo)
	binding, checker, branchResolver := b.snapshotPRBinding(req.SessionID, repoKey)
	if checker != nil {
		active, checkErr := checker(ctx, req.SessionID)
		if checkErr != nil {
			return "session_state", "GITHUB_BROKER_SESSION_LOOKUP_FAILED", fmt.Errorf("githubbroker: verify session state: %w", checkErr)
		}
		if !active {
			b.RevokeSession(req.SessionID)
			return "session_state", "GITHUB_BROKER_UNAUTHORIZED", ErrUnauthorized
		}
	}
	if branchResolver != nil {
		if syncErr := b.SyncSessionBranches(ctx, req.SessionID); syncErr != nil {
			return "branch_binding", "GITHUB_BROKER_BRANCH_FORBIDDEN", fmt.Errorf("%w: refresh durable branch binding for %s: %v", ErrForbiddenBranch, fullRepo, githubapp.Redact(syncErr.Error()))
		}
		binding, _, _ = b.snapshotPRBinding(req.SessionID, repoKey)
	}
	if !validBranchName(binding.Head) {
		return "branch_binding", "GITHUB_BROKER_BRANCH_BINDING_MISSING", fmt.Errorf("%w: no branch is bound for %s", ErrForbiddenBranch, fullRepo)
	}
	if binding.Head != head {
		return "branch_binding", "GITHUB_BROKER_BRANCH_FORBIDDEN", fmt.Errorf("%w: requested %q, expected %q", ErrForbiddenBranch, head, binding.Head)
	}
	if binding.Base == "" {
		return "branch_binding", "GITHUB_BROKER_BASE_FORBIDDEN", fmt.Errorf("%w: durable base branch is no longer pinned for %s", ErrForbiddenBranch, fullRepo)
	}
	if binding.Base != base {
		return "branch_binding", "GITHUB_BROKER_BASE_FORBIDDEN", fmt.Errorf("%w: requested base %q does not match pinned base %q", ErrForbiddenBranch, base, binding.Base)
	}
	return "", "", nil
}

func (b *Broker) snapshotPRBinding(sessionID domain.SessionID, repoKey string) (
	binding RepositoryBranch,
	checker func(context.Context, domain.SessionID) (bool, error),
	branchResolver func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error),
) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if grant := b.grants[sessionID]; grant != nil {
		binding = grant.branches[repoKey]
	}
	return binding, b.sessionActive, b.branchResolver
}

func authErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrUnauthorized):
		return "GITHUB_BROKER_UNAUTHORIZED"
	case errors.Is(err, ErrForbiddenRepo):
		return "GITHUB_BROKER_REPOSITORY_FORBIDDEN"
	case errors.Is(err, ErrInvalidRequest):
		return "GITHUB_BROKER_INVALID_REQUEST"
	case errors.Is(err, ErrDisabled):
		return "GITHUB_BROKER_DISABLED"
	default:
		return "GITHUB_BROKER_AUTH_FAILED"
	}
}

func tokenMintErrorCode(err error) string {
	if errors.Is(err, ErrForbiddenRepo) {
		return "GITHUB_BROKER_REPOSITORY_FORBIDDEN"
	}
	return "GITHUB_BROKER_TOKEN_MINT_FAILED"
}

func githubAPIErrorCode(err error) string {
	if errors.Is(err, ErrPullRequestMismatch) {
		return "GITHUB_BROKER_PULL_REQUEST_MISMATCH"
	}
	return "GITHUB_BROKER_GITHUB_API_FAILED"
}

func prVerifyErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrActorMismatch):
		return "GITHUB_BROKER_ACTOR_MISMATCH"
	case errors.Is(err, ErrPullRequestMismatch):
		return "GITHUB_BROKER_PULL_REQUEST_MISMATCH"
	case errors.Is(err, ErrPullRequestConflict):
		return "GITHUB_BROKER_PULL_REQUEST_CONFLICT"
	default:
		return "GITHUB_BROKER_PR_VERIFICATION_FAILED"
	}
}

func (b *Broker) logPRCreate(f prCreateLogFields) {
	repository := f.repository
	if repository == "" {
		repository = "unresolved"
	}
	b.logger.Info("github worker pull request operation",
		"session", f.sessionID,
		"repository", repository,
		"operation", "create_pr",
		"credential_route", "worker_app_installation",
		"stage", f.stage,
		"code", f.code,
		"reason", f.reason,
		"authorized_head", f.authorizedHead,
		"requested_head", f.requestedHead,
		"base", f.base,
		"expected_actor", f.expectedActor,
		"actual_actor", f.actualActor,
		"result", f.result,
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
	if remoteRef, ok := strings.CutPrefix(base, "refs/remotes/"); ok {
		remote, branch, hasBranch := strings.Cut(remoteRef, "/")
		if hasBranch && remote != "" && branch != "" {
			return branch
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
