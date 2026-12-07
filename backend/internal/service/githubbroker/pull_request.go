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
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

const (
	maxPRCreateBodyBytes      = 64 << 10
	publicationVerifyTimeout  = 3 * time.Second
	publicationPersistTimeout = 5 * time.Second
)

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
		SHA  string `json:"sha"`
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
	var (
		authorized bool
		prToken    string
	)
	reject := func(stage, code string, err error) (PullRequestCreateResponse, error) {
		logFields.stage = stage
		logFields.code = code
		if err != nil {
			logFields.reason = githubapp.Redact(err.Error())
		}
		b.logPRCreate(logFields)
		if authorized {
			b.recordPublicationBlocked(ctx, req.SessionID, stage, code, err, logFields.repository, logFields.requestedHead, logFields.base, prToken)
		}
		return PullRequestCreateResponse{}, &PRCreateError{
			Stage:          stage,
			Code:           code,
			AuthorizedHead: logFields.authorizedHead,
			RequestedHead:  logFields.requestedHead,
			Err:            err,
		}
	}
	succeed := func(result string, resp PullRequestCreateResponse, headSHA string) (PullRequestCreateResponse, error) {
		logFields.stage = "complete"
		logFields.result = result
		logFields.actualActor = resp.Author
		b.logPRCreate(logFields)
		b.clearPublicationBlocked(ctx, req.SessionID, resp.Repository, resp.Head, resp.Base, headSHA)
		return resp, nil
	}

	b.createPRMu.Lock()
	defer b.createPRMu.Unlock()

	projectID, fullRepo, repoName, err := b.authorize("create_pull_request", IssueRequest{
		SessionID: req.SessionID, BrokerToken: req.BrokerToken, Host: req.Host, Repository: req.Repository,
	})
	logFields.repository = fullRepo
	if err != nil {
		return reject("auth", authErrorCode(err), err)
	}
	authorized = true
	if !b.createPR {
		return reject("auth", "GITHUB_BROKER_DISABLED", ErrDisabled)
	}

	repoKey := strings.ToLower(fullRepo)
	binding, checker := b.snapshotPRBinding(req.SessionID, repoKey)
	if checker != nil {
		active, checkErr := checker(ctx, req.SessionID)
		if checkErr != nil {
			return reject("session_state", "GITHUB_BROKER_SESSION_LOOKUP_FAILED", fmt.Errorf("githubbroker: verify session state: %w", checkErr))
		}
		if !active {
			b.logAuthRejected("create_pull_request", req.SessionID, projectID, AuthRejectReasonInactiveSession)
			b.RevokeSession(req.SessionID)
			return reject("session_state", "GITHUB_BROKER_UNAUTHORIZED", &AuthRejectionError{Reason: AuthRejectReasonInactiveSession})
		}
	}

	logFields.authorizedHead = binding.Head
	var head string
	if rawHead := strings.TrimSpace(req.Head); rawHead != "" {
		normalized, sameRepo := normalizeSameRepoHeadSelector(rawHead, fullRepo)
		logFields.requestedHead = normalized
		if !sameRepo {
			return reject("branch_binding", "GITHUB_BROKER_BRANCH_FORBIDDEN", fmt.Errorf("%w: cross-repository head %q is not allowed for %s", ErrForbiddenBranch, rawHead, fullRepo))
		}
		if !validBranchName(normalized) {
			return reject("request_validation", "GITHUB_BROKER_INVALID_REQUEST", fmt.Errorf("%w: invalid head branch %q", ErrInvalidRequest, normalized))
		}
		head = normalized
	} else if validBranchName(binding.Head) {
		head = binding.Head
		logFields.requestedHead = head
	} else {
		return reject("request_validation", "GITHUB_BROKER_INVALID_REQUEST", fmt.Errorf("%w: head branch is required", ErrInvalidRequest))
	}
	if binding.Head != "" && head != binding.Head {
		b.logger.Warn("github worker pull request head differs from tracked session branch",
			"session", req.SessionID,
			"repository", fullRepo,
			"tracked_head", binding.Head,
			"requested_head", head,
		)
	}

	base := strings.TrimSpace(req.Base)
	if base == "" {
		base = binding.Base
	}
	logFields.base = base
	if base != "" && !validBranchName(base) {
		return reject("request_validation", "GITHUB_BROKER_INVALID_REQUEST", fmt.Errorf("%w: invalid base branch %q", ErrInvalidRequest, base))
	}
	if binding.Base != "" && base != binding.Base {
		b.logger.Warn("github worker pull request base differs from tracked session base",
			"session", req.SessionID,
			"repository", fullRepo,
			"tracked_base", binding.Base,
			"requested_base", base,
		)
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
	prToken = token
	if base == "" {
		resolvedBase, baseErr := b.resolveRepoDefaultBranch(ctx, token, fullRepo)
		if isUnauthorizedAPI(baseErr) {
			token, err = b.refreshPRToken(ctx, tokenReq, fullRepo)
			if err != nil {
				return reject("token_mint", tokenMintErrorCode(err), err)
			}
			prToken = token
			resolvedBase, baseErr = b.resolveRepoDefaultBranch(ctx, token, fullRepo)
		}
		if baseErr != nil || !validBranchName(resolvedBase) {
			if baseErr != nil {
				return reject("request_validation", "GITHUB_BROKER_INVALID_REQUEST", fmt.Errorf("%w: base branch is required; repository default branch could not be resolved: %w", ErrInvalidRequest, baseErr))
			}
			return reject("request_validation", "GITHUB_BROKER_INVALID_REQUEST", fmt.Errorf("%w: base branch is required; repository default branch is empty or invalid", ErrInvalidRequest))
		}
		base = resolvedBase
		logFields.base = base
	}
	prs, err := b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
	if isUnauthorizedAPI(err) {
		token, err = b.refreshPRToken(ctx, tokenReq, fullRepo)
		if err != nil {
			return reject("token_mint", tokenMintErrorCode(err), err)
		}
		prToken = token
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
		return succeed("existing", response, pullRequestHeadSHA(prs))
	}

	// Revalidate current capability and session liveness immediately before POST
	// so revocation during upstream lookup cannot publish a PR.
	if stage, code, revalErr := b.revalidatePRSession(ctx, req, fullRepo); revalErr != nil {
		return reject(stage, code, revalErr)
	}

	payload := githubPullRequestCreatePayload{Title: title, Body: req.Body, Head: head, Base: base, Draft: req.Draft}
	status, body, postErr := b.workerAPI(ctx, token, http.MethodPost, githubRepoPath(fullRepo)+"/pulls", payload)
	if postErr == nil && status == http.StatusUnauthorized {
		if stage, code, revalErr := b.revalidatePRSession(ctx, req, fullRepo); revalErr != nil {
			return reject(stage, code, revalErr)
		}
		token, err = b.refreshPRToken(ctx, tokenReq, fullRepo)
		if err != nil {
			return reject("token_mint", tokenMintErrorCode(err), err)
		}
		prToken = token
		prs, err = b.findMatchingPullRequests(ctx, token, fullRepo, head, base)
		if err == nil && len(prs) > 0 {
			response, verifyErr := b.verifyPR(prs, fullRepo, head, base, expectedActor, true)
			if verifyErr == nil && strings.EqualFold(response.State, "open") {
				return succeed("recovered_after_auth_refresh", response, pullRequestHeadSHA(prs))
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
		if stage, code, revalErr := b.revalidatePRSession(ctx, req, fullRepo); revalErr != nil {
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
				return succeed("recovered", response, pullRequestHeadSHA(prs))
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
				return succeed("recovered", response, pullRequestHeadSHA(prs))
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
	return succeed("created", response, strings.TrimSpace(created.Head.SHA))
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

func (b *Broker) revalidatePRSession(ctx context.Context, req PullRequestCreateRequest, fullRepo string) (stage, code string, err error) {
	var projectID domain.ProjectID
	if projectID, _, _, err = b.authorize("create_pull_request_revalidate", IssueRequest{
		SessionID: req.SessionID, BrokerToken: req.BrokerToken, Host: req.Host, Repository: fullRepo,
	}); err != nil {
		return "auth", authErrorCode(err), err
	}
	_, checker := b.snapshotPRBinding(req.SessionID, strings.ToLower(fullRepo))
	if checker != nil {
		active, checkErr := checker(ctx, req.SessionID)
		if checkErr != nil {
			return "session_state", "GITHUB_BROKER_SESSION_LOOKUP_FAILED", fmt.Errorf("githubbroker: verify session state: %w", checkErr)
		}
		if !active {
			b.logAuthRejected("create_pull_request_revalidate", req.SessionID, projectID, AuthRejectReasonInactiveSession)
			b.RevokeSession(req.SessionID)
			return "session_state", "GITHUB_BROKER_UNAUTHORIZED", &AuthRejectionError{Reason: AuthRejectReasonInactiveSession}
		}
	}
	return "", "", nil
}

func (b *Broker) snapshotPRBinding(sessionID domain.SessionID, repoKey string) (
	binding RepositoryBranch,
	checker func(context.Context, domain.SessionID) (bool, error),
) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if grant := b.grants[sessionID]; grant != nil {
		binding = grant.branches[repoKey]
	}
	return binding, b.sessionActive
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

func normalizeSameRepoHeadSelector(raw, fullRepo string) (branch string, sameRepo bool) {
	trimmed := strings.TrimSpace(raw)
	owner := strings.SplitN(fullRepo, "/", 2)[0]
	if prefix, rest, ok := strings.Cut(trimmed, ":"); ok {
		if !strings.EqualFold(prefix, owner) {
			return trimmed, false
		}
		return rest, true
	}
	return trimmed, true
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

func (b *Broker) snapshotPublicationHooks() (
	recorder func(context.Context, domain.SessionID, *domain.SessionPublicationBlocked) error,
	clearer func(context.Context, domain.SessionID, string, string, string, string) error,
	localResolver func(context.Context, domain.SessionID, string, string) (string, error),
) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.publicationStateRecorder, b.publicationStateClearer, b.localCommitResolver
}

func (b *Broker) recordPublicationBlocked(ctx context.Context, sessionID domain.SessionID, stage, code string, err error, fullRepo, head, base, token string) {
	recorder, _, localResolver := b.snapshotPublicationHooks()
	if recorder == nil || sessionID == "" {
		return
	}
	reason := ""
	if err != nil {
		reason = githubapp.Redact(err.Error())
	}
	verifyCtx, cancelVerify := context.WithTimeout(context.WithoutCancel(ctx), publicationVerifyTimeout)
	commitSHA, provenance := b.resolvePublicationCommit(verifyCtx, sessionID, localResolver, token, fullRepo, head)
	cancelVerify()

	state := &domain.SessionPublicationBlocked{
		Stage:            stage,
		Code:             code,
		Reason:           reason,
		Repository:       fullRepo,
		Head:             head,
		Base:             base,
		CommitSHA:        commitSHA,
		CommitProvenance: provenance,
		NextAction:       buildPublicationNextAction(sessionID, fullRepo, head, base, commitSHA, provenance),
		BlockedAt:        time.Now().UTC(),
	}
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), publicationPersistTimeout)
	defer cancelPersist()
	if recErr := recorder(persistCtx, sessionID, state); recErr != nil {
		b.logger.Warn("failed to persist publication-blocked state",
			"session", sessionID,
			"stage", stage,
			"code", code,
			"err", githubapp.Redact(recErr.Error()),
		)
	}
}

func (b *Broker) clearPublicationBlocked(ctx context.Context, sessionID domain.SessionID, fullRepo, head, base, headSHA string) {
	_, clearer, _ := b.snapshotPublicationHooks()
	if clearer == nil || sessionID == "" {
		return
	}
	clearCtx, cancelClear := context.WithTimeout(context.WithoutCancel(ctx), publicationPersistTimeout)
	defer cancelClear()
	if clearErr := clearer(clearCtx, sessionID, fullRepo, head, base, headSHA); clearErr != nil {
		b.logger.Warn("failed to clear publication-blocked state",
			"session", sessionID,
			"err", githubapp.Redact(clearErr.Error()),
		)
	}
}

func pullRequestHeadSHA(prs []githubPullRequest) string {
	if len(prs) == 1 {
		return strings.TrimSpace(prs[0].Head.SHA)
	}
	return ""
}

func (b *Broker) resolvePublicationCommit(
	ctx context.Context,
	sessionID domain.SessionID,
	localResolver func(context.Context, domain.SessionID, string, string) (string, error),
	token, fullRepo, head string,
) (string, domain.SessionPublicationProvenance) {
	localSHA := ""
	if localResolver != nil && fullRepo != "" && validBranchName(head) {
		if sha, err := localResolver(ctx, sessionID, fullRepo, head); err == nil && isFullCommitSHA(sha) {
			localSHA = strings.ToLower(strings.TrimSpace(sha))
		}
	}
	if token != "" && fullRepo != "" && validBranchName(head) {
		remoteSHA, found, remoteErr := b.lookupRemoteBranchSHA(ctx, token, fullRepo, head)
		if remoteErr == nil {
			if found && isFullCommitSHA(remoteSHA) {
				remoteSHA = strings.ToLower(strings.TrimSpace(remoteSHA))
				if localSHA == "" || localSHA == remoteSHA {
					return remoteSHA, domain.PublicationProvenanceVerifiedPushed
				}
				// Remote tip differs from localSHA; without verifying ancestry,
				// localSHA may already be an ancestor of remoteSHA, so keep it
				// unverified rather than claiming unpushed_local.
				return localSHA, domain.PublicationProvenanceLocalCommit
			}
			if !found {
				if localSHA != "" {
					return localSHA, domain.PublicationProvenanceUnpushedLocal
				}
				return "", domain.PublicationProvenanceUnresolved
			}
		}
	}
	if localSHA != "" {
		return localSHA, domain.PublicationProvenanceLocalCommit
	}
	return "", domain.PublicationProvenanceUnresolved
}

func (b *Broker) lookupRemoteBranchSHA(ctx context.Context, token, fullRepo, head string) (sha string, found bool, err error) {
	escapedHead := escapeGitRefPath(head)
	status, body, err := b.workerAPI(ctx, token, http.MethodGet, githubRepoPath(fullRepo)+"/git/ref/heads/"+escapedHead, nil)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusNotFound {
		return "", false, nil
	}
	if status != http.StatusOK {
		return "", false, apiStatusError("verify remote branch ref", status, body)
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(body, &ref); err != nil {
		return "", false, err
	}
	if ref.Ref != "" && ref.Ref != "refs/heads/"+head {
		return "", false, nil
	}
	if !isFullCommitSHA(ref.Object.SHA) {
		return "", false, nil
	}
	return strings.ToLower(strings.TrimSpace(ref.Object.SHA)), true, nil
}

func (b *Broker) resolveRepoDefaultBranch(ctx context.Context, token, fullRepo string) (string, error) {
	status, body, err := b.workerAPI(ctx, token, http.MethodGet, githubRepoPath(fullRepo), nil)
	if err != nil {
		return "", fmt.Errorf("githubbroker: resolve repository default branch: %w", err)
	}
	if status != http.StatusOK {
		return "", apiStatusError("resolve repository default branch", status, body)
	}
	var repo struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(body, &repo); err != nil {
		return "", fmt.Errorf("githubbroker: decode repository metadata: %w", err)
	}
	if repo.FullName != "" && !strings.EqualFold(repo.FullName, fullRepo) {
		return "", fmt.Errorf("githubbroker: repository metadata mismatch: got %q, want %q", repo.FullName, fullRepo)
	}
	return strings.TrimSpace(repo.DefaultBranch), nil
}

func buildPublicationNextAction(sessionID domain.SessionID, fullRepo, head, base, commitSHA string, provenance domain.SessionPublicationProvenance) string {
	shortSHA := commitSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	claimCmd := fmt.Sprintf("ao session claim-pr %s <pr-url>", sessionID)
	if base == "" {
		return fmt.Sprintf("Specify an explicit --base branch and retry PR creation, or open a PR for %s and run: %s", firstNonEmptyString(fullRepo, "the repository"), claimCmd)
	}
	switch provenance {
	case domain.PublicationProvenanceVerifiedPushed:
		return fmt.Sprintf("Remote push verified (%s on %s). Retry PR creation, or open a PR for %s (%s -> %s) and run: %s", shortSHA, head, fullRepo, head, base, claimCmd)
	case domain.PublicationProvenanceUnpushedLocal:
		return fmt.Sprintf("Local commit %s on %s is not pushed to remote. Push %s to %s, then retry PR creation or open a PR (%s -> %s) and run: %s", shortSHA, head, head, fullRepo, head, base, claimCmd)
	case domain.PublicationProvenanceLocalCommit:
		return fmt.Sprintf("Local commit %s on %s (remote push unverified). Verify %s is pushed to %s, then retry PR creation or open a PR (%s -> %s) and run: %s", shortSHA, head, head, fullRepo, head, base, claimCmd)
	default:
		if head != "" && fullRepo != "" {
			return fmt.Sprintf("Verify branch %s in the session worktree and push to %s, then retry PR creation or open a PR (%s -> %s) and run: %s", head, fullRepo, head, base, claimCmd)
		}
		return fmt.Sprintf("Verify the session branch and push to the repository, then retry PR creation or open a PR and run: %s", claimCmd)
	}
}

func escapeGitRefPath(ref string) string {
	parts := strings.Split(ref, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func isFullCommitSHA(raw string) bool {
	s := strings.TrimSpace(raw)
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
