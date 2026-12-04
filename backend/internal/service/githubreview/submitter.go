// Package githubreview submits AO review results through a narrowly scoped
// GitHub App credential. Reviewer harnesses pass structured results to the
// daemon and never receive the App token or private key.
package githubreview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

var (
	// ErrInvalidRequest reports a malformed or incomplete native review request.
	ErrInvalidRequest = errors.New("github review: invalid request")
	// ErrRepositoryForbidden reports a request for a repository outside the allowlist.
	ErrRepositoryForbidden = errors.New("github review: repository is not authorized")
	// ErrSameActor reports a reviewer App actor that cannot independently review this PR.
	ErrSameActor = errors.New("github review: reviewer and worker resolve to the same GitHub actor")
	// ErrStaleHead reports that the PR head no longer matches the reviewed commit.
	ErrStaleHead = errors.New("github review: pull request head changed since the review started")
	// ErrStaleBase reports that the PR base no longer matches the admitted base commit.
	ErrStaleBase = errors.New("github review: pull request base changed since admission")
	// ErrDraftPR reports that the PR is currently a draft and not eligible for review publication.
	ErrDraftPR = errors.New("github review: pull request is a draft")
	// ErrClosedPR reports that the review target is no longer open.
	ErrClosedPR = errors.New("github review: pull request is closed or merged")
	// ErrUnverifiedActor reports that the provider actors could not be proven.
	ErrUnverifiedActor = errors.New("github review: could not verify pull request actors")
	// ErrProviderRejected reports a native review request rejected by GitHub.
	ErrProviderRejected = errors.New("github review: provider rejected native review")
	// ErrUnverifiedReview reports that GitHub's response did not match the requested review.
	ErrUnverifiedReview = errors.New("github review: provider response did not match the requested review")
	// ErrConflictingRetry reports that a run already has a different submission recorded.
	ErrConflictingRetry = errors.New("github review: run already has a different provider submission")
	// ErrReviewLookupUncertain reports that an ambiguous delivery could not be reconciled.
	ErrReviewLookupUncertain = errors.New("github review: could not prove whether a previous submission exists")
	// ErrIssueNotFound reports that a linked issue does not exist in the repository.
	ErrIssueNotFound = errors.New("github review: linked issue not found")
	// ErrIssueIsPullRequest reports that a linked issue reference resolves to a pull request instead of an issue.
	ErrIssueIsPullRequest = errors.New("github review: linked reference is a pull request, not an issue")
	// ErrPrePostFailure marks an attempt known not to have created a provider
	// review, either during preflight or through a definitive rejection. The
	// service may release a new claim while preserving one from an ambiguous try.
	ErrPrePostFailure = errors.New("github review: failed before review POST")
)

const (
	// EventApprove submits a native GitHub approval.
	EventApprove = "APPROVE"
	// EventRequestChanges submits a native GitHub changes-requested review.
	EventRequestChanges = "REQUEST_CHANGES"
	// EventComment submits a native GitHub comment review.
	EventComment   = "COMMENT"
	maxReviewPages = 20
)

var (
	reviewPermission     = map[string]string{"metadata": "read", "pull_requests": "write"}
	reviewReadPermission = map[string]string{"metadata": "read", "pull_requests": "read"}
	issueReadPermission  = map[string]string{"metadata": "read", "issues": "read"}
)

// AppIdentity resolves the effective bot account for a GitHub App.
type AppIdentity interface {
	AppActorLogin(context.Context) (string, error)
}

// AppTokenProvider is the token-scoped subset needed by this submitter.
type AppTokenProvider interface {
	AppIdentity
	MintScopedToken(context.Context, githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error)
	InvalidateScopedToken(githubapp.ScopedTokenRequest)
}

// Config binds the daemon reviewer App to the repository allowlist. WorkerApp
// is optional when workers use legacy user credentials; when configured, its
// effective actor is also checked against the reviewer App.
type Config struct {
	ReviewerApp  AppTokenProvider
	WorkerApp    AppIdentity
	APIBaseURL   string
	GitHubHost   string
	Repositories []string
	HTTPClient   *http.Client
}

