package externalreview_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/externalreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubapp"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

const (
	testBaseSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testHeadSHA  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testHeadSHA2 = "cccccccccccccccccccccccccccccccccccccccc"
	testRepo     = "wangyu0426/ao-eval-lab"
	testPRNum    = 10
)

type fakeAppProvider struct {
	actor string
	repos []string
}

func (f *fakeAppProvider) AppActorLogin(context.Context) (string, error) {
	return f.actor, nil
}

func (f *fakeAppProvider) MintScopedToken(_ context.Context, req githubapp.ScopedTokenRequest) (githubapp.ScopedToken, error) {
	full := make([]string, 0, len(req.Repositories))
	for _, r := range req.Repositories {
		full = append(full, "wangyu0426/"+r)
	}
	return githubapp.ScopedToken{
		Token:     "ghs_test_reviewer_token",
		FullNames: full,
	}, nil
}

func (f *fakeAppProvider) InvalidateScopedToken(githubapp.ScopedTokenRequest) {}

type fakeGitHubPR struct {
	mu           sync.Mutex
	repoFullName string
	number       int
	state        string
	draft        bool
	merged       bool
	headSHA      string
	baseSHA      string
	authorLogin  string
	authorType   string
	authorID     int64
	title        string
	body         string
	postStatus   int
	postCalls    int
	reviews      []map[string]any
}

func newFakeGitHubServer(t *testing.T, pr *fakeGitHubPR) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/issues/") {
			switch {
			case strings.HasSuffix(r.URL.Path, "/issues/10"):
				_ = json.NewEncoder(w).Encode(map[string]any{"number": 10, "title": "Admitted issue"})
			case strings.HasSuffix(r.URL.Path, "/issues/99"):
				_ = json.NewEncoder(w).Encode(map[string]any{"number": 99, "title": "Alternate issue"})
			case strings.HasSuffix(r.URL.Path, "/issues/11"):
				_ = json.NewEncoder(w).Encode(map[string]any{"number": 11, "title": "PR masquerade", "pull_request": map[string]any{"url": "https://api.github.com/repos/" + pr.repoFullName + "/pulls/11"}})
			default:
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Not Found"})
			}
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews") {
			_ = json.NewEncoder(w).Encode(pr.reviews)
			return
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/pulls/") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       9010,
				"number":   pr.number,
				"html_url": "https://github.com/" + pr.repoFullName + "/pull/10",
				"state":    pr.state,
				"draft":    pr.draft,
				"merged":   pr.merged,
				"title":    pr.title,
				"body":     pr.body,
				"head": map[string]any{
					"sha": pr.headSHA,
					"ref": "ext/feature",
				},
				"base": map[string]any{
					"sha": pr.baseSHA,
					"ref": "main",
					"repo": map[string]any{
						"full_name": pr.repoFullName,
					},
				},
				"user": map[string]any{
					"login": pr.authorLogin,
					"type":  pr.authorType,
					"id":    pr.authorID,
				},
			})
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews") {
			pr.postCalls++
			if pr.postStatus != 0 && pr.postStatus != http.StatusOK && pr.postStatus != http.StatusCreated {
				w.WriteHeader(pr.postStatus)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "transient github outage"})
				return
			}
			var body struct {
				CommitID string `json:"commit_id"`
				Event    string `json:"event"`
				Body     string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			state := "COMMENTED"
			switch body.Event {
			case "APPROVE":
				state = "APPROVED"
			case "REQUEST_CHANGES":
				state = "CHANGES_REQUESTED"
			}
			created := map[string]any{
				"id":        int64(5000 + pr.postCalls),
				"state":     state,
				"commit_id": body.CommitID,
				"html_url":  "https://github.com/" + pr.repoFullName + "/pull/10#pullrequestreview-5001",
				"body":      body.Body,
				"user": map[string]any{
					"login": "yu-ao-bot[bot]",
				},
			}
			pr.reviews = append(pr.reviews, created)
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(created)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type fakeLauncher struct {
	mu       sync.Mutex
	spawns   []reviewcore.LaunchSpec
	spawnErr error
	alive    map[string]bool
	aliveErr error
}

func (f *fakeLauncher) InterfaceMode(domain.ReviewerHarness) domain.ReviewerInterfaceMode {
	return domain.ReviewerInterfaceTUI
}
func (f *fakeLauncher) Preflight(context.Context, domain.ReviewerHarness, string, ...domain.ReviewerInterfaceMode) error {
	return nil
}
func (f *fakeLauncher) Spawn(_ context.Context, spec reviewcore.LaunchSpec) (reviewcore.LaunchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.spawnErr != nil {
		return reviewcore.LaunchResult{}, f.spawnErr
	}
	f.spawns = append(f.spawns, spec)
	handleID := "review-ext-" + spec.RunID
	if f.alive == nil {
		f.alive = make(map[string]bool)
	}
	f.alive[handleID] = true
	return reviewcore.LaunchResult{HandleID: handleID}, nil
}
func (f *fakeLauncher) RestoreTerminal(context.Context, reviewcore.LaunchSpec) (reviewcore.LaunchResult, error) {
	return reviewcore.LaunchResult{}, nil
}
func (f *fakeLauncher) Notify(context.Context, string, reviewcore.LaunchSpec) error { return nil }
func (f *fakeLauncher) Alive(_ context.Context, handleID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.aliveErr != nil {
		return false, f.aliveErr
	}
	return f.alive[handleID], nil
}
func (f *fakeLauncher) setAlive(handleID string, alive bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.alive == nil {
		f.alive = make(map[string]bool)
	}
	f.alive[handleID] = alive
}
func (f *fakeLauncher) Reusable(domain.ReviewerHarness) bool                        { return false }
func (f *fakeLauncher) Cancel(context.Context, string, domain.ReviewerHarness) error {
	return nil
}
func (f *fakeLauncher) Destroy(context.Context, string) error { return nil }

func (f *fakeLauncher) spawnCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.spawns)
}

