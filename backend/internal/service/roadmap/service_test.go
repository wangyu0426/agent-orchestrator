package roadmap_test

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/roadmap"
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

type fakeGraph struct {
	view domain.TrackerDependencyGraphView
}

func (g fakeGraph) Get(context.Context, domain.ProjectID) (domain.TrackerDependencyGraphView, error) {
	return g.view, nil
}

type fakeStore struct {
	failSessions bool
	sessions     []domain.SessionRecord
	prs          map[domain.SessionID][]domain.PullRequest
	checks       map[string][]domain.PullRequestCheck
	reviews      map[string][]domain.PullRequestReview
	threads      map[string][]domain.PullRequestReviewThread
	feedback     map[string][]domain.PullRequestConversationFeedback
	runs         map[domain.SessionID][]domain.ReviewRun
	failPR       map[string]bool // checks fail for this PR URL
	calls        int
}

func (s *fakeStore) ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error) {
	s.calls++
	if s.failSessions {
		return nil, errors.New("sqlite: busy")
	}
	return s.sessions, nil
}
func (s *fakeStore) ListPRsBySession(_ context.Context, id domain.SessionID) ([]domain.PullRequest, error) {
	s.calls++
	return s.prs[id], nil
}
func (s *fakeStore) ListChecks(_ context.Context, u string) ([]domain.PullRequestCheck, error) {
	s.calls++
	if s.failPR[u] {
		return nil, errors.New("sqlite: busy")
	}
	return s.checks[u], nil
}
func (s *fakeStore) ListPRReviews(_ context.Context, u string) ([]domain.PullRequestReview, error) {
	s.calls++
	return s.reviews[u], nil
}
func (s *fakeStore) ListPRReviewThreads(_ context.Context, u string) ([]domain.PullRequestReviewThread, error) {
	s.calls++
	return s.threads[u], nil
}
func (s *fakeStore) ListActivePRConversationFeedback(_ context.Context, u string) ([]domain.PullRequestConversationFeedback, error) {
	s.calls++
	return s.feedback[u], nil
}
func (s *fakeStore) ListReviewRunsBySession(_ context.Context, id domain.SessionID) ([]domain.ReviewRun, error) {
	s.calls++
	return s.runs[id], nil
}

func issue(n int, scope domain.TrackerDependencyGraphScope, state domain.TrackerDependencyGraphState, parent int, blockedBy []int, sessions ...domain.SessionID) domain.TrackerDependencyGraphIssue {
	return domain.TrackerDependencyGraphIssue{
		Number: n, Title: "Issue " + itoa(n), IssueState: "open", Scope: scope, ParentIssue: parent,
		ResolverState: state, ReleaseEligible: scope == domain.TrackerDependencyGraphChild && state == domain.TrackerDependencyGraphReady,
		Reason: strings.ToLower(string(state)), Blockers: []string{}, RequiredMergeCommits: []string{},
		BlockedBy: blockedBy, SessionIDs: sessions,
	}
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

// scenario: root 100 fans out to 101, 102, 103, 105; 103 fans in on 101 and 102
// and is blocked and undispatched; 104 is a prerequisite of 102.
func scenario() (fakeGraph, *fakeStore) {
	observed := t0.Add(time.Hour)
	last := observed
	view := domain.TrackerDependencyGraphView{
		ProjectID: "demo", Freshness: domain.TrackerDependencyGraphFresh, Complete: true,
		ConfiguredRoots: []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}},
		SnapshotRoots:   []domain.TrackerDependencyGraphRoot{{Issue: 100, ReleaseAssignee: "alice"}},
		SnapshotID:      "snap-1", ObservedAt: &observed, LastAttemptAt: &last,
		Issues: []domain.TrackerDependencyGraphIssue{
			issue(100, domain.TrackerDependencyGraphRootScope, domain.TrackerDependencyGraphBlocked, 0, nil),
			issue(101, domain.TrackerDependencyGraphChild, domain.TrackerDependencyGraphDone, 100, nil, "s-101"),
			issue(102, domain.TrackerDependencyGraphChild, domain.TrackerDependencyGraphRunning, 100, []int{104}, "s-102-claude", "s-102-codex"),
			issue(103, domain.TrackerDependencyGraphChild, domain.TrackerDependencyGraphBlocked, 100, []int{101, 102}),
			issue(104, domain.TrackerDependencyGraphPrerequisite, domain.TrackerDependencyGraphDone, 0, nil),
			issue(105, domain.TrackerDependencyGraphChild, domain.TrackerDependencyGraphReady, 100, nil),
		},
		Edges: []domain.TrackerDependencyGraphEdge{
			{FromIssue: 100, ToIssue: 101, Kind: domain.TrackerDependencyGraphParentEdge},
			{FromIssue: 100, ToIssue: 102, Kind: domain.TrackerDependencyGraphParentEdge},
			{FromIssue: 100, ToIssue: 103, Kind: domain.TrackerDependencyGraphParentEdge},
			{FromIssue: 100, ToIssue: 105, Kind: domain.TrackerDependencyGraphParentEdge},
			{FromIssue: 102, ToIssue: 104, Kind: domain.TrackerDependencyGraphBlockedByEdge},
			{FromIssue: 103, ToIssue: 101, Kind: domain.TrackerDependencyGraphBlockedByEdge},
			{FromIssue: 103, ToIssue: 102, Kind: domain.TrackerDependencyGraphBlockedByEdge},
		},
	}
	const (
		merged = "https://example.invalid/demo/pull/201"
		closed = "https://example.invalid/demo/pull/210"
		open   = "https://example.invalid/demo/pull/211"
	)
	st := &fakeStore{
		sessions: []domain.SessionRecord{
			{ID: "s-101", ProjectID: "demo", Harness: "claude-code", CreatedAt: t0, UpdatedAt: t0.Add(2 * time.Hour), IsTerminated: true, OutputType: domain.SessionOutputPR, AutoReviewEnabled: true},
			// Provider switch across attempts: the first provider's PR was closed,
			// a second provider's session opened its own PR for the same issue.
			{ID: "s-102-claude", ProjectID: "demo", Harness: "claude-code", CreatedAt: t0.Add(time.Hour), UpdatedAt: t0.Add(3 * time.Hour), IsTerminated: true, OutputType: domain.SessionOutputPR, AutoReviewEnabled: true},
			{ID: "s-102-codex", ProjectID: "demo", Harness: "codex", CreatedAt: t0.Add(4 * time.Hour), UpdatedAt: t0.Add(8 * time.Hour), OutputType: domain.SessionOutputPR, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityActive}},
		},
		prs: map[domain.SessionID][]domain.PullRequest{
			"s-101":        {{URL: merged, Number: 201, Repo: "example/demo", Merged: true, HeadSHA: "m1", MergeCommitSHA: "mc1", TargetBranch: "main", CI: domain.CIPassing, Review: domain.ReviewApproved, ObservedAt: t0.Add(2 * time.Hour), CIObservedAt: t0.Add(2 * time.Hour), ReviewObservedAt: t0.Add(2 * time.Hour)}},
			"s-102-claude": {{URL: closed, Number: 210, Repo: "example/demo", Closed: true, HeadSHA: "c1", TargetBranch: "main", CI: domain.CIFailing, ObservedAt: t0.Add(3 * time.Hour)}},
			"s-102-codex": {{URL: open, Number: 211, Repo: "example/demo", HeadSHA: "head2", TargetBranch: "main", CI: domain.CIPending, Review: domain.ReviewRequired, Mergeability: domain.MergeBlocked,
				ObservedAt: t0.Add(8 * time.Hour), CIObservedAt: t0.Add(8 * time.Hour), ReviewObservedAt: t0.Add(8 * time.Hour), ReviewPartial: true}},
		},
		checks: map[string][]domain.PullRequestCheck{
			merged: {{Name: "build", CommitHash: "m1", Status: domain.PRCheckPassed, CreatedAt: t0}},
			closed: {{Name: "build", CommitHash: "c1", Status: domain.PRCheckFailed, CreatedAt: t0}},
			open: {
				{Name: "build", CommitHash: "head1", Status: domain.PRCheckPassed, CreatedAt: t0},
				{Name: "build", CommitHash: "head2", Status: domain.PRCheckInProgress, CreatedAt: t0.Add(8 * time.Hour)},
				{Name: "test", CommitHash: "head2", Status: domain.PRCheckPassed, CreatedAt: t0.Add(8 * time.Hour)},
			},
		},
		reviews: map[string][]domain.PullRequestReview{
			open: {
				{ID: "r1", Author: "bob", State: domain.ReviewApproved, TargetSHA: "head1", SubmittedAt: t0.Add(5 * time.Hour)},
				{ID: "r2", Author: "carol", State: domain.ReviewChangesRequest, TargetSHA: "head1", SubmittedAt: t0.Add(5 * time.Hour)},
			},
		},
		threads: map[string][]domain.PullRequestReviewThread{
			open: {{ThreadID: "t1", Path: "a.go", Line: 3}, {ThreadID: "t2", Path: "b.go", Line: 9, Resolved: true}},
		},
		runs: map[domain.SessionID][]domain.ReviewRun{
			"s-102-codex": {
				{ID: "run-1", Harness: "codex", PRURL: open, TargetSHA: "head1", Status: domain.ReviewRunDelivered, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: t0.Add(5 * time.Hour)},
				{ID: "run-2", Harness: "claude-code", PRURL: open, TargetSHA: "head2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: t0.Add(7 * time.Hour)},
				{ID: "run-3", Harness: "claude-code", PRURL: open, TargetSHA: "head2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, TriggerSource: domain.ReviewTriggerManual, CreatedAt: t0.Add(8 * time.Hour)},
			},
		},
	}
	return fakeGraph{view}, st
}

