package autoreview

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

type fakeStore struct {
	session domain.SessionRecord
	project domain.ProjectRecord
	prs     []domain.PullRequest
	runs    []domain.ReviewRun
}

func (f *fakeStore) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	return f.session, true, nil
}
func (f *fakeStore) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return []domain.SessionRecord{f.session}, nil
}
func (f *fakeStore) GetProject(context.Context, string) (domain.ProjectRecord, bool, error) {
	return f.project, true, nil
}
func (f *fakeStore) ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error) {
	return f.prs, nil
}
func (f *fakeStore) ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error) {
	return f.runs, nil
}

type budgetFakeStore struct {
	*fakeStore
	budget domain.AutoReviewRoundBudget
}

func (f *budgetFakeStore) GetAutoReviewRoundBudget(context.Context, string, string, int, string) (domain.AutoReviewRoundBudget, error) {
	return f.budget, nil
}

type fakeTrigger struct {
	calls   int
	harness domain.ReviewerHarness
	result  reviewcore.TriggerResult
	reuse   bool
}

func (f *fakeTrigger) TriggerAuto(_ context.Context, _ domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	f.calls++
	f.harness = harness
	if f.result.Reviews != nil || f.result.Runs != nil || f.result.SkipReason != "" {
		return f.result, nil
	}
	return reviewcore.TriggerResult{Created: true}, nil
}

func (f *fakeTrigger) ReusesAutoReviewProcess(context.Context, domain.SessionID, reviewcore.TriggerOptions) (bool, error) {
	return f.reuse, nil
}

func TestEvaluateSessionEligibility(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		mutate func(*fakeStore)
		want   bool
	}{
		{name: "eligible", want: true},
		{name: "disabled", mutate: func(f *fakeStore) { f.session.AutoReviewEnabled = false }},
		{name: "non-worker", mutate: func(f *fakeStore) { f.session.Kind = domain.KindOrchestrator }},
		{name: "active", mutate: func(f *fakeStore) { f.session.Activity.State = domain.ActivityActive }},
		{name: "idle less than threshold", mutate: func(f *fakeStore) { f.session.Activity.LastActivityAt = now.Add(-59 * time.Second) }},
		{name: "waiting input", mutate: func(f *fakeStore) { f.session.Activity.State = domain.ActivityWaitingInput }},
		{name: "blocked", mutate: func(f *fakeStore) { f.session.Activity.State = domain.ActivityBlocked }},
		{name: "terminated", mutate: func(f *fakeStore) { f.session.IsTerminated = true }},
		{name: "draft", want: true, mutate: func(f *fakeStore) { f.prs[0].Draft = true }},
		{name: "closed", mutate: func(f *fakeStore) { f.prs[0].Closed = true }},
		{name: "merged", mutate: func(f *fakeStore) { f.prs[0].Merged = true }},
		{name: "missing head", mutate: func(f *fakeStore) { f.prs[0].HeadSHA = "" }},
		{name: "no PR", mutate: func(f *fakeStore) { f.prs = nil }},
		{name: "approved current head", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: now}}
		}},
		{name: "changes requested current head", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now}}
		}},
		{name: "new head after changes requested", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "old", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now}}
		}},
		{name: "failed current head retries after backoff", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(-10 * time.Minute)},
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(-5 * time.Minute)},
			}
		}},
		{name: "failed current head defers during backoff", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(-10 * time.Minute)},
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(-5 * time.Minute)},
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(-time.Minute)},
			}
		}},
		{name: "manual failures do not spend the auto retry budget", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerManual, CreatedAt: now},
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerManual, CreatedAt: now.Add(time.Second)},
				{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerManual, CreatedAt: now.Add(2 * time.Second)},
			}
		}},
		{name: "cancelled current head waits for new commit", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunCancelled, CreatedAt: now}}
		}},
		{name: "new head after cancelled review", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "old", Status: domain.ReviewRunCancelled, CreatedAt: now}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{
				session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.AgentHarness("codex"), AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
			}
			if tt.mutate != nil {
				tt.mutate(store)
			}
			trigger := &fakeTrigger{}
			result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
			if err != nil {
				t.Fatal(err)
			}
			if result.Triggered != tt.want || (trigger.calls == 1) != tt.want {
				t.Fatalf("triggered=%v calls=%d, want %v (reason=%s)", result.Triggered, trigger.calls, tt.want, result.Reason)
			}
			if tt.want && trigger.harness != domain.ReviewerCodex {
				t.Fatalf("harness=%q, want codex", trigger.harness)
			}
		})
	}
}

func TestEvaluateSessionPausesThirdChangesRequestedRound(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &budgetFakeStore{
		fakeStore: &fakeStore{
			session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.AgentHarness("codex"), AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
			project: domain.ProjectRecord{ID: "p1"},
			prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
			runs:    []domain.ReviewRun{{ID: "third", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now}},
		},
		budget: domain.AutoReviewRoundBudget{RoundsUsed: 3, EffectiveLimit: 3, NeedsHuman: true, Reason: "round cap reached"},
	}
	trigger := &fakeTrigger{}
	result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if result.Triggered || trigger.calls != 0 || result.Reason != "automatic_review_round_limit_reached" || result.Detail != "round cap reached" {
		t.Fatalf("result=%+v calls=%d; want no dispatch and an actionable round-cap reason", result, trigger.calls)
	}
}

