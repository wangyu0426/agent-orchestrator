package githubbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
)

type fakePRProvider struct {
	actor string
	token githubapp.ScopedToken
}

func (f *fakePRProvider) MintScopedToken(_ context.Context, _ githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error) {
	return f.token, nil
}

func (f *fakePRProvider) InvalidateScopedToken(_ githubapp.ScopedTokenRequest) {}

func (f *fakePRProvider) AppActorLogin(_ context.Context) (string, error) {
	return f.actor, nil
}

func TestCreatePullRequest_PersistsRedactedPublicationBlockedAndProvenance(t *testing.T) {
	const (
		pushedSHA = "1111111111111111111111111111111111111111"
		localSHA  = "2222222222222222222222222222222222222222"
	)
	tests := []struct {
		name           string
		localSHA       string
		remoteStatus   int
		remoteSHA      string
		wantSHA        string
		wantProvenance domain.SessionPublicationProvenance
	}{
		{
			name:           "verified pushed commit",
			localSHA:       pushedSHA,
			remoteStatus:   http.StatusOK,
			remoteSHA:      pushedSHA,
			wantSHA:        pushedSHA,
			wantProvenance: domain.PublicationProvenanceVerifiedPushed,
		},
		{
			name:           "unpushed local commit when remote ref missing",
			localSHA:       localSHA,
			remoteStatus:   http.StatusNotFound,
			wantSHA:        localSHA,
			wantProvenance: domain.PublicationProvenanceUnpushedLocal,
		},
		{
			name:           "unpushed local commit when remote tip differs",
			localSHA:       localSHA,
			remoteStatus:   http.StatusOK,
			remoteSHA:      pushedSHA,
			wantSHA:        localSHA,
			wantProvenance: domain.PublicationProvenanceUnpushedLocal,
		},
		{
			name:           "local commit when remote verification fails",
			localSHA:       localSHA,
			remoteStatus:   http.StatusInternalServerError,
			wantSHA:        localSHA,
			wantProvenance: domain.PublicationProvenanceLocalCommit,
		},
		{
			name:           "unresolved when neither local nor remote ref exists",
			localSHA:       "",
			remoteStatus:   http.StatusNotFound,
			wantSHA:        "",
			wantProvenance: domain.PublicationProvenanceUnresolved,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`[]`))
				case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls":
					w.WriteHeader(http.StatusUnprocessableEntity)
					_, _ = w.Write([]byte(`{"message":"validation failed with ghs_secretToken1234567890"}`))
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/repo/git/ref/heads/"):
					if tc.remoteStatus != http.StatusOK {
						w.WriteHeader(tc.remoteStatus)
						_, _ = w.Write([]byte(`{"message":"not found"}`))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"ref":    "refs/heads/ao/feature",
						"object": map[string]any{"sha": tc.remoteSHA},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			broker, err := New(Config{
				Provider: &fakePRProvider{
					actor: "ao-worker[bot]",
					token: githubapp.ScopedToken{Token: "ghs_worker_token", FullNames: []string{"acme/repo"}},
				},
				AllowedRepos:               []string{"acme/repo"},
				APIBaseURL:                 server.URL,
				HTTPClient:                 server.Client(),
				PullRequestCreationEnabled: true,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			var recorded *domain.SessionPublicationBlocked
			broker.SetPublicationStateRecorder(func(_ context.Context, _ domain.SessionID, state *domain.SessionPublicationBlocked) error {
				recorded = state
				return nil
			})
			broker.SetLocalCommitResolver(func(_ context.Context, _ domain.SessionID, _ string, _ string) (string, error) {
				return tc.localSHA, nil
			})

			tok, err := broker.RegisterSessionWithBranches("sess-1", "proj-1", []string{"acme/repo"}, map[string]RepositoryBranch{
				"acme/repo": {Head: "ao/feature", Base: "main"},
			})
			if err != nil {
				t.Fatalf("RegisterSessionWithBranches: %v", err)
			}

			_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
				SessionID:   "sess-1",
				BrokerToken: tok,
				Repository:  "acme/repo",
				Head:        "ao/feature",
				Title:       "Test PR",
			})
			if err == nil {
				t.Fatalf("expected CreatePullRequest error")
			}
			if recorded == nil {
				t.Fatalf("expected PublicationBlocked to be persisted")
			}
			if strings.Contains(recorded.Reason, "ghs_secretToken1234567890") {
				t.Fatalf("expected secret token to be redacted from Reason, got %q", recorded.Reason)
			}
			if recorded.Stage != "github_api" || recorded.Code != "GITHUB_BROKER_GITHUB_API_FAILED" {
				t.Fatalf("unexpected stage/code: %s/%s", recorded.Stage, recorded.Code)
			}
			if recorded.Repository != "acme/repo" || recorded.Head != "ao/feature" || recorded.Base != "main" {
				t.Fatalf("unexpected repo/branches: %+v", recorded)
			}
			if recorded.CommitSHA != tc.wantSHA || recorded.CommitProvenance != tc.wantProvenance {
				t.Fatalf("got commit=%q provenance=%q, want %q %q", recorded.CommitSHA, recorded.CommitProvenance, tc.wantSHA, tc.wantProvenance)
			}
			if !strings.Contains(recorded.NextAction, "ao session claim-pr sess-1 <pr-url>") {
				t.Fatalf("expected actionable claim-pr handoff in NextAction, got %q", recorded.NextAction)
			}
		})
	}
}

