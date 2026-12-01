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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

type prTestProvider struct {
	mu            sync.Mutex
	actor         string
	mints         []githubapp.ScopedTokenRequest
	invalidations []githubapp.ScopedTokenRequest
}

func (p *prTestProvider) MintScopedToken(_ context.Context, req githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mints = append(p.mints, req)
	return githubapp.ScopedToken{
		Token:        fmt.Sprintf("worker-token-%d", len(p.mints)),
		ExpiresAt:    time.Now().Add(time.Hour),
		Repositories: req.Repositories,
		FullNames:    []string{"org/repo"},
		Permissions:  req.Permissions,
	}, nil
}

func (p *prTestProvider) InvalidateScopedToken(req githubapp.ScopedTokenRequest) {
	p.mu.Lock()
	p.invalidations = append(p.invalidations, req)
	p.mu.Unlock()
}

func (p *prTestProvider) AppActorLogin(context.Context) (string, error) { return p.actor, nil }

type prTestState struct {
	mu                  sync.Mutex
	prs                 []githubPullRequest
	posts               int
	getUnauthorizedOnce bool
	dropPostResponse    bool
	postStatus          int
	postBody            string
	lastCreatePayload   githubPullRequestCreatePayload
	lastCreateToken     string
}

func (s *prTestState) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Path != "/repos/org/repo/pulls" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		if s.getUnauthorizedOnce && r.Header.Get("Authorization") == "Bearer worker-token-1" {
			s.getUnauthorizedOnce = false
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(s.prs)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.posts++
	s.lastCreateToken = r.Header.Get("Authorization")
	if err := json.NewDecoder(r.Body).Decode(&s.lastCreatePayload); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if s.postStatus != 0 {
		w.WriteHeader(s.postStatus)
		_, _ = w.Write([]byte(s.postBody))
		return
	}
	pr := makeTestPR(8, "yu-ao-worker[bot]", "open", s.lastCreatePayload.Head, s.lastCreatePayload.Base)
	s.prs = []githubPullRequest{pr}
	if s.dropPostResponse {
		s.dropPostResponse = false
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			panic("test server does not support HTTP hijacking")
		}
		conn, _, err := hijacker.Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(pr)
}

func makeTestPR(number int, author, state, head, base string) githubPullRequest {
	pr := githubPullRequest{Number: number, HTMLURL: fmt.Sprintf("https://github.com/org/repo/pull/%d", number), State: state}
	pr.User.Login = author
	pr.Head.Ref = head
	pr.Head.Repo = &struct {
		FullName string `json:"full_name"`
	}{FullName: "org/repo"}
	pr.Base.Ref = base
	pr.Base.Repo = &struct {
		FullName string `json:"full_name"`
	}{FullName: "org/repo"}
	return pr
}

func newPRTestBroker(t *testing.T, state *prTestState, logger *slog.Logger) (*Broker, string, *prTestProvider) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider:                   provider,
		AllowedRepos:               []string{"org/repo"},
		APIBaseURL:                 srv.URL,
		PullRequestCreationEnabled: true,
		Logger:                     logger,
	})
	if err != nil {
		t.Fatalf("New broker: %v", err)
	}
	token, err := broker.RegisterSessionWithBranches("session-1", "project-1", []string{"org/repo"}, map[string]RepositoryBranch{
		"org/repo": {Head: "ao/session-1", Base: "main"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}
	return broker, token, provider
}

func prCreateRequest(token string) PullRequestCreateRequest {
	return PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Title: "Worker App PR", Body: "body", Draft: true,
	}
}