func stage(t *testing.T, stages []domain.RoadmapStageEvidence, name domain.RoadmapStageName) domain.RoadmapStageEvidence {
	t.Helper()
	for _, s := range stages {
		if s.Stage == name {
			return s
		}
	}
	t.Fatalf("stage %s missing", name)
	return domain.RoadmapStageEvidence{}
}

func want(t *testing.T, s domain.RoadmapStageEvidence, status domain.RoadmapStageStatus, state domain.RoadmapEvidenceState, reason string) {
	t.Helper()
	if s.Status != status || s.EvidenceState != state || s.Reason != reason {
		t.Fatalf("%s = %s/%s/%s, want %s/%s/%s", s.Stage, s.Status, s.EvidenceState, s.Reason, status, state, reason)
	}
}

func TestSnapshotFanInFanOutAndUndispatched(t *testing.T) {
	g, st := scenario()
	out, err := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Version != "roadmap.v1" || len(out.Issues) != 6 || len(out.Edges) != 7 || out.Bounds.Truncated {
		t.Fatalf("unexpected snapshot: %+v", out.Bounds)
	}
	byNum := map[int]domain.RoadmapIssueSummary{}
	for _, i := range out.Issues {
		byNum[i.Number] = i
	}
	// Blocked undispatched fan-in node keeps its native edges and states.
	i103 := byNum[103]
	if i103.Dispatch != domain.RoadmapUndispatched || i103.ResolverState != domain.TrackerDependencyGraphBlocked || len(i103.BlockedBy) != 2 {
		t.Fatalf("103: %+v", i103)
	}
	want(t, stage(t, i103.Stages, domain.RoadmapStageIntake), domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent, "blocked_by_prerequisites")
	want(t, stage(t, i103.Stages, domain.RoadmapStageCI), domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent, "not_started")
	want(t, stage(t, byNum[105].Stages, domain.RoadmapStageIntake), domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent, "awaiting_dispatch")
	want(t, stage(t, byNum[100].Stages, domain.RoadmapStageIntake), domain.RoadmapStatusNotApplicable, domain.RoadmapEvidenceCurrent, "discovery_root")
	want(t, stage(t, byNum[104].Stages, domain.RoadmapStageMerge), domain.RoadmapStatusNotApplicable, domain.RoadmapEvidenceCurrent, "completed_without_pull_request")
	// Done issue with a merged PR.
	want(t, stage(t, byNum[101].Stages, domain.RoadmapStageMerge), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "merged")
	// 102 rolls up the open PR, not the closed one from the other provider.
	if byNum[102].AttemptCount != 2 || byNum[102].PullRequestCount != 2 {
		t.Fatalf("102 counts: %+v", byNum[102])
	}
	if got := stage(t, byNum[102].Stages, domain.RoadmapStageCI); got.Reason != "ci_pending" {
		t.Fatalf("rollup used wrong PR: %+v", got)
	}
}