// Submitter performs native GitHub review submissions as the reviewer App.
type Submitter struct {
	reviewerApp AppTokenProvider
	workerApp   AppIdentity
	apiBaseURL  string
	host        string
	allowed     map[string]string
	httpClient  *http.Client
}

// Request identifies exactly one AO review attempt and the PR head it reviewed.
type Request struct {
	RunID                string
	PRURL                string
	PRAuthor             string
	ExpectedReviewer     string
	ExpectedAuthor       string
	BeforePost           func(context.Context) error
	ExpectedHeadSHA      string
	ExpectedBaseSHA      string
	RejectDraft          bool
	AllowedExternalActor string
	Event                string
	Body                 string
	Comments             []Comment
}

// Comment is one inline GitHub review comment anchored to a changed file line.
type Comment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// Result contains fields verified from the created or recovered GitHub review.
type Result struct {
	ID        string
	Author    string
	State     string
	CommitSHA string
	URL       string
}

// New validates the configured repository allowlist without making a network
// request. Actor identities are resolved only when a review is submitted.
func New(cfg Config) (*Submitter, error) {
	if cfg.ReviewerApp == nil {
		return nil, fmt.Errorf("%w: reviewer App is required", ErrInvalidRequest)
	}
	allowed := make(map[string]string, len(cfg.Repositories))
	for _, raw := range cfg.Repositories {
		owner, repo, ok := strings.Cut(strings.TrimSpace(raw), "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(raw, "?#") {
			return nil, fmt.Errorf("%w: repository %q must be owner/repo", ErrInvalidRequest, raw)
		}
		full := owner + "/" + strings.TrimSuffix(repo, ".git")
		allowed[strings.ToLower(full)] = full
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("%w: at least one owner/repo must be allowed", ErrInvalidRequest)
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if base == "" {
		base = "https://api.github.com"
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w: API base URL must be an absolute HTTP(S) URL", ErrInvalidRequest)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("%w: plain HTTP API base URLs are allowed only for loopback test servers", ErrInvalidRequest)
	}
	host := strings.ToLower(strings.TrimSpace(cfg.GitHubHost))
	if host == "" {
		host = "github.com"
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return &Submitter{
		reviewerApp: cfg.ReviewerApp,
		workerApp:   cfg.WorkerApp,
		apiBaseURL:  base,
		host:        host,
		allowed:     allowed,
		httpClient:  client,
	}, nil
}

// Target is the provider-verified actor mapping for one open PR head.
type Target struct {
	Author   string
	Reviewer string
}

type preparedReview struct {
	target      Target
	token       string
	tokenReq    githubapp.ScopedTokenRequest
	apiPath     string
	fullRepo    string
	event       string
	workerActor string
}

// Validate verifies the exact review payload and its target without posting.
func (s *Submitter) Validate(ctx context.Context, in Request) (Target, error) {
	prepared, err := s.prepare(ctx, in, false)
	if err != nil {
		return Target{}, err
	}
	return s.verifyTarget(ctx, in, prepared)
}

func (s *Submitter) prepare(ctx context.Context, in Request, write bool) (preparedReview, error) {
	owner, repo, number, fullRepo, err := s.parsePRURL(in.PRURL)
	if err != nil {
		return preparedReview{}, err
	}
	if s.allowed[strings.ToLower(fullRepo)] == "" {
		return preparedReview{}, fmt.Errorf("%w: %s is outside the configured reviewer repository scope", ErrRepositoryForbidden, fullRepo)
	}
	if strings.TrimSpace(in.RunID) == "" || len(in.RunID) > 256 || !validSHA(in.ExpectedHeadSHA) {
		return preparedReview{}, fmt.Errorf("%w: run id and full reviewed head SHA are required", ErrInvalidRequest)
	}
	event := strings.ToUpper(strings.TrimSpace(in.Event))
	if event != EventApprove && event != EventRequestChanges && event != EventComment {
		return preparedReview{}, fmt.Errorf("%w: event must be APPROVE, REQUEST_CHANGES, or COMMENT", ErrInvalidRequest)
	}
	if event == EventRequestChanges && strings.TrimSpace(in.Body) == "" && len(in.Comments) == 0 {
		return preparedReview{}, fmt.Errorf("%w: REQUEST_CHANGES requires a review body or inline comment", ErrInvalidRequest)
	}
	if event == EventComment && strings.TrimSpace(in.Body) == "" && len(in.Comments) == 0 {
		return preparedReview{}, fmt.Errorf("%w: COMMENT requires a review body or inline comment", ErrInvalidRequest)
	}
	if len(in.Body) > 65536 || len(in.Comments) > 100 {
		return preparedReview{}, fmt.Errorf("%w: review body or inline comment count exceeds GitHub limits", ErrInvalidRequest)
	}
	for i := range in.Comments {
		comment := in.Comments[i]
		cleanPath := path.Clean(strings.TrimSpace(comment.Path))
		side := strings.ToUpper(strings.TrimSpace(comment.Side))
		if path.IsAbs(strings.TrimSpace(comment.Path)) || strings.Contains(comment.Path, "\\") || comment.Line < 1 || (cleanPath == "." || cleanPath == "..") || strings.HasPrefix(cleanPath, "../") || (side != "LEFT" && side != "RIGHT") || strings.TrimSpace(comment.Body) == "" || len(comment.Body) > 65536 {
			return preparedReview{}, fmt.Errorf("%w: each inline comment requires a repository path, positive line, LEFT/RIGHT side, and non-empty body", ErrInvalidRequest)
		}
	}

	reviewerActor, err := s.reviewerApp.AppActorLogin(ctx)
	if err != nil {
		return preparedReview{}, fmt.Errorf("%w: resolve reviewer App actor: %w", ErrPrePostFailure, err)
	}
	reviewerActor = normalizeActor(reviewerActor)
	if !strings.HasSuffix(reviewerActor, "[bot]") {
		return preparedReview{}, fmt.Errorf("%w: GitHub did not return the reviewer App actor", ErrUnverifiedActor)
	}
	var workerActor string
	if s.workerApp != nil {
		workerActor, err = s.workerApp.AppActorLogin(ctx)
		if err != nil {
			return preparedReview{}, fmt.Errorf("%w: resolve worker App actor: %w", ErrPrePostFailure, err)
		}
		workerActor = normalizeActor(workerActor)
		if !strings.HasSuffix(workerActor, "[bot]") {
			return preparedReview{}, ErrUnverifiedActor
		}
		if sameActor(reviewerActor, workerActor) {
			return preparedReview{}, ErrSameActor
		}
	}
	if sameActor(reviewerActor, in.PRAuthor) {
		return preparedReview{}, ErrSameActor
	}

	permissions := reviewReadPermission
	if write {
		permissions = reviewPermission
	}
	tokenReq := githubapp.ScopedTokenRequest{Repositories: []string{repo}, Permissions: clonePermissions(permissions)}
	token, err := s.reviewerApp.MintScopedToken(ctx, tokenReq)
	if err != nil {
		return preparedReview{}, fmt.Errorf("%w: mint reviewer token for %s: %w", ErrPrePostFailure, fullRepo, err)
	}
	if len(token.FullNames) != 1 || !strings.EqualFold(token.FullNames[0], fullRepo) {
		s.reviewerApp.InvalidateScopedToken(tokenReq)
		return preparedReview{}, fmt.Errorf("%w: reviewer token scope %v does not match %s", ErrRepositoryForbidden, token.FullNames, fullRepo)
	}

	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)

	return preparedReview{target: Target{Reviewer: reviewerActor}, token: token.Token,
		tokenReq: tokenReq, apiPath: apiPath, fullRepo: fullRepo, event: event, workerActor: workerActor}, nil
}

func (s *Submitter) verifyTarget(ctx context.Context, in Request, prepared preparedReview) (Target, error) {

	var pull struct {
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		Merged bool   `json:"merged"`
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
		User struct {
			Login string `json:"login"`
			Type  string `json:"type"`
			ID    int64  `json:"id"`
		} `json:"user"`
	}
	if err := s.doJSON(ctx, prepared.token, prepared.tokenReq, http.MethodGet, prepared.apiPath, nil, &pull, http.StatusOK); err != nil {
		return Target{}, fmt.Errorf("%w: read pull request head: %w", ErrPrePostFailure, err)
	}
	if pull.Base.Repo.FullName != "" && !strings.EqualFold(pull.Base.Repo.FullName, prepared.fullRepo) {
		return Target{}, fmt.Errorf("%w: provider repository %q does not match %q", ErrRepositoryForbidden, pull.Base.Repo.FullName, prepared.fullRepo)
	}
	if !strings.EqualFold(pull.Head.SHA, in.ExpectedHeadSHA) {
		return Target{}, fmt.Errorf("%w: expected %s, provider reports %s", ErrStaleHead, in.ExpectedHeadSHA, pull.Head.SHA)
	}
	if in.ExpectedBaseSHA != "" && !strings.EqualFold(pull.Base.SHA, in.ExpectedBaseSHA) {
		return Target{}, fmt.Errorf("%w: expected %s, provider reports %s", ErrStaleBase, in.ExpectedBaseSHA, pull.Base.SHA)
	}
	if pull.State != "open" || pull.Merged {
		return Target{}, ErrClosedPR
	}
	if in.RejectDraft && pull.Draft {
		return Target{}, ErrDraftPR
	}
	author := strings.TrimSpace(pull.User.Login)
	if sameActor(prepared.target.Reviewer, author) {
		return Target{}, ErrSameActor
	}
	if strings.TrimSpace(in.AllowedExternalActor) != "" {
		if pull.User.ID <= 0 || !sameActor(author, in.AllowedExternalActor) || !sameActor(author, in.PRAuthor) {
			return Target{}, fmt.Errorf("%w: admitted external actor %q does not match live provider author %q", ErrUnverifiedActor, in.AllowedExternalActor, author)
		}
	} else {
		// GraphQL's Bot login may be the App slug. Accept that projection
		// only for the configured, authenticated Worker App and a live REST bot
		// account on the same repository-scoped endpoint.
		verifiedWorker := pull.User.Type == "Bot" && sameActor(author, prepared.workerActor)
		verifiedWorkerProjection := verifiedWorker && sameActor(in.PRAuthor, strings.TrimSuffix(prepared.workerActor, "[bot]"))
		verifiedHuman := pull.User.Type == "User" && !strings.HasSuffix(normalizeActor(author), "[bot]")
		if pull.User.ID <= 0 || (!verifiedWorker && !verifiedHuman) ||
			(!sameActor(author, in.PRAuthor) && !verifiedWorkerProjection) {
			return Target{}, fmt.Errorf("%w: stored PR author %q does not match a trusted provider author %q", ErrUnverifiedActor, in.PRAuthor, author)
		}
	}
	if (in.ExpectedReviewer != "" && !sameActor(prepared.target.Reviewer, in.ExpectedReviewer)) ||
		(in.ExpectedAuthor != "" && !sameActor(author, in.ExpectedAuthor)) {
		return Target{}, ErrUnverifiedActor
	}
	return Target{Author: author, Reviewer: prepared.target.Reviewer}, nil
}

// Submit reconciles a prior provider mutation by run and payload before posting.
func (s *Submitter) Submit(ctx context.Context, in Request) (Result, error) {
	// Normalize a private copy because callers can retain the durable payload.
	in.Comments = append([]Comment(nil), in.Comments...)
	for i := range in.Comments {
		in.Comments[i].Side = strings.ToUpper(strings.TrimSpace(in.Comments[i].Side))
	}
	prepared, err := s.prepare(ctx, in, true)
	if err != nil {
		return Result{}, err
	}
	event, apiPath, tokenReq := prepared.event, prepared.apiPath, prepared.tokenReq
	token, reviewerActor := prepared.token, prepared.target.Reviewer
	marker := requestMarker(in.RunID, event, in.Body, in.Comments)
	existing, found, findErr := s.findRunReview(ctx, token, tokenReq, apiPath, marker, in, event, reviewerActor)
	if findErr != nil {
		return Result{}, fmt.Errorf("%w: inspect prior review marker: %w", ErrPrePostFailure, findErr)
	}
	if _, err := s.verifyTarget(ctx, in, prepared); err != nil {
		return Result{}, err
	}
	if found {
		return existing, nil
	}
	if in.BeforePost != nil {
		if err := in.BeforePost(ctx); err != nil {
			return Result{}, err
		}
	}

	comments := make([]Comment, 0, len(in.Comments))
	comments = append(comments, in.Comments...)
	payload := map[string]any{
		"commit_id": in.ExpectedHeadSHA,
		"event":     event,
		"body":      appendMarker(in.Body, marker),
	}
	if len(comments) > 0 {
		payload["comments"] = comments
	}
	var created reviewResponse
	if err := s.doJSON(ctx, token, tokenReq, http.MethodPost, apiPath+"/reviews", payload, &created, http.StatusOK, http.StatusCreated); err != nil {
		if errors.Is(err, ErrPrePostFailure) {
			return Result{}, err
		}
		if errors.Is(err, ErrProviderRejected) || errors.Is(err, ErrStaleHead) {
			return Result{}, err
		}
		// POST delivery may be ambiguous. Reconcile by the stable attempt marker
		// before returning an error so a caller retry cannot contradict or repeat it.
		if existing, found, findErr := s.findRunReview(ctx, token, tokenReq, apiPath, marker, in, event, reviewerActor); findErr != nil {
			return Result{}, fmt.Errorf("%w: could not reconcile provider delivery: %w; original submission error: %w", ErrReviewLookupUncertain, findErr, err)
		} else if found {
			return existing, nil
		}
		return Result{}, err
	}
	result, err := verifyReview(created, in.ExpectedHeadSHA, event, reviewerActor)
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

type reviewResponse struct {
	ID       int64  `json:"id"`
	Login    string `json:"-"`
	State    string `json:"state"`
	CommitID string `json:"commit_id"`
	URL      string `json:"html_url"`
	Body     string `json:"body"`
	User     struct {
		Login string `json:"login"`
	} `json:"user"`
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Submitter) findRunReview(ctx context.Context, token string, tokenReq githubapp.ScopedTokenRequest, pullPath, marker string, in Request, event, expectedActor string) (Result, bool, error) {
	for page := 1; page <= maxReviewPages; page++ {
		endpoint := pullPath + "/reviews?per_page=100&page=" + strconv.Itoa(page)
		var reviews []reviewResponse
		if err := s.doJSON(ctx, token, tokenReq, http.MethodGet, endpoint, nil, &reviews, http.StatusOK); err != nil {
			return Result{}, false, fmt.Errorf("inspect prior GitHub review submissions: %w", err)
		}
		prefix := runMarkerPrefix(in.RunID)
		for _, review := range reviews {
			if !strings.Contains(review.Body, prefix) {
				continue
			}
			if !strings.Contains(review.Body, marker) {
				return Result{}, false, ErrConflictingRetry
			}
			result, err := verifyReview(review, in.ExpectedHeadSHA, event, expectedActor)
			if err != nil {
				return Result{}, false, fmt.Errorf("%w: prior run marker was found but its state, actor, or commit did not match", ErrConflictingRetry)
			}
			return result, true, nil
		}
		if len(reviews) < 100 {
			return Result{}, false, nil
		}
	}
	return Result{}, false, ErrReviewLookupUncertain
}

func (s *Submitter) doJSON(ctx context.Context, token string, tokenReq githubapp.ScopedTokenRequest, method, endpoint string, payload, out any, success ...int) error {
	var reader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("%w: encode GitHub review request: %w", ErrPrePostFailure, err)
		}
		reader = bytes.NewReader(b)
	}
	u := s.apiBaseURL + endpoint
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return fmt.Errorf("%w: build GitHub review request: %w", ErrPrePostFailure, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ao-agent-orchestrator/native-review")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub native review request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read GitHub native review response: %w", err)
	}
	for _, code := range success {
		if resp.StatusCode == code {
			if out == nil || len(b) == 0 {
				return nil
			}
			if err := json.Unmarshal(b, out); err != nil {
				return fmt.Errorf("decode GitHub native review response: %w", err)
			}
			return nil
		}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		s.reviewerApp.InvalidateScopedToken(tokenReq)
		if method == http.MethodPost {
			return fmt.Errorf("%w: GitHub rejected the scoped reviewer token before creating a review", ErrPrePostFailure)
		}
		return fmt.Errorf("GitHub rejected the scoped reviewer token; token cache invalidated")
	}
	message := githubMessage(b)
	if method == http.MethodPost {
		if resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusForbidden && (resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0")) {
			return fmt.Errorf("%w: GitHub rate limited native review publication", ErrPrePostFailure)
		}
		if resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(message), "head") {
			return fmt.Errorf("%w: %s", ErrStaleHead, message)
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnprocessableEntity {
			return fmt.Errorf("%w: GitHub returned HTTP %d: %s", ErrProviderRejected, resp.StatusCode, message)
		}
	}
	return fmt.Errorf("GitHub API returned HTTP %d: %s", resp.StatusCode, message)
}