func TestBroker_CreatePullRequestUsesWorkerAppAndIdempotentlyReturnsExistingPR(t *testing.T) {
	state := &prTestState{}
	broker, token, provider := newPRTestBroker(t, state, nil)
	created, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token))
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if created.URL != "https://github.com/org/repo/pull/8" || created.Author != "yu-ao-worker[bot]" || created.Existing {
		t.Fatalf("created response = %+v", created)
	}
	if state.lastCreateToken != "Bearer worker-token-1" || state.lastCreatePayload.Head != "ao/session-1" || state.lastCreatePayload.Base != "main" || !state.lastCreatePayload.Draft {
		t.Fatalf("provider create auth/payload = %q %+v", state.lastCreateToken, state.lastCreatePayload)
	}
	if len(provider.mints) != 1 || provider.mints[0].Permissions["pull_requests"] != "write" || provider.mints[0].Permissions["contents"] != "read" {
		t.Fatalf("PR token permissions = %+v", provider.mints)
	}
	created, err = broker.CreatePullRequest(context.Background(), prCreateRequest(token))
	if err != nil || !created.Existing || state.posts != 1 {
		t.Fatalf("idempotent retry response=%+v err=%v post count=%d", created, err, state.posts)
	}
}

func TestBroker_CreatePullRequestRejectsExistingWrongActorWithoutRecreating(t *testing.T) {
	state := &prTestState{prs: []githubPullRequest{makeTestPR(5, "wangyu0426", "open", "ao/session-1", "main")}}
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	broker, token, _ := newPRTestBroker(t, state, logger)
	_, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token))
	if !errors.Is(err, ErrActorMismatch) || state.posts != 0 {
		t.Fatalf("error=%v, posts=%d, want author mismatch and no create", err, state.posts)
	}
	for _, want := range []string{"expected_actor=yu-ao-worker[bot]", "actual_actor=wangyu0426", "result=rejected"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("mismatch diagnostic missing %q: %s", want, logs.String())
		}
	}
}

func TestBroker_CreatePullRequestFlagsWrongActorInCreateResponse(t *testing.T) {
	state := &prTestState{}
	broker, token, _ := newPRTestBroker(t, state, nil)
	stateHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]githubPullRequest{})
			return
		}
		state.mu.Lock()
		state.posts++
		state.mu.Unlock()
		pr := makeTestPR(9, "wangyu0426", "open", "ao/session-1", "main")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pr)
	})
	// Swap the test broker's API origin while retaining its registered grant and provider.
	srv := httptest.NewServer(stateHandler)
	t.Cleanup(srv.Close)
	broker.apiBaseURL = srv.URL
	_, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token))
	if !errors.Is(err, ErrActorMismatch) {
		t.Fatalf("CreatePullRequest error = %v, want ErrActorMismatch", err)
	}
}

func TestBroker_CreatePullRequestRecoversAmbiguousResponseWithoutDuplicate(t *testing.T) {
	state := &prTestState{dropPostResponse: true}
	broker, token, _ := newPRTestBroker(t, state, nil)
	response, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token))
	if err != nil || !response.Existing || response.Author != "yu-ao-worker[bot]" || state.posts != 1 {
		t.Fatalf("response=%+v err=%v posts=%d", response, err, state.posts)
	}
}

func TestBroker_CreatePullRequestRefreshesExpiredWorkerToken(t *testing.T) {
	state := &prTestState{getUnauthorizedOnce: true}
	broker, token, provider := newPRTestBroker(t, state, nil)
	response, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token))
	if err != nil || response.Author != "yu-ao-worker[bot]" || state.lastCreateToken != "Bearer worker-token-2" {
		t.Fatalf("response=%+v err=%v create token=%q", response, err, state.lastCreateToken)
	}
	if len(provider.mints) != 2 || len(provider.invalidations) != 1 {
		t.Fatalf("refresh mints=%d invalidations=%d", len(provider.mints), len(provider.invalidations))
	}
}

