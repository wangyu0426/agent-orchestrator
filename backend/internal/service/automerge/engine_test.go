package automerge_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/automerge"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

var (
	headA = strings.Repeat("a", 40)
	headB = strings.Repeat("b", 40)
)

// github is the provider as both the gate reader and the guarded merge see it.
type github struct {
	facts    map[int]*ports.SCMAutoMergeFacts
	reads    int
	merges   []ports.SCMMergeRequest
	readErr  error
	mergeErr error
	onRead   func()
}

func (g *github) AutoMergeFacts(_ context.Context, ref ports.SCMPRRef) (ports.SCMAutoMergeFacts, error) {
	g.reads++
	if g.onRead != nil {
		g.onRead()
	}
	return *g.facts[ref.Number], g.readErr
}

func (g *github) FetchPullRequests(_ context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	f := g.facts[refs[0].Number]
	return []ports.SCMObservation{{
		Fetched:      true,
		PR:           ports.SCMPRObservation{Number: refs[0].Number, HeadSHA: f.HeadSHA},
		CI:           ports.SCMCIObservation{Summary: string(domain.CIPassing), HeadSHA: f.HeadSHA},
		Mergeability: ports.SCMMergeabilityObservation{State: string(domain.MergeMergeable)},
	}}, nil
}

func (g *github) FetchReviewThreads(context.Context, ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	return ports.SCMReviewObservation{}, nil
}

func (g *github) MergePullRequest(_ context.Context, request ports.SCMMergeRequest) (ports.SCMMergeResult, error) {
	g.merges = append(g.merges, request)
	if g.mergeErr != nil {
		return ports.SCMMergeResult{}, g.mergeErr
	}
	g.facts[request.PR.Number].Open = false
	return ports.SCMMergeResult{MergeCommitSHA: "squashed"}, nil
}

type fixture struct {
	t      *testing.T
	ctx    context.Context
	store  *sqlite.Store
	gh     *github
	engine *automerge.Engine
	now    time.Time
}

func url(n int) string { return fmt.Sprintf("https://github.com/acme/app/pull/%d", n) }