func TestIssueDetailMultipleAttemptsProviderSwitchRepeatedReviewsAndStaleHead(t *testing.T) {
	g, st := scenario()
	d, err := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Attempts) != 2 || d.Attempts[0].Harness != "claude-code" || d.Attempts[1].Harness != "codex" {
		t.Fatalf("attempts: %+v", d.Attempts)
	}
	closed := d.Attempts[0].PullRequests[0]
	if closed.State != "closed" || closed.HeadSha != "c1" {
		t.Fatalf("closed PR: %+v", closed)
	}
	want(t, stage(t, closed.Stages, domain.RoadmapStageMerge), domain.RoadmapStatusNotApplicable, domain.RoadmapEvidenceCurrent, "closed_unmerged")
	open := d.Attempts[1].PullRequests[0]
	if open.Number != 211 || open.HeadSha != "head2" || open.State != "open" {
		t.Fatalf("open PR: %+v", open)
	}
	// Repeated reviews are all kept, newest first, with head currency.
	if len(open.ReviewRuns) != 3 || open.ReviewRuns[0].ID != "run-3" || open.ReviewRuns[2].HeadCurrent {
		t.Fatalf("review runs: %+v", open.ReviewRuns)
	}
	// Latest claude-code run on head approved; codex has only an old-head run,
	// so the stage passes on the current head's evidence only.
	want(t, stage(t, open.Stages, domain.RoadmapStageReview), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "approved_on_head")
	// Checks for an older head are not counted for the current head.
	bt := stage(t, open.Stages, domain.RoadmapStageBuildTest)
	want(t, bt, domain.RoadmapStatusActive, domain.RoadmapEvidenceCurrent, "checks_running")
	if bt.HeadSha != "head2" || bt.Facts["checks_other_head"] != 1 || bt.Facts["checks_on_head"] != 2 {
		t.Fatalf("build_test: %+v", bt)
	}
	// An approval recorded on head1 is stale evidence for head2.
	hg := stage(t, open.Stages, domain.RoadmapStageHumanGate)
	want(t, hg, domain.RoadmapStatusPending, domain.RoadmapEvidenceStale, "approval_on_older_head")
	if hg.Facts["approved_older_head"] != 1 {
		t.Fatalf("human gate facts: %+v", hg.Facts)
	}
	// Partial review observation with an unresolved thread stays attention/partial.
	cm := stage(t, open.Stages, domain.RoadmapStageCommentsRework)
	want(t, cm, domain.RoadmapStatusAttention, domain.RoadmapEvidencePartial, "unresolved_comments")
	if cm.Facts["threads_unresolved"] != 1 {
		t.Fatalf("comments facts: %+v", cm.Facts)
	}
	want(t, stage(t, open.Stages, domain.RoadmapStageMerge), domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "merge_blocked")
}

func TestMergedOlderPRDoesNotHideOpenPR(t *testing.T) {
	g, st := scenario()
	// Older attempt's PR merges later (newer observation) than the open PR.
	closed := st.prs["s-102-claude"][0]
	closed.Closed, closed.Merged, closed.ObservedAt = false, true, t0.Add(20*time.Hour)
	st.prs["s-102-claude"] = []domain.PullRequest{closed}
	out, _ := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	for _, i := range out.Issues {
		if i.Number == 102 {
			want(t, stage(t, i.Stages, domain.RoadmapStageCI), domain.RoadmapStatusActive, domain.RoadmapEvidenceCurrent, "ci_pending")
			if stage(t, i.Stages, domain.RoadmapStageMerge).Reason == "merged" {
				t.Fatal("merged PR hid the in-flight PR")
			}
		}
	}
}

type failingPRs struct{ *fakeStore }

func (f failingPRs) ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error) {
	return nil, errors.New("sqlite: busy")
}

func TestPRListReadFailureIsNotReportedAsNoPullRequest(t *testing.T) {
	g, st := scenario()
	out, err := roadmap.New(g, failingPRs{st}).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range out.Issues {
		if i.Number == 102 {
			for _, n := range []domain.RoadmapStageName{domain.RoadmapStageBuildTest, domain.RoadmapStageReview, domain.RoadmapStageCI, domain.RoadmapStageMerge} {
				want(t, stage(t, i.Stages, n), domain.RoadmapStatusError, domain.RoadmapEvidenceError, "evidence_read_failed")
			}
		}
	}
}

func TestStaleReviewAndCheckEvidenceOnNewHead(t *testing.T) {
	g, st := scenario()
	pr := st.prs["s-102-codex"][0]
	pr.HeadSHA = "head3"
	st.prs["s-102-codex"] = []domain.PullRequest{pr}
	d, err := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	if err != nil {
		t.Fatal(err)
	}
	open := d.Attempts[1].PullRequests[0]
	want(t, stage(t, open.Stages, domain.RoadmapStageReview), domain.RoadmapStatusPending, domain.RoadmapEvidenceStale, "reviewed_older_head")
	want(t, stage(t, open.Stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceStale, "checks_for_older_head")
	want(t, stage(t, open.Stages, domain.RoadmapStageCI), domain.RoadmapStatusActive, domain.RoadmapEvidenceStale, "ci_pending")
	if open.ReviewRuns[0].HeadCurrent {
		t.Fatal("review run must not be current for a new head")
	}
}

func TestUnknownPartialAndErrorEvidenceDoNotFailTheRead(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.failPR = map[string]bool{open: true}
	// A PR AO never observed checks or reviews for.
	st.prs["s-101"] = []domain.PullRequest{{URL: "https://example.invalid/demo/pull/300", Number: 300, HeadSHA: "x"}}
	out, err := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if err != nil {
		t.Fatalf("evidence errors must degrade stages, not fail the read: %v", err)
	}
	for _, i := range out.Issues {
		if i.Number == 102 {
			want(t, stage(t, i.Stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusError, domain.RoadmapEvidenceError, "evidence_read_failed")
		}
		if i.Number == 101 {
			want(t, stage(t, i.Stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "no_checks_observed")
			want(t, stage(t, i.Stages, domain.RoadmapStageCI), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "ci_not_observed")
			want(t, stage(t, i.Stages, domain.RoadmapStageMerge), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "mergeability_unknown")
		}
	}
}

func TestStaleGraphMarksIntakeStale(t *testing.T) {
	g, st := scenario()
	g.view.Freshness = domain.TrackerDependencyGraphStale
	g.view.StaleReason = "snapshot_expired"
	out, _ := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if out.Graph.Freshness != domain.TrackerDependencyGraphStale || out.Graph.StaleReason != "snapshot_expired" {
		t.Fatalf("graph status: %+v", out.Graph)
	}
	want(t, stage(t, out.Issues[5].Stages, domain.RoadmapStageIntake), domain.RoadmapStatusPending, domain.RoadmapEvidenceStale, "awaiting_dispatch")
}

func TestUnavailableGraphIsEmptyNotAnError(t *testing.T) {
	st := &fakeStore{}
	g := fakeGraph{domain.TrackerDependencyGraphView{ProjectID: "demo", Freshness: domain.TrackerDependencyGraphAbsent}}
	out, err := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if err != nil || len(out.Issues) != 0 || out.Graph.Freshness != domain.TrackerDependencyGraphAbsent || out.Graph.Complete {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if st.calls != 0 {
		t.Fatalf("no evidence should be read without a graph, got %d calls", st.calls)
	}
}

func TestBoundsRootSelectionAndValidation(t *testing.T) {
	g, st := scenario()
	svc := roadmap.New(g, st)
	out, err := svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{Limit: 2})
	if err != nil || len(out.Issues) != 2 || !out.Bounds.Truncated || out.Bounds.TotalIssues != 6 || out.Bounds.ReturnedIssues != 2 {
		t.Fatalf("limit: %+v err=%v", out.Bounds, err)
	}
	for _, e := range out.Edges {
		if e.FromIssue > 101 || e.ToIssue > 101 {
			t.Fatalf("edge outside returned issues: %+v", e)
		}
	}
	// Root 103 reaches its two prerequisites and 102's prerequisite, not siblings.
	out, err = svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{Root: 103})
	if err != nil || len(out.Issues) != 4 || out.SelectedRoot == nil || *out.SelectedRoot != 103 {
		t.Fatalf("root: %+v err=%v", out.Bounds, err)
	}
	if _, err = svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{Root: 999}); !isKind(err, apierr.KindNotFound) {
		t.Fatalf("unknown root: %v", err)
	}
	if _, err = svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{Limit: 201}); !isKind(err, apierr.KindInvalid) {
		t.Fatalf("limit: %v", err)
	}
	if _, err = svc.Issue(context.Background(), "demo", 999); !isKind(err, apierr.KindNotFound) {
		t.Fatalf("unknown issue: %v", err)
	}
}

