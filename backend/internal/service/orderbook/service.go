// Package orderbook materializes every open tracker issue of a project as a
// node and derives, per node, what it is waiting on. It is a read-only join of
// the tracker (the archive of orders) with the dependency-graph snapshot,
// sessions and their PRs, and scheduled intakes. Nothing is stored.
package orderbook

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/trackerintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Store is the narrow durable read surface.
type Store interface {
	GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error)
	ListSessions(ctx context.Context, project domain.ProjectID) ([]domain.SessionRecord, error)
	ListPRsBySession(ctx context.Context, id domain.SessionID) ([]domain.PullRequest, error)
	ListTrackerScheduledIntakes(ctx context.Context, projectID string) ([]domain.TrackerScheduledIntake, error)
}

// Graph is the dependency-graph read use case.
type Graph interface {
	Get(context.Context, domain.ProjectID) (domain.TrackerDependencyGraphView, error)
}

// Service builds order books.
type Service struct {
	store    Store
	graph    Graph
	tracker  ports.Tracker
	defaults domain.ProjectDefaults
	clock    func() time.Time
}

// New constructs the service. tracker may be nil; Get then errors.
func New(store Store, graph Graph, tracker ports.Tracker, defaults domain.ProjectDefaults) *Service {
	return &Service{store: store, graph: graph, tracker: tracker, defaults: defaults, clock: time.Now}
}

// Get returns the order book. A failed tracker list is an error: a partial
// forest must never look complete. Other source failures are reported in
// Sources and clear Complete.
func (s *Service) Get(ctx context.Context, projectID domain.ProjectID) (domain.OrderBook, error) {
	project, found, err := s.store.GetProject(ctx, string(projectID))
	if err != nil {
		return domain.OrderBook{}, err
	}
	if !found {
		return domain.OrderBook{}, apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	}
	intake, _ := project.Config.EffectiveTrackerIntake(s.defaults)
	intake = intake.WithDefaults()
	repo, ok := trackerintake.ProjectTrackerRepo(project, intake)
	if !ok || s.tracker == nil {
		return domain.OrderBook{}, apierr.Unavailable("TRACKER_UNAVAILABLE", "project has no usable issue tracker")
	}

	issues, err := s.tracker.List(ctx, repo, domain.ListFilter{State: domain.ListOpen})
	if err != nil {
		return domain.OrderBook{}, apierr.Unavailable("TRACKER_LIST_FAILED", "failed to list open tracker issues: "+err.Error())
	}
	now := s.clock().UTC()
	book := domain.OrderBook{
		ProjectID:  projectID,
		FetchedAt:  now,
		Sources:    domain.OrderBookSources{Tracker: domain.OrderBookSource{Status: domain.OrderBookSourceOK, ObservedAt: &now}},
		Nodes:      []domain.OrderBookNode{},
		RootIDs:    []domain.TrackerID{},
		Counts:     map[domain.OrderBookWaitingKind]int{},
		UnknownIDs: []domain.TrackerID{},
	}

	// Nodes keyed by canonical key; the tracker may in principle repeat an id.
	nodes := map[domain.IssueID]*domain.OrderBookNode{}
	byNumber := map[int]domain.IssueID{}
	var keys []domain.IssueID
	for _, issue := range issues {
		if issue.State == domain.IssueDone || issue.State == domain.IssueCancelled {
			continue
		}
		key := keyOf(issue.ID)
		if key == "" || nodes[key] != nil {
			continue
		}
		nodes[key] = &domain.OrderBookNode{
			ID: issue.ID, URL: issue.URL, Title: issue.Title, State: issue.State,
			Labels: nonNil(issue.Labels), Assignees: nonNil(issue.Assignees),
			OtherParentIDs: []domain.TrackerID{}, ChildIDs: []domain.TrackerID{}, BlockedBy: []domain.TrackerID{},
		}
		keys = append(keys, key)
		if n, ok := issueNumber(issue.ID.Native); ok {
			byNumber[n] = key
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })

	s.applyGraph(ctx, &book, project, repo, nodes, byNumber)
	sessionFacts := s.loadSessions(ctx, &book, projectID)
	intakes := s.loadIntakes(ctx, &book, projectID)

	for _, key := range keys {
		n := nodes[key]
		n.WaitingOn = derive(n, sessionFacts[key], intakes[key], nodes, now)
		book.Counts[n.WaitingOn.Kind]++
		if n.WaitingOn.Kind == domain.OrderBookWaitingUnknown {
			book.UnknownIDs = append(book.UnknownIDs, n.ID)
		}
		if n.ParentID == nil {
			book.RootIDs = append(book.RootIDs, n.ID)
		}
		book.Nodes = append(book.Nodes, *n)
	}
	book.Complete = book.Sources.Tracker.Status == domain.OrderBookSourceOK &&
		book.Sources.Graph.Status == domain.OrderBookSourceOK &&
		book.Sources.Sessions.Status == domain.OrderBookSourceOK &&
		book.Sources.Intakes.Status == domain.OrderBookSourceOK
	return book, nil
}