func newFixture(t *testing.T, policy *domain.AutoMergeConfig) *fixture {
	t.Helper()
	f := &fixture{
		t: t, ctx: context.Background(), store: sqlitetest.MustOpen(t),
		gh:  &github{facts: map[int]*ports.SCMAutoMergeFacts{}},
		now: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}
	if err := f.store.UpsertProject(f.ctx, domain.ProjectRecord{
		ID: "mer", Path: "/tmp/mer", RegisteredAt: f.now, Config: domain.ProjectConfig{AutoMerge: policy},
	}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	return f
}

// restart replaces the engine, dropping everything it held in memory.
func (f *fixture) restart() {
	f.engine = automerge.NewEngine(automerge.Deps{
		Store: f.store, Reader: f.gh, Clock: func() time.Time { return f.now },
		Merger: prsvc.NewActionService(prsvc.ActionDeps{Store: f.store, Reader: f.gh, Merger: f.gh, MergeWriter: f.store}),
	})
}

func enabled() *domain.AutoMergeConfig {
	return &domain.AutoMergeConfig{Enabled: true, RequiredChecks: []string{"test"}}
}

// addPR tracks a fully green, approved PR for a new worker session.
func (f *fixture) addPR(n int) domain.SessionRecord {
	f.t.Helper()
	session, err := f.store.CreateSession(f.ctx, domain.SessionRecord{
		ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		IssueID:   domain.IssueID(fmt.Sprintf("github:acme/app#%d", 100+n)),
		Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: f.now},
		Metadata:  domain.SessionMetadata{Branch: fmt.Sprintf("ao/mer-%d/root", n), WorkspacePath: "/ws"},
		CreatedAt: f.now, UpdatedAt: f.now,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.writePR(session.ID, n, headA)
	f.review(session.ID, n, fmt.Sprintf("run-%d", n), headA, domain.VerdictApproved)
	f.gh.facts[n] = &ports.SCMAutoMergeFacts{
		HeadSHA: headA, Open: true, SourceBranch: fmt.Sprintf("ao/mer-%d/topic", n),
		BaseBranch: "main", DefaultBranch: "main", Body: fmt.Sprintf("Work.\n\nCloses #%d", 100+n),
		ClosingIssues: []string{fmt.Sprintf("acme/app#%d", 100+n)},
		Mergeable:     "MERGEABLE", MergeState: "CLEAN",
		Checks: []ports.SCMCheckObservation{{Name: "test", Status: string(domain.PRCheckPassed)}},
	}
	return session
}

func (f *fixture) writePR(session domain.SessionID, n int, head string) {
	f.t.Helper()
	if err := f.store.WriteSCMObservation(f.ctx, domain.PullRequest{
		URL: url(n), SessionID: session, Number: n, Provider: "github", Host: "github.com", Repo: "acme/app",
		HeadSHA: head, TargetBranch: "main", CI: domain.CIPassing, Mergeability: domain.MergeMergeable, UpdatedAt: f.now,
	}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) review(session domain.SessionID, n int, id, head string, verdict domain.ReviewVerdict) {
	f.t.Helper()
	review := domain.Review{
		ID: fmt.Sprintf("review-%d", n), SessionID: session, ProjectID: "mer", Harness: domain.ReviewerClaudeCode,
		PRURL: url(n), CreatedAt: f.now, UpdatedAt: f.now,
	}
	if err := f.store.UpsertReview(f.ctx, review); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.InsertReviewRun(f.ctx, domain.ReviewRun{
		ID: id, ReviewID: review.ID, SessionID: session, Harness: review.Harness, PRURL: url(n),
		TargetSHA: head, Status: domain.ReviewRunComplete, Verdict: verdict, CreatedAt: f.now,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sweep() {
	f.t.Helper()
	if err := f.engine.Sweep(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) failingGate(n int) domain.AutoMergeGate {
	f.t.Helper()
	e, ok, err := f.store.GetAutoMergeEvaluation(f.ctx, url(n))
	if err != nil || !ok {
		f.t.Fatalf("evaluation: ok=%v err=%v", ok, err)
	}
	return e.FailingGate
}

func (f *fixture) records() []domain.AutoMergeRecord {
	f.t.Helper()
	records, err := f.store.ListAutoMergeRecords(f.ctx, "mer", 10)
	if err != nil {
		f.t.Fatal(err)
	}
	return records
}

func TestGreenPRMergesWithAudit(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.sweep()

	if len(f.gh.merges) != 1 || f.gh.merges[0].Method != ports.SCMMergeSquash || f.gh.merges[0].ExpectedHeadSHA != headA {
		t.Fatalf("merges = %+v", f.gh.merges)
	}
	records := f.records()
	if len(records) != 1 || records[0].Outcome != domain.AutoMergeMerged || records[0].HeadSHA != headA ||
		records[0].MergeCommitSHA != "squashed" || records[0].CreatedAt.IsZero() || len(records[0].Gates) != 9 {
		t.Fatalf("records = %+v", records)
	}
	pr, _, err := f.store.GetPR(f.ctx, url(1))
	if err != nil || !pr.Merged {
		t.Fatalf("pr not recorded merged: %+v %v", pr, err)
	}
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatal("merged twice")
	}
}

func TestPolicyOffOrPausedDoesNothing(t *testing.T) {
	for name, policy := range map[string]*domain.AutoMergeConfig{
		"unset":       nil,
		"disabled":    {RequiredChecks: []string{"test"}},
		"kill switch": {Enabled: true, Paused: true, RequiredChecks: []string{"test"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, policy)
			f.addPR(1)
			f.sweep()
			_, evaluated, err := f.store.GetAutoMergeEvaluation(f.ctx, url(1))
			if err != nil || evaluated || f.gh.reads != 0 || len(f.gh.merges) != 0 {
				t.Fatalf("evaluated=%v reads=%d merges=%d err=%v", evaluated, f.gh.reads, len(f.gh.merges), err)
			}
		})
	}
}

// The kill switch must stop a merge whose gates are already being read.
func TestKillSwitchDuringEvaluation(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.onRead = func() {
		policy := enabled()
		policy.Paused = true
		if _, err := f.store.UpdateProjectSettings(f.ctx, "mer", "", domain.ProjectConfig{AutoMerge: policy}); err != nil {
			t.Fatal(err)
		}
	}
	f.sweep()
	if len(f.gh.merges) != 0 || len(f.records()) != 0 {
		t.Fatalf("merges=%d records=%d", len(f.gh.merges), len(f.records()))
	}
}

func TestEachGateBlocks(t *testing.T) {
	facts := func(change func(*ports.SCMAutoMergeFacts)) func(*fixture, domain.SessionRecord) {
		return func(f *fixture, _ domain.SessionRecord) { change(f.gh.facts[1]) }
	}
	comment := func(trusted bool, body string, minute int) ports.SCMAutoMergeComment {
		return ports.SCMAutoMergeComment{Trusted: trusted, Body: body, CreatedAt: time.Unix(int64(minute*60), 0)}
	}
	cases := []struct {
		name   string
		change func(*fixture, domain.SessionRecord)
		gate   domain.AutoMergeGate
	}{
		{"red required check", facts(func(f *ports.SCMAutoMergeFacts) { f.Checks[0].Status = "failed" }), domain.AutoMergeGateCI},
		{"skipped required check", facts(func(f *ports.SCMAutoMergeFacts) { f.Checks[0].Status = "skipped" }), domain.AutoMergeGateCI},
		{"pending required check", facts(func(f *ports.SCMAutoMergeFacts) { f.Checks[0].Status = "in_progress" }), domain.AutoMergeGateCI},
		{"no checks reported", facts(func(f *ports.SCMAutoMergeFacts) { f.Checks = nil }), domain.AutoMergeGateCI},
		{"only skipped optional checks", facts(func(f *ports.SCMAutoMergeFacts) {
			f.Checks = []ports.SCMCheckObservation{{Name: "mobile", Status: "skipped"}}
		}), domain.AutoMergeGateCI},
		{"red optional check", facts(func(f *ports.SCMAutoMergeFacts) {
			f.Checks = append(f.Checks, ports.SCMCheckObservation{Name: "lint", Status: "failed"})
		}), domain.AutoMergeGateCI},
		{"fresh changes requested over stored approval", facts(func(f *ports.SCMAutoMergeFacts) { f.ChangesRequested = true }), domain.AutoMergeGateReview},
		{"unknown optional check", facts(func(f *ports.SCMAutoMergeFacts) {
			f.Checks = append(f.Checks, ports.SCMCheckObservation{Name: "lint", Status: "unknown"})
		}), domain.AutoMergeGateCI},
		{"cancelled optional check", facts(func(f *ports.SCMAutoMergeFacts) {
			f.Checks = append(f.Checks, ports.SCMCheckObservation{Name: "lint", Status: "cancelled"})
		}), domain.AutoMergeGateCI},
		{"unresolved thread", facts(func(f *ports.SCMAutoMergeFacts) { f.UnresolvedThreads = 1 }), domain.AutoMergeGateThreads},
		{"reference only", facts(func(f *ports.SCMAutoMergeFacts) { f.Body = "Refs #101" }), domain.AutoMergeGateCloses},
		{"closes another issue", facts(func(f *ports.SCMAutoMergeFacts) { f.Body = "Closes #1010" }), domain.AutoMergeGateCloses},
		{"not linked by GitHub", facts(func(f *ports.SCMAutoMergeFacts) { f.ClosingIssues = nil }), domain.AutoMergeGateCloses},
		{"conflict", facts(func(f *ports.SCMAutoMergeFacts) { f.Mergeable, f.MergeState = "CONFLICTING", "DIRTY" }), domain.AutoMergeGateMergeable},
		{"behind base", facts(func(f *ports.SCMAutoMergeFacts) { f.MergeState = "BEHIND" }), domain.AutoMergeGateMergeable},
		{"hold label", facts(func(f *ports.SCMAutoMergeFacts) { f.Labels = []string{"AO:Hold"} }), domain.AutoMergeGateHold},
		{"hold comment", facts(func(f *ports.SCMAutoMergeFacts) {
			f.Comments = []ports.SCMAutoMergeComment{comment(true, "/ao hold\nwaiting", 1), comment(false, "/ao unhold", 2)}
		}), domain.AutoMergeGateHold},
		{"head moved after approval", facts(func(f *ports.SCMAutoMergeFacts) { f.HeadSHA = headB }), domain.AutoMergeGateHead},
		{"fork", facts(func(f *ports.SCMAutoMergeFacts) { f.CrossRepository = true }), domain.AutoMergeGateEligible},
		{"not an AO branch", facts(func(f *ports.SCMAutoMergeFacts) { f.SourceBranch = "dependabot/x" }), domain.AutoMergeGateEligible},
		{"another session's branch", facts(func(f *ports.SCMAutoMergeFacts) { f.SourceBranch = "ao/mer-2/x" }), domain.AutoMergeGateEligible},
		{"stacked base", facts(func(f *ports.SCMAutoMergeFacts) { f.BaseBranch = "ao/mer-1/root" }), domain.AutoMergeGateEligible},
		{"observed new head", func(f *fixture, s domain.SessionRecord) { f.writePR(s.ID, 1, headB) }, domain.AutoMergeGateReview},
		{"later changes requested", func(f *fixture, s domain.SessionRecord) {
			f.now = f.now.Add(time.Minute)
			if err := f.store.UpsertReview(f.ctx, domain.Review{ID: "review-codex", SessionID: s.ID, ProjectID: "mer", Harness: domain.ReviewerCodex, PRURL: url(1), CreatedAt: f.now, UpdatedAt: f.now}); err != nil {
				f.t.Fatal(err)
			}
			if err := f.store.InsertReviewRun(f.ctx, domain.ReviewRun{ID: "no", ReviewID: "review-codex", SessionID: s.ID, Harness: domain.ReviewerCodex, PRURL: url(1), TargetSHA: headA, Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, CreatedAt: f.now}); err != nil {
				f.t.Fatal(err)
			}
		}, domain.AutoMergeGateReview},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, enabled())
			session := f.addPR(1)
			tc.change(f, session)
			f.sweep()
			if len(f.gh.merges) != 0 || len(f.records()) != 0 {
				t.Fatalf("merged: %+v", f.gh.merges)
			}
			if got := f.failingGate(1); got != tc.gate {
				t.Fatalf("failing gate = %q, want %q", got, tc.gate)
			}
		})
	}
}

// A dismissal AO never observed must not leave the PR blocked.
func TestDismissedFreshChangesRequestMerges(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.facts[1].ChangesRequested = true
	f.sweep()
	f.gh.facts[1].ChangesRequested = false
	f.now = f.now.Add(time.Hour)
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatalf("failing gate = %q", f.failingGate(1))
	}
}

// A hold added to the linked issue after owner_hold passed changes nothing AO
// stores. The periodic re-read still finds it.
func TestHoldAddedAfterACleanEvaluationBlocks(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.facts[1].MergeState = "BEHIND"
	f.sweep()
	if got := f.failingGate(1); got != domain.AutoMergeGateMergeable {
		t.Fatalf("failing gate before the hold = %q", got)
	}

	// The blocker clears and the hold lands, with no stored change.
	f.gh.facts[1].MergeState = "CLEAN"
	f.gh.facts[1].Labels = []string{"hold"}
	f.now = f.now.Add(5 * time.Minute)
	f.sweep()
	if len(f.gh.merges) != 0 || f.failingGate(1) != domain.AutoMergeGateHold {
		t.Fatalf("merges=%d failing gate=%q", len(f.gh.merges), f.failingGate(1))
	}
}

func TestSkippedOptionalCheckDoesNotBlock(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.facts[1].Checks = append(f.gh.facts[1].Checks, ports.SCMCheckObservation{Name: "mobile", Status: "skipped"})
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatalf("failing gate = %q", f.failingGate(1))
	}
}

