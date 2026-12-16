package githubbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

const maxReviewReplyBodyBytes = 64 << 10

var (
	// ErrForbiddenReviewTarget indicates the pull request is not associated with
	// the worker session, or the comment is not a top-level inline review
	// comment on that pull request.
	ErrForbiddenReviewTarget = errors.New("githubbroker: review comment target not authorized for session")
	// ErrReplyOutcomeUnknown indicates GitHub may or may not have accepted a
	// reply. The broker never repeats such a write on its own.
	ErrReplyOutcomeUnknown = errors.New("githubbroker: review reply outcome is unknown")
)

// ReviewReplyPermissions are held by the daemon while replying to an inline
// review comment and never returned to a worker process.
var ReviewReplyPermissions = map[string]string{
	"pull_requests": "write",
	"metadata":      "read",
}

// ReviewReplyRequest is a session-authenticated request to reply to one existing
// top-level inline review comment.
type ReviewReplyRequest struct {
	SessionID   domain.SessionID
	BrokerToken string
	Host        string
	Repository  string
	PullRequest int
	CommentID   int64
	Body        string
}

// ReviewReplyResponse is returned only for a reply that GitHub attributes to the
// Worker App.
type ReviewReplyResponse struct {
	ID          int64  `json:"id"`
	URL         string `json:"url"`
	InReplyToID int64  `json:"in_reply_to_id"`
	Repository  string `json:"repository"`
	PullRequest int    `json:"pull_request"`
	Author      string `json:"author"`
	Body        string `json:"body"`
	// Existing reports that an identical reply was already the latest one in the
	// thread, so nothing new was posted.
	Existing bool `json:"existing,omitempty"`
}

// SessionPullRequestChecker reports whether repository#number is durably
// associated with an active worker session of the given project. It returns an
// error wrapping ErrForbiddenReviewTarget or ErrForbiddenRepo when it is not.
type SessionPullRequestChecker func(ctx context.Context, sessionID domain.SessionID, projectID domain.ProjectID, repository string, number int) error

// SetSessionPullRequestChecker installs the durable session/PR ownership lookup.
// Review replies fail closed without it.
func (b *Broker) SetSessionPullRequestChecker(fn SessionPullRequestChecker) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.pullRequestChecker = fn
	b.mu.Unlock()
}

type githubReviewComment struct {
	ID             int64  `json:"id"`
	InReplyToID    int64  `json:"in_reply_to_id"`
	PullRequestURL string `json:"pull_request_url"`
	HTMLURL        string `json:"html_url"`
	Body           string `json:"body"`
	User           struct {
		Login string `json:"login"`
	} `json:"user"`
}