func TestPerAttemptAndPerPRCapsAreReported(t *testing.T) {
	g, st := scenario()
	var prs []domain.PullRequest
	for i := 0; i < domain.RoadmapMaxPRsPerAttempt+2; i++ {
		prs = append(prs, domain.PullRequest{URL: "https://example.invalid/demo/pull/" + itoa(500+i), Number: 500 + i, ObservedAt: t0.Add(time.Duration(i) * time.Minute)})
	}
	st.prs["s-102-codex"] = prs
	var runs []domain.ReviewRun
	for i := 0; i < domain.RoadmapMaxReviewRunsPerPR+5; i++ {
		runs = append(runs, domain.ReviewRun{ID: itoa(i), PRURL: prs[len(prs)-1].URL, TargetSHA: "x", CreatedAt: t0.Add(time.Duration(i) * time.Minute)})
	}
	st.runs["s-102-codex"] = runs
	d, err := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	if err != nil {
		t.Fatal(err)
	}
	a := d.Attempts[1]
	if len(a.PullRequests) != domain.RoadmapMaxPRsPerAttempt || !a.PullRequestsTruncated {
		t.Fatalf("PR cap: %d truncated=%v", len(a.PullRequests), a.PullRequestsTruncated)
	}
	top := a.PullRequests[0]
	if len(top.ReviewRuns) != domain.RoadmapMaxReviewRunsPerPR || !top.ReviewRunsTruncated {
		t.Fatalf("run cap: %d truncated=%v", len(top.ReviewRuns), top.ReviewRunsTruncated)
	}
}

// The store surface is read-only by construction; this keeps it that way.
func TestStoreSurfaceIsReadOnly(t *testing.T) {
	typ := reflect.TypeFor[roadmap.Store]()
	for i := 0; i < typ.NumMethod(); i++ {
		if name := typ.Method(i).Name; !strings.HasPrefix(name, "List") {
			t.Fatalf("roadmap.Store method %q is not a read", name)
		}
	}
}

func TestReadsAreRepeatableAndLeaveInputsUntouched(t *testing.T) {
	g, st := scenario()
	svc := roadmap.New(g, st)
	a, _ := svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	b, _ := svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if !reflect.DeepEqual(a, b) {
		t.Fatal("repeated reads differ")
	}
	if len(g.view.Issues) != 6 || g.view.Issues[2].SessionIDs[0] != "s-102-claude" {
		t.Fatal("graph input mutated")
	}
}

func isKind(err error, kind apierr.Kind) bool {
	var e *apierr.Error
	return errors.As(err, &e) && e.Kind == kind
}

func TestCancelledCheckBesidePassingIsInconclusive(t *testing.T) {
	g, st := scenario()
	const merged = "https://example.invalid/demo/pull/201"
	st.checks[merged] = append(st.checks[merged], domain.PullRequestCheck{Name: "e2e", CommitHash: "m1", Status: domain.PRCheckCancelled, CreatedAt: t0})
	d, err := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	if err != nil {
		t.Fatal(err)
	}
	bt := stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest)
	want(t, bt, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceCurrent, "checks_cancelled")
	if bt.Facts["passed"] != 1 || bt.Facts["cancelled"] != 1 {
		t.Fatalf("facts: %+v", bt.Facts)
	}
}

func TestSummaryReportsCappedAttemptAndPRCounts(t *testing.T) {
	g, st := scenario()
	for i := range g.view.Issues {
		if g.view.Issues[i].Number == 102 {
			g.view.Issues[i].SessionIDsTruncated = true
		}
	}
	var prs []domain.PullRequest
	for i := 0; i < domain.RoadmapMaxPRsPerAttempt+1; i++ {
		prs = append(prs, domain.PullRequest{URL: "https://example.invalid/demo/pull/" + itoa(600+i), Number: 600 + i})
	}
	st.prs["s-102-codex"] = prs
	out, _ := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	for _, i := range out.Issues {
		switch i.Number {
		case 102:
			if !i.AttemptsTruncated || !i.PullRequestsTruncated {
				t.Fatalf("102 must flag both caps: %+v", i)
			}
		case 101:
			if i.AttemptsTruncated || i.PullRequestsTruncated {
				t.Fatalf("101 is not capped: %+v", i)
			}
		}
	}
}