func TestBroker_CreatePullRequestRejectsWrongSessionRepoAndBranch(t *testing.T) {
	state := &prTestState{}
	broker, token, _ := newPRTestBroker(t, state, nil)
	cases := []struct {
		name string
		edit func(*PullRequestCreateRequest)
		want error
	}{
		{name: "wrong session", edit: func(r *PullRequestCreateRequest) { r.SessionID = "other-session" }, want: ErrUnauthorized},
		{name: "wrong repo", edit: func(r *PullRequestCreateRequest) { r.Repository = "org/other" }, want: ErrForbiddenRepo},
		{name: "wrong branch", edit: func(r *PullRequestCreateRequest) { r.Head = "release" }, want: ErrForbiddenBranch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := prCreateRequest(token)
			tc.edit(&req)
			if _, err := broker.CreatePullRequest(context.Background(), req); !errors.Is(err, tc.want) {
				t.Fatalf("error=%v, want %v", err, tc.want)
			}
		})
	}
	if state.posts != 0 {
		t.Fatalf("invalid requests reached GitHub create endpoint %d times", state.posts)
	}
}

func TestBroker_CreatePullRequestRejectsWrongProviderRepositoryHeadOrBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   githubPullRequest
	}{
		{name: "repository", pr: func() githubPullRequest {
			pr := makeTestPR(4, "yu-ao-worker[bot]", "open", "ao/session-1", "main")
			pr.Base.Repo.FullName = "org/other"
			return pr
		}()},
		{name: "head", pr: makeTestPR(4, "yu-ao-worker[bot]", "open", "wrong-head", "main")},
		{name: "base", pr: makeTestPR(4, "yu-ao-worker[bot]", "open", "ao/session-1", "release")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &prTestState{}
			broker, token, _ := newPRTestBroker(t, state, nil)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode([]githubPullRequest{})
					return
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(tc.pr)
			}))
			t.Cleanup(srv.Close)
			broker.apiBaseURL = srv.URL
			if _, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token)); !errors.Is(err, ErrPullRequestMismatch) {
				t.Fatalf("error=%v, want ErrPullRequestMismatch", err)
			}
		})
	}
}

func TestBroker_FindMatchingPullRequestsRequiresExactCaseSensitiveRefs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		actualHead string
		actualBase string
	}{
		{name: "head case differs", actualHead: "ao/Session-1", actualBase: "main"},
		{name: "base case differs", actualHead: "ao/session-1", actualBase: "Main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &prTestState{prs: []githubPullRequest{makeTestPR(4, "yu-ao-worker[bot]", "open", tc.actualHead, tc.actualBase)}}
			broker, _, _ := newPRTestBroker(t, state, nil)
			prs, err := broker.findMatchingPullRequests(context.Background(), "test-token", "org/repo", "ao/session-1", "main")
			if err != nil {
				t.Fatalf("findMatchingPullRequests: %v", err)
			}
			if len(prs) != 0 {
				t.Fatalf("case-only ref mismatch matched existing PR: %+v", prs)
			}
		})
	}
}

func TestBroker_VerifyPullRequestRejectsCaseOnlyRefMismatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		head string
		base string
	}{
		{name: "head case differs", head: "ao/Session-1", base: "main"},
		{name: "base case differs", head: "ao/session-1", base: "Main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := makeTestPR(4, "yu-ao-worker[bot]", "open", tc.head, tc.base)
			if _, err := (&Broker{}).verifyPR([]githubPullRequest{pr}, "org/repo", "ao/session-1", "main", "yu-ao-worker[bot]", false); !errors.Is(err, ErrPullRequestMismatch) {
				t.Fatalf("verifyPR error = %v, want ErrPullRequestMismatch", err)
			}
		})
	}
}

func TestBroker_CreatePullRequestLogsSafeIdentityDiagnostics(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	state := &prTestState{}
	broker, token, _ := newPRTestBroker(t, state, logger)
	if _, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token)); err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	for _, want := range []string{"session=session-1", "repository=org/repo", "operation=create_pr", "credential_route=worker_app_installation", "expected_actor=yu-ao-worker[bot]", "actual_actor=yu-ao-worker[bot]", "result=created"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("diagnostic log missing %q: %s", want, logs.String())
		}
	}
	for _, secret := range []string{"worker-token", "private-key", "AO_GITHUB_BROKER_TOKEN"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("diagnostics leaked %q: %s", secret, logs.String())
		}
	}
}