// ReplyToReviewComment is the broker's only worker operation on pull request
// review threads. It binds the caller to an active worker session, its
// repository and its associated PR, verifies the target is a top-level inline
// review comment on that PR, and posts with a daemon-held Worker App token.
func (b *Broker) ReplyToReviewComment(ctx context.Context, req ReviewReplyRequest) (resp ReviewReplyResponse, err error) {
	if b == nil {
		return ReviewReplyResponse{}, ErrDisabled
	}
	var fullRepo string
	defer func() {
		result, reason := "posted", ""
		if resp.Existing {
			result = "existing"
		}
		if err != nil {
			result, reason = "rejected", githubapp.Redact(err.Error())
		}
		b.logger.Info("github worker review reply operation",
			"session", req.SessionID,
			"repository", fullRepo,
			"pull_request", req.PullRequest,
			"comment", req.CommentID,
			"credential_route", "worker_app_installation",
			"result", result,
			"reason", reason,
		)
	}()

	// Serialized so a retry cannot pass the duplicate check while an earlier
	// attempt is still being posted.
	b.replyMu.Lock()
	defer b.replyMu.Unlock()

	projectID, fullRepo, repoName, err := b.authorize("reply_review_comment", IssueRequest{
		SessionID: req.SessionID, BrokerToken: req.BrokerToken, Host: req.Host, Repository: req.Repository,
	})
	if err != nil {
		return ReviewReplyResponse{}, err
	}
	// Set only for a distinct Worker App; the reply must not use a shared identity.
	if !b.createPR {
		return ReviewReplyResponse{}, ErrDisabled
	}
	if req.PullRequest <= 0 || req.CommentID <= 0 {
		return ReviewReplyResponse{}, fmt.Errorf("%w: pull request number and comment id must be positive", ErrInvalidRequest)
	}
	if strings.TrimSpace(req.Body) == "" || len(req.Body) > maxReviewReplyBodyBytes || !utf8.ValidString(req.Body) {
		return ReviewReplyResponse{}, fmt.Errorf("%w: reply body must be non-empty UTF-8 of at most %d bytes", ErrInvalidRequest, maxReviewReplyBodyBytes)
	}
	if err := b.verifyReplyTarget(ctx, req, projectID, fullRepo); err != nil {
		return ReviewReplyResponse{}, err
	}

	actorResolver, ok := b.provider.(appActorResolver)
	if !ok {
		return ReviewReplyResponse{}, errors.New("githubbroker: Worker App identity lookup is unavailable")
	}
	actor, err := actorResolver.AppActorLogin(ctx)
	if err != nil {
		return ReviewReplyResponse{}, fmt.Errorf("githubbroker: resolve Worker App actor: %w", errors.New(githubapp.Redact(err.Error())))
	}
	if strings.TrimSpace(actor) == "" {
		return ReviewReplyResponse{}, errors.New("githubbroker: resolve Worker App actor: empty actor")
	}

	tokenReq := githubapp.ScopedTokenRequest{
		Repositories: []string{repoName},
		Permissions:  cloneMap(ReviewReplyPermissions),
	}
	token, err := b.mintPRToken(ctx, tokenReq, fullRepo)
	if err != nil {
		return ReviewReplyResponse{}, err
	}

	commentPath := githubRepoPath(fullRepo) + "/pulls/comments/" + strconv.FormatInt(req.CommentID, 10)
	status, body, err := b.workerAPI(ctx, token, http.MethodGet, commentPath, nil)
	if err == nil && status == http.StatusUnauthorized {
		if token, err = b.refreshPRToken(ctx, tokenReq, fullRepo); err != nil {
			return ReviewReplyResponse{}, err
		}
		status, body, err = b.workerAPI(ctx, token, http.MethodGet, commentPath, nil)
	}
	if err != nil {
		return ReviewReplyResponse{}, fmt.Errorf("githubbroker: look up review comment: %w", err)
	}
	if status == http.StatusNotFound {
		return ReviewReplyResponse{}, fmt.Errorf("%w: comment %d is not an inline review comment in %s", ErrForbiddenReviewTarget, req.CommentID, fullRepo)
	}
	if status != http.StatusOK {
		return ReviewReplyResponse{}, apiStatusError("look up review comment", status, body)
	}
	var target githubReviewComment
	if err := json.Unmarshal(body, &target); err != nil {
		return ReviewReplyResponse{}, fmt.Errorf("githubbroker: decode review comment: %w", err)
	}
	if target.ID != req.CommentID || !isPullRequestAPIURL(target.PullRequestURL, fullRepo, req.PullRequest) {
		return ReviewReplyResponse{}, fmt.Errorf("%w: comment %d does not belong to %s#%d", ErrForbiddenReviewTarget, req.CommentID, fullRepo, req.PullRequest)
	}
	if target.InReplyToID != 0 {
		return ReviewReplyResponse{}, fmt.Errorf("%w: comment %d is itself a reply; reply to top-level comment %d", ErrForbiddenReviewTarget, req.CommentID, target.InReplyToID)
	}

	prPath := githubRepoPath(fullRepo) + "/pulls/" + strconv.Itoa(req.PullRequest)
	existing, found, err := b.findLatestReply(ctx, token, prPath, req, actor)
	if err != nil {
		return ReviewReplyResponse{}, err
	}
	if found {
		return reviewReplyResponse(existing, fullRepo, req.PullRequest, true), nil
	}

	// Revalidate immediately before the write so revocation or a changed PR
	// association during the upstream lookups cannot publish a reply.
	if _, _, _, err := b.authorize("reply_review_comment_revalidate", IssueRequest{
		SessionID: req.SessionID, BrokerToken: req.BrokerToken, Host: req.Host, Repository: fullRepo,
	}); err != nil {
		return ReviewReplyResponse{}, err
	}
	if err := b.verifyReplyTarget(ctx, req, projectID, fullRepo); err != nil {
		return ReviewReplyResponse{}, err
	}

	status, body, postErr := b.workerAPI(ctx, token, http.MethodPost,
		prPath+"/comments/"+strconv.FormatInt(req.CommentID, 10)+"/replies",
		map[string]string{"body": req.Body})
	var created githubReviewComment
	if postErr == nil && status == http.StatusCreated {
		if json.Unmarshal(body, &created) == nil && created.ID > 0 {
			if !strings.EqualFold(created.User.Login, actor) {
				return ReviewReplyResponse{}, fmt.Errorf("%w: a reply was posted as %q, expected %q; do not retry", ErrActorMismatch, created.User.Login, actor)
			}
			return reviewReplyResponse(created, fullRepo, req.PullRequest, false), nil
		}
	} else if postErr == nil && status >= 400 && status < 500 {
		// A client error means GitHub did not accept the write.
		if status == http.StatusUnauthorized {
			b.provider.InvalidateScopedToken(tokenReq)
		}
		return ReviewReplyResponse{}, apiStatusError("create review reply", status, body)
	}

	// Delivery is ambiguous (transport error, server error or unusable success
	// response): look for the reply, and never post it again here.
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publicationVerifyTimeout)
	defer cancel()
	if reply, found, lookupErr := b.findLatestReply(lookupCtx, token, prPath, req, actor); lookupErr == nil && found {
		return reviewReplyResponse(reply, fullRepo, req.PullRequest, false), nil
	}
	cause := fmt.Sprintf("HTTP %d", status)
	if postErr != nil {
		cause = githubapp.Redact(postErr.Error())
	}
	return ReviewReplyResponse{}, fmt.Errorf("%w: %s; check the thread on %s#%d before retrying", ErrReplyOutcomeUnknown, cause, fullRepo, req.PullRequest)
}