// A path-filtered workflow never reports on a PR outside its paths.
func TestAbsentRequiredCheckDoesNotBlock(t *testing.T) {
	policy := enabled()
	policy.RequiredChecks = append(policy.RequiredChecks, "replay")
	f := newFixture(t, policy)
	f.addPR(1)
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatalf("failing gate = %q", f.failingGate(1))
	}
}

func TestBlockingRequiredCheckIsNamed(t *testing.T) {
	for _, status := range []string{"failed", "in_progress", "skipped"} {
		t.Run(status, func(t *testing.T) {
			policy := enabled()
			policy.RequiredChecks = append(policy.RequiredChecks, "replay")
			f := newFixture(t, policy)
			f.addPR(1)
			f.gh.facts[1].Checks = append(f.gh.facts[1].Checks, ports.SCMCheckObservation{Name: "replay", Status: status})
			f.sweep()
			evaluation, _, err := f.store.GetAutoMergeEvaluation(f.ctx, url(1))
			if err != nil {
				t.Fatal(err)
			}
			if len(f.gh.merges) != 0 || evaluation.FailingGate != domain.AutoMergeGateCI || evaluation.Detail != "replay is "+status {
				t.Fatalf("merges=%d gate=%q detail=%q", len(f.gh.merges), evaluation.FailingGate, evaluation.Detail)
			}
		})
	}
}