func TestBroker_IssueTokenDoesNotGrantPRWrite(t *testing.T) {
	state := &prTestState{}
	broker, token, provider := newPRTestBroker(t, state, nil)
	if _, err := broker.IssueToken(context.Background(), IssueRequest{SessionID: "session-1", BrokerToken: token, Repository: "org/repo"}); err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	if got := provider.mints[0].Permissions["pull_requests"]; got != "read" {
		t.Fatalf("worker CLI token pull_requests permission = %q, want read", got)
	}
}

func TestBroker_AcceptsSafeEnterpriseAPIPathPrefix(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  string
		bad  bool
	}{
		{name: "GHES API prefix", url: "https://github.example.com/api/v3"},
		{name: "loopback test server", url: "http://127.0.0.1:8080"},
		{name: "path traversal", url: "https://github.example.com/api/../v3", bad: true},
		{name: "query", url: "https://github.example.com/api/v3?token=secret", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Config{Provider: &prTestProvider{actor: "worker[bot]"}, AllowedRepos: []string{"org/repo"}, APIBaseURL: tc.url})
			if (err != nil) != tc.bad {
				t.Fatalf("New(%q) error=%v, bad=%v", tc.url, err, tc.bad)
			}
		})
	}
}

func TestNormalizeBaseBranchRefStripsRemoteComponent(t *testing.T) {
	for _, tc := range []struct {
		name string
		ref  string
		want string
	}{
		{name: "origin remote", ref: "refs/remotes/origin/main", want: "main"},
		{name: "upstream remote", ref: "refs/remotes/upstream/main", want: "main"},
		{name: "upstream remote with nested branch", ref: "refs/remotes/upstream/feature/review", want: "feature/review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeBaseBranchRef(tc.ref); got != tc.want {
				t.Fatalf("NormalizeBaseBranchRef(%q) = %q, want %q", tc.ref, got, tc.want)
			}
		})
	}
}

func TestBroker_CreatePullRequestRequiresBranchBindingAndDistinctApp(t *testing.T) {
	state := &prTestState{}
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	token, err := broker.RegisterSession("session-1", "project-1", []string{"org/repo"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	if _, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token)); !errors.Is(err, ErrDisabled) {
		t.Fatalf("shared legacy App create error=%v, want ErrDisabled", err)
	}
}

func TestBroker_RegisterSessionPersistsBranchBinding(t *testing.T) {
	path := t.TempDir() + "/grants.json"
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{Provider: provider, AllowedRepos: []string{"org/repo"}, GrantsPath: path})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := broker.RegisterSessionWithBranches("session-1", "project-1", []string{"org/repo"}, map[string]RepositoryBranch{
		"org/repo": {Head: "ao/session-1", Base: "main"},
	}); err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}
	reloaded, err := New(Config{Provider: provider, AllowedRepos: []string{"org/repo"}, GrantsPath: path})
	if err != nil {
		t.Fatalf("reload New: %v", err)
	}
	grant := reloaded.grants["session-1"]
	if grant == nil || grant.branches["org/repo"] != (RepositoryBranch{Head: "ao/session-1", Base: "main"}) {
		t.Fatalf("restored branch binding = %+v", grant)
	}
}