type fakeCheckout struct {
	dir string
}

func (f *fakeCheckout) PrepareReviewCheckout(_ context.Context, _ domain.ProjectRecord, admission domain.ExternalPRAdmission) (string, error) {
	return filepath.Join(f.dir, admission.ID, "checkout"), nil
}

type fakeQuotaSource struct {
	mu      sync.Mutex
	windows map[workerquota.Target][]workerquota.Window
}

func (f *fakeQuotaSource) Read(_ context.Context, _ []workerquota.Target) (map[workerquota.Target][]workerquota.Window, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[workerquota.Target][]workerquota.Window, len(f.windows))
	for k, v := range f.windows {
		out[k] = append([]workerquota.Window(nil), v...)
	}
	return out, nil
}

type fakeIssueVerifier struct {
	validIssues map[int]bool
}

func (f *fakeIssueVerifier) VerifyLinkedIssue(_ context.Context, _ string, issueNumber int) error {
	if !f.validIssues[issueNumber] {
		return errors.New("issue not found in repository")
	}
	return nil
}

type testHarness struct {
	st        *store.Store
	pr        *fakeGitHubPR
	submitter *githubreview.Submitter
	launcher  *fakeLauncher
	checkout  *fakeCheckout
	svc       *externalreview.Service
	now       time.Time
	idSeq     atomic.Int64
}

