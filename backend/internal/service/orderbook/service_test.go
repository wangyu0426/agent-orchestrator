package orderbook

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

var t0 = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

type fakeStore struct {
	sessions    []domain.SessionRecord
	prs         map[domain.SessionID][]domain.PullRequest
	intakes     []domain.TrackerScheduledIntake
	sessionsErr error
}

func (f *fakeStore) GetProject(_ context.Context, id string) (domain.ProjectRecord, bool, error) {
	return domain.ProjectRecord{ID: id, RepoOriginURL: "https://github.com/o/r.git"}, id == "p", nil
}
func (f *fakeStore) ListSessions(context.Context, domain.ProjectID) ([]domain.SessionRecord, error) {
	return f.sessions, f.sessionsErr
}
func (f *fakeStore) ListPRsBySession(_ context.Context, id domain.SessionID) ([]domain.PullRequest, error) {
	return f.prs[id], nil
}
func (f *fakeStore) ListTrackerScheduledIntakes(context.Context, string) ([]domain.TrackerScheduledIntake, error) {
	return f.intakes, nil
}

type fakeGraph struct {
	view domain.TrackerDependencyGraphView
	err  error
}

func (g fakeGraph) Get(context.Context, domain.ProjectID) (domain.TrackerDependencyGraphView, error) {
	return g.view, g.err
}

type fakeTracker struct {
	issues []domain.Issue
	err    error
}

func (t fakeTracker) Get(context.Context, domain.TrackerID) (domain.Issue, error) {
	return domain.Issue{}, nil
}
func (t fakeTracker) List(context.Context, domain.TrackerRepo, domain.ListFilter) ([]domain.Issue, error) {
	return t.issues, t.err
}
func (t fakeTracker) Preflight(context.Context) error { return nil }

func issue(n int, assignees ...string) domain.Issue {
	return domain.Issue{
		ID:    domain.TrackerID{Provider: domain.TrackerProviderGitHub, Native: fmt.Sprintf("o/r#%d", n)},
		Title: fmt.Sprintf("issue %d", n), State: domain.IssueOpen, URL: fmt.Sprintf("https://x/%d", n), Assignees: assignees,
	}
}

func freshGraph(issues []domain.TrackerDependencyGraphIssue, edges ...domain.TrackerDependencyGraphEdge) fakeGraph {
	at := t0
	return fakeGraph{view: domain.TrackerDependencyGraphView{
		Freshness: domain.TrackerDependencyGraphFresh, Complete: true, ObservedAt: &at, Issues: issues, Edges: edges,
	}}
}

func build(t *testing.T, st *fakeStore, g fakeGraph, tr fakeTracker) (domain.OrderBook, error) {
	t.Helper()
	svc := New(st, g, tr, domain.ProjectDefaults{})
	svc.clock = func() time.Time { return t0 }
	return svc.Get(context.Background(), "p")
}

func node(t *testing.T, b domain.OrderBook, n int) domain.OrderBookNode {
	t.Helper()
	want := fmt.Sprintf("o/r#%d", n)
	for _, x := range b.Nodes {
		if x.ID.Native == want {
			return x
		}
	}
	t.Fatalf("node %s missing", want)
	return domain.OrderBookNode{}
}

func TestCompletenessOrphanAndSharedNode(t *testing.T) {
	tr := fakeTracker{issues: []domain.Issue{issue(1), issue(2), issue(3), issue(9), issue(1)}} // duplicate 1
	parent := func(a, b int) domain.TrackerDependencyGraphEdge {
		return domain.TrackerDependencyGraphEdge{FromIssue: a, ToIssue: b, Kind: domain.TrackerDependencyGraphParentEdge}
	}
	g := freshGraph([]domain.TrackerDependencyGraphIssue{
		{Number: 1, ResolverState: domain.TrackerDependencyGraphDone}, {Number: 2, ResolverState: domain.TrackerDependencyGraphReady}, {Number: 3, ResolverState: domain.TrackerDependencyGraphReady},
	}, parent(1, 3), parent(2, 3), parent(2, 3), parent(77, 3)) // 77 is closed/not open
	b, err := build(t, &fakeStore{}, g, tr)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Nodes) != 4 {
		t.Fatalf("nodes = %d, want 4 (tracker open count)", len(b.Nodes))
	}
	n3 := node(t, b, 3)
	if n3.ParentID == nil || n3.ParentID.Native != "o/r#1" || len(n3.OtherParentIDs) != 1 || n3.OtherParentIDs[0].Native != "o/r#2" {
		t.Fatalf("shared node parents: %+v %+v", n3.ParentID, n3.OtherParentIDs)
	}
	if n3.Orphan || !node(t, b, 9).Orphan || node(t, b, 9).ParentID != nil {
		t.Fatal("orphan marking wrong")
	}
	if len(b.RootIDs) != 3 { // 1, 2, 9
		t.Fatalf("roots = %v", b.RootIDs)
	}
	total := 0
	for _, c := range b.Counts {
		total += c
	}
	if total != 4 {
		t.Fatalf("counts total %d", total)
	}
}