func TestBroker_ReconcileRestoresLegacyGrantBranchWithoutRotatingCapability(t *testing.T) {
	state := &prTestState{}
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	grantsPath := t.TempDir() + "/grants.json"
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL,
		GrantsPath: grantsPath, PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	capability, err := broker.RegisterSession("session-1", "project-1", []string{"org/repo"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}
	replacement, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL,
		GrantsPath: grantsPath, PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("replacement New: %v", err)
	}
	replacement.SetSessionActiveChecker(func(context.Context, domain.SessionID) (bool, error) { return true, nil })
	replacement.SetSessionBranchResolver(func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error) {
		return map[string]RepositoryBranch{"org/repo": {Head: "ao/session-1", Base: "main"}}, nil
	})
	replacement.ReconcileSessions(context.Background())
	response, err := replacement.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: capability, Host: "github.com", Repository: "org/repo", Title: "resumed worker",
	})
	if err != nil || response.Author != "yu-ao-worker[bot]" || response.Head != "ao/session-1" {
		t.Fatalf("surviving worker create response=%+v err=%v", response, err)
	}
}

func TestBroker_CreatePullRequestReportsActiveSessionFailure(t *testing.T) {
	state := &prTestState{}
	broker, token, _ := newPRTestBroker(t, state, nil)
	broker.SetSessionActiveChecker(func(context.Context, domain.SessionID) (bool, error) { return false, nil })
	if _, err := broker.CreatePullRequest(context.Background(), prCreateRequest(token)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("inactive session error = %v, want ErrUnauthorized", err)
	}
	if state.posts != 0 {
		t.Fatalf("inactive session reached provider create endpoint %d times", state.posts)
	}
}

func TestBroker_CreatePullRequestRecoversNullBranchBindingFromDurableResolver(t *testing.T) {
	state := &prTestState{}
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL,
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Simulate initial registration before MarkSpawned persisted the branch (branches=null).
	token, err := broker.RegisterSession("session-1", "project-1", []string{"org/repo"})
	if err != nil {
		t.Fatalf("RegisterSession: %v", err)
	}

	// Without a durable resolver, missing branch binding fails closed with explicit stage/code.
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/root", Base: "main", Title: "missing binding",
	})
	var prErr *PRCreateError
	if !errors.Is(err, ErrForbiddenBranch) || !errors.As(err, &prErr) {
		t.Fatalf("missing binding err = %v, want PRCreateError wrapping ErrForbiddenBranch", err)
	}
	if prErr.Stage != "branch_binding" || prErr.Code != "GITHUB_BROKER_BRANCH_BINDING_MISSING" {
		t.Fatalf("missing binding stage=%q code=%q, want branch_binding / GITHUB_BROKER_BRANCH_BINDING_MISSING", prErr.Stage, prErr.Code)
	}

	// Once durable facts are available, CreatePullRequest recovers automatically.
	broker.SetSessionBranchResolver(func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error) {
		return map[string]RepositoryBranch{"org/repo": {Head: "ao/scheduled-intake/root", Base: "main"}}, nil
	})
	resp, err := broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/root", Title: "recovered binding",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest after durable recovery: %v", err)
	}
	if resp.Head != "ao/scheduled-intake/root" || resp.Base != "main" || resp.Author != "yu-ao-worker[bot]" {
		t.Fatalf("unexpected recovered response: %+v", resp)
	}
}

