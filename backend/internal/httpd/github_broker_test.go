package httpd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubbroker"
)

type stubTokenMinter struct {
	token     string
	expiresAt time.Time
	invalided int
	mintErr   error
	minted    []githubapp.ScopedTokenRequest
}

func (s *stubTokenMinter) MintScopedToken(_ context.Context, req githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error) {
	s.minted = append(s.minted, req)
	if s.mintErr != nil {
		return githubapp.ScopedToken{}, s.mintErr
	}
	return githubapp.ScopedToken{
		Token:        s.token,
		ExpiresAt:    s.expiresAt,
		Repositories: req.Repositories,
		FullNames:    []string{"wangyu0426/agent-orchestrator"},
		Permissions:  req.Permissions,
	}, nil
}

func (s *stubTokenMinter) InvalidateScopedToken(_ githubapp.ScopedTokenRequest) {
	s.invalided++
}

func (s *stubTokenMinter) AppActorLogin(context.Context) (string, error) {
	return "yu-ao-worker[bot]", nil
}

func TestMountGitHubBroker_LoopbackAuthAndFailClosed(t *testing.T) {
	minter := &stubTokenMinter{
		token:     "ghs_http_broker_token_1234567890",
		expiresAt: time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC),
	}
	broker, err := githubbroker.New(githubbroker.Config{
		Provider:     minter,
		AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	sessToken, err := broker.RegisterSession("sess-1", "proj-1", []string{"wangyu0426/agent-orchestrator"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	r := chi.NewRouter()
	mountGitHubBroker(r, broker)

	// Happy path on loopback.
	body := bytes.NewBufferString(`{"session_id":"sess-1","host":"github.com","repository":"wangyu0426/agent-orchestrator","permissions":{"workflows":"write","actions":"write"}}`)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/token", body)
	req.Host = "127.0.0.1:4242"
	req.Header.Set("Authorization", "Bearer "+sessToken)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", got)
	}
	var resp githubbroker.IssueResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Token != minter.token || resp.Username != githubbroker.GitUsername {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if got := minter.minted[0].Permissions; got["actions"] != "read" || got["workflows"] != "" || got["actions"] == "write" {
		t.Fatalf("worker-supplied permission fields changed the minted scope: %v", got)
	}

	// Missing bearer token -> 401.
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/token", bytes.NewBufferString(`{"session_id":"sess-1"}`))
	req2.Host = "127.0.0.1:4242"
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got %d", rec2.Code)
	}

	// Unauthorized repo -> 403.
	req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/token", bytes.NewBufferString(`{"session_id":"sess-1","repository":"other/repo"}`))
	req3.Host = "127.0.0.1:4242"
	req3.Header.Set("Authorization", "Bearer "+sessToken)
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized repo, got %d", rec3.Code)
	}

	// Invalidate endpoint -> 204.
	req4 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/invalidate", bytes.NewBufferString(`{"session_id":"sess-1","repository":"wangyu0426/agent-orchestrator"}`))
	req4.Host = "127.0.0.1:4242"
	req4.Header.Set("Authorization", "Bearer "+sessToken)
	rec4 := httptest.NewRecorder()
	r.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusNoContent || minter.invalided != 1 {
		t.Fatalf("expected 204 and invalided=1, got %d and %d", rec4.Code, minter.invalided)
	}

	// LAN listener must block /internal/github/broker/token with 404.
	lanHandler := lanControlBlock(r)
	lanReq := httptest.NewRequest(http.MethodPost, "http://192.168.1.5:4242/internal/github/broker/token", bytes.NewBufferString(`{"session_id":"sess-1"}`))
	lanReq.Host = "192.168.1.5:4242"
	lanReq.Header.Set("Authorization", "Bearer "+sessToken)
	lanRec := httptest.NewRecorder()
	lanHandler.ServeHTTP(lanRec, lanReq)
	if lanRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on LAN listener, got %d", lanRec.Code)
	}
}