func TestUnknownBucketAndReady(t *testing.T) {
	g := freshGraph([]domain.TrackerDependencyGraphIssue{{Number: 2, ResolverState: domain.TrackerDependencyGraphReady, ReleaseEligible: true}, {Number: 4, ResolverState: domain.TrackerDependencyGraphReady}})
	b, err := build(t, &fakeStore{}, g, fakeTracker{issues: []domain.Issue{issue(1), issue(2), issue(3, "alice"), issue(4)}})
	if err != nil {
		t.Fatal(err)
	}
	if k := node(t, b, 2).WaitingOn.Kind; k != domain.OrderBookWaitingReady {
		t.Fatalf("2 = %s", k)
	}
	if len(b.UnknownIDs) != 3 || b.Counts[domain.OrderBookWaitingUnknown] != 3 { // 1, 3, and 4 (READY but not release-eligible) {
		t.Fatalf("unknown = %v", b.UnknownIDs)
	}
}

func TestWaitingOnPrecedence(t *testing.T) {
	blockedEdge := domain.TrackerDependencyGraphEdge{FromIssue: 1, ToIssue: 2, Kind: domain.TrackerDependencyGraphBlockedByEdge}
	g := freshGraph([]domain.TrackerDependencyGraphIssue{{Number: 1, ResolverState: domain.TrackerDependencyGraphBlocked}, {Number: 2}}, blockedEdge)
	tr := fakeTracker{issues: []domain.Issue{issue(1), issue(2)}}
	key := func(n int) domain.IssueID { return domain.IssueID(fmt.Sprintf("github:o/r#%d", n)) }
	intake := domain.TrackerScheduledIntake{ID: "s1", IssueID: key(1), Status: domain.TrackerScheduledIntakeScheduled, NotBefore: t0.Add(-time.Hour)}
	pr := domain.PullRequest{URL: "u", CI: domain.CIPassing, Review: domain.ReviewApproved, HeadSHA: "abc"}
	st := &fakeStore{
		sessions: []domain.SessionRecord{{ID: "s-1", Kind: domain.KindWorker, IssueID: key(1), IsTerminated: true}},
		prs:      map[domain.SessionID][]domain.PullRequest{"s-1": {pr}},
		intakes:  []domain.TrackerScheduledIntake{intake},
	}
	steps := []struct {
		name   string
		mutate func()
		want   domain.OrderBookWaitingKind
	}{
		{"pr beats scheduled and blocked", func() {}, domain.OrderBookWaitingPR},
		{"scheduled beats blocked", func() { st.prs = nil }, domain.OrderBookWaitingScheduled},
		{"blocked", func() { st.intakes = nil }, domain.OrderBookWaitingBlocked},
		{"waiting_input beats pr", func() {
			st.prs = map[domain.SessionID][]domain.PullRequest{"s-1": {pr}}
			st.sessions = []domain.SessionRecord{{ID: "s-1", Kind: domain.KindWorker, IssueID: key(1), Activity: domain.Activity{State: domain.ActivityWaitingInput}}}
		}, domain.OrderBookWaitingInput},
		{"running beats waiting_input", func() {
			st.sessions = append(st.sessions, domain.SessionRecord{ID: "s-2", Kind: domain.KindWorker, IssueID: key(1), Activity: domain.Activity{State: domain.ActivityActive}})
		}, domain.OrderBookWaitingRunning},
	}
	for _, s := range steps {
		s.mutate()
		b, err := build(t, st, g, tr)
		if err != nil {
			t.Fatal(err)
		}
		if got := node(t, b, 1).WaitingOn.Kind; got != s.want {
			t.Fatalf("%s: got %s", s.name, got)
		}
	}
	b, _ := build(t, &fakeStore{}, g, tr)
	w := node(t, b, 1).WaitingOn
	if w.Kind != domain.OrderBookWaitingBlocked || len(w.Unmet) != 1 || w.Unmet[0].Native != "o/r#2" {
		t.Fatalf("blocked detail: %+v", w)
	}
}

func TestScheduledPendingReasons(t *testing.T) {
	g := freshGraph(nil)
	tr := fakeTracker{issues: []domain.Issue{issue(1)}}
	mk := func(status domain.TrackerScheduledIntakeStatus, nb time.Time, reason string) *fakeStore {
		return &fakeStore{intakes: []domain.TrackerScheduledIntake{{ID: "s", IssueID: "github:o/r#1", Status: status, NotBefore: nb, StatusReason: reason}}}
	}
	cases := []struct {
		st           *fakeStore
		reason, text string
	}{
		{mk(domain.TrackerScheduledIntakeScheduled, t0.Add(time.Hour), ""), "not_before", ""},
		{mk(domain.TrackerScheduledIntakePendingQuota, t0.Add(-time.Hour), "claude quota"), "pending_quota", "claude quota"},
		{mk(domain.TrackerScheduledIntakePendingQuota, t0.Add(-time.Hour), ""), "pending_quota", "no reason recorded"},
		{mk(domain.TrackerScheduledIntakeScheduled, t0.Add(-time.Hour), ""), "past_not_before_unreleased", "no reason recorded"},
	}
	for i, c := range cases {
		b, err := build(t, c.st, g, tr)
		if err != nil {
			t.Fatal(err)
		}
		w := b.Nodes[0].WaitingOn
		if w.Kind != domain.OrderBookWaitingScheduled || w.Reason != c.reason || w.Detail != c.text {
			t.Fatalf("case %d: %+v", i, w)
		}
	}
}