func (s *Submitter) parsePRURL(raw string) (owner, repo string, number int, fullRepo string, err error) {
	u, parseErr := url.Parse(strings.TrimSpace(raw))
	if parseErr != nil || !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Hostname(), s.host) || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return "", "", 0, "", fmt.Errorf("%w: PR URL must be an HTTPS GitHub pull request on %s", ErrInvalidRequest, s.host)
	}
	parts := strings.Split(strings.Trim(path.Clean(u.Path), "/"), "/")
	if len(parts) != 4 || !strings.EqualFold(parts[2], "pull") {
		return "", "", 0, "", fmt.Errorf("%w: malformed GitHub pull request URL", ErrInvalidRequest)
	}
	n, convErr := strconv.Atoi(parts[3])
	if convErr != nil || n <= 0 {
		return "", "", 0, "", fmt.Errorf("%w: pull request number must be positive", ErrInvalidRequest)
	}
	owner, repo, number = parts[0], strings.TrimSuffix(parts[1], ".git"), n
	if owner == "" || repo == "" || strings.ContainsAny(owner+repo, "?#") {
		return "", "", 0, "", fmt.Errorf("%w: malformed GitHub repository path", ErrInvalidRequest)
	}
	return owner, repo, number, owner + "/" + repo, nil
}