func TestBroker_CreatePullRequestRejectsUnallocatedSameNamespaceAndStaleBinding(t *testing.T) {
	state := &prTestState{}
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL,
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	token, err := broker.RegisterSessionWithBranches("session-1", "project-1", []string{"org/repo"}, map[string]RepositoryBranch{
		"org/repo": {Head: "ao/scheduled-intake/root", Base: "dep/base"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}

	// Unallocated same-namespace branch is rejected (checkout is not authorization).
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/issue-115", Title: "unallocated sibling",
	})
	if !errors.Is(err, ErrForbiddenBranch) {
		t.Fatalf("unallocated sibling err = %v, want ErrForbiddenBranch", err)
	}

	// Simulate an AO-controlled durable rename: resolver now returns the new branch.
	broker.SetSessionBranchResolver(func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error) {
		return map[string]RepositoryBranch{"org/repo": {Head: "ao/scheduled-intake/renamed", Base: "dep/base"}}, nil
	})

	// Requesting the old stale head fails closed because CreatePullRequest always refreshes durably.
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/root", Title: "stale head",
	})
	if !errors.Is(err, ErrForbiddenBranch) {
		t.Fatalf("stale head after rename err = %v, want ErrForbiddenBranch", err)
	}
	if state.posts != 0 || len(provider.mints) != 0 {
		t.Fatalf("stale head should not mint or post: posts=%d mints=%d", state.posts, len(provider.mints))
	}

	// Exact match against the current AO-owned durable branch succeeds and preserves pinned base.
	resp, err := broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/renamed", Title: "exact durable branch",
	})
	if err != nil {
		t.Fatalf("exact durable branch CreatePullRequest: %v", err)
	}
	if resp.Head != "ao/scheduled-intake/renamed" || resp.Base != "dep/base" || resp.Author != "yu-ao-worker[bot]" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestBroker_CreatePullRequestDistinguishesLocalVsUpstreamRejectionLogs(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	state := &prTestState{postStatus: http.StatusUnprocessableEntity, postBody: `{"message":"Validation Failed"}`}
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL,
		PullRequestCreationEnabled: true, Logger: logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	token, err := broker.RegisterSessionWithBranches("session-1", "project-1", []string{"org/repo"}, map[string]RepositoryBranch{
		"org/repo": {Head: "ao/session-1", Base: "main"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}

	// 1. Local branch rejection: stage=branch_binding, expected_actor empty.
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/wrong/branch", Title: "wrong head",
	})
	var localErr *PRCreateError
	if !errors.As(err, &localErr) || localErr.Stage != "branch_binding" || localErr.Code != "GITHUB_BROKER_BRANCH_FORBIDDEN" {
		t.Fatalf("local rejection = %+v (err=%v), want stage=branch_binding", localErr, err)
	}

	// 2. Upstream GitHub API rejection: stage=github_api, expected_actor populated.
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/session-1", Title: "upstream failure",
	})
	var upstreamErr *PRCreateError
	if !errors.As(err, &upstreamErr) || upstreamErr.Stage != "github_api" || upstreamErr.Code != "GITHUB_BROKER_GITHUB_API_FAILED" {
		t.Fatalf("upstream rejection = %+v (err=%v), want stage=github_api", upstreamErr, err)
	}

	lines := strings.Split(strings.TrimSpace(logBuf.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected 2 structured log lines, got %d: %s", len(lines), logBuf.String())
	}
	if !strings.Contains(lines[0], `"stage":"branch_binding"`) || !strings.Contains(lines[0], `"code":"GITHUB_BROKER_BRANCH_FORBIDDEN"`) {
		t.Fatalf("expected local branch_binding log, got %s", lines[0])
	}
	if !strings.Contains(lines[1], `"stage":"github_api"`) || !strings.Contains(lines[1], `"expected_actor":"yu-ao-worker[bot]"`) {
		t.Fatalf("expected upstream github_api log with expected_actor, got %s", lines[1])
	}
}