func newTestHarness(t *testing.T, quota *workerquota.Policy, issueVerifier externalreview.IssueVerifier) *testHarness {
	t.Helper()
	st, err := sqlitetest.Open(t.TempDir())
	if err != nil {
		t.Fatalf("sqlitetest.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)

	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:            "eval-lab",
		DisplayName:   "ao-eval-lab",
		Path:          t.TempDir(),
		RepoOriginURL: "https://github.com/wangyu0426/ao-eval-lab.git",
		Kind:          "",
		RegisteredAt:  now,
		Config: domain.ProjectConfig{
			Reviewers: []domain.ReviewerConfig{
				{Harness: domain.ReviewerCodex, AgentConfig: domain.AgentConfig{Model: "codex-luna-max", Effort: "high"}},
			},
		},
	}); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if err := st.UpsertProject(ctx, domain.ProjectRecord{
		ID:           "scratch-1",
		DisplayName:  "Scratch",
		Path:         t.TempDir(),
		Kind:         domain.ProjectKindScratch,
		RegisteredAt: now,
	}); err != nil {
		t.Fatalf("seed scratch project: %v", err)
	}

	pr := &fakeGitHubPR{
		repoFullName: testRepo,
		number:       testPRNum,
		state:        "open",
		draft:        false,
		merged:       false,
		headSHA:      testHeadSHA,
		baseSHA:      testBaseSHA,
		authorLogin:  "wangyu0426",
		authorType:   "User",
		authorID:     5265574,
		title:        "External PR fixture",
		body:         "Fixes #10",
	}
	srv := newFakeGitHubServer(t, pr)
	submitter, err := githubreview.New(githubreview.Config{
		ReviewerApp:  &fakeAppProvider{actor: "yu-ao-bot[bot]"},
		WorkerApp:    &fakeAppProvider{actor: "yu-ao-worker[bot]"},
		APIBaseURL:   srv.URL,
		GitHubHost:   "github.com",
		Repositories: []string{testRepo},
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("githubreview.New: %v", err)
	}
	launcher := &fakeLauncher{}
	checkout := &fakeCheckout{dir: t.TempDir()}

	h := &testHarness{
		st:        st,
		pr:        pr,
		submitter: submitter,
		launcher:  launcher,
		checkout:  checkout,
		now:       now,
	}
	h.svc = h.newService(quota, issueVerifier)
	return h
}

func (h *testHarness) newService(quota *workerquota.Policy, issueVerifier externalreview.IssueVerifier) *externalreview.Service {
	if issueVerifier == nil {
		issueVerifier = h.submitter
	}
	return externalreview.New(externalreview.Config{
		Store:          h.st,
		LivePR:         h.submitter,
		NativeReviewer: h.submitter,
		IssueVerifier:  issueVerifier,
		Launcher:       h.launcher,
		Checkout:       h.checkout,
		Quota:          quota,
		Clock:          func() time.Time { return h.now },
		NewID: func() string {
			return string(rune('a'+h.idSeq.Add(1))) + "-id"
		},
	})
}

func baseAdmitReq() externalreview.AdmitRequest {
	return externalreview.AdmitRequest{
		ProjectID:       "eval-lab",
		Repo:            testRepo,
		PRNumber:        testPRNum,
		ExpectedBaseSHA: testBaseSHA,
		ExpectedHeadSHA: testHeadSHA,
		LinkedIssue:     "#10",
		AllowedActor:    "wangyu0426",
		AdmittedBy:      "wangyu0426",
	}
}

func TestExternalPRReview_HappyPathWithoutWorkerSession(t *testing.T) {
	h := newTestHarness(t, nil, &fakeIssueVerifier{validIssues: map[int]bool{10: true}})
	ctx := context.Background()

	// Dry-run validates everything and mutates nothing.
	dryReq := baseAdmitReq()
	dryReq.DryRun = true
	dryRes, err := h.svc.Admit(ctx, dryReq)
	if err != nil {
		t.Fatalf("Admit(dry-run): %v", err)
	}
	if !dryRes.DryRun || dryRes.Created || !dryRes.Route.QuotaAvailable || dryRes.Route.Harness != domain.ReviewerCodex || dryRes.Route.Model != "codex-luna-max" {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	listed, err := h.svc.List(ctx, "")
	if err != nil || len(listed) != 0 {
		t.Fatalf("dry-run should persist nothing, got %d (%v)", len(listed), err)
	}

	// Owner admits and triggers review on exact head without any AO Worker session.
	req := baseAdmitReq()
	req.Trigger = true
	res, err := h.svc.Admit(ctx, req)
	if err != nil {
		t.Fatalf("Admit(trigger): %v", err)
	}
	if !res.Created || res.Run == nil {
		t.Fatalf("expected created admission and run, got %+v", res)
	}
	if h.launcher.spawnCount() != 1 {
		t.Fatalf("expected 1 reviewer spawn, got %d", h.launcher.spawnCount())
	}
	// Verify zero Worker sessions were fabricated.
	sessions, err := h.st.ListAllSessions(ctx)
	if err != nil {
		t.Fatalf("ListAllSessions: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 fabricated worker sessions, got %d", len(sessions))
	}

	// Reviewer submits structured findings; daemon publishes via separate reviewer App.
	submitted, err := h.svc.Submit(ctx, externalreview.SubmitRequest{
		AdmissionID: res.Admission.ID,
		RunID:       res.Run.ID,
		Verdict:     domain.VerdictChangesRequested,
		Event:       githubreview.EventRequestChanges,
		Body:        "Found a nil pointer edge case.",
		Findings: []domain.ExternalPRReviewFinding{
			{Path: "main.go", Line: 42, Side: "RIGHT", Body: "Check err before dereference."},
		},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if submitted.Status != domain.ExternalReviewRunComplete ||
		submitted.Verdict != domain.VerdictChangesRequested ||
		submitted.GithubReviewState != domain.GithubReviewStateChangesRequested ||
		submitted.GithubReviewAuthor != "yu-ao-bot[bot]" ||
		submitted.GithubReviewCommitSHA != testHeadSHA ||
		submitted.HandoffStatus != domain.ExternalHandoffOperatorPending ||
		len(submitted.Findings) != 1 {
		t.Fatalf("unexpected submitted run: %+v", submitted)
	}

	// Operator acknowledges findings.
	ack, err := h.svc.AcknowledgeHandoff(ctx, submitted.ID)
	if err != nil || ack.HandoffStatus != domain.ExternalHandoffAcknowledged {
		t.Fatalf("AcknowledgeHandoff = %+v, %v", ack, err)
	}
}

func TestExternalPRReview_NegativeAdmissionValidation(t *testing.T) {
	h := newTestHarness(t, nil, &fakeIssueVerifier{validIssues: map[int]bool{10: true}})
	ctx := context.Background()

	cases := []struct {
		name    string
		mutate  func(*externalreview.AdmitRequest, *fakeGitHubPR)
		wantErr error
	}{
		{
			name:    "unknown project",
			mutate:  func(r *externalreview.AdmitRequest, _ *fakeGitHubPR) { r.ProjectID = "missing" },
			wantErr: externalreview.ErrUnauthorizedProject,
		},
		{
			name:    "scratch project",
			mutate:  func(r *externalreview.AdmitRequest, _ *fakeGitHubPR) { r.ProjectID = "scratch-1" },
			wantErr: externalreview.ErrUnauthorizedProject,
		},
		{
			name:    "wrong repo for project",
			mutate:  func(r *externalreview.AdmitRequest, _ *fakeGitHubPR) { r.Repo = "other/repo" },
			wantErr: externalreview.ErrUnauthorizedProject,
		},
		{
			name: "unauthorized live actor despite forged PR body",
			mutate: func(r *externalreview.AdmitRequest, pr *fakeGitHubPR) {
				pr.authorLogin = "untrusted-user"
				pr.body = "Author: wangyu0426\nFixes #10"
			},
			wantErr: externalreview.ErrUnauthorizedActor,
		},
		{
			name: "reviewer self-review actor collision",
			mutate: func(r *externalreview.AdmitRequest, pr *fakeGitHubPR) {
				r.AllowedActor = "yu-ao-bot[bot]"
				pr.authorLogin = "yu-ao-bot[bot]"
				pr.authorType = "Bot"
			},
			wantErr: externalreview.ErrUnauthorizedActor,
		},
		{
			name: "wrong head SHA",
			mutate: func(r *externalreview.AdmitRequest, _ *fakeGitHubPR) {
				r.ExpectedHeadSHA = testHeadSHA2
			},
			wantErr: externalreview.ErrStaleHead,
		},
		{
			name: "wrong base SHA",
			mutate: func(r *externalreview.AdmitRequest, _ *fakeGitHubPR) {
				r.ExpectedBaseSHA = testHeadSHA2
			},
			wantErr: externalreview.ErrStaleBase,
		},
		{
			name: "cross-repo linked issue",
			mutate: func(r *externalreview.AdmitRequest, _ *fakeGitHubPR) {
				r.LinkedIssue = "other/repo#10"
			},
			wantErr: externalreview.ErrIssueMismatch,
		},
		{
			name: "nonexistent linked issue",
			mutate: func(r *externalreview.AdmitRequest, _ *fakeGitHubPR) {
				r.LinkedIssue = "#999"
			},
			wantErr: externalreview.ErrIssueMismatch,
		},
		{
			name: "closed PR",
			mutate: func(_ *externalreview.AdmitRequest, pr *fakeGitHubPR) {
				pr.state = "closed"
			},
			wantErr: externalreview.ErrPRNotOpen,
		},
		{
			name: "merged PR",
			mutate: func(_ *externalreview.AdmitRequest, pr *fakeGitHubPR) {
				pr.state = "closed"
				pr.merged = true
			},
			wantErr: externalreview.ErrPRNotOpen,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := baseAdmitReq()
			h.pr.mu.Lock()
			h.pr.state = "open"
			h.pr.draft = false
			h.pr.merged = false
			h.pr.headSHA = testHeadSHA
			h.pr.baseSHA = testBaseSHA
			h.pr.authorLogin = "wangyu0426"
			h.pr.authorType = "User"
			h.pr.body = "Fixes #10"
			tc.mutate(&req, h.pr)
			h.pr.mu.Unlock()

			_, err := h.svc.Admit(ctx, req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Admit() err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestExternalPRReview_DraftAdmittedButNotTriggeredUntilReady(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	h.pr.mu.Lock()
	h.pr.draft = true
	h.pr.mu.Unlock()

	res, err := h.svc.Admit(ctx, baseAdmitReq())
	if err != nil {
		t.Fatalf("Admit(draft): %v", err)
	}
	if !res.Admission.IsDraft || res.Status.EffectiveState != "draft" || res.Status.ReadyForReview {
		t.Fatalf("expected draft state, got %+v", res.Status)
	}
	if _, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: res.Admission.ID}); !errors.Is(err, externalreview.ErrPRDraft) {
		t.Fatalf("Trigger(draft) err = %v, want ErrPRDraft", err)
	}
	if h.launcher.spawnCount() != 0 {
		t.Fatalf("draft PR must never spawn reviewer, got %d", h.launcher.spawnCount())
	}

	// Mark PR ready: now trigger executes once.
	h.pr.mu.Lock()
	h.pr.draft = false
	h.pr.mu.Unlock()

	trig, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: res.Admission.ID})
	if err != nil {
		t.Fatalf("Trigger(ready): %v", err)
	}
	if !trig.Created || h.launcher.spawnCount() != 1 {
		t.Fatalf("expected 1 spawn after ready, got created=%v spawns=%d", trig.Created, h.launcher.spawnCount())
	}
}

func TestExternalPRReview_DedupeAcrossRestartAndImmutableConflict(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	res1, err := h.svc.Admit(ctx, baseAdmitReq())
	if err != nil {
		t.Fatalf("Admit 1: %v", err)
	}
	trig1, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: res1.Admission.ID})
	if err != nil || !trig1.Created {
		t.Fatalf("Trigger 1: %+v, %v", trig1, err)
	}

	// Simulate daemon restart with a brand new Service instance on the same SQLite DB.
	restarted := h.newService(nil, nil)

	// Re-admitting same (PR, head) with identical provenance dedupes.
	res2, err := restarted.Admit(ctx, baseAdmitReq())
	if err != nil || res2.Created || res2.Admission.ID != res1.Admission.ID {
		t.Fatalf("Admit after restart: %+v, %v", res2, err)
	}
	// Contradictory re-admission (different linked issue) fails with ErrConflict.
	bad := baseAdmitReq()
	bad.LinkedIssue = "#99"
	if _, err := restarted.Admit(ctx, bad); !errors.Is(err, externalreview.ErrConflict) {
		t.Fatalf("contradictory re-admission err = %v, want ErrConflict", err)
	}

	// Re-triggering initial intent after restart dedupes without launching a second reviewer.
	trig2, err := restarted.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: res1.Admission.ID})
	if err != nil || trig2.Created || !trig2.Deduped || trig2.Run.ID != trig1.Run.ID {
		t.Fatalf("Trigger after restart: %+v, %v", trig2, err)
	}
	if h.launcher.spawnCount() != 1 {
		t.Fatalf("expected exactly 1 reviewer spawn across restart, got %d", h.launcher.spawnCount())
	}
}

