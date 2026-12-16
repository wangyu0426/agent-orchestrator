package githubbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type replyTestGitHub struct {
	mu       sync.Mutex
	target   githubReviewComment
	replies  []githubReviewComment // newest first
	posts    int
	paths    []string
	tokens   []string
	postCode int
	postBody string
	author   string
	drop     bool // accept the reply, then drop the connection
}

func (g *replyTestGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paths = append(g.paths, r.Method+" "+r.URL.Path)
	g.tokens = append(g.tokens, r.Header.Get("Authorization"))
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/org/repo/pulls/comments/100":
		_ = json.NewEncoder(w).Encode(g.target)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/org/repo/pulls/7/comments":
		_ = json.NewEncoder(w).Encode(g.replies)
	case r.Method == http.MethodPost && r.URL.Path == "/repos/org/repo/pulls/7/comments/100/replies":
		g.posts++
		if g.postCode != 0 {
			w.WriteHeader(g.postCode)
			_, _ = w.Write([]byte(g.postBody))
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		reply := githubReviewComment{ID: int64(200 + g.posts), InReplyToID: 100, Body: in["body"], HTMLURL: "https://github.com/org/repo/pull/7#discussion_r201"}
		reply.User.Login = g.author
		g.replies = append([]githubReviewComment{reply}, g.replies...)
		if g.drop {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(reply)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}
}

func newReplyTestGitHub() *replyTestGitHub {
	return &replyTestGitHub{
		author: "yu-ao-worker[bot]",
		target: githubReviewComment{ID: 100, PullRequestURL: "https://api.github.com/repos/org/repo/pulls/7"},
	}
}

func newReplyTestBroker(t *testing.T, github *replyTestGitHub, logger *slog.Logger) (*Broker, ReviewReplyRequest, *prTestProvider) {
	t.Helper()
	srv := httptest.NewServer(github)
	t.Cleanup(srv.Close)
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo", "org/other"},
		APIBaseURL: srv.URL, PullRequestCreationEnabled: true, Logger: logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	capability, err := broker.RegisterSession("sess-1", "proj-1", []string{"org/repo"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	broker.SetSessionActiveChecker(func(context.Context, domain.SessionID) (bool, error) { return true, nil })
	broker.SetSessionPullRequestChecker(func(_ context.Context, _ domain.SessionID, _ domain.ProjectID, repository string, number int) error {
		if repository != "org/repo" || number != 7 {
			return ErrForbiddenReviewTarget
		}
		return nil
	})
	return broker, ReviewReplyRequest{
		SessionID: "sess-1", BrokerToken: capability, Repository: "org/repo",
		PullRequest: 7, CommentID: 100, Body: "Fixed in abc123.",
	}, provider
}

func TestReplyToReviewCommentUsesScopedDaemonTokenAndIsIdempotent(t *testing.T) {
	github := newReplyTestGitHub()
	var logs bytes.Buffer
	broker, req, provider := newReplyTestBroker(t, github, slog.New(slog.NewTextHandler(&logs, nil)))

	resp, err := broker.ReplyToReviewComment(t.Context(), req)
	if err != nil {
		t.Fatalf("ReplyToReviewComment: %v", err)
	}
	if resp.ID != 201 || resp.InReplyToID != 100 || resp.PullRequest != 7 || resp.Repository != "org/repo" || resp.Author != "yu-ao-worker[bot]" || resp.Existing {
		t.Fatalf("response = %+v", resp)
	}
	if len(provider.mints) != 1 || !reflect.DeepEqual(provider.mints[0].Permissions, map[string]string{"pull_requests": "write", "metadata": "read"}) ||
		!reflect.DeepEqual(provider.mints[0].Repositories, []string{"repo"}) {
		t.Fatalf("mints = %+v", provider.mints)
	}
	for _, token := range github.tokens {
		if token != "Bearer worker-token-1" {
			t.Fatalf("upstream authorization = %q", token)
		}
	}
	encoded, _ := json.Marshal(resp)
	if strings.Contains(string(encoded)+logs.String(), "worker-token-") || strings.Contains(logs.String(), req.BrokerToken) || strings.Contains(logs.String(), req.Body) {
		t.Fatalf("response or logs leaked a credential or body: %s %s", encoded, logs.String())
	}

	again, err := broker.ReplyToReviewComment(t.Context(), req)
	if err != nil || !again.Existing || again.ID != 201 || github.posts != 1 {
		t.Fatalf("retry = %+v, err=%v, posts=%d; want the existing reply", again, err, github.posts)
	}

	// A later answer in the same thread makes the same text a new reply.
	followUp := githubReviewComment{ID: 300, InReplyToID: 100, Body: "Still broken"}
	followUp.User.Login = "reviewer"
	github.replies = append([]githubReviewComment{followUp}, github.replies...)
	if later, err := broker.ReplyToReviewComment(t.Context(), req); err != nil || later.Existing || github.posts != 2 {
		t.Fatalf("reply after follow-up = %+v, err=%v, posts=%d", later, err, github.posts)
	}

	issued, err := broker.IssueToken(t.Context(), IssueRequest{SessionID: req.SessionID, BrokerToken: req.BrokerToken, Repository: "org/repo"})
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	if got := provider.mints[len(provider.mints)-1].Permissions["pull_requests"]; got != "read" || issued.Token == "worker-token-1" {
		t.Fatalf("generic worker token pull_requests = %q", got)
	}
}

func TestReplyToReviewCommentRejectsBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Broker, *replyTestGitHub, *ReviewReplyRequest)
		want   error
	}{
		{"wrong capability", func(_ *Broker, _ *replyTestGitHub, r *ReviewReplyRequest) { r.BrokerToken = "nope" }, ErrUnauthorized},
		{"unknown session", func(_ *Broker, _ *replyTestGitHub, r *ReviewReplyRequest) { r.SessionID = "sess-2" }, ErrUnauthorized},
		{"inactive session", func(b *Broker, _ *replyTestGitHub, _ *ReviewReplyRequest) {
			b.SetSessionActiveChecker(func(context.Context, domain.SessionID) (bool, error) { return false, nil })
		}, ErrUnauthorized},
		{"no liveness checker", func(b *Broker, _ *replyTestGitHub, _ *ReviewReplyRequest) { b.SetSessionActiveChecker(nil) }, ErrForbiddenReviewTarget},
		{"no ownership checker", func(b *Broker, _ *replyTestGitHub, _ *ReviewReplyRequest) { b.SetSessionPullRequestChecker(nil) }, ErrForbiddenReviewTarget},
		{"unbound repository", func(_ *Broker, _ *replyTestGitHub, r *ReviewReplyRequest) { r.Repository = "org/other" }, ErrForbiddenRepo},
		{"unassociated PR", func(_ *Broker, _ *replyTestGitHub, r *ReviewReplyRequest) { r.PullRequest = 8 }, ErrForbiddenReviewTarget},
		{"missing comment", func(_ *Broker, _ *replyTestGitHub, r *ReviewReplyRequest) { r.CommentID = 101 }, ErrForbiddenReviewTarget},
		{"comment on another PR", func(_ *Broker, g *replyTestGitHub, _ *ReviewReplyRequest) {
			g.target.PullRequestURL = "https://api.github.com/repos/org/repo/pulls/77"
		}, ErrForbiddenReviewTarget},
		{"comment on another repository", func(_ *Broker, g *replyTestGitHub, _ *ReviewReplyRequest) {
			g.target.PullRequestURL = "https://api.github.com/repos/org/other/pulls/7"
		}, ErrForbiddenReviewTarget},
		{"comment is a reply", func(_ *Broker, g *replyTestGitHub, _ *ReviewReplyRequest) { g.target.InReplyToID = 99 }, ErrForbiddenReviewTarget},
		{"empty body", func(_ *Broker, _ *replyTestGitHub, r *ReviewReplyRequest) { r.Body = " \n" }, ErrInvalidRequest},
		{"oversized body", func(_ *Broker, _ *replyTestGitHub, r *ReviewReplyRequest) {
			r.Body = strings.Repeat("a", maxReviewReplyBodyBytes+1)
		}, ErrInvalidRequest},
		{"shared App identity", func(b *Broker, _ *replyTestGitHub, _ *ReviewReplyRequest) { b.createPR = false }, ErrDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			github := newReplyTestGitHub()
			broker, req, _ := newReplyTestBroker(t, github, nil)
			tc.mutate(broker, github, &req)
			if _, err := broker.ReplyToReviewComment(t.Context(), req); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if github.posts != 0 {
				t.Fatalf("posted %d replies for a rejected request", github.posts)
			}
		})
	}
}

func TestReplyToReviewCommentHandlesUpstreamWriteFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*replyTestGitHub)
		want      error
		message   string
	}{
		{"definitive rejection", func(g *replyTestGitHub) {
			g.postCode, g.postBody = http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`
		}, nil, "HTTP 422: Validation Failed"},
		{"server error", func(g *replyTestGitHub) { g.postCode = http.StatusBadGateway }, ErrReplyOutcomeUnknown, "check the thread"},
		{"lost response is recovered", func(g *replyTestGitHub) { g.drop = true }, nil, ""},
		{"actor mismatch", func(g *replyTestGitHub) { g.author = "someone" }, ErrActorMismatch, "do not retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			github := newReplyTestGitHub()
			tc.configure(github)
			broker, req, _ := newReplyTestBroker(t, github, nil)
			resp, err := broker.ReplyToReviewComment(t.Context(), req)
			if tc.message == "" {
				if err != nil || resp.ID != 201 {
					t.Fatalf("resp = %+v, err = %v", resp, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.message) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("err = %v, want %v containing %q", err, tc.want, tc.message)
			}
			if github.posts != 1 {
				t.Fatalf("posts = %d, want exactly one; paths %s", github.posts, fmt.Sprint(github.paths))
			}
		})
	}
}