func TestMountGitHubBroker_PermissionGrantErrorIsActionableAndRedacted(t *testing.T) {
	minter := &stubTokenMinter{mintErr: githubapp.ErrScopeDenied}
	broker, err := githubbroker.New(githubbroker.Config{
		Provider: minter, AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	broker.SetWorkerPermissionScopeResolver(func(context.Context, domain.SessionID, domain.ProjectID, string) (githubbroker.WorkerPermissionScope, error) {
		return githubbroker.WorkerPermissionScope{ActionsRead: true, WorkflowsWrite: true}, nil
	})
	capability, err := broker.RegisterSession("sess-grant", "project-grant", []string{"wangyu0426/agent-orchestrator"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	r := chi.NewRouter()
	mountGitHubBroker(r, broker)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/token", bytes.NewBufferString(`{"session_id":"sess-grant"}`))
	req.Host = "127.0.0.1:4242"
	req.Header.Set("Authorization", "Bearer "+capability)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "GITHUB_BROKER_PERMISSION_GRANT_REQUIRED") {
		t.Fatalf("permission rejection status=%d body=%q", rec.Code, rec.Body.String())
	}
	for _, want := range []string{"Actions: read", "Workflows: write", "installation has access to this repository"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("permission rejection body %q lacks %q", rec.Body.String(), want)
		}
	}
	if strings.Contains(rec.Body.String(), "ghs_") {
		t.Fatalf("permission rejection exposed a credential: %q", rec.Body.String())
	}
}

func TestMountGitHubBroker_CreatePRUsesVerifiedWorkerRoute(t *testing.T) {
	provider := &stubTokenMinter{token: "ghs_http_worker_pr_token_1234567890", expiresAt: time.Now().Add(time.Hour)}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+provider.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/repos/wangyu0426/agent-orchestrator/pulls" {
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/repos/wangyu0426/agent-orchestrator/pulls" {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode GitHub PR body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 17, "html_url": "https://github.com/wangyu0426/agent-orchestrator/pull/17",
				"state": "open", "draft": body["draft"],
				"user": map[string]any{"login": "yu-ao-worker[bot]"},
				"head": map[string]any{"ref": body["head"], "repo": map[string]any{"full_name": "wangyu0426/agent-orchestrator"}},
				"base": map[string]any{"ref": body["base"], "repo": map[string]any{"full_name": "wangyu0426/agent-orchestrator"}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(github.Close)
	broker, err := githubbroker.New(githubbroker.Config{
		Provider: provider, AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
		APIBaseURL: github.URL, PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	capability, err := broker.RegisterSessionWithBranches("sess-pr", "proj-pr", []string{"wangyu0426/agent-orchestrator"}, map[string]githubbroker.RepositoryBranch{
		"wangyu0426/agent-orchestrator": {Head: "ao/sess-pr", Base: "main"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}
	r := chi.NewRouter()
	mountGitHubBroker(r, broker)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/pull-requests", bytes.NewBufferString(`{"session_id":"sess-pr","repository":"wangyu0426/agent-orchestrator","title":"worker PR","draft":true}`))
	req.Host = "127.0.0.1:4242"
	req.Header.Set("Authorization", "Bearer "+capability)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response githubbroker.PullRequestCreateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode create PR response: %v", err)
	}
	if response.URL != "https://github.com/wangyu0426/agent-orchestrator/pull/17" || response.Author != "yu-ao-worker[bot]" || response.Head != "ao/sess-pr" || response.Base != "main" {
		t.Fatalf("create PR response = %+v", response)
	}
}

func TestMountGitHubBroker_PRCreateFailsClosedWhenBrokerMissing(t *testing.T) {
	r := chi.NewRouter()
	mountGitHubBroker(r, nil)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/pull-requests", bytes.NewBufferString(`{"session_id":"sess-pr","repository":"org/repo","title":"title"}`))
	req.Host = "127.0.0.1:4242"
	req.Header.Set("Authorization", "Bearer capability")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "disabled") {
		t.Fatalf("missing broker response status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestMountGitHubBroker_UnauthorizedEnvelopeIncludesSanitizedReason(t *testing.T) {
	minter := &stubTokenMinter{
		token:     "ghs_http_diag_token_1234567890",
		expiresAt: time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC),
	}
	broker, err := githubbroker.New(githubbroker.Config{
		Provider:     minter,
		AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	tok, err := broker.RegisterSession("sess-http-diag", "proj-1", []string{"wangyu0426/agent-orchestrator"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	r := chi.NewRouter()
	mountGitHubBroker(r, broker)

	assertUnauthorized := func(name, authHeader, body, wantReason, secret string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/token", bytes.NewBufferString(body))
		req.Host = "127.0.0.1:4242"
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: expected 401, got %d body=%s", name, rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("%s: decode response: %v", name, err)
		}
		if payload["code"] != "GITHUB_BROKER_UNAUTHORIZED" || payload["reason"] != wantReason {
			t.Fatalf("%s: unexpected payload %+v (want reason=%q)", name, payload, wantReason)
		}
		if secret != "" && strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("%s: response leaked secret %q: %s", name, secret, rec.Body.String())
		}
	}

	assertUnauthorized("missing bearer", "", `{"session_id":"sess-http-diag"}`, githubbroker.AuthRejectReasonMissingCredentials, "")
	assertUnauthorized("missing grant", "Bearer unknown-secret-value", `{"session_id":"sess-missing"}`, githubbroker.AuthRejectReasonMissingGrant, "unknown-secret-value")
	assertUnauthorized("verifier mismatch", "Bearer wrong-secret-value", `{"session_id":"sess-http-diag"}`, githubbroker.AuthRejectReasonVerifierMismatch, "wrong-secret-value")

	broker.SetSessionActiveChecker(func(context.Context, domain.SessionID) (bool, error) {
		return false, nil
	})
	assertUnauthorized("inactive session", "Bearer "+tok, `{"session_id":"sess-http-diag"}`, githubbroker.AuthRejectReasonInactiveSession, tok)
}

func TestMountGitHubBroker_ReviewReplyRoute(t *testing.T) {
	provider := &stubTokenMinter{token: "ghs_http_reply_token_1234567890", expiresAt: time.Now().Add(time.Hour)}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/wangyu0426/agent-orchestrator/pulls/comments/100":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 100, "pull_request_url": "https://api.github.com/repos/wangyu0426/agent-orchestrator/pulls/7"})
		case "/repos/wangyu0426/agent-orchestrator/pulls/7/comments":
			_ = json.NewEncoder(w).Encode([]any{})
		case "/repos/wangyu0426/agent-orchestrator/pulls/7/comments/100/replies":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 201, "in_reply_to_id": 100, "user": map[string]any{"login": "yu-ao-worker[bot]"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(github.Close)
	broker, err := githubbroker.New(githubbroker.Config{
		Provider: provider, AllowedRepos: []string{"wangyu0426/agent-orchestrator"},
		APIBaseURL: github.URL, PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("githubbroker.New: %v", err)
	}
	capability, err := broker.RegisterSession("sess-reply", "proj", []string{"wangyu0426/agent-orchestrator"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	broker.SetSessionActiveChecker(func(context.Context, domain.SessionID) (bool, error) { return true, nil })
	broker.SetSessionPullRequestChecker(func(_ context.Context, _ domain.SessionID, _ domain.ProjectID, _ string, number int) error {
		if number != 7 {
			return githubbroker.ErrForbiddenReviewTarget
		}
		return nil
	})
	r := chi.NewRouter()
	mountGitHubBroker(r, broker)
	do := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4242/internal/github/broker/review-replies", strings.NewReader(body))
		req.Host = "127.0.0.1:4242"
		req.Header.Set("Authorization", "Bearer "+capability)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	rec := do(`{"session_id":"sess-reply","pull_request":7,"comment_id":100,"body":"done"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"author":"yu-ao-worker[bot]"`) || strings.Contains(rec.Body.String(), provider.token) {
		t.Fatalf("reply status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = do(`{"session_id":"sess-reply","pull_request":8,"comment_id":100,"body":"done"}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "GITHUB_BROKER_REVIEW_TARGET_FORBIDDEN") {
		t.Fatalf("wrong PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Review verdicts, thread resolution and other fields are not part of this operation.
	if rec = do(`{"session_id":"sess-reply","pull_request":7,"comment_id":100,"body":"done","event":"APPROVE"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d body=%s", rec.Code, rec.Body.String())
	}
}