func TestExternalPRReview_HeadChangedMidReviewAndStaleApproval(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	res, err := h.svc.Admit(ctx, baseAdmitReq())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	trig, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: res.Admission.ID})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}

	// Head changes mid-review: Submit must block and make ZERO GitHub review writes.
	h.pr.mu.Lock()
	h.pr.headSHA = testHeadSHA2
	h.pr.mu.Unlock()

	_, err = h.svc.Submit(ctx, externalreview.SubmitRequest{
		AdmissionID: res.Admission.ID,
		RunID:       trig.Run.ID,
		Verdict:     domain.VerdictApproved,
		Event:       githubreview.EventApprove,
		Body:        "LGTM",
	})
	if !errors.Is(err, externalreview.ErrStaleHead) {
		t.Fatalf("Submit after head change err = %v, want ErrStaleHead", err)
	}
	h.pr.mu.Lock()
	posts := h.pr.postCalls
	h.pr.mu.Unlock()
	if posts != 0 {
		t.Fatalf("stale head submit must not post to GitHub, got %d POSTs", posts)
	}

	// Now test an approved review becoming stale when head advances later.
	h.pr.mu.Lock()
	h.pr.headSHA = testHeadSHA2
	h.pr.mu.Unlock()
	req2 := baseAdmitReq()
	req2.ExpectedHeadSHA = testHeadSHA2
	req2.Trigger = true
	res2, err := h.svc.Admit(ctx, req2)
	if err != nil {
		t.Fatalf("Admit head2: %v", err)
	}
	if _, err := h.svc.Submit(ctx, externalreview.SubmitRequest{
		AdmissionID: res2.Admission.ID,
		RunID:       res2.Run.ID,
		Verdict:     domain.VerdictApproved,
		Event:       githubreview.EventApprove,
		Body:        "Approved head2",
	}); err != nil {
		t.Fatalf("Submit head2: %v", err)
	}

	// Advance head again -> existing approval is derived as stale!
	h.pr.mu.Lock()
	h.pr.headSHA = "dddddddddddddddddddddddddddddddddddddddd"
	h.pr.mu.Unlock()
	status, err := h.svc.Get(ctx, res2.Admission.ID, true)
	if err != nil {
		t.Fatalf("Get(refresh): %v", err)
	}
	if !status.HeadStale || !status.ApprovalStale || status.EffectiveState != "stale_head" {
		t.Fatalf("expected stale approval after head change, got %+v", status)
	}
}