func TestSessionReadFailureKeepsGraphAndDegradesLinkedIssues(t *testing.T) {
	g, st := scenario()
	st.failSessions = true
	svc := roadmap.New(g, st)
	out, err := svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if err != nil || len(out.Issues) != 6 || len(out.Edges) != 7 {
		t.Fatalf("graph must survive: %v %d", err, len(out.Issues))
	}
	for _, i := range out.Issues {
		switch i.Number {
		case 101, 102:
			if i.AttemptsUnavailable != len(g.view.Issues[i.Number-100].SessionIDs) {
				t.Fatalf("%d unavailable=%d", i.Number, i.AttemptsUnavailable)
			}
			wantIntake := "completed"
			if i.Number == 102 {
				wantIntake = "dispatched"
			}
			want(t, stage(t, i.Stages, domain.RoadmapStageIntake), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, wantIntake)
			want(t, stage(t, i.Stages, domain.RoadmapStageImplementation), domain.RoadmapStatusError, domain.RoadmapEvidenceError, "evidence_read_failed")
			want(t, stage(t, i.Stages, domain.RoadmapStageMerge), domain.RoadmapStatusError, domain.RoadmapEvidenceError, "evidence_read_failed")
		case 103:
			want(t, stage(t, i.Stages, domain.RoadmapStageIntake), domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent, "blocked_by_prerequisites")
		}
	}
	if _, err := svc.Issue(context.Background(), "demo", 102); err != nil {
		t.Fatal(err)
	}
}

func TestDeletedLinkedSessionIsUnavailableNotNoAttempt(t *testing.T) {
	g, st := scenario()
	// The graph still links s-101, but its row was deleted since the scan.
	st.sessions = st.sessions[1:]
	svc := roadmap.New(g, st)
	out, err := svc.Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range out.Issues {
		switch i.Number {
		case 101:
			if i.Dispatch != domain.RoadmapDispatched || i.AttemptCount != 0 || i.AttemptsUnavailable != 1 {
				t.Fatalf("101: %+v", i)
			}
			want(t, stage(t, i.Stages, domain.RoadmapStageImplementation), domain.RoadmapStatusError, domain.RoadmapEvidenceError, "linked_session_missing")
			want(t, stage(t, i.Stages, domain.RoadmapStageMerge), domain.RoadmapStatusError, domain.RoadmapEvidenceError, "linked_session_missing")
		case 102:
			if i.AttemptsUnavailable != 0 {
				t.Fatalf("102: %+v", i)
			}
		}
	}
	d, _ := svc.Issue(context.Background(), "demo", 101)
	if d.Issue.AttemptsUnavailable != 1 || len(d.Attempts) != 0 {
		t.Fatalf("detail: %+v", d.Issue)
	}
}

func TestChangesRequestedReviewOnHeadBlocksCommentsStage(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.threads[open] = nil // body-only review: no thread, no feedback
	st.reviews[open] = []domain.PullRequestReview{{ID: "r9", Author: "dan", State: domain.ReviewChangesRequest, TargetSHA: "head2", SubmittedAt: t0.Add(9 * time.Hour)}}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	cm := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageCommentsRework)
	want(t, cm, domain.RoadmapStatusAttention, domain.RoadmapEvidencePartial, "changes_requested_on_head")
	// On an older head the review is history, not a current block.
	st.reviews[open][0].TargetSHA = "head1"
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	cm = stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageCommentsRework)
	if cm.Reason == "changes_requested_on_head" || cm.Facts["changes_requested_older_heads"] != 1 {
		t.Fatalf("older-head review must not block: %+v", cm)
	}
}

func TestChecksWithoutCommitHashAreNotHeadEvidence(t *testing.T) {
	g, st := scenario()
	const merged = "https://example.invalid/demo/pull/201"
	st.checks[merged] = []domain.PullRequestCheck{{Name: "build", Status: domain.PRCheckPassed, CreatedAt: t0}}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	bt := stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest)
	want(t, bt, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "checks_not_attributed_to_head")
	if bt.Facts["checks_unattributed"] != 1 || bt.Facts["checks_on_head"] != 0 {
		t.Fatalf("facts: %+v", bt.Facts)
	}
}

func TestDetailEnvelopeCarriesUnavailableAttempts(t *testing.T) {
	g, st := scenario()
	st.sessions = st.sessions[1:]
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	if d.AttemptsUnavailable != 1 || d.Issue.AttemptsUnavailable != 1 {
		t.Fatalf("envelope=%d issue=%d", d.AttemptsUnavailable, d.Issue.AttemptsUnavailable)
	}
}

func TestReviewsWithoutHeadAreNotCurrentEvidence(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.threads[open] = nil
	st.reviews[open] = []domain.PullRequestReview{{ID: "legacy", Author: "bob", State: domain.ReviewApproved, SubmittedAt: t0}}
	st.prs["s-102-codex"][0].Review = domain.ReviewNone
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	hg := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate)
	want(t, hg, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
	st.reviews[open] = []domain.PullRequestReview{{ID: "legacy", Author: "bob", State: domain.ReviewChangesRequest, SubmittedAt: t0}}
	st.prs["s-102-codex"][0].ReviewPartial = false
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	cm := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageCommentsRework)
	want(t, cm, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
}

func TestOlderOpenPRSurvivesCapAndDrivesRollup(t *testing.T) {
	g, st := scenario()
	var prs []domain.PullRequest
	for i := 0; i < domain.RoadmapMaxPRsPerAttempt+3; i++ {
		prs = append(prs, domain.PullRequest{URL: "https://example.invalid/demo/pull/" + itoa(700+i), Number: 700 + i, Merged: true, ObservedAt: t0.Add(time.Duration(10+i) * time.Hour)})
	}
	prs = append(prs, domain.PullRequest{URL: "https://example.invalid/demo/pull/799", Number: 799, ObservedAt: t0, CI: domain.CIPending})
	st.prs["s-102-codex"] = prs
	out, _ := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	for _, i := range out.Issues {
		if i.Number == 102 {
			if !i.PullRequestsTruncated {
				t.Fatal("expected truncation")
			}
			want(t, stage(t, i.Stages, domain.RoadmapStageCI), domain.RoadmapStatusActive, domain.RoadmapEvidenceCurrent, "ci_pending")
		}
	}
}