// verifyReplyTarget checks session liveness and the durable session/PR binding.
func (b *Broker) verifyReplyTarget(ctx context.Context, req ReviewReplyRequest, projectID domain.ProjectID, fullRepo string) error {
	b.mu.RLock()
	active, owns := b.sessionActive, b.pullRequestChecker
	b.mu.RUnlock()
	if active == nil || owns == nil {
		return fmt.Errorf("%w: session pull request verification is unavailable", ErrForbiddenReviewTarget)
	}
	alive, err := active(ctx, req.SessionID)
	if err != nil {
		return fmt.Errorf("githubbroker: verify session state: %w", err)
	}
	if !alive {
		b.logAuthRejected("reply_review_comment", req.SessionID, projectID, AuthRejectReasonInactiveSession)
		b.RevokeSession(req.SessionID)
		return &AuthRejectionError{Reason: AuthRejectReasonInactiveSession}
	}
	return owns(ctx, req.SessionID, projectID, fullRepo, req.PullRequest)
}

// findLatestReply returns the newest reply in the target thread when it is the
// Worker App's and has the requested body, which marks a repeated request. Only
// the newest page of PR review comments is read: a retry's reply is on it.
func (b *Broker) findLatestReply(ctx context.Context, token, prPath string, req ReviewReplyRequest, actor string) (githubReviewComment, bool, error) {
	query := url.Values{"sort": {"created"}, "direction": {"desc"}, "per_page": {"100"}}
	status, body, err := b.workerAPI(ctx, token, http.MethodGet, prPath+"/comments?"+query.Encode(), nil)
	if err != nil {
		return githubReviewComment{}, false, fmt.Errorf("githubbroker: list review comments: %w", err)
	}
	if status != http.StatusOK {
		return githubReviewComment{}, false, apiStatusError("list review comments", status, body)
	}
	var comments []githubReviewComment
	if err := json.Unmarshal(body, &comments); err != nil {
		return githubReviewComment{}, false, fmt.Errorf("githubbroker: decode review comments: %w", err)
	}
	for _, c := range comments {
		if c.InReplyToID != req.CommentID {
			continue
		}
		same := strings.EqualFold(c.User.Login, actor) && normalizeReplyBody(c.Body) == normalizeReplyBody(req.Body)
		return c, same, nil
	}
	return githubReviewComment{}, false, nil
}

func normalizeReplyBody(body string) string {
	return strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
}

func isPullRequestAPIURL(raw, fullRepo string, number int) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	want := "/repos/" + fullRepo + "/pulls/" + strconv.Itoa(number)
	return strings.HasSuffix(strings.ToLower(u.Path), strings.ToLower(want))
}

func reviewReplyResponse(c githubReviewComment, fullRepo string, number int, existing bool) ReviewReplyResponse {
	return ReviewReplyResponse{
		ID:          c.ID,
		URL:         c.HTMLURL,
		InReplyToID: c.InReplyToID,
		Repository:  fullRepo,
		PullRequest: number,
		Author:      c.User.Login,
		Body:        c.Body,
		Existing:    existing,
	}
}