func TestExternalPRReview_ClosedMidReviewBlocksWrite(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	req := baseAdmitReq()
	req.Trigger = true
	res, err := h.svc.Admit(ctx, req)
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	h.pr.mu.Lock()
	h.pr.state = "closed"
	h.pr.mu.Unlock()

	if _, err := h.svc.Submit(ctx, externalreview.SubmitRequest{
		AdmissionID: res.Admission.ID,
		RunID:       res.Run.ID,
		Verdict:     domain.VerdictApproved,
		Event:       githubreview.EventApprove,
		Body:        "LGTM",
	}); !errors.Is(err, externalreview.ErrPRNotOpen) {
		t.Fatalf("Submit on closed PR err = %v, want ErrPRNotOpen", err)
	}
	h.pr.mu.Lock()
	posts := h.pr.postCalls
	h.pr.mu.Unlock()
	if posts != 0 {
		t.Fatalf("closed PR submit must not post to GitHub, got %d POSTs", posts)
	}
}

func TestExternalPRReview_UnavailableQuotaDefersThenRecovers(t *testing.T) {
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	target := workerquota.Target{Harness: domain.HarnessCodex, Model: "codex-luna-max", Effort: "high"}
	qSource := &fakeQuotaSource{
		windows: map[workerquota.Target][]workerquota.Window{
			target: {{
				BucketID:       "codex-5h",
				Exhausted:      true,
				Remaining:      0,
				RemainingKnown: true,
				ObservedAt:     now.Add(-time.Minute),
				ValidUntil:     now.Add(15 * time.Minute),
				ResetAt:        now.Add(15 * time.Minute),
			}},
		},
	}
	policy := &workerquota.Policy{
		Role:    workerquota.RoleReviewer,
		Primary: &target,
		Source:  qSource,
	}

	h := newTestHarness(t, policy, nil)
	ctx := context.Background()

	admitRes, err := h.svc.Admit(ctx, baseAdmitReq())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	if admitRes.Route.QuotaAvailable {
		t.Fatalf("expected quota unavailable in planned route, got %+v", admitRes.Route)
	}

	trig, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: admitRes.Admission.ID})
	if !errors.Is(err, externalreview.ErrQuotaUnavailable) {
		t.Fatalf("Trigger(exhausted quota) err = %v, want ErrQuotaUnavailable", err)
	}
	if !trig.Deferred || trig.Run.Status != domain.ExternalReviewRunDeferred || h.launcher.spawnCount() != 0 {
		t.Fatalf("expected deferred run and 0 spawns, got %+v spawns=%d", trig, h.launcher.spawnCount())
	}

	// Quota recovers -> next Trigger promotes deferred run and spawns reviewer once.
	qSource.mu.Lock()
	qSource.windows[target] = []workerquota.Window{{
		BucketID:       "codex-5h",
		Exhausted:      false,
		Remaining:      80,
		RemainingKnown: true,
		ObservedAt:     now,
		ValidUntil:     now.Add(15 * time.Minute),
	}}
	qSource.mu.Unlock()

	trig2, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: admitRes.Admission.ID})
	if err != nil || !trig2.Created || trig2.Run.ID != trig.Run.ID || h.launcher.spawnCount() != 1 {
		t.Fatalf("expected promoted deferred run on quota recovery, got %+v err=%v spawns=%d", trig2, err, h.launcher.spawnCount())
	}
}

func TestExternalPRReview_PublicationFailureAndReplayWithoutRerunningLLM(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	req := baseAdmitReq()
	req.Trigger = true
	res, err := h.svc.Admit(ctx, req)
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}

	// Simulate transient GitHub 503 during publication.
	h.pr.mu.Lock()
	h.pr.postStatus = http.StatusServiceUnavailable
	h.pr.mu.Unlock()

	sub, err := h.svc.Submit(ctx, externalreview.SubmitRequest{
		AdmissionID: res.Admission.ID,
		RunID:       res.Run.ID,
		Verdict:     domain.VerdictChangesRequested,
		Event:       githubreview.EventRequestChanges,
		Body:        "Fix missing error check.",
		Findings:    []domain.ExternalPRReviewFinding{{Path: "app.go", Line: 12, Side: "RIGHT", Body: "Handle err."}},
	})
	if err != nil {
		t.Fatalf("Submit should succeed durably even when GitHub POST degrades: %v", err)
	}
	if sub.Status != domain.ExternalReviewRunComplete ||
		sub.Verdict != domain.VerdictChangesRequested ||
		sub.GithubReviewState != domain.GithubReviewStateDegraded ||
		sub.HandoffStatus != domain.ExternalHandoffOperatorPending {
		t.Fatalf("expected durable verdict with DEGRADED publication, got %+v", sub)
	}

	// GitHub recovers -> ReconcilePublications replays WITHOUT launching reviewer again.
	h.pr.mu.Lock()
	h.pr.postStatus = http.StatusOK
	h.pr.mu.Unlock()

	if err := h.svc.ReconcilePublications(ctx); err != nil {
		t.Fatalf("ReconcilePublications: %v", err)
	}
	status, err := h.svc.Get(ctx, res.Admission.ID, false)
	if err != nil || status.LatestRun == nil {
		t.Fatalf("Get: %+v, %v", status, err)
	}
	if status.LatestRun.GithubReviewState != domain.GithubReviewStateChangesRequested || status.LatestRun.GithubReviewID == "" {
		t.Fatalf("expected published GitHub review after replay, got %+v", status.LatestRun)
	}
	if h.launcher.spawnCount() != 1 {
		t.Fatalf("replay must NOT rerun LLM; expected 1 spawn, got %d", h.launcher.spawnCount())
	}
}