func (s *Service) applyGraph(ctx context.Context, book *domain.OrderBook, project domain.ProjectRecord, repo domain.TrackerRepo, nodes map[domain.IssueID]*domain.OrderBookNode, byNumber map[int]domain.IssueID) {
	view, err := s.graph.Get(ctx, domain.ProjectID(project.ID))
	if err != nil {
		book.Sources.Graph = domain.OrderBookSource{Status: domain.OrderBookSourceFailed, Reason: err.Error()}
		return
	}
	src := domain.OrderBookSource{Status: domain.OrderBookSourceOK, ObservedAt: view.ObservedAt}
	switch view.Freshness {
	case domain.TrackerDependencyGraphStale:
		src.Status, src.Reason = domain.OrderBookSourceStale, view.StaleReason
	case domain.TrackerDependencyGraphAbsent:
		src.Status, src.Reason = domain.OrderBookSourceUnavailable, firstNonEmpty(view.LastScanError, view.StaleReason, "no complete graph observation")
	}
	book.Sources.Graph = src
	if src.Status == domain.OrderBookSourceUnavailable {
		return // orphan cannot be judged without a graph
	}

	idOf := func(number int) domain.TrackerID {
		return domain.TrackerID{Provider: repo.Provider, Native: fmt.Sprintf("%s#%d", repo.Native, number), Host: repo.Host}
	}
	inGraph := map[int]bool{}
	for _, gi := range view.Issues {
		inGraph[gi.Number] = true
		if key, ok := byNumber[gi.Number]; ok {
			nodes[key].Resolver = &domain.OrderBookResolver{State: gi.ResolverState, Reason: gi.Reason, Blockers: nonNil(gi.Blockers), ReleaseEligible: gi.ReleaseEligible}
		}
	}
	type edge struct {
		from, to int
		kind     domain.TrackerDependencyGraphEdgeKind
	}
	parents := map[int][]int{}
	blocked := map[int][]int{}
	seen := map[edge]bool{}
	for _, e := range view.Edges {
		k := edge{e.FromIssue, e.ToIssue, e.Kind}
		if seen[k] {
			continue
		}
		seen[k] = true
		inGraph[e.FromIssue], inGraph[e.ToIssue] = true, true
		switch e.Kind {
		case domain.TrackerDependencyGraphParentEdge:
			if _, ok := byNumber[e.FromIssue]; ok {
				parents[e.ToIssue] = append(parents[e.ToIssue], e.FromIssue)
			}
		case domain.TrackerDependencyGraphBlockedByEdge:
			blocked[e.FromIssue] = append(blocked[e.FromIssue], e.ToIssue)
		}
	}
	for number, key := range byNumber {
		n := nodes[key]
		n.Orphan = !inGraph[number]
		ps := parents[number]
		sort.Ints(ps)
		for i, p := range ps {
			if i == 0 {
				pid := nodes[byNumber[p]].ID
				n.ParentID = &pid
				parent := nodes[byNumber[p]]
				parent.ChildIDs = append(parent.ChildIDs, n.ID)
			} else {
				n.OtherParentIDs = append(n.OtherParentIDs, nodes[byNumber[p]].ID)
			}
		}
		bs := blocked[number]
		sort.Ints(bs)
		for _, b := range bs {
			n.BlockedBy = append(n.BlockedBy, idOf(b))
		}
	}
	for _, n := range nodes {
		sort.Slice(n.ChildIDs, func(i, j int) bool { return n.ChildIDs[i].Native < n.ChildIDs[j].Native })
	}
}

type sessionFact struct {
	running, waiting *domain.SessionRecord
	pr               *domain.OrderBookPR
}

func (s *Service) loadSessions(ctx context.Context, book *domain.OrderBook, projectID domain.ProjectID) map[domain.IssueID]*sessionFact {
	now := s.clock().UTC()
	out := map[domain.IssueID]*sessionFact{}
	records, err := s.store.ListSessions(ctx, projectID)
	if err != nil {
		book.Sources.Sessions = domain.OrderBookSource{Status: domain.OrderBookSourceFailed, Reason: err.Error()}
		return out
	}
	book.Sources.Sessions = domain.OrderBookSource{Status: domain.OrderBookSourceOK, ObservedAt: &now}
	for i := range records {
		rec := records[i]
		if rec.IssueID == "" || rec.Kind != domain.KindWorker || rec.IsTaskPreparation {
			continue
		}
		key := trackerintake.ScheduledIssueKey(rec.IssueID)
		f := out[key]
		if f == nil {
			f = &sessionFact{}
			out[key] = f
		}
		if !rec.IsTerminated && rec.Activity.State != domain.ActivityExited {
			if rec.Activity.State.NeedsInput() {
				if f.waiting == nil {
					f.waiting = &rec
				}
			} else if f.running == nil {
				f.running = &rec
			}
		}
		if f.pr == nil {
			prs, err := s.store.ListPRsBySession(ctx, rec.ID)
			if err != nil {
				book.Sources.Sessions = domain.OrderBookSource{Status: domain.OrderBookSourceFailed, Reason: err.Error()}
				continue
			}
			for _, pr := range prs {
				if pr.Merged || pr.Closed {
					continue
				}
				f.pr = &domain.OrderBookPR{URL: pr.URL, Draft: pr.Draft, CI: pr.CI, Review: pr.Review, HeadSHA: pr.HeadSHA, Substate: prSubstate(pr)}
				break
			}
		}
	}
	return out
}