func TestPRSubstate(t *testing.T) {
	for _, c := range []struct {
		pr   domain.PullRequest
		want string
	}{
		{domain.PullRequest{Draft: true}, "draft"},
		{domain.PullRequest{CI: domain.CIFailing}, "ci_failing"},
		{domain.PullRequest{CI: domain.CIPassing, Review: domain.ReviewChangesRequest}, "changes_requested"},
		{domain.PullRequest{CI: domain.CIPending}, "ci_pending"},
		{domain.PullRequest{CI: domain.CIPassing, Review: domain.ReviewApproved}, "ready_to_merge"},
		{domain.PullRequest{CI: domain.CIPassing, Review: domain.ReviewRequired}, "awaiting_review"},
	} {
		if got := prSubstate(c.pr); got != c.want {
			t.Fatalf("%+v = %s want %s", c.pr, got, c.want)
		}
	}
}

func TestSourceMarking(t *testing.T) {
	tr := fakeTracker{issues: []domain.Issue{issue(1)}}

	stale := freshGraph(nil)
	stale.view.Freshness, stale.view.StaleReason = domain.TrackerDependencyGraphStale, "snapshot_expired"
	b, err := build(t, &fakeStore{}, stale, tr)
	if err != nil || b.Sources.Graph.Status != domain.OrderBookSourceStale || b.Complete {
		t.Fatalf("stale: %+v %v", b.Sources.Graph, err)
	}

	absent := fakeGraph{view: domain.TrackerDependencyGraphView{Freshness: domain.TrackerDependencyGraphAbsent}}
	b, _ = build(t, &fakeStore{}, absent, tr)
	if b.Sources.Graph.Status != domain.OrderBookSourceUnavailable || b.Nodes[0].Orphan {
		t.Fatalf("absent graph must not mark orphans: %+v", b.Sources.Graph)
	}

	b, _ = build(t, &fakeStore{}, fakeGraph{err: errors.New("boom")}, tr)
	if b.Sources.Graph.Status != domain.OrderBookSourceFailed || len(b.Nodes) != 1 {
		t.Fatalf("failed graph: %+v", b.Sources.Graph)
	}

	b, _ = build(t, &fakeStore{sessionsErr: errors.New("db")}, freshGraph(nil), tr)
	if b.Sources.Sessions.Status != domain.OrderBookSourceFailed || b.Complete {
		t.Fatalf("failed sessions: %+v", b.Sources.Sessions)
	}

	b, _ = build(t, &fakeStore{}, freshGraph(nil), tr)
	if !b.Complete || b.Sources.Tracker.ObservedAt == nil {
		t.Fatal("expected complete book")
	}
}

func TestTrackerFailureErrors(t *testing.T) {
	if _, err := build(t, &fakeStore{}, freshGraph(nil), fakeTracker{err: errors.New("rate limited")}); err == nil {
		t.Fatal("tracker list failure must error")
	}
}

func TestParentAndBlockedByShareEndpoints(t *testing.T) {
	g := freshGraph([]domain.TrackerDependencyGraphIssue{{Number: 1}, {Number: 2}},
		domain.TrackerDependencyGraphEdge{FromIssue: 1, ToIssue: 2, Kind: domain.TrackerDependencyGraphParentEdge},
		domain.TrackerDependencyGraphEdge{FromIssue: 2, ToIssue: 1, Kind: domain.TrackerDependencyGraphBlockedByEdge},
		domain.TrackerDependencyGraphEdge{FromIssue: 1, ToIssue: 2, Kind: domain.TrackerDependencyGraphBlockedByEdge})
	b, err := build(t, &fakeStore{}, g, fakeTracker{issues: []domain.Issue{issue(1), issue(2)}})
	if err != nil {
		t.Fatal(err)
	}
	n1, n2 := node(t, b, 1), node(t, b, 2)
	if n2.ParentID == nil || n2.ParentID.Native != "o/r#1" || len(n1.ChildIDs) != 1 {
		t.Fatalf("parent edge lost: %+v", n2.ParentID)
	}
	if len(n1.BlockedBy) != 1 || n1.BlockedBy[0].Native != "o/r#2" || len(n2.BlockedBy) != 1 {
		t.Fatalf("blocked_by lost: %+v %+v", n1.BlockedBy, n2.BlockedBy)
	}
	if n1.WaitingOn.Kind != domain.OrderBookWaitingBlocked || len(n1.WaitingOn.Unmet) != 1 {
		t.Fatalf("unmet lost: %+v", n1.WaitingOn)
	}
}