func TestExternalPRReview_ManualRereviewExplicitBoundedAndAuditable(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	req := baseAdmitReq()
	req.Trigger = true
	res, err := h.svc.Admit(ctx, req)
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	// Complete initial run.
	if _, err := h.svc.Submit(ctx, externalreview.SubmitRequest{
		AdmissionID: res.Admission.ID,
		RunID:       res.Run.ID,
		Verdict:     domain.VerdictChangesRequested,
		Event:       githubreview.EventRequestChanges,
		Body:        "Initial pass",
	}); err != nil {
		t.Fatalf("Submit initial: %v", err)
	}

	// Manual re-review without reason must fail.
	if _, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{
		AdmissionID: res.Admission.ID,
		Rereview:    true,
	}); !errors.Is(err, externalreview.ErrInvalid) {
		t.Fatalf("manual re-review without reason err = %v, want ErrInvalid", err)
	}

	// Execute up to MaxExternalManualRereviewsPerHead (3) auditable re-reviews.
	for i := 1; i <= domain.MaxExternalManualRereviewsPerHead; i++ {
		trig, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{
			AdmissionID: res.Admission.ID,
			Rereview:    true,
			Reason:      "operator requested second look",
			RequestedBy: "wangyu0426",
		})
		if err != nil || !trig.Created {
			t.Fatalf("rereview %d: %+v, %v", i, trig, err)
		}
		if trig.Run.TriggerSource != domain.ExternalReviewTriggerManualRereview || trig.Run.RereviewReason == "" {
			t.Fatalf("expected auditable re-review metadata, got %+v", trig.Run)
		}
		if _, err := h.svc.Submit(ctx, externalreview.SubmitRequest{
			AdmissionID: res.Admission.ID,
			RunID:       trig.Run.ID,
			Verdict:     domain.VerdictApproved,
			Event:       githubreview.EventApprove,
			Body:        "Rereview pass",
		}); err != nil {
			t.Fatalf("submit rereview %d: %v", i, err)
		}
	}

	// 4th manual re-review on same head must be rejected by bounded cap.
	if _, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{
		AdmissionID: res.Admission.ID,
		Rereview:    true,
		Reason:      "exceeds cap",
	}); !errors.Is(err, externalreview.ErrRereviewLimitExceeded) {
		t.Fatalf("4th manual re-review err = %v, want ErrRereviewLimitExceeded", err)
	}
}

func TestExternalPRReview_LinkedIssueFailClosedPRMasqueradeAndOverflow(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	// Nil IssueVerifier fails closed (even on --dry-run) and writes nothing.
	unverifiedSvc := externalreview.New(externalreview.Config{
		Store:          h.st,
		LivePR:         h.submitter,
		NativeReviewer: h.submitter,
		IssueVerifier:  nil,
		Launcher:       h.launcher,
		Checkout:       h.checkout,
		Clock:          func() time.Time { return h.now },
	})
	dryReq := baseAdmitReq()
	dryReq.DryRun = true
	if _, err := unverifiedSvc.Admit(ctx, dryReq); !errors.Is(err, externalreview.ErrIssueMismatch) {
		t.Fatalf("Admit(nil IssueVerifier, dry-run) err = %v, want ErrIssueMismatch", err)
	}
	if items, _ := h.svc.List(ctx, ""); len(items) != 0 {
		t.Fatalf("expected 0 persisted admissions on failed dry-run, got %d", len(items))
	}

	// PR masquerading as an issue (#11 has pull_request field) is rejected.
	prIssueReq := baseAdmitReq()
	prIssueReq.LinkedIssue = "#11"
	if _, err := h.svc.Admit(ctx, prIssueReq); !errors.Is(err, externalreview.ErrIssueMismatch) {
		t.Fatalf("Admit(PR masquerade #11) err = %v, want ErrIssueMismatch", err)
	}

	// Overflowing issue number is rejected cleanly without strconv overflow wrap.
	overflowReq := baseAdmitReq()
	overflowReq.LinkedIssue = "#99999999999999999999999999999"
	if _, err := h.svc.Admit(ctx, overflowReq); !errors.Is(err, externalreview.ErrIssueMismatch) {
		t.Fatalf("Admit(overflow issue) err = %v, want ErrIssueMismatch", err)
	}
}