func TestExistingHeadDecisionUsesBackoffAndPermanentClassification(t *testing.T) {
	prURL := "pr1"
	base := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		runs        []domain.ReviewRun
		now         time.Time
		wantReason  string
		wantBlocked bool
	}{
		{
			name: "failed auto run within backoff defers",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed, Body: "temporary network error", CreatedAt: base},
			},
			now:         base.Add(30 * time.Second),
			wantReason:  "auto_review_retry_backoff",
			wantBlocked: true,
		},
		{
			name: "four transient failures recover after backoff expires",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed, Body: "timeout 1", CreatedAt: base},
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed, Body: "timeout 2", CreatedAt: base.Add(2 * time.Minute)},
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed, Body: "timeout 3", CreatedAt: base.Add(5 * time.Minute)},
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed, Body: "timeout 4", CreatedAt: base.Add(10 * time.Minute)},
			},
			now:         base.Add(10*time.Minute + 8*time.Minute),
			wantReason:  "",
			wantBlocked: false,
		},
		{
			name: "permanent auth/config failure blocks without retrying",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed, Body: "reviewer preflight: invalid API key", CreatedAt: base},
			},
			now:         base.Add(2 * time.Hour),
			wantReason:  "permanent_review_failure",
			wantBlocked: true,
		},
		{
			name: "other sha does not count",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "old", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed, CreatedAt: base},
			},
			now:         base.Add(10 * time.Second),
			wantReason:  "",
			wantBlocked: false,
		},
		{
			name: "manual failures do not count",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "sha1", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual, Status: domain.ReviewRunFailed, CreatedAt: base},
			},
			now:         base.Add(10 * time.Second),
			wantReason:  "",
			wantBlocked: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := existingHeadDecision(tt.runs, prURL, "sha1", tt.now)
			if got.Blocked != tt.wantBlocked || got.Reason != tt.wantReason {
				t.Fatalf("existingHeadDecision() = %+v, want blocked=%v reason=%q", got, tt.wantBlocked, tt.wantReason)
			}
		})
	}
}

func TestEvaluateSessionRoutesSoleRunningReviewThroughEngine(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	running := domain.ReviewRun{PRURL: "pr1", TargetSHA: "sha1", Harness: domain.ReviewerCodex, Status: domain.ReviewRunRunning, CreatedAt: now}
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
		runs:    []domain.ReviewRun{running},
	}
	trigger := &fakeTrigger{result: reviewcore.TriggerResult{
		Reviews: []reviewcore.PRReviewState{{PRURL: "pr1", TargetSHA: "sha1", Status: reviewcore.ReviewStateRunning}},
		Runs:    []domain.ReviewRun{running},
	}}

	result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if trigger.calls != 1 || result.Triggered || result.Reason != "review_running" {
		t.Fatalf("result=%+v calls=%d, want reconciled running skip", result, trigger.calls)
	}
}

func TestEvaluateSessionReportsCancelledAfterStaleRunningReconciliation(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
		runs:    []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "sha1", Harness: domain.ReviewerCodex, Status: domain.ReviewRunRunning}},
	}
	cancelled := domain.ReviewRun{PRURL: "pr1", TargetSHA: "sha1", Harness: domain.ReviewerCodex, Status: domain.ReviewRunCancelled}
	trigger := &fakeTrigger{result: reviewcore.TriggerResult{
		Reviews: []reviewcore.PRReviewState{{PRURL: "pr1", TargetSHA: "sha1", Status: reviewcore.ReviewStateNeedsReview}},
		Runs:    []domain.ReviewRun{cancelled},
	}}

	result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if trigger.calls != 1 || result.Triggered || result.Reason != "cancelled_same_sha" {
		t.Fatalf("result=%+v calls=%d, want cancelled_same_sha", result, trigger.calls)
	}
}

func TestEvaluateSessionReviewerHarnessPrecedence(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		session  domain.ReviewerHarness
		project  domain.ReviewerHarness
		worker   domain.AgentHarness
		expected domain.ReviewerHarness
	}{
		{name: "session wins", session: domain.ReviewerOpenCode, project: domain.ReviewerClaudeCode, worker: domain.AgentHarness("codex"), expected: domain.ReviewerOpenCode},
		{name: "project fallback", project: domain.ReviewerOpenCode, worker: domain.AgentHarness("codex"), expected: domain.ReviewerOpenCode},
		{name: "safe worker inheritance", worker: domain.HarnessCodex, expected: domain.ReviewerCodex},
		{name: "known reviewer outside safe inheritance set", worker: domain.HarnessKimi, expected: domain.ReviewerClaudeCode},
		{name: "non-reviewer worker fallback", worker: domain.HarnessAider, expected: domain.ReviewerClaudeCode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{
				session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: tt.worker, ReviewerHarness: tt.session, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
			}
			if tt.project != "" {
				store.project.Config.Reviewers = []domain.ReviewerConfig{{Harness: tt.project}}
			}
			trigger := &fakeTrigger{}
			result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
			if err != nil || !result.Triggered {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if trigger.harness != tt.expected {
				t.Fatalf("harness=%q, want %q", trigger.harness, tt.expected)
			}
		})
	}
}