func TestReleasedHoldMerges(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.facts[1].Comments = []ports.SCMAutoMergeComment{
		{Trusted: true, Body: "/ao hold", CreatedAt: f.now},
		{Trusted: true, Body: "/ao unhold", CreatedAt: f.now.Add(time.Minute)},
	}
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatalf("failing gate = %q", f.failingGate(1))
	}
}

// A failing gate is read once, then left until something that can change it does.
func TestFailingGateIsRereadOnlyPeriodically(t *testing.T) {
	f := newFixture(t, enabled())
	session := f.addPR(1)
	f.gh.facts[1].UnresolvedThreads = 1
	f.sweep()
	f.now = f.now.Add(5*time.Minute - time.Second)
	f.sweep()
	if f.gh.reads != 1 {
		t.Fatalf("reads = %d, want 1", f.gh.reads)
	}
	f.now = f.now.Add(time.Second)
	f.sweep()
	if f.gh.reads != 2 || len(f.gh.merges) != 0 {
		t.Fatalf("reads=%d merges=%d, want 2 and 0", f.gh.reads, len(f.gh.merges))
	}
	f.gh.facts[1].UnresolvedThreads = 0
	f.review(session.ID, 1, "again", headA, domain.VerdictApproved)
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatalf("not merged after a new verdict: %q", f.failingGate(1))
	}
}