// prSubstate uses only CI, review and draft facts.
func prSubstate(pr domain.PullRequest) string {
	switch {
	case pr.Draft:
		return "draft"
	case pr.CI == domain.CIFailing:
		return "ci_failing"
	case pr.Review == domain.ReviewChangesRequest:
		return "changes_requested"
	case pr.CI == domain.CIPending || pr.CI == domain.CIUnknown:
		return "ci_pending"
	case pr.Review == domain.ReviewApproved:
		return "ready_to_merge"
	default:
		return "awaiting_review"
	}
}

func (s *Service) loadIntakes(ctx context.Context, book *domain.OrderBook, projectID domain.ProjectID) map[domain.IssueID]domain.TrackerScheduledIntake {
	now := s.clock().UTC()
	out := map[domain.IssueID]domain.TrackerScheduledIntake{}
	entries, err := s.store.ListTrackerScheduledIntakes(ctx, string(projectID))
	if err != nil {
		book.Sources.Intakes = domain.OrderBookSource{Status: domain.OrderBookSourceFailed, Reason: err.Error()}
		return out
	}
	book.Sources.Intakes = domain.OrderBookSource{Status: domain.OrderBookSourceOK, ObservedAt: &now}
	for _, e := range entries {
		if e.Status.IsActive() {
			out[trackerintake.ScheduledIssueKey(e.IssueID)] = e
		}
	}
	return out
}

func derive(n *domain.OrderBookNode, f *sessionFact, intake domain.TrackerScheduledIntake, nodes map[domain.IssueID]*domain.OrderBookNode, now time.Time) domain.OrderBookWaitingOn {
	if f != nil && f.running != nil {
		return domain.OrderBookWaitingOn{Kind: domain.OrderBookWaitingRunning, SessionID: f.running.ID}
	}
	if f != nil && f.waiting != nil {
		return domain.OrderBookWaitingOn{Kind: domain.OrderBookWaitingInput, SessionID: f.waiting.ID}
	}
	if f != nil && f.pr != nil {
		return domain.OrderBookWaitingOn{Kind: domain.OrderBookWaitingPR, PR: f.pr}
	}
	if intake.ID != "" {
		nb := intake.NotBefore.UTC()
		w := domain.OrderBookWaitingOn{Kind: domain.OrderBookWaitingScheduled, ScheduleID: intake.ID, NotBefore: &nb, Detail: intake.StatusReason}
		switch {
		case intake.Status == domain.TrackerScheduledIntakePendingQuota:
			w.Reason = "pending_quota"
		case now.Before(nb):
			w.Reason = "not_before"
		default:
			w.Reason = "past_not_before_unreleased"
		}
		if w.Detail == "" && w.Reason != "not_before" {
			w.Detail = "no reason recorded"
		}
		return w
	}
	var unmet []domain.TrackerID
	for _, b := range n.BlockedBy {
		if _, open := nodes[keyOf(b)]; open {
			unmet = append(unmet, b)
		}
	}
	if len(unmet) > 0 || (n.Resolver != nil && n.Resolver.State == domain.TrackerDependencyGraphBlocked) {
		w := domain.OrderBookWaitingOn{Kind: domain.OrderBookWaitingBlocked, Unmet: unmet}
		if n.Resolver != nil {
			w.Reason = n.Resolver.Reason
		}
		return w
	}
	if n.Resolver != nil && n.Resolver.State == domain.TrackerDependencyGraphReady && n.Resolver.ReleaseEligible && len(n.Assignees) == 0 {
		return domain.OrderBookWaitingOn{Kind: domain.OrderBookWaitingReady}
	}
	return domain.OrderBookWaitingOn{Kind: domain.OrderBookWaitingUnknown}
}

func keyOf(id domain.TrackerID) domain.IssueID {
	return trackerintake.ScheduledIssueKey(trackerintake.CanonicalIssueID(id))
}

func issueNumber(native string) (int, bool) {
	i := strings.LastIndex(native, "#")
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(native[i+1:])
	return n, err == nil && n > 0
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