func requestMarker(runID, event, body string, comments []Comment) string {
	encoded, _ := json.Marshal(struct {
		Event    string
		Body     string
		Comments []Comment
	}{Event: event, Body: body, Comments: comments})
	fingerprint := sha256.Sum256(encoded)
	return fmt.Sprintf("%s payload:%s -->", runMarkerPrefix(runID), hex.EncodeToString(fingerprint[:]))
}

func runMarkerPrefix(runID string) string {
	runHash := sha256.Sum256([]byte(runID))
	return fmt.Sprintf("<!-- ao-review-run:%s", hex.EncodeToString(runHash[:]))
}

func appendMarker(body, marker string) string {
	if strings.TrimSpace(body) == "" {
		return marker
	}
	return strings.TrimRight(body, " \t\r\n") + "\n\n" + marker
}

func verifyReview(review reviewResponse, expectedSHA, expectedEvent, expectedActor string) (Result, error) {
	wantState := map[string]string{EventApprove: "APPROVED", EventRequestChanges: "CHANGES_REQUESTED", EventComment: "COMMENTED"}[expectedEvent]
	actor := strings.TrimSpace(review.User.Login)
	state := strings.ToUpper(strings.TrimSpace(review.State))
	commit := strings.TrimSpace(review.CommitID)
	if review.ID <= 0 || !sameActor(actor, expectedActor) || state != wantState || !strings.EqualFold(commit, expectedSHA) {
		return Result{}, fmt.Errorf("%w: expected actor=%q state=%q commit=%q, received actor=%q state=%q commit=%q", ErrUnverifiedReview, expectedActor, wantState, expectedSHA, actor, state, commit)
	}
	return Result{ID: strconv.FormatInt(review.ID, 10), Author: actor, State: state, CommitSHA: commit, URL: strings.TrimSpace(review.URL)}, nil
}