func TestRollupIsPartialWhenAnotherAttemptIsUnreadable(t *testing.T) {
	g, st := scenario()
	// s-102-claude's PR list fails; s-102-codex's open PR is still readable.
	out, _ := roadmap.New(g, perSessionFail{st, "s-102-claude"}).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	for _, i := range out.Issues {
		if i.Number == 102 {
			want(t, stage(t, i.Stages, domain.RoadmapStageCI), domain.RoadmapStatusActive, domain.RoadmapEvidencePartial, "ci_pending")
			want(t, stage(t, i.Stages, domain.RoadmapStageImplementation), domain.RoadmapStatusPassed, domain.RoadmapEvidencePartial, "pull_request_opened")
		}
		if i.Number == 101 {
			want(t, stage(t, i.Stages, domain.RoadmapStageMerge), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "merged")
		}
	}
	// A deleted linked session degrades the rollup the same way, and the
	// per-attempt detail is not rewritten.
	st.sessions = st.sessions[:2] // drop s-102-codex's row
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Issue.Stages, domain.RoadmapStageMerge), domain.RoadmapStatusNotApplicable, domain.RoadmapEvidencePartial, "closed_unmerged")
	want(t, stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageMerge), domain.RoadmapStatusNotApplicable, domain.RoadmapEvidenceCurrent, "closed_unmerged")
}

type perSessionFail struct {
	*fakeStore
	id domain.SessionID
}

func (f perSessionFail) ListPRsBySession(ctx context.Context, id domain.SessionID) ([]domain.PullRequest, error) {
	if id == f.id {
		return nil, errors.New("sqlite: busy")
	}
	return f.fakeStore.ListPRsBySession(ctx, id)
}

func TestHumanGateRespectsProviderRequirement(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.reviews[open] = []domain.PullRequestReview{{ID: "a", Author: "bob", State: domain.ReviewApproved, TargetSHA: "head2", SubmittedAt: t0}}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102) // provider review still required
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate), domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "approval_insufficient")
	st.prs["s-102-codex"][0].Review = domain.ReviewApproved
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "human_approved")
}

func TestReviewStageUsesRunsBeyondTheListCap(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	runs := []domain.ReviewRun{{ID: "old-changes", Harness: "codex", PRURL: open, TargetSHA: "head2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, CreatedAt: t0}}
	for i := 0; i < domain.RoadmapMaxReviewRunsPerPR+2; i++ {
		runs = append(runs, domain.ReviewRun{ID: itoa(i), Harness: "claude-code", PRURL: open, TargetSHA: "head2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: t0.Add(time.Duration(i+1) * time.Hour)})
	}
	st.runs["s-102-codex"] = runs
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	pr := d.Attempts[1].PullRequests[0]
	if !pr.ReviewRunsTruncated || len(pr.ReviewRuns) != domain.RoadmapMaxReviewRunsPerPR {
		t.Fatalf("list cap: %d %v", len(pr.ReviewRuns), pr.ReviewRunsTruncated)
	}
	want(t, stage(t, pr.Stages, domain.RoadmapStageReview), domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "changes_requested_on_head")
}

func TestUnknownCheckStatusIsNotPassed(t *testing.T) {
	g, st := scenario()
	const merged = "https://example.invalid/demo/pull/201"
	st.checks[merged] = append(st.checks[merged], domain.PullRequestCheck{Name: "lint", CommitHash: "m1", Status: domain.PRCheckUnknown, CreatedAt: t0})
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	bt := stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest)
	want(t, bt, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceCurrent, "checks_unknown_status")
	// Skipped checks stay non-blocking.
	st.checks[merged][1].Status = domain.PRCheckSkipped
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	want(t, stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "checks_passed")
}

func TestResolverTruncatedSessionsMakeRollupPartial(t *testing.T) {
	g, st := scenario()
	for i := range g.view.Issues {
		if g.view.Issues[i].Number == 102 {
			g.view.Issues[i].SessionIDsTruncated = true
		}
	}
	out, _ := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	for _, i := range out.Issues {
		if i.Number == 102 {
			want(t, stage(t, i.Stages, domain.RoadmapStageCI), domain.RoadmapStatusActive, domain.RoadmapEvidencePartial, "ci_pending")
		}
	}
}

func TestNoPRAmongReadableAttemptsIsPartialWhenAnotherIsMissing(t *testing.T) {
	g, st := scenario()
	// 102 links two sessions: drop the claude row, and give codex no PR.
	st.sessions = []domain.SessionRecord{st.sessions[0], st.sessions[2]}
	st.prs["s-102-codex"] = nil
	out, _ := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	for _, i := range out.Issues {
		if i.Number == 102 {
			want(t, stage(t, i.Stages, domain.RoadmapStageCI), domain.RoadmapStatusPending, domain.RoadmapEvidencePartial, "no_pull_request_among_readable_attempts")
		}
	}
}

func TestObservedAtTracksTheEvidenceNotTheSessionRow(t *testing.T) {
	g, st := scenario()
	done := t0.Add(8*time.Hour + 30*time.Minute)
	st.runs["s-102-codex"][2].CompletedAt = &done
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	codex := d.Attempts[1]
	// Session row updated at +8h; the PR was observed at +8h; make them differ.
	if got := codex.Implementation.ObservedAt; got == nil || !got.Equal(t0.Add(8*time.Hour)) {
		t.Fatalf("implementation observedAt = %v", got)
	}
	st.sessions[2].UpdatedAt = t0.Add(30 * time.Hour)
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	if got := d.Attempts[1].Implementation.ObservedAt; !got.Equal(t0.Add(8 * time.Hour)) {
		t.Fatalf("session update must not age the PR evidence: %v", got)
	}
	rv := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview)
	if rv.ObservedAt == nil || !rv.ObservedAt.Equal(done) {
		t.Fatalf("review observedAt = %v, want completion %v", rv.ObservedAt, done)
	}
}

func TestUnattributedChangeRequestBlocksHumanApproval(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.prs["s-102-codex"][0].Review = domain.ReviewApproved
	st.reviews[open] = []domain.PullRequestReview{
		{ID: "a", Author: "bob", State: domain.ReviewApproved, TargetSHA: "head2", SubmittedAt: t0},
		{ID: "b", Author: "carol", State: domain.ReviewChangesRequest, SubmittedAt: t0},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	hg := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate)
	want(t, hg, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
	// An unattributed approval alone does not block an attributed one.
	st.reviews[open][1].State = domain.ReviewApproved
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "human_approved")
}

func TestProviderChangesRequestedBlocksCurrentHeadApproval(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.prs["s-102-codex"][0].Review = domain.ReviewChangesRequest
	st.reviews[open] = []domain.PullRequestReview{{ID: "a", Author: "bob", State: domain.ReviewApproved, TargetSHA: "head2", SubmittedAt: t0}}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate), domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "provider_changes_requested")
}