type notifyingTrigger struct {
	called chan domain.SessionID
}

func (f *notifyingTrigger) TriggerAuto(_ context.Context, id domain.SessionID, _ domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	f.called <- id
	return reviewcore.TriggerResult{Created: true}, nil
}

func TestCoordinatorPeriodicallyEvaluatesPersistedFacts(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
	}
	trigger := &notifyingTrigger{called: make(chan domain.SessionID, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := New(store, trigger, Config{Clock: func() time.Time { return now }, SweepInterval: time.Millisecond}).Start(ctx)

	select {
	case id := <-trigger.called:
		if id != "s1" {
			t.Fatalf("triggered session = %q, want s1", id)
		}
	case <-time.After(time.Second):
		t.Fatal("periodic coordinator sweep did not evaluate persisted facts")
	}

	cancel()
	<-done
}

type evidenceCaptureFakeStore struct {
	*fakeStore
	captures []domain.ReviewEvidenceCaptureState
}

func (s *evidenceCaptureFakeStore) ListReviewEvidenceCaptureStatesBySession(context.Context, domain.SessionID) ([]domain.ReviewEvidenceCaptureState, error) {
	return s.captures, nil
}

func TestCoordinatorSkipsEvidenceBlockedPRsAndRespectsBackoff(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	baseSession := domain.SessionRecord{
		ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex,
		AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)},
	}

	t.Run("deterministic block skips trigger without hot loop", func(t *testing.T) {
		store := &evidenceCaptureFakeStore{
			fakeStore: &fakeStore{
				session: baseSession,
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "sha1", BaseSHA: "base1"}},
			},
			captures: []domain.ReviewEvidenceCaptureState{{
				SessionID: "s1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", BaseSHA: "base1",
				Classification: domain.EvidenceCaptureDeterministic, ReasonCode: "gitlink_changed",
				Reason: "submodule changed", Blocked: true, AttemptCount: 1, LastFailedAt: now,
			}},
		}
		trigger := &fakeTrigger{}
		result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
		if err != nil {
			t.Fatal(err)
		}
		if trigger.calls != 0 || result.Triggered || result.Reason != "evidence_capture_blocked" {
			t.Fatalf("result=%+v calls=%d, want evidence_capture_blocked without trigger", result, trigger.calls)
		}
	})

	t.Run("transient failure honors backoff then retries on expiry", func(t *testing.T) {
		retryAt := now.Add(time.Minute)
		store := &evidenceCaptureFakeStore{
			fakeStore: &fakeStore{
				session: baseSession,
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "sha1", BaseSHA: "base1"}},
			},
			captures: []domain.ReviewEvidenceCaptureState{{
				SessionID: "s1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", BaseSHA: "base1",
				Classification: domain.EvidenceCaptureTransient, Reason: "temp error",
				Blocked: false, AttemptCount: 1, LastFailedAt: now, NextRetryAt: &retryAt,
			}},
		}
		trigger := &fakeTrigger{}
		result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
		if err != nil {
			t.Fatal(err)
		}
		if trigger.calls != 0 || result.Triggered || result.Reason != "evidence_capture_retry_backoff" {
			t.Fatalf("during backoff: result=%+v calls=%d, want evidence_capture_retry_backoff", result, trigger.calls)
		}

		// After backoff expires, evaluation triggers normally.
		result, err = New(store, trigger, Config{Clock: func() time.Time { return retryAt.Add(time.Second) }}).EvaluateSession(context.Background(), "s1")
		if err != nil {
			t.Fatal(err)
		}
		if trigger.calls != 1 || !result.Triggered {
			t.Fatalf("after backoff: result=%+v calls=%d, want Triggered=true", result, trigger.calls)
		}
	})

	t.Run("skips blocked PR when another open PR is eligible", func(t *testing.T) {
		store := &evidenceCaptureFakeStore{
			fakeStore: &fakeStore{
				session: baseSession,
				project: domain.ProjectRecord{ID: "p1"},
				prs: []domain.PullRequest{
					{URL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "sha1", BaseSHA: "base1"},
					{URL: "https://github.com/o/r/pull/2", Number: 2, HeadSHA: "sha2", BaseSHA: "base2"},
				},
			},
			captures: []domain.ReviewEvidenceCaptureState{{
				SessionID: "s1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", BaseSHA: "base1",
				Classification: domain.EvidenceCaptureDeterministic, ReasonCode: "gitlink_changed",
				Reason: "submodule changed", Blocked: true, AttemptCount: 1, LastFailedAt: now,
			}},
		}
		trigger := &fakeTrigger{}
		result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
		if err != nil {
			t.Fatal(err)
		}
		if trigger.calls != 1 || !result.Triggered {
			t.Fatalf("multi-PR session with one blocked PR: result=%+v calls=%d, want Triggered=true", result, trigger.calls)
		}
	})
}