func validSHA(raw string) bool {
	if len(raw) != 40 && len(raw) != 64 {
		return false
	}
	for _, r := range raw {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

func normalizeActor(raw string) string {
	return strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "@")))
}
func sameActor(left, right string) bool {
	return normalizeActor(left) != "" && normalizeActor(left) == normalizeActor(right)
}

func clonePermissions(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func githubMessage(body []byte) string {
	var parsed struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil && strings.TrimSpace(parsed.Message) != "" {
		message := strings.TrimSpace(parsed.Message)
		if len(message) > 300 {
			message = message[:300]
		}
		return message
	}
	return "provider rejected request"
}

// HasRunMarker identifies the durable run in an already actor-verified review.
func HasRunMarker(runID, body string) bool {
	return strings.Contains(body, runMarkerPrefix(runID)+" payload:")
}

// LivePR holds authoritative provider facts for a GitHub pull request fetched
// using a read-only repository-scoped reviewer App token.
type LivePR struct {
	ProviderPRID  string
	RepoFullName  string
	Number        int
	HTMLURL       string
	State         string
	Draft         bool
	Merged        bool
	Closed        bool
	HeadSHA       string
	BaseSHA       string
	SourceBranch  string
	TargetBranch  string
	Title         string
	Body          string
	AuthorLogin   string
	AuthorType    string
	AuthorID      int64
	ReviewerActor string
}

// FetchLivePR reads authoritative pull request facts from GitHub without
// requesting write permissions or mutating provider state.
func (s *Submitter) FetchLivePR(ctx context.Context, prURL string) (LivePR, error) {
	owner, repo, number, fullRepo, err := s.parsePRURL(prURL)
	if err != nil {
		return LivePR{}, err
	}
	if s.allowed[strings.ToLower(fullRepo)] == "" {
		return LivePR{}, fmt.Errorf("%w: %s is outside the configured reviewer repository scope", ErrRepositoryForbidden, fullRepo)
	}
	reviewerActor, err := s.reviewerApp.AppActorLogin(ctx)
	if err != nil {
		return LivePR{}, fmt.Errorf("%w: resolve reviewer App actor: %w", ErrPrePostFailure, err)
	}
	reviewerActor = normalizeActor(reviewerActor)
	if !strings.HasSuffix(reviewerActor, "[bot]") {
		return LivePR{}, fmt.Errorf("%w: GitHub did not return the reviewer App actor", ErrUnverifiedActor)
	}
	tokenReq := githubapp.ScopedTokenRequest{Repositories: []string{repo}, Permissions: clonePermissions(reviewReadPermission)}
	token, err := s.reviewerApp.MintScopedToken(ctx, tokenReq)
	if err != nil {
		return LivePR{}, fmt.Errorf("%w: mint reviewer token for %s: %w", ErrPrePostFailure, fullRepo, err)
	}
	if len(token.FullNames) != 1 || !strings.EqualFold(token.FullNames[0], fullRepo) {
		s.reviewerApp.InvalidateScopedToken(tokenReq)
		return LivePR{}, fmt.Errorf("%w: reviewer token scope %v does not match %s", ErrRepositoryForbidden, token.FullNames, fullRepo)
	}
	apiPath := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	var pull struct {
		ID      int64  `json:"id"`
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
		Draft   bool   `json:"draft"`
		Merged  bool   `json:"merged"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		Head    struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
		User struct {
			Login string `json:"login"`
			Type  string `json:"type"`
			ID    int64  `json:"id"`
		} `json:"user"`
	}
	if err := s.doJSON(ctx, token.Token, tokenReq, http.MethodGet, apiPath, nil, &pull, http.StatusOK); err != nil {
		return LivePR{}, fmt.Errorf("%w: read pull request: %w", ErrPrePostFailure, err)
	}
	liveRepo := strings.TrimSpace(pull.Base.Repo.FullName)
	if liveRepo == "" {
		liveRepo = fullRepo
	}
	if !strings.EqualFold(liveRepo, fullRepo) {
		return LivePR{}, fmt.Errorf("%w: provider repository %q does not match %q", ErrRepositoryForbidden, liveRepo, fullRepo)
	}
	closed := strings.EqualFold(pull.State, "closed") && !pull.Merged
	state := "open"
	switch {
	case pull.Merged:
		state = "merged"
	case closed:
		state = "closed"
	case pull.Draft:
		state = "draft"
	}
	return LivePR{
		ProviderPRID:  strconv.FormatInt(pull.ID, 10),
		RepoFullName:  liveRepo,
		Number:        pull.Number,
		HTMLURL:       strings.TrimSpace(pull.HTMLURL),
		State:         state,
		Draft:         pull.Draft,
		Merged:        pull.Merged,
		Closed:        closed,
		HeadSHA:       strings.TrimSpace(pull.Head.SHA),
		BaseSHA:       strings.TrimSpace(pull.Base.SHA),
		SourceBranch:  strings.TrimSpace(pull.Head.Ref),
		TargetBranch:  strings.TrimSpace(pull.Base.Ref),
		Title:         strings.TrimSpace(pull.Title),
		Body:          pull.Body,
		AuthorLogin:   strings.TrimSpace(pull.User.Login),
		AuthorType:    strings.TrimSpace(pull.User.Type),
		AuthorID:      pull.User.ID,
		ReviewerActor: reviewerActor,
	}, nil
}

// VerifyLinkedIssue verifies via the GitHub Issues API that issueNumber exists
// in repoFull and is an actual issue (not a pull request masquerading as an
// issue). Uses a read-only repository-scoped token and fails closed on any
// credential, scope, or provider error.
func (s *Submitter) VerifyLinkedIssue(ctx context.Context, repoFull string, issueNumber int) error {
	if issueNumber <= 0 {
		return fmt.Errorf("%w: linked issue number must be positive", ErrInvalidRequest)
	}
	owner, repo, ok := strings.Cut(strings.TrimSpace(repoFull), "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") || strings.ContainsAny(repoFull, "?#") {
		return fmt.Errorf("%w: repository %q must be owner/repo", ErrInvalidRequest, repoFull)
	}
	repo = strings.TrimSuffix(repo, ".git")
	fullRepo := owner + "/" + repo
	if s.allowed[strings.ToLower(fullRepo)] == "" {
		return fmt.Errorf("%w: %s is outside the configured reviewer repository scope", ErrRepositoryForbidden, fullRepo)
	}
	tokenReq := githubapp.ScopedTokenRequest{Repositories: []string{repo}, Permissions: clonePermissions(issueReadPermission)}
	token, err := s.reviewerApp.MintScopedToken(ctx, tokenReq)
	if err != nil {
		return fmt.Errorf("%w: mint reviewer issue-read token for %s: %w", ErrPrePostFailure, fullRepo, err)
	}
	if len(token.FullNames) != 1 || !strings.EqualFold(token.FullNames[0], fullRepo) {
		s.reviewerApp.InvalidateScopedToken(tokenReq)
		return fmt.Errorf("%w: reviewer token scope %v does not match %s", ErrRepositoryForbidden, token.FullNames, fullRepo)
	}
	apiPath := fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(owner), url.PathEscape(repo), issueNumber)
	var issue struct {
		Number      int             `json:"number"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	if err := s.doJSON(ctx, token.Token, tokenReq, http.MethodGet, apiPath, nil, &issue, http.StatusOK); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "HTTP 404:") || strings.Contains(msg, "HTTP 410:") {
			return fmt.Errorf("%w: %s#%d", ErrIssueNotFound, fullRepo, issueNumber)
		}
		return fmt.Errorf("%w: verify linked issue %s#%d: %w", ErrPrePostFailure, fullRepo, issueNumber, err)
	}
	prField := bytes.TrimSpace(issue.PullRequest)
	if len(prField) > 0 && string(prField) != "null" {
		return fmt.Errorf("%w: %s#%d is a pull request, not an issue", ErrIssueIsPullRequest, fullRepo, issueNumber)
	}
	if issue.Number != issueNumber {
		return fmt.Errorf("%w: provider returned issue #%d, expected #%d", ErrIssueNotFound, issue.Number, issueNumber)
	}
	return nil
}
