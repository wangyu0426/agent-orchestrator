// Package roadmap builds the versioned, read-only roadmap read model: the
// dependency resolver's last complete graph joined with the pull request,
// check, review, and session facts AO has already stored. It never queries a
// provider, scans, dispatches, or writes; every dependency is a read.
package roadmap

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

// GraphReader is the existing project graph read (service/dependencygraph).
type GraphReader interface {
	Get(context.Context, domain.ProjectID) (domain.TrackerDependencyGraphView, error)
}

// Store is the read-only evidence surface. It deliberately has no write
// methods, so the service cannot mutate state.
type Store interface {
	ListSessions(ctx context.Context, project domain.ProjectID) ([]domain.SessionRecord, error)
	ListPRsBySession(ctx context.Context, id domain.SessionID) ([]domain.PullRequest, error)
	ListChecks(ctx context.Context, prURL string) ([]domain.PullRequestCheck, error)
	ListPRReviews(ctx context.Context, prURL string) ([]domain.PullRequestReview, error)
	ListPRReviewThreads(ctx context.Context, prURL string) ([]domain.PullRequestReviewThread, error)
	ListActivePRConversationFeedback(ctx context.Context, prURL string) ([]domain.PullRequestConversationFeedback, error)
	ListReviewRunsBySession(ctx context.Context, id domain.SessionID) ([]domain.ReviewRun, error)
}

// Service serves the roadmap read model.
type Service struct {
	graph GraphReader
	store Store
}

// New creates a roadmap reader.
func New(graph GraphReader, store Store) *Service {
	return &Service{graph: graph, store: store}
}

// SnapshotQuery selects a bounded view. Root zero means the whole graph; Limit
// zero means the default.
type SnapshotQuery struct {
	Root  int
	Limit int
}

// Snapshot returns the bounded graph with a stage rollup per issue.
func (s *Service) Snapshot(ctx context.Context, projectID domain.ProjectID, q SnapshotQuery) (domain.RoadmapSnapshot, error) {
	if q.Limit < 0 || q.Limit > domain.RoadmapMaxIssueLimit || q.Root < 0 {
		return domain.RoadmapSnapshot{}, apierr.Invalid("INVALID_ROADMAP_QUERY", "limit must be 1-200 and root a positive issue number", nil)
	}
	limit := q.Limit
	if limit == 0 {
		limit = domain.RoadmapDefaultIssueLimit
	}
	view, err := s.graph.Get(ctx, projectID)
	if err != nil {
		return domain.RoadmapSnapshot{}, err
	}
	out := domain.RoadmapSnapshot{
		Version:   domain.RoadmapContractVersion,
		ProjectID: projectID,
		Graph:     graphStatus(view),
		Roots:     roots(view),
		Bounds:    domain.RoadmapBounds{Limit: limit},
		Issues:    []domain.RoadmapIssueSummary{},
		Edges:     []domain.TrackerDependencyGraphEdge{},
	}
	selected := view.Issues
	if q.Root > 0 {
		root := q.Root
		out.SelectedRoot = &root
		selected = reachable(view, root)
		if len(selected) == 0 && view.Complete {
			return domain.RoadmapSnapshot{}, apierr.NotFound("ROADMAP_ROOT_NOT_FOUND", "Root issue is not in the stored graph")
		}
	}
	out.Bounds.TotalIssues = len(selected)
	if len(selected) > limit {
		selected = bound(selected, limit, q.Root)
		out.Bounds.Truncated = true
	}
	out.Bounds.ReturnedIssues = len(selected)
	if len(selected) == 0 {
		return out, nil
	}
	ev := s.newEvidence(ctx, projectID)
	included := make(map[int]bool, len(selected))
	for _, issue := range selected {
		included[issue.Number] = true
		summary, _ := ev.card(ctx, view, issue)
		out.Issues = append(out.Issues, summary)
	}
	for _, edge := range view.Edges {
		if included[edge.FromIssue] && included[edge.ToIssue] {
			out.Edges = append(out.Edges, edge)
		}
	}
	return out, nil
}

// Issue returns one issue with every attempt and pull request.
func (s *Service) Issue(ctx context.Context, projectID domain.ProjectID, number int) (domain.RoadmapIssueDetail, error) {
	view, err := s.graph.Get(ctx, projectID)
	if err != nil {
		return domain.RoadmapIssueDetail{}, err
	}
	var found *domain.TrackerDependencyGraphIssue
	for i := range view.Issues {
		if view.Issues[i].Number == number {
			found = &view.Issues[i]
			break
		}
	}
	if found == nil {
		return domain.RoadmapIssueDetail{}, apierr.NotFound("ROADMAP_ISSUE_NOT_FOUND", "Issue is not in the stored graph")
	}
	ev := s.newEvidence(ctx, projectID)
	summary, attempts := ev.card(ctx, view, *found)
	return domain.RoadmapIssueDetail{
		Version:             domain.RoadmapContractVersion,
		ProjectID:           projectID,
		Graph:               graphStatus(view),
		Issue:               summary,
		AttemptsUnavailable: summary.AttemptsUnavailable,
		Attempts:            attempts,
		AttemptsTruncated:   found.SessionIDsTruncated,
	}, nil
}