func TestPendingMergeabilityAndReadErrorsRetryWithBackoff(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.facts[1].Mergeable, f.gh.facts[1].MergeState = "UNKNOWN", "UNKNOWN"
	f.sweep()
	f.sweep()
	if f.gh.reads != 1 {
		t.Fatalf("reads before backoff elapsed = %d", f.gh.reads)
	}
	f.now = f.now.Add(time.Minute)
	f.gh.readErr = errors.New("boom")
	if err := f.engine.Sweep(f.ctx); err == nil {
		t.Fatal("read error not reported")
	}
	f.now = f.now.Add(2 * time.Minute)
	f.gh.readErr = nil
	f.gh.facts[1].Mergeable, f.gh.facts[1].MergeState = "MERGEABLE", "CLEAN"
	f.sweep()
	if len(f.gh.merges) != 1 {
		t.Fatalf("not merged: %q", f.failingGate(1))
	}
}

func TestRefusedMergeIsRecordedOnceAndNotRetried(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.mergeErr = ports.ErrSCMNotMergeable
	if err := f.engine.Sweep(f.ctx); err == nil {
		t.Fatal("refusal not reported")
	}
	f.now = f.now.Add(time.Hour)
	f.sweep()
	records := f.records()
	if len(f.gh.merges) != 1 || len(records) != 1 || records[0].Outcome != domain.AutoMergeFailed {
		t.Fatalf("merges=%d records=%+v", len(f.gh.merges), records)
	}
	if got := f.failingGate(1); got != domain.AutoMergeGateMergeable {
		t.Fatalf("failing gate = %q", got)
	}
}