func TestBroker_CreatePullRequestFailsClosedOnRefreshErrorRemovalAndBaseMismatch(t *testing.T) {
	state := &prTestState{}
	srv := httptest.NewServer(http.HandlerFunc(state.serveHTTP))
	t.Cleanup(srv.Close)
	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL,
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	token, err := broker.RegisterSessionWithBranches("session-1", "project-1", []string{"org/repo"}, map[string]RepositoryBranch{
		"org/repo": {Head: "ao/scheduled-intake/root", Base: "dep/base"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}

	// 1. Pinned base mismatch on root branch fails closed.
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/root", Base: "main", Title: "override base on root",
	})
	var baseErr *PRCreateError
	if !errors.Is(err, ErrForbiddenBranch) || !errors.As(err, &baseErr) || baseErr.Code != "GITHUB_BROKER_BASE_FORBIDDEN" {
		t.Fatalf("pinned base mismatch on root = %v (%+v), want GITHUB_BROKER_BASE_FORBIDDEN", err, baseErr)
	}

	// 2. Explicit base when no durable base is pinned also fails closed.
	broker.SetSessionBranchResolver(func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error) {
		return map[string]RepositoryBranch{"org/repo": {Head: "ao/scheduled-intake/root", Base: ""}}, nil
	})
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/root", Base: "main", Title: "explicit base without pinned base",
	})
	if !errors.Is(err, ErrForbiddenBranch) || !errors.As(err, &baseErr) || baseErr.Code != "GITHUB_BROKER_BASE_FORBIDDEN" {
		t.Fatalf("explicit base without pinned base = %v (%+v), want GITHUB_BROKER_BASE_FORBIDDEN", err, baseErr)
	}

	// 3. Resolver error during refresh fails closed without minting or posting.
	broker.SetSessionBranchResolver(func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error) {
		return nil, errors.New("sqlite unavailable")
	})
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/issue-115", Title: "refresh error",
	})
	if !errors.Is(err, ErrForbiddenBranch) {
		t.Fatalf("refresh error = %v, want ErrForbiddenBranch", err)
	}

	// 4. Resolver returning empty (binding removed) fails closed without retaining stale head.
	broker.SetSessionBranchResolver(func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error) {
		return map[string]RepositoryBranch{}, nil
	})
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/scheduled-intake/issue-115", Title: "refresh removed",
	})
	var missingErr *PRCreateError
	if !errors.Is(err, ErrForbiddenBranch) || !errors.As(err, &missingErr) || missingErr.Code != "GITHUB_BROKER_BRANCH_BINDING_MISSING" {
		t.Fatalf("refresh removed = %v (%+v), want GITHUB_BROKER_BRANCH_BINDING_MISSING", err, missingErr)
	}
	if state.posts != 0 || len(provider.mints) != 0 {
		t.Fatalf("rejected requests should not mint or post: posts=%d mints=%d", state.posts, len(provider.mints))
	}
}

func TestBroker_CreatePullRequestRevalidatesBeforePostAgainstRevokeAndRename(t *testing.T) {
	var onGet func()
	state := &prTestState{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && onGet != nil {
			fn := onGet
			onGet = nil
			fn()
		}
		state.serveHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	provider := &prTestProvider{actor: "yu-ao-worker[bot]"}
	broker, err := New(Config{
		Provider: provider, AllowedRepos: []string{"org/repo"}, APIBaseURL: srv.URL,
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	token, err := broker.RegisterSessionWithBranches("session-1", "project-1", []string{"org/repo"}, map[string]RepositoryBranch{
		"org/repo": {Head: "ao/session-1", Base: "main"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}

	// 1. Durable rename during upstream GET lookup blocks POST.
	currentHead := "ao/session-1"
	broker.SetSessionBranchResolver(func(context.Context, domain.SessionID) (map[string]RepositoryBranch, error) {
		return map[string]RepositoryBranch{"org/repo": {Head: currentHead, Base: "main"}}, nil
	})
	onGet = func() {
		currentHead = "ao/session-1-renamed"
	}
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/session-1", Title: "renamed mid-flight",
	})
	if !errors.Is(err, ErrForbiddenBranch) {
		t.Fatalf("mid-flight rename err = %v, want ErrForbiddenBranch", err)
	}
	if state.posts != 0 {
		t.Fatalf("mid-flight rename should not POST, got %d posts", state.posts)
	}

	// 2. Session revocation during upstream GET lookup blocks POST.
	onGet = func() {
		broker.RevokeSession("session-1")
	}
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID: "session-1", BrokerToken: token, Host: "github.com", Repository: "org/repo",
		Head: "ao/session-1-renamed", Title: "revoked mid-flight",
	})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("mid-flight revoke err = %v, want ErrUnauthorized", err)
	}
	if state.posts != 0 {
		t.Fatalf("mid-flight revoke should not POST, got %d posts", state.posts)
	}
}