func TestExternalPRReview_IntentBypassConcurrencyAndCaseInsensitiveDedupe(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	// Mixed-case repository name canonicalizes to the same admission and dedupes across restarts.
	req1 := baseAdmitReq()
	req1.Repo = "WangYu0426/AO-Eval-Lab"
	res1, err := h.svc.Admit(ctx, req1)
	if err != nil || !res1.Created {
		t.Fatalf("Admit(mixed-case): %+v, %v", res1, err)
	}
	req2 := baseAdmitReq()
	req2.Repo = "wangyu0426/ao-eval-lab"
	res2, err := h.svc.Admit(ctx, req2)
	if err != nil || res2.Created || res2.Admission.ID != res1.Admission.ID {
		t.Fatalf("Admit(lower-case) should reuse canonical admission: %+v, %v", res2, err)
	}

	// Ordinary trigger MUST reject arbitrary non-initial ReviewIntent (closing the re-review bypass).
	if _, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{
		AdmissionID:  res1.Admission.ID,
		ReviewIntent: "bypass-arbitrary-intent",
	}); !errors.Is(err, externalreview.ErrInvalid) {
		t.Fatalf("Trigger(arbitrary intent without rereview) err = %v, want ErrInvalid", err)
	}

	// Manual re-review MUST reject invalid or out-of-range ReviewIntent server-side.
	for _, badIntent := range []string{"initial", "custom", "manual_rereview:0", "manual_rereview:4", "manual_rereview:999"} {
		if _, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{
			AdmissionID:  res1.Admission.ID,
			Rereview:     true,
			Reason:       "audit reason",
			ReviewIntent: badIntent,
		}); !errors.Is(err, externalreview.ErrInvalid) {
			t.Fatalf("Trigger(rereview, badIntent=%q) err = %v, want ErrInvalid", badIntent, err)
		}
	}

	// Start initial review pass.
	trig1, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: res1.Admission.ID})
	if err != nil || !trig1.Created {
		t.Fatalf("Trigger(initial): %+v, %v", trig1, err)
	}
	// Verify reviewer prompt explicitly instructs how to obtain the PR diff.
	h.launcher.mu.Lock()
	prompt := h.launcher.spawns[0].PromptOverride
	h.launcher.mu.Unlock()
	if !strings.Contains(prompt, "git diff "+testBaseSHA+"..."+testHeadSHA) {
		t.Fatalf("reviewer prompt missing explicit git diff command: %s", prompt)
	}

	// Concurrent manual re-review while initial run is live must fail with ErrReviewAlreadyRunning.
	if _, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{
		AdmissionID: res1.Admission.ID,
		Rereview:    true,
		Reason:      "concurrent attempt",
	}); !errors.Is(err, externalreview.ErrReviewAlreadyRunning) {
		t.Fatalf("concurrent rereview err = %v, want ErrReviewAlreadyRunning", err)
	}
	if h.launcher.spawnCount() != 1 {
		t.Fatalf("expected 1 spawn, got %d", h.launcher.spawnCount())
	}
}

func TestExternalPRReview_ExplicitOverrideRespectsQuotaAndRouteReady(t *testing.T) {
	now := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	codexTarget := workerquota.Target{Harness: domain.HarnessCodex, Model: "codex-luna-max", Effort: "high"}
	claudeTarget := workerquota.Target{Harness: domain.HarnessClaudeCode, Model: "claude-opus-4-6", Effort: "high"}

	qSource := &fakeQuotaSource{
		windows: map[workerquota.Target][]workerquota.Window{
			codexTarget: {{
				BucketID: "codex-5h", Exhausted: false, Remaining: 90, RemainingKnown: true,
				ObservedAt: now, ValidUntil: now.Add(15 * time.Minute),
			}},
			claudeTarget: {{
				BucketID: "claude-5h", Exhausted: true, Remaining: 0, RemainingKnown: true,
				ObservedAt: now, ValidUntil: now.Add(20 * time.Minute), ResetAt: now.Add(20 * time.Minute),
			}},
		},
	}
	policy := &workerquota.Policy{
		Role:    workerquota.RoleReviewer,
		Primary: &codexTarget,
		Source:  qSource,
	}

	h := newTestHarness(t, policy, nil)
	ctx := context.Background()

	admitRes, err := h.svc.Admit(ctx, baseAdmitReq())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}

	// Explicit harness override to exhausted claude-code MUST NOT bypass quota!
	trig, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{
		AdmissionID: admitRes.Admission.ID,
		Harness:     domain.ReviewerClaudeCode,
		Model:       "claude-opus-4-6",
		Effort:      "high",
	})
	if !errors.Is(err, externalreview.ErrQuotaUnavailable) {
		t.Fatalf("Trigger(exhausted override) err = %v, want ErrQuotaUnavailable", err)
	}
	if !trig.Deferred || trig.Run.Status != domain.ExternalReviewRunDeferred || trig.Run.DeferralRetryAt == nil || h.launcher.spawnCount() != 0 {
		t.Fatalf("expected deferred override run with retryAt and 0 spawns, got %+v spawns=%d", trig, h.launcher.spawnCount())
	}

	// Unavailable route via RouteReady MUST defer without spawning.
	unreadySvc := externalreview.New(externalreview.Config{
		Store:          h.st,
		LivePR:         h.submitter,
		NativeReviewer: h.submitter,
		IssueVerifier:  h.submitter,
		Launcher:       h.launcher,
		Checkout:       h.checkout,
		Quota:          policy,
		RouteReady:     func(context.Context, workerquota.Target) bool { return false },
		Clock:          func() time.Time { return h.now },
	})
	trigUnready, err := unreadySvc.Trigger(ctx, externalreview.TriggerRequest{
		AdmissionID: admitRes.Admission.ID,
		Harness:     domain.ReviewerCodex,
	})
	if !errors.Is(err, externalreview.ErrQuotaUnavailable) || !trigUnready.Deferred || trigUnready.Route.DeferralReason != "reviewer_route_unavailable" {
		t.Fatalf("Trigger(unready route) = %+v, err=%v", trigUnready, err)
	}
	if h.launcher.spawnCount() != 0 {
		t.Fatalf("unready route must not spawn reviewer, got %d", h.launcher.spawnCount())
	}
}