// An owner who turns auto-merge off after a lost result still gets the record settled.
func TestLostMergeResultIsReconciled(t *testing.T) {
	for name, policy := range map[string]*domain.AutoMergeConfig{
		"active":      enabled(),
		"disabled":    {RequiredChecks: []string{"test"}},
		"kill switch": {Enabled: true, Paused: true, RequiredChecks: []string{"test"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, enabled())
			f.addPR(1)
			f.gh.mergeErr = errors.New("connection reset")
			if err := f.engine.Sweep(f.ctx); err == nil {
				t.Fatal("error not reported")
			}
			if got := f.records()[0].Outcome; got != domain.AutoMergeUnknown {
				t.Fatalf("outcome = %q", got)
			}
			if _, err := f.store.UpdateProjectSettings(f.ctx, "mer", "", domain.ProjectConfig{AutoMerge: policy}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.MarkPRMerged(f.ctx, url(1), "landed", f.now); err != nil {
				t.Fatal(err)
			}
			f.sweep()
			if got := f.records()[0]; got.Outcome != domain.AutoMergeMerged || got.MergeCommitSHA != "landed" {
				t.Fatalf("record = %+v", got)
			}
		})
	}
}

// A request that never reached GitHub leaves the PR open: it is tried again,
// ever less often, and only the attempt that lands is recorded as merged.
func TestUnknownOutcomeOnAnOpenPRIsRetriedWithBackoff(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.gh.mergeErr = errors.New("connection reset")
	attempt := func(after time.Duration, want int) {
		t.Helper()
		f.now = f.now.Add(after)
		_ = f.engine.Sweep(f.ctx)
		if got := len(f.records()); got != want {
			t.Fatalf("after %s: attempts = %d, want %d", after, got, want)
		}
	}
	attempt(0, 1)
	attempt(29*time.Second, 1)
	attempt(time.Second, 2)
	attempt(59*time.Second, 2)
	f.gh.mergeErr = nil
	attempt(time.Second, 3)

	outcomes := map[domain.AutoMergeOutcome]int{}
	for _, record := range f.records() {
		outcomes[record.Outcome]++
	}
	if outcomes[domain.AutoMergeFailed] != 2 || outcomes[domain.AutoMergeMerged] != 1 {
		t.Fatalf("records = %+v", f.records())
	}
}

func TestGreenPRsMergeSeriallyAgainstTheNewBase(t *testing.T) {
	f := newFixture(t, enabled())
	f.addPR(1)
	f.addPR(2)
	f.sweep()
	if len(f.gh.merges) != 1 || f.gh.merges[0].PR.Number != 1 {
		t.Fatalf("first sweep merges = %+v", f.gh.merges)
	}
	// The first merge left the second conflicting with the new base.
	f.gh.facts[2].Mergeable, f.gh.facts[2].MergeState = "CONFLICTING", "DIRTY"
	f.sweep()
	if len(f.gh.merges) != 1 || f.failingGate(2) != domain.AutoMergeGateMergeable {
		t.Fatalf("second sweep merges = %+v", f.gh.merges)
	}
	if f.gh.reads != 2 {
		t.Fatalf("reads = %d, want a fresh one for the second PR", f.gh.reads)
	}
}
