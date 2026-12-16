package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

func TestParseGHReviewReplyArgs(t *testing.T) {
	const endpoint = "repos/org/repo/pulls/7/comments/100/replies"
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(bodyFile, []byte("from file"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(githubbroker.EnvBrokerHost, "github.com")

	for _, tc := range []struct {
		args  []string
		stdin string
		body  string
	}{
		{args: []string{"api", endpoint, "-f", "body=hi"}, body: "hi"},
		{args: []string{"api", "-XPOST", "/" + endpoint, "-fbody=a=b"}, body: "a=b"},
		{args: []string{"api", "--method", "POST", "https://api.github.com/" + endpoint, "--raw-field=body=@literal"}, body: "@literal"},
		{args: []string{"api", endpoint, "-F", "body=@" + bodyFile, "--silent"}, body: "from file"},
		{args: []string{"api", endpoint, "-F", "body=@-"}, stdin: "from stdin", body: "from stdin"},
		{args: []string{"api", endpoint, "--input", "-", "-H", "Accept: application/vnd.github+json"}, stdin: `{"body":"json"}`, body: "json"},
	} {
		reply, ok, err := parseGHReviewReplyArgs(tc.args, strings.NewReader(tc.stdin))
		if !ok || err != nil || reply.body != tc.body || reply.repository != "org/repo" || reply.pullRequest != 7 || reply.commentID != 100 {
			t.Errorf("%q = %+v ok=%v err=%v", tc.args, reply, ok, err)
		}
	}

	for _, args := range [][]string{
		{"api", endpoint, "-f", "body=hi", "--jq", ".id"},
		{"api", endpoint, "-f", "body=hi", "-f", "event=APPROVE"},
		{"api", endpoint, "-f", "body=hi", "-f", "body=again"},
		{"api", endpoint, "-X", "PATCH", "-f", "body=hi"},
		{"api", endpoint, "-X", "POST"},
		{"api", endpoint, "-f", "body=hi", "repos/org/repo"},
		{"api", endpoint + "?x=1", "-f", "body=hi"},
		{"api", "https://evil.example/" + endpoint, "-f", "body=hi"},
		{"api", "repos/org/{repo}/pulls/7/comments/100/replies", "-f", "body=hi"},
		{"api", "repos/org/repo/pulls/x/comments/100/replies", "-f", "body=hi"},
		{"api", endpoint, "--input", "-"},
	} {
		if _, ok, err := parseGHReviewReplyArgs(args, strings.NewReader(`{"body":"x","event":"APPROVE"}`)); !ok || err == nil {
			t.Errorf("%q: ok=%v err=%v, want a brokered rejection", args, ok, err)
		}
	}

	for _, args := range [][]string{
		{"api", endpoint},
		{"api", "repos/org/repo/pulls/7/comments"},
		{"api", "repos/org/repo/issues/7/comments", "-f", "body=" + endpoint},
		{"pr", "comment", "7", "--body", "hi"},
	} {
		if _, ok, _ := parseGHReviewReplyArgs(args, strings.NewReader("")); ok {
			t.Errorf("%q was claimed by the review reply route", args)
		}
	}
}

func TestGitHubBrokerGHReviewReplyUsesDaemonOperation(t *testing.T) {
	cfg := setConfigEnv(t)
	t.Setenv("AO_SESSION_ID", "sess-42")
	t.Setenv(githubbroker.EnvBrokerToken, "cap-secret-123")
	t.Setenv(githubbroker.EnvBrokerHost, "github.com")
	var requests []brokerReviewReplyRequestDTO
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/github/broker/review-replies" || r.Header.Get("Authorization") != "Bearer cap-secret-123" {
			t.Errorf("unexpected daemon request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var request brokerReviewReplyRequestDTO
		_ = json.NewDecoder(r.Body).Decode(&request)
		requests = append(requests, request)
		if request.PullRequest != 7 {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "not associated", "code": "GITHUB_BROKER_REVIEW_TARGET_FORBIDDEN"})
			return
		}
		_ = json.NewEncoder(w).Encode(brokerReviewReplyResponseDTO{ID: 201, InReplyToID: 100, Author: "yu-ao-worker[bot]", URL: "https://github.com/org/repo/pull/7#discussion_r201"})
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	deps := Deps{ProcessAlive: func(int) bool { return true }}

	out, _, err := executeCLI(t, deps, "github-broker", "gh", "api", "repos/org/repo/pulls/7/comments/100/replies", "-f", "body=done")
	if err != nil || !strings.Contains(out, `"id":201`) || !strings.Contains(out, "discussion_r201") {
		t.Fatalf("reply out=%q err=%v", out, err)
	}
	want := brokerReviewReplyRequestDTO{SessionID: "sess-42", Host: "github.com", Repository: "org/repo", PullRequest: 7, CommentID: 100, Body: "done"}
	if len(requests) != 1 || requests[0] != want {
		t.Fatalf("daemon requests = %+v", requests)
	}

	_, _, err = executeCLI(t, deps, "github-broker", "gh", "api", "repos/org/repo/pulls/8/comments/100/replies", "-f", "body=done")
	if err == nil || !strings.Contains(err.Error(), "not associated") || !strings.Contains(err.Error(), "Do not fall back") || strings.Contains(err.Error(), "cap-secret") {
		t.Fatalf("rejected reply err = %v", err)
	}
}