func TestExternalPRReview_OrphanedRunRecoveryAndCompletedRunPreservation(t *testing.T) {
	h := newTestHarness(t, nil, nil)
	ctx := context.Background()

	admitRes, err := h.svc.Admit(ctx, baseAdmitReq())
	if err != nil {
		t.Fatalf("Admit: %v", err)
	}
	trig1, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: admitRes.Admission.ID})
	if err != nil || !trig1.Created {
		t.Fatalf("Trigger 1: %+v, %v", trig1, err)
	}

	// While live reviewer handle is alive, ReconcileRunningRuns and Trigger MUST NOT reap or double-run.
	if err := h.svc.ReconcileRunningRuns(ctx); err != nil {
		t.Fatalf("ReconcileRunningRuns(alive): %v", err)
	}
	dedup, err := h.svc.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: admitRes.Admission.ID})
	if err != nil || !dedup.Deduped || dedup.Run.ID != trig1.Run.ID || h.launcher.spawnCount() != 1 {
		t.Fatalf("expected live run dedupe without double-run, got %+v err=%v spawns=%d", dedup, err, h.launcher.spawnCount())
	}

	// Simulate reviewer process exit / daemon crash: handle is dead.
	h.launcher.setAlive(trig1.Run.ReviewerHandleID, false)
	restarted := h.newService(nil, nil)
	if err := restarted.ReconcileRunningRuns(ctx); err != nil {
		t.Fatalf("ReconcileRunningRuns(dead): %v", err)
	}
	// ReconcileRunningRuns must mark it failed and NOT silently spawn a replacement.
	status, err := restarted.Get(ctx, admitRes.Admission.ID, false)
	if err != nil || status.LatestRun == nil || status.LatestRun.Status != domain.ExternalReviewRunFailed {
		t.Fatalf("expected orphaned run to be marked failed, got %+v err=%v", status.LatestRun, err)
	}
	if h.launcher.spawnCount() != 1 {
		t.Fatalf("recovery must not silently relaunch reviewer, got %d spawns", h.launcher.spawnCount())
	}

	// Explicit operator retry now succeeds cleanly!
	trig2, err := restarted.Trigger(ctx, externalreview.TriggerRequest{AdmissionID: admitRes.Admission.ID})
	if err != nil || !trig2.Created || trig2.Run.ID == trig1.Run.ID || h.launcher.spawnCount() != 2 {
		t.Fatalf("explicit retry after orphan recovery failed: %+v err=%v spawns=%d", trig2, err, h.launcher.spawnCount())
	}

	// Complete trig2, then simulate its process exiting -> ReconcileRunningRuns MUST preserve completed run!
	completed, err := restarted.Submit(ctx, externalreview.SubmitRequest{
		AdmissionID: admitRes.Admission.ID,
		RunID:       trig2.Run.ID,
		Verdict:     domain.VerdictApproved,
		Event:       githubreview.EventApprove,
		Body:        "Looks good",
	})
	if err != nil || completed.Status != domain.ExternalReviewRunComplete {
		t.Fatalf("Submit: %+v, %v", completed, err)
	}
	h.launcher.setAlive(trig2.Run.ReviewerHandleID, false)
	if err := restarted.ReconcileRunningRuns(ctx); err != nil {
		t.Fatalf("ReconcileRunningRuns(post-complete): %v", err)
	}
	after, err := restarted.Get(ctx, admitRes.Admission.ID, false)
	if err != nil || after.LatestRun == nil || after.LatestRun.Status != domain.ExternalReviewRunComplete || after.LatestRun.Verdict != domain.VerdictApproved {
		t.Fatalf("completed run must be preserved, got %+v err=%v", after.LatestRun, err)
	}

	// Interrupted launch (running row with empty ReviewerHandleID left after crash) is also reaped.
	interrupted := domain.ExternalPRReviewRun{
		ID:            "extrun-interrupted-crash",
		AdmissionID:   admitRes.Admission.ID,
		ProjectID:     admitRes.Admission.ProjectID,
		PRURL:         admitRes.Admission.PRURL,
		TargetHeadSHA: admitRes.Admission.ExpectedHeadSHA,
		TargetBaseSHA: admitRes.Admission.ExpectedBaseSHA,
		Harness:       domain.ReviewerCodex,
		InterfaceMode: domain.ReviewerInterfaceTUI,
		TriggerSource: domain.ExternalReviewTriggerManualRereview,
		ReviewIntent:  "manual_rereview:1",
		RereviewReason: "crash test",
		Status:        domain.ExternalReviewRunRunning,
		FindingsJSON:  "[]",
		CreatedAt:     h.now,
		UpdatedAt:     h.now,
	}
	if err := h.st.InsertExternalPRReviewRun(ctx, interrupted); err != nil {
		t.Fatalf("insert interrupted run: %v", err)
	}
	if err := restarted.ReconcileRunningRuns(ctx); err != nil {
		t.Fatalf("ReconcileRunningRuns(interrupted): %v", err)
	}
	reaped, found, err := h.st.GetExternalPRReviewRun(ctx, interrupted.ID)
	if err != nil || !found || reaped.Status != domain.ExternalReviewRunFailed {
		t.Fatalf("expected interrupted launch row to be reaped as failed, got %+v found=%v err=%v", reaped, found, err)
	}
}