// bound keeps the first limit issues in issue order, but never drops the
// requested root: it takes the place of the last slot when it would be cut.
func bound(issues []domain.TrackerDependencyGraphIssue, limit, root int) []domain.TrackerDependencyGraphIssue {
	kept := issues[:limit:limit]
	if root == 0 {
		return kept
	}
	for _, i := range kept {
		if i.Number == root {
			return kept
		}
	}
	for _, i := range issues[limit:] {
		if i.Number == root {
			out := append(append([]domain.TrackerDependencyGraphIssue{}, kept[:limit-1]...), i)
			sort.SliceStable(out, func(a, b int) bool { return out[a].Number < out[b].Number })
			return out
		}
	}
	return kept
}

func graphStatus(v domain.TrackerDependencyGraphView) domain.RoadmapGraphStatus {
	return domain.RoadmapGraphStatus{
		Freshness: v.Freshness, Complete: v.Complete, StaleReason: v.StaleReason,
		SnapshotID: v.SnapshotID, ObservedAt: v.ObservedAt, LastAttemptAt: v.LastAttemptAt, LastScanError: v.LastScanError,
	}
}

func roots(v domain.TrackerDependencyGraphView) []domain.RoadmapRoot {
	observed := map[int]bool{}
	for _, r := range v.SnapshotRoots {
		observed[r.Issue] = true
	}
	out := make([]domain.RoadmapRoot, 0, len(v.ConfiguredRoots))
	for _, r := range v.ConfiguredRoots {
		out = append(out, domain.RoadmapRoot{Issue: r.Issue, InSnapshot: observed[r.Issue]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Issue < out[j].Issue })
	return out
}

// reachable returns, in issue order, the root plus everything reachable
// through parent and blocked_by edges. Fan-in (a shared prerequisite) and
// fan-out (many children) both resolve to one entry per issue.
func reachable(v domain.TrackerDependencyGraphView, root int) []domain.TrackerDependencyGraphIssue {
	byNumber := make(map[int]domain.TrackerDependencyGraphIssue, len(v.Issues))
	for _, i := range v.Issues {
		byNumber[i.Number] = i
	}
	if _, ok := byNumber[root]; !ok {
		return nil
	}
	next := map[int][]int{}
	for _, e := range v.Edges {
		next[e.FromIssue] = append(next[e.FromIssue], e.ToIssue)
	}
	seen := map[int]bool{root: true}
	queue := []int{root}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		for _, m := range next[n] {
			if _, ok := byNumber[m]; ok && !seen[m] {
				seen[m] = true
				queue = append(queue, m)
			}
		}
	}
	out := make([]domain.TrackerDependencyGraphIssue, 0, len(seen))
	for _, i := range v.Issues {
		if seen[i.Number] {
			out = append(out, i)
		}
	}
	return out
}

// evidence caches per-request session records.
type evidence struct {
	store    Store
	sessions map[domain.SessionID]domain.SessionRecord
	// sessionsErr records a failed session read. It degrades the stages of
	// issues that have linked sessions; the graph itself is still returned.
	sessionsErr error
}

func (s *Service) newEvidence(ctx context.Context, projectID domain.ProjectID) *evidence {
	records, err := s.store.ListSessions(ctx, projectID)
	m := make(map[domain.SessionID]domain.SessionRecord, len(records))
	for _, r := range records {
		m[r.ID] = r
	}
	return &evidence{store: s.store, sessions: m, sessionsErr: err}
}