func TestProviderChangesRequestedBlocksWithoutAnyCurrentApproval(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.prs["s-102-codex"][0].Review = domain.ReviewChangesRequest
	for _, rv := range [][]domain.PullRequestReview{
		nil, // no stored rows at all
		{{ID: "c", Author: "carol", State: domain.ReviewChangesRequest, TargetSHA: "head1", SubmittedAt: t0}}, // older head only
		{{ID: "a", Author: "bob", State: domain.ReviewApproved, TargetSHA: "head1", SubmittedAt: t0}},         // stale approval
	} {
		st.reviews[open] = rv
		d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
		want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate), domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "provider_changes_requested")
	}
}

func TestSkippedOnlyChecksAreNonBlocking(t *testing.T) {
	g, st := scenario()
	const merged = "https://example.invalid/demo/pull/201"
	st.checks[merged] = []domain.PullRequestCheck{
		{Name: "docs", CommitHash: "m1", Status: domain.PRCheckSkipped, CreatedAt: t0},
		{Name: "deploy", CommitHash: "m1", Status: domain.PRCheckSkipped, CreatedAt: t0},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	bt := stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest)
	want(t, bt, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "checks_skipped")
	if bt.Facts["skipped"] != 2 || bt.Facts["passed"] != 0 {
		t.Fatalf("facts: %+v", bt.Facts)
	}
}

func TestImplementationRollupIsPartialWhenAttemptsIncomplete(t *testing.T) {
	g, st := scenario()
	st.sessions = []domain.SessionRecord{st.sessions[0], st.sessions[2]} // claude row gone
	st.prs["s-102-codex"] = nil
	out, _ := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{})
	for _, i := range out.Issues {
		if i.Number == 102 {
			want(t, stage(t, i.Stages, domain.RoadmapStageImplementation), domain.RoadmapStatusActive, domain.RoadmapEvidencePartial, "session_running")
		}
	}
}

func TestUnknownPRHeadIsNotTreatedAsOlderHead(t *testing.T) {
	g, st := scenario()
	st.prs["s-102-codex"][0].HeadSHA = ""
	st.prs["s-102-codex"][0].Review = domain.ReviewNone
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	stages := d.Attempts[1].PullRequests[0].Stages
	want(t, stage(t, stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "pr_head_unknown")
	want(t, stage(t, stages, domain.RoadmapStageReview), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "pr_head_unknown")
	want(t, stage(t, stages, domain.RoadmapStageCI), domain.RoadmapStatusActive, domain.RoadmapEvidenceCurrent, "ci_pending")
	want(t, stage(t, stages, domain.RoadmapStageHumanGate), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
}

func TestHeadlessPRWithNoEvidenceIsUnknownNotPendingOrMissing(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.prs["s-102-codex"][0].HeadSHA = ""
	st.checks[open] = nil
	st.runs["s-102-codex"] = nil
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	stages := d.Attempts[1].PullRequests[0].Stages
	want(t, stage(t, stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "pr_head_unknown")
	want(t, stage(t, stages, domain.RoadmapStageReview), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "pr_head_unknown")
	// A session that never reviews stays not applicable even without a head.
	st.sessions[2].AutoReviewEnabled = false
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview), domain.RoadmapStatusNotApplicable, domain.RoadmapEvidenceCurrent, "auto_review_disabled")
}

func TestLaterApprovalClearsEarlierChangeRequestInCommentsStage(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.threads[open] = nil
	st.prs["s-102-codex"][0].ReviewPartial = false
	st.reviews[open] = []domain.PullRequestReview{
		{ID: "1", Author: "carol", State: domain.ReviewChangesRequest, TargetSHA: "head2", SubmittedAt: t0},
		{ID: "2", Author: "carol", State: domain.ReviewApproved, TargetSHA: "head2", SubmittedAt: t0.Add(time.Hour)},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	cm := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageCommentsRework)
	want(t, cm, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "no_unresolved_comments")
	// A comment-only review after the request does not clear it.
	st.reviews[open] = []domain.PullRequestReview{
		{ID: "1", Author: "carol", State: domain.ReviewChangesRequest, TargetSHA: "head2", SubmittedAt: t0},
		{ID: "2", Author: "carol", State: domain.ReviewNone, TargetSHA: "head2", SubmittedAt: t0.Add(time.Hour)},
	}
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageCommentsRework), domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "changes_requested_on_head")
}

func TestPausedSessionIsAttentionNotActive(t *testing.T) {
	for state, reason := range map[domain.ActivityState]string{
		domain.ActivityWaitingInput: "waiting_for_input",
		domain.ActivityBlocked:      "blocked_on_decision",
		domain.ActivityIdle:         "session_running",
		domain.ActivityExited:       "ended_without_pull_request",
	} {
		g, st := scenario()
		st.prs["s-102-codex"] = nil
		st.sessions[2].Activity.State = state
		d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
		impl := d.Attempts[1].Implementation
		wantStatus := domain.RoadmapStatusAttention
		if state == domain.ActivityIdle {
			wantStatus = domain.RoadmapStatusActive
		}
		want(t, impl, wantStatus, domain.RoadmapEvidenceCurrent, reason)
	}
}