func TestCreatePullRequest_MissingBaseResolvesRepoDefaultAndPreservesPinnedBase(t *testing.T) {
	var createdBase string
	var repoCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo":
			repoCalls++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"full_name":"acme/repo","default_branch":"main"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls":
			var payload githubPullRequestCreatePayload
			_ = json.NewDecoder(r.Body).Decode(&payload)
			createdBase = payload.Base
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   42,
				"html_url": "https://github.com/acme/repo/pull/42",
				"state":    "open",
				"user":     map[string]any{"login": "ao-worker[bot]"},
				"head":     map[string]any{"ref": payload.Head, "repo": map[string]any{"full_name": "acme/repo"}},
				"base":     map[string]any{"ref": payload.Base, "repo": map[string]any{"full_name": "acme/repo"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	broker, err := New(Config{
		Provider: &fakePRProvider{
			actor: "ao-worker[bot]",
			token: githubapp.ScopedToken{Token: "ghs_worker_token", FullNames: []string{"acme/repo"}},
		},
		AllowedRepos:               []string{"acme/repo"},
		APIBaseURL:                 server.URL,
		HTTPClient:                 server.Client(),
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1) Tracked base absent -> resolves repo default_branch ("main").
	tok1, err := broker.RegisterSessionWithBranches("sess-no-base", "proj-1", []string{"acme/repo"}, map[string]RepositoryBranch{
		"acme/repo": {Head: "ao/no-base", Base: ""},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}
	resp, err := broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID:   "sess-no-base",
		BrokerToken: tok1,
		Repository:  "acme/repo",
		Title:       "Resolve default base",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest(no base): %v", err)
	}
	if resp.Base != "main" || createdBase != "main" || repoCalls != 1 {
		t.Fatalf("expected resolved default_branch=main (repoCalls=1), got resp.Base=%q createdBase=%q repoCalls=%d", resp.Base, createdBase, repoCalls)
	}

	// 2) Dependency-pinned tracked base present -> preserved without querying repo default.
	tok2, err := broker.RegisterSessionWithBranches("sess-pinned", "proj-1", []string{"acme/repo"}, map[string]RepositoryBranch{
		"acme/repo": {Head: "ao/child", Base: "ao/parent-dep"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}
	resp, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID:   "sess-pinned",
		BrokerToken: tok2,
		Repository:  "acme/repo",
		Title:       "Preserve pinned base",
	})
	if err != nil {
		t.Fatalf("CreatePullRequest(pinned base): %v", err)
	}
	if resp.Base != "ao/parent-dep" || createdBase != "ao/parent-dep" || repoCalls != 1 {
		t.Fatalf("expected pinned base ao/parent-dep (repoCalls=1), got resp.Base=%q createdBase=%q repoCalls=%d", resp.Base, createdBase, repoCalls)
	}
}

func TestCreatePullRequest_AmbiguousResponseRecoversWithoutDuplicateAndClearsBlocked(t *testing.T) {
	postCalls := 0
	prExists := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls":
			w.Header().Set("Content-Type", "application/json")
			if !prExists {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"number":   99,
				"html_url": "https://github.com/acme/repo/pull/99",
				"state":    "open",
				"user":     map[string]any{"login": "ao-worker[bot]"},
				"head":     map[string]any{"ref": "ao/feature", "repo": map[string]any{"full_name": "acme/repo"}},
				"base":     map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/repo"}},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls":
			postCalls++
			prExists = true
			// Ambiguous 502 after PR was actually created upstream.
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"message":"bad gateway"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	broker, err := New(Config{
		Provider: &fakePRProvider{
			actor: "ao-worker[bot]",
			token: githubapp.ScopedToken{Token: "ghs_worker_token", FullNames: []string{"acme/repo"}},
		},
		AllowedRepos:               []string{"acme/repo"},
		APIBaseURL:                 server.URL,
		HTTPClient:                 server.Client(),
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	persisted := &domain.SessionPublicationBlocked{
		Stage:      "github_api",
		Code:       "PRIOR",
		Repository: "acme/repo",
		Head:       "ao/feature",
		Base:       "main",
	}
	broker.SetPublicationStateRecorder(func(_ context.Context, _ domain.SessionID, state *domain.SessionPublicationBlocked) error {
		persisted = state
		return nil
	})
	broker.SetPublicationStateClearer(func(_ context.Context, _ domain.SessionID, repo, head, base, headSHA string) error {
		if persisted != nil && persisted.MatchesRecovery(repo, head, base, headSHA) {
			persisted = nil
		}
		return nil
	})

	tok, err := broker.RegisterSessionWithBranches("sess-ambig", "proj-1", []string{"acme/repo"}, map[string]RepositoryBranch{
		"acme/repo": {Head: "ao/feature", Base: "main"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}

	resp, err := broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID:   "sess-ambig",
		BrokerToken: tok,
		Repository:  "acme/repo",
		Title:       "Ambiguous create",
	})
	if err != nil {
		t.Fatalf("expected recovery after ambiguous POST, got err: %v", err)
	}
	if resp.Number != 99 || !resp.Existing || postCalls != 1 {
		t.Fatalf("expected recovered PR #99 with 1 POST, got resp=%+v postCalls=%d", resp, postCalls)
	}
	if persisted != nil {
		t.Fatalf("expected PublicationBlocked to be cleared on recovery, got %+v", persisted)
	}

	// Second retry must be idempotent and not issue another POST.
	resp2, err := broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID:   "sess-ambig",
		BrokerToken: tok,
		Repository:  "acme/repo",
		Title:       "Ambiguous create",
	})
	if err != nil {
		t.Fatalf("expected idempotent retry to succeed: %v", err)
	}
	if resp2.Number != 99 || postCalls != 1 {
		t.Fatalf("expected no duplicate POST on retry, got resp=%+v postCalls=%d", resp2, postCalls)
	}
}

func TestCreatePullRequest_MissingBaseFailsClosedWhenRepoLookupFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"upstream down"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	broker, err := New(Config{
		Provider: &fakePRProvider{
			actor: "ao-worker[bot]",
			token: githubapp.ScopedToken{Token: "ghs_worker_token", FullNames: []string{"acme/repo"}},
		},
		AllowedRepos:               []string{"acme/repo"},
		APIBaseURL:                 server.URL,
		HTTPClient:                 server.Client(),
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var recorded *domain.SessionPublicationBlocked
	broker.SetPublicationStateRecorder(func(_ context.Context, _ domain.SessionID, state *domain.SessionPublicationBlocked) error {
		recorded = state
		return nil
	})
	tok, err := broker.RegisterSessionWithBranches("sess-bad-base", "proj-1", []string{"acme/repo"}, map[string]RepositoryBranch{
		"acme/repo": {Head: "ao/no-base", Base: ""},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}
	_, err = broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID:   "sess-bad-base",
		BrokerToken: tok,
		Repository:  "acme/repo",
		Title:       "Missing base",
	})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest, got %v", err)
	}
	if recorded == nil || recorded.Stage != "request_validation" || !strings.Contains(recorded.NextAction, "--base") {
		t.Fatalf("expected persisted missing-base handoff, got %+v", recorded)
	}
}

func TestCreatePullRequest_UnrelatedSameRepoPRRetainsBlockedState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls":
			var payload githubPullRequestCreatePayload
			_ = json.NewDecoder(r.Body).Decode(&payload)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   101,
				"html_url": "https://github.com/acme/repo/pull/101",
				"state":    "open",
				"user":     map[string]any{"login": "ao-worker[bot]"},
				"head":     map[string]any{"ref": payload.Head, "sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "repo": map[string]any{"full_name": "acme/repo"}},
				"base":     map[string]any{"ref": payload.Base, "repo": map[string]any{"full_name": "acme/repo"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	broker, err := New(Config{
		Provider: &fakePRProvider{
			actor: "ao-worker[bot]",
			token: githubapp.ScopedToken{Token: "ghs_worker_token", FullNames: []string{"acme/repo"}},
		},
		AllowedRepos:               []string{"acme/repo"},
		APIBaseURL:                 server.URL,
		HTTPClient:                 server.Client(),
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	persisted := &domain.SessionPublicationBlocked{
		Stage:      "github_api",
		Code:       "GITHUB_BROKER_GITHUB_API_FAILED",
		Repository: "acme/repo",
		Head:       "ao/original-work",
		Base:       "main",
		CommitSHA:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	broker.SetPublicationStateClearer(func(_ context.Context, _ domain.SessionID, repo, head, base, headSHA string) error {
		if persisted != nil && persisted.MatchesRecovery(repo, head, base, headSHA) {
			persisted = nil
		}
		return nil
	})

	tok, err := broker.RegisterSessionWithBranches("sess-unrelated", "proj-1", []string{"acme/repo"}, map[string]RepositoryBranch{
		"acme/repo": {Head: "ao/original-work", Base: "main"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}

	// Creating an unrelated PR in the same repo must NOT clear the original blocked publication.
	if _, err := broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID:   "sess-unrelated",
		BrokerToken: tok,
		Repository:  "acme/repo",
		Head:        "ao/other-branch",
		Base:        "main",
		Title:       "Unrelated PR",
	}); err != nil {
		t.Fatalf("CreatePullRequest(unrelated): %v", err)
	}
	if persisted == nil {
		t.Fatalf("expected unrelated same-repo PR to retain PublicationBlocked")
	}

	// Creating the matching PR clears it.
	persisted.CommitSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := broker.CreatePullRequest(context.Background(), PullRequestCreateRequest{
		SessionID:   "sess-unrelated",
		BrokerToken: tok,
		Repository:  "acme/repo",
		Head:        "ao/original-work",
		Base:        "main",
		Title:       "Original PR",
	}); err != nil {
		t.Fatalf("CreatePullRequest(matching): %v", err)
	}
	if persisted != nil {
		t.Fatalf("expected matching PR to clear PublicationBlocked, got %+v", persisted)
	}
}

func TestCreatePullRequest_CancelledContextStillPersistsBlockedState(t *testing.T) {
	const localSHA = "3333333333333333333333333333333333333333"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/repo/pulls":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/repo/pulls":
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte(`{"message":"timeout"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/repo/git/ref/heads/"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"remote verify failed"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	broker, err := New(Config{
		Provider: &fakePRProvider{
			actor: "ao-worker[bot]",
			token: githubapp.ScopedToken{Token: "ghs_worker_token", FullNames: []string{"acme/repo"}},
		},
		AllowedRepos:               []string{"acme/repo"},
		APIBaseURL:                 server.URL,
		HTTPClient:                 server.Client(),
		PullRequestCreationEnabled: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var recorded *domain.SessionPublicationBlocked
	broker.SetPublicationStateRecorder(func(recCtx context.Context, _ domain.SessionID, state *domain.SessionPublicationBlocked) error {
		if recCtx.Err() != nil {
			return recCtx.Err()
		}
		recorded = state
		return nil
	})
	broker.SetLocalCommitResolver(func(resCtx context.Context, _ domain.SessionID, _, _ string) (string, error) {
		if resCtx.Err() != nil {
			return "", resCtx.Err()
		}
		return localSHA, nil
	})

	tok, err := broker.RegisterSessionWithBranches("sess-cancel", "proj-1", []string{"acme/repo"}, map[string]RepositoryBranch{
		"acme/repo": {Head: "ao/feature", Base: "main"},
	})
	if err != nil {
		t.Fatalf("RegisterSessionWithBranches: %v", err)
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = broker.CreatePullRequest(reqCtx, PullRequestCreateRequest{
		SessionID:   "sess-cancel",
		BrokerToken: tok,
		Repository:  "acme/repo",
		Head:        "ao/feature",
		Base:        "main",
		Title:       "Cancelled request",
	})
	if err == nil {
		t.Fatalf("expected CreatePullRequest error on cancelled context")
	}
	if recorded == nil {
		t.Fatalf("expected PublicationBlocked to be persisted despite cancelled request context")
	}
	if recorded.CommitProvenance == domain.PublicationProvenanceVerifiedPushed {
		t.Fatalf("must not claim verified_pushed when remote verification failed: %+v", recorded)
	}
	if recorded.CommitSHA != localSHA || recorded.CommitProvenance != domain.PublicationProvenanceLocalCommit {
		t.Fatalf("expected local_commit fallback with %s, got sha=%q provenance=%q", localSHA, recorded.CommitSHA, recorded.CommitProvenance)
	}
}