// card builds the summary and the per-attempt detail for one issue.
func (e *evidence) card(ctx context.Context, view domain.TrackerDependencyGraphView, issue domain.TrackerDependencyGraphIssue) (domain.RoadmapIssueSummary, []domain.RoadmapAttempt) {
	attempts := make([]domain.RoadmapAttempt, 0, len(issue.SessionIDs))
	unavailable := 0
	for _, id := range issue.SessionIDs {
		rec, ok := e.sessions[id]
		if !ok {
			unavailable++
			continue
		}
		attempts = append(attempts, e.attempt(ctx, rec))
	}
	sort.SliceStable(attempts, func(i, j int) bool {
		if !attempts[i].CreatedAt.Equal(attempts[j].CreatedAt) {
			return attempts[i].CreatedAt.Before(attempts[j].CreatedAt)
		}
		return attempts[i].SessionID < attempts[j].SessionID
	})
	prCount, prTruncated := 0, false
	for _, a := range attempts {
		prCount += len(a.PullRequests)
		prTruncated = prTruncated || a.PullRequestsTruncated
	}
	summary := domain.RoadmapIssueSummary{
		Number: issue.Number, Title: issue.Title, IssueState: issue.IssueState, Scope: issue.Scope,
		ParentIssue: issue.ParentIssue, BlockedBy: nonNilInts(issue.BlockedBy),
		ResolverState: issue.ResolverState, ReleaseEligible: issue.ReleaseEligible,
		Reason: issue.Reason, Blockers: nonNilStrings(issue.Blockers),
		Dispatch: domain.RoadmapUndispatched, AttemptCount: len(attempts), PullRequestCount: prCount,
		AttemptsUnavailable: unavailable, AttemptsTruncated: issue.SessionIDsTruncated, PullRequestsTruncated: prTruncated,
	}
	if len(issue.SessionIDs) > 0 {
		summary.Dispatch = domain.RoadmapDispatched
	}
	unreadable := ""
	switch {
	case e.sessionsErr != nil:
		unreadable = "evidence_read_failed"
	case unavailable > 0:
		unreadable = "linked_session_missing"
	}
	summary.Stages = rollup(view, issue, attempts, unreadable)
	return summary, attempts
}

func nonNilInts(v []int) []int {
	if v == nil {
		return []int{}
	}
	return v
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func (e *evidence) attempt(ctx context.Context, rec domain.SessionRecord) domain.RoadmapAttempt {
	a := domain.RoadmapAttempt{
		SessionID: rec.ID, Harness: rec.Harness, CreatedAt: rec.CreatedAt.UTC(),
		IsTerminated: rec.IsTerminated, ActivityState: rec.Activity.State,
		PullRequests: []domain.RoadmapPullRequest{},
	}
	updated := rec.UpdatedAt.UTC()
	prs, prErr := e.store.ListPRsBySession(ctx, rec.ID)
	runs, runErr := e.store.ListReviewRunsBySession(ctx, rec.ID)
	// Keep the rollup candidate under the cap: unfinished PRs first, then
	// merged, then closed, newest first within each.
	sort.SliceStable(prs, func(i, j int) bool {
		if ri, rj := currentRank(prState(prs[i])), currentRank(prState(prs[j])); ri != rj {
			return ri > rj
		}
		return prs[i].ObservedAt.After(prs[j].ObservedAt)
	})
	if len(prs) > domain.RoadmapMaxPRsPerAttempt {
		prs = prs[:domain.RoadmapMaxPRsPerAttempt]
		a.PullRequestsTruncated = true
	}
	for _, pr := range prs {
		a.PullRequests = append(a.PullRequests, e.pullRequest(ctx, rec, pr, runs, runErr))
	}
	// A PR-evidenced stage is as old as the PR observation, not the session row.
	observed := updated
	if len(prs) > 0 {
		var newest time.Time
		for _, pr := range prs {
			newest = latest(newest, pr.ObservedAt)
		}
		observed = newest.UTC()
	}
	a.Implementation = implementation(rec, len(a.PullRequests) > 0, prErr, timePtr(observed))
	return a
}

func implementation(rec domain.SessionRecord, hasPR bool, prErr error, updated *time.Time) domain.RoadmapStageEvidence {
	ev := domain.RoadmapStageEvidence{Stage: domain.RoadmapStageImplementation, EvidenceState: domain.RoadmapEvidenceCurrent, ObservedAt: updated}
	switch {
	case prErr != nil:
		ev.Status, ev.EvidenceState, ev.Reason = domain.RoadmapStatusError, domain.RoadmapEvidenceError, "evidence_read_failed"
	case hasPR:
		ev.Status, ev.Reason = domain.RoadmapStatusPassed, "pull_request_opened"
	case rec.OutputType.HasArtifact():
		ev.Status, ev.Reason = domain.RoadmapStatusPassed, "artifact_delivered"
	case rec.IsTerminated || rec.Activity.State == domain.ActivityExited:
		// An explicit agent exit ends the attempt even if the row is not terminated.
		ev.Status, ev.Reason = domain.RoadmapStatusAttention, "ended_without_pull_request"
	case rec.Activity.State == domain.ActivityWaitingInput:
		ev.Status, ev.Reason = domain.RoadmapStatusAttention, "waiting_for_input"
	case rec.Activity.State == domain.ActivityBlocked:
		ev.Status, ev.Reason = domain.RoadmapStatusAttention, "blocked_on_decision"
	default:
		ev.Status, ev.Reason = domain.RoadmapStatusActive, "session_running"
	}
	return ev
}

func prState(pr domain.PullRequest) string {
	switch {
	case pr.Merged:
		return "merged"
	case pr.Closed:
		return "closed"
	case pr.Draft:
		return "draft"
	}
	return "open"
}

func sameSHA(a, b string) bool { return a != "" && strings.EqualFold(a, b) }

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}