func TestReviewRunsWithoutTargetAreUnattributedNotStale(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.runs["s-102-codex"] = []domain.ReviewRun{{ID: "legacy", Harness: "codex", PRURL: open, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: t0}}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	rv := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview)
	want(t, rv, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
	if rv.Facts["review_runs_unattributed"] != 1 {
		t.Fatalf("facts: %+v", rv.Facts)
	}
	// An unattributed change request keeps an on-head approval from passing.
	st.runs["s-102-codex"] = []domain.ReviewRun{
		{ID: "legacy", Harness: "codex", PRURL: open, Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, CreatedAt: t0},
		{ID: "ok", Harness: "claude-code", PRURL: open, TargetSHA: "head2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: t0.Add(time.Hour)},
	}
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
}

func TestMixedOlderHeadAndTargetlessRunsStayUnknown(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.runs["s-102-codex"] = []domain.ReviewRun{
		{ID: "old", Harness: "codex", PRURL: open, TargetSHA: "head1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: t0},
		{ID: "legacy", Harness: "codex", PRURL: open, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: t0.Add(time.Hour)},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
}

func TestRootFilterOnUnavailableGraphIsEmpty200(t *testing.T) {
	st := &fakeStore{}
	g := fakeGraph{domain.TrackerDependencyGraphView{
		ProjectID: "demo", Freshness: domain.TrackerDependencyGraphAbsent,
		ConfiguredRoots: []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}},
	}}
	out, err := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{Root: 100})
	if err != nil || len(out.Issues) != 0 || out.SelectedRoot == nil || *out.SelectedRoot != 100 || out.Graph.Complete {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if st.calls != 0 {
		t.Fatalf("no evidence reads expected, got %d", st.calls)
	}
}

func TestTruncatedRootFilterKeepsTheRoot(t *testing.T) {
	g, st := scenario()
	// Root 105 reaches only itself in the scenario; build a deeper case: 105
	// blocked-by 101..104 so the root sorts after its prerequisites.
	g.view.Edges = append(g.view.Edges,
		domain.TrackerDependencyGraphEdge{FromIssue: 105, ToIssue: 101, Kind: domain.TrackerDependencyGraphBlockedByEdge},
		domain.TrackerDependencyGraphEdge{FromIssue: 105, ToIssue: 102, Kind: domain.TrackerDependencyGraphBlockedByEdge},
		domain.TrackerDependencyGraphEdge{FromIssue: 105, ToIssue: 104, Kind: domain.TrackerDependencyGraphBlockedByEdge},
	)
	out, err := roadmap.New(g, st).Snapshot(context.Background(), "demo", roadmap.SnapshotQuery{Root: 105, Limit: 2})
	if err != nil || len(out.Issues) != 2 || !out.Bounds.Truncated {
		t.Fatalf("%+v %v", out.Bounds, err)
	}
	found := false
	for i, is := range out.Issues {
		found = found || is.Number == 105
		if i > 0 && out.Issues[i-1].Number > is.Number {
			t.Fatal("issues must stay in issue order")
		}
	}
	if !found {
		t.Fatalf("selected root dropped: %+v", out.Issues)
	}
}

func TestLaterCommentOnlyReviewKeepsApproval(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	st.prs["s-102-codex"][0].Review = domain.ReviewApproved
	st.reviews[open] = []domain.PullRequestReview{
		{ID: "1", Author: "bob", State: domain.ReviewApproved, TargetSHA: "head2", SubmittedAt: t0},
		{ID: "2", Author: "bob", State: domain.ReviewNone, TargetSHA: "head2", SubmittedAt: t0.Add(time.Hour)},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageHumanGate), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "human_approved")
}

func TestUnattributedCheckBesideHeadPassIsInconclusive(t *testing.T) {
	g, st := scenario()
	const merged = "https://example.invalid/demo/pull/201"
	for _, extra := range []domain.PRCheckStatus{domain.PRCheckFailed, domain.PRCheckInProgress, domain.PRCheckPassed} {
		st.checks[merged] = []domain.PullRequestCheck{
			{Name: "build", CommitHash: "m1", Status: domain.PRCheckPassed, CreatedAt: t0},
			{Name: "legacy", Status: extra, CreatedAt: t0},
		}
		d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
		bt := stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest)
		want(t, bt, domain.RoadmapStatusUnknown, domain.RoadmapEvidencePartial, "checks_partly_unattributed")
		if bt.Facts["checks_unattributed"] != 1 {
			t.Fatalf("facts: %+v", bt.Facts)
		}
	}
	// A failure attributed to this head still wins over unattributed rows.
	st.checks[merged] = []domain.PullRequestCheck{
		{Name: "build", CommitHash: "m1", Status: domain.PRCheckFailed, CreatedAt: t0},
		{Name: "legacy", Status: domain.PRCheckPassed, CreatedAt: t0},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	want(t, stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusFailed, domain.RoadmapEvidenceCurrent, "checks_failed")
}

func TestOlderHeadChecksBesideUnattributedCheckAreUnknownNotStale(t *testing.T) {
	g, st := scenario()
	const merged = "https://example.invalid/demo/pull/201"
	st.checks[merged] = []domain.PullRequestCheck{
		{Name: "build", CommitHash: "older", Status: domain.PRCheckPassed, CreatedAt: t0},
		{Name: "legacy", Status: domain.PRCheckPassed, CreatedAt: t0},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	bt := stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest)
	want(t, bt, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "checks_not_attributed_to_head")
	if bt.Facts["checks_other_head"] != 1 || bt.Facts["checks_unattributed"] != 1 {
		t.Fatalf("facts: %+v", bt.Facts)
	}
	// Without the targetless row the older-head checks remain provably stale.
	st.checks[merged] = st.checks[merged][:1]
	d, _ = roadmap.New(g, st).Issue(context.Background(), "demo", 101)
	want(t, stage(t, d.Attempts[0].PullRequests[0].Stages, domain.RoadmapStageBuildTest), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceStale, "checks_for_older_head")
}

func TestReviewObservedAtComesFromTheDecidingRuns(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	done := t0.Add(2 * time.Hour)
	st.runs["s-102-codex"] = []domain.ReviewRun{
		{ID: "ok", Harness: "claude-code", PRURL: open, TargetSHA: "head2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: t0, CompletedAt: &done},
		// A much newer pass for an older head must not freshen the approval.
		{ID: "old", Harness: "codex", PRURL: open, TargetSHA: "head1", Status: domain.ReviewRunRunning, CreatedAt: t0.Add(50 * time.Hour)},
	}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	rv := stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview)
	want(t, rv, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "approved_on_head")
	if rv.ObservedAt == nil || !rv.ObservedAt.Equal(done) {
		t.Fatalf("observedAt = %v, want %v", rv.ObservedAt, done)
	}
}

func TestUnattributedFailedOrRunningReviewBlocksOnHeadApproval(t *testing.T) {
	g, st := scenario()
	const open = "https://example.invalid/demo/pull/211"
	ok := domain.ReviewRun{ID: "ok", Harness: "claude-code", PRURL: open, TargetSHA: "head2", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: t0}
	for _, status := range []domain.ReviewRunStatus{domain.ReviewRunFailed, domain.ReviewRunRunning} {
		st.runs["s-102-codex"] = []domain.ReviewRun{ok, {ID: "legacy", Harness: "codex", PRURL: open, Status: status, CreatedAt: t0.Add(time.Hour)}}
		d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
		want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview), domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head")
	}
	// A cancelled or approved targetless run does not block the approval.
	st.runs["s-102-codex"] = []domain.ReviewRun{ok, {ID: "legacy", Harness: "codex", PRURL: open, Status: domain.ReviewRunCancelled, CreatedAt: t0.Add(time.Hour)}}
	d, _ := roadmap.New(g, st).Issue(context.Background(), "demo", 102)
	want(t, stage(t, d.Attempts[1].PullRequests[0].Stages, domain.RoadmapStageReview), domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "approved_on_head")
}
