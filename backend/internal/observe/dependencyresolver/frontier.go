package dependencyresolver

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Root lifecycle defaults.
const (
	// DefaultRootRetireAfter is how long a root must stay fully DONE (verified
	// by full observation) before it is retired from per-cycle root reads.
	DefaultRootRetireAfter = 15 * time.Minute
	// DefaultRootAuditInterval bounds how long a retired root's structure
	// (its sub-issue list and dependency edges) may go unverified. It is the
	// worst-case detection latency for a change the change feed did not report.
	DefaultRootAuditInterval = 30 * time.Minute
)

// rootLifecycle is the derived, in-memory lifecycle of one configured root.
//
// Frontier membership: a node is on the scheduling frontier when its root is
// not retired and it is not DONE (READY, RUNNING, BLOCKED or ERROR). A BLOCKED
// or ERROR node is never dropped because it is unresolved. A root retires only
// after full observation showed every child DONE with valid completion
// evidence for RootRetireAfter, and every node of its closure is in the
// verified-DONE observation cache.
//
// A retired root keeps its frozen snapshot, so graph publication, cross-root
// overlap checks and dependency classification still see its full history, but
// the cycle skips the root issue read, release-assignee validation and the
// root sub-issue listing. The frozen snapshot is a scheduling hint only:
// releases are always strictly revalidated against fresh reads, and retired
// roots can release nothing because every child is DONE.
//
// A retired root returns to full observation ("reactivates") when:
//   - the audit interval elapsed ("audit_due");
//   - the change feed reported its root issue or any node of its closure
//     ("change_feed"), or overflowed ("change_feed_overflow");
//   - a closure node's cached evidence was rolled out and the live re-read
//     failed or is no longer verified DONE ("refresh_failed",
//     "evidence_invalidated");
//   - its publication fence is set ("publication_fence").
//
// Restart: nothing is persisted. A restarted daemon sees every root active and
// rebuilds the lifecycle from authoritative state, so a cold start costs one
// full observation and is bounded by the same observation budget as before.
type rootLifecycle struct {
	state         domain.TrackerDependencyRootLifecycle
	completeSince time.Time
	verifiedAt    time.Time
	nextAudit     time.Time
	frozen        *rootSnapshot
	reason        string
	reactivatedAt time.Time
}

func (c *projectObservationCache) lifecycleFor(root int) *rootLifecycle {
	if c.lifecycle == nil {
		c.lifecycle = make(map[int]*rootLifecycle)
	}
	lc := c.lifecycle[root]
	if lc == nil {
		lc = &rootLifecycle{state: domain.TrackerDependencyRootActive}
		c.lifecycle[root] = lc
	}
	return lc
}

func (c *projectObservationCache) reactivate(root int, reason string, now time.Time) {
	lc := c.lifecycleFor(root)
	if lc.state == domain.TrackerDependencyRootRetired {
		c.stats.reactivated++
	}
	// Cached sub-issue lists of the root's members may predate a silent
	// append or move; the walk this cycle must list them live. Completion
	// evidence stays cached. If the walk does not finish (budget, provider
	// failure) the lists stay dropped, and the root cannot re-retire until a
	// later cycle completes a full live observation: an unsuccessful audit is
	// never recorded as a completed one (lastVerifiedAt only advances then).
	if lc.frozen != nil {
		for issue := range lc.frozen.children {
			if node, ok := c.nodes[issue]; ok {
				node.children, node.hasChildren = nil, false
			}
		}
	}
	lc.state, lc.frozen, lc.completeSince = domain.TrackerDependencyRootActive, nil, time.Time{}
	lc.reason, lc.reactivatedAt = reason, now
}

// retainRoot returns the frozen snapshot of a retired root when it is still
// valid, re-verifying history nodes the rolling recheck rolled out of the
// cache. It reactivates the root and reports false otherwise.
func (o *Observer) retainRoot(ctx context.Context, cache *projectObservationCache, source graphSource, root int, snapshotID string, active map[string]bool, repo domain.TrackerRepo, now time.Time) (rootSnapshot, bool) {
	lc := cache.lifecycle[root]
	if lc == nil || lc.state != domain.TrackerDependencyRootRetired || lc.frozen == nil {
		return rootSnapshot{}, false
	}
	frozen := *lc.frozen
	reason := ""
	switch {
	case !now.Before(lc.nextAudit):
		reason = "audit_due"
	case cache.overflow:
		reason = "change_feed_overflow"
	case cache.dirty[root]:
		reason = "change_feed"
	default:
		for issue := range frozen.graph {
			if cache.dirty[issue] {
				reason = "change_feed"
				break
			}
		}
	}
	var missing []int
	if reason == "" {
		for _, issue := range sortedGraphIssues(frozen.graph) {
			if _, cached := cache.nodes[issue]; !cached {
				missing = append(missing, issue)
			}
		}
	}
	if reason == "" && len(missing) > 0 {
		graph := make(map[int]ports.GitHubDependencyObservation, len(frozen.graph))
		for issue, observation := range frozen.graph {
			graph[issue] = observation
		}
		for _, issue := range missing {
			observation, err := source.observe(ctx, issue)
			if err != nil {
				reason = "refresh_failed"
				break
			}
			if _, cached := cache.nodes[issue]; !cached {
				reason = "evidence_invalidated"
				break
			}
			graph[issue] = observation
			cache.stats.refreshed++
		}
		frozen.graph = graph
	}
	if reason == "" {
		memo := map[int]Result{}
		for issue := range frozen.children {
			if classify(issue, repo.Native, cache.key.policy, frozen.graph, active, map[int]bool{}, memo).State != StateDone {
				reason = "evidence_invalidated"
				break
			}
		}
	}
	if reason != "" {
		cache.reactivate(root, reason, now)
		o.logger.Info("tracker dependency resolver: root reactivated", "root", root, "reason", reason)
		return rootSnapshot{}, false
	}
	lc.frozen = &frozen
	frozen.snapshot = snapshotID
	cache.stats.retained++
	return frozen, true
}

// updateLifecycle derives the root's lifecycle from this cycle's
// classification of its children and refreshes the retained snapshot.
func (o *Observer) updateLifecycle(cache *projectObservationCache, snapshot rootSnapshot, retained bool, counts map[State]int, now time.Time) {
	lc := cache.lifecycleFor(snapshot.root)
	if retained {
		return
	}
	allDone := len(snapshot.children) > 0 && counts[StateDone] == len(snapshot.children)
	if !allDone {
		if lc.state != domain.TrackerDependencyRootActive {
			cache.reactivate(snapshot.root, "child_not_done", now)
		}
		lc.state, lc.frozen, lc.completeSince = domain.TrackerDependencyRootActive, nil, time.Time{}
		return
	}
	lc.verifiedAt = now
	if lc.completeSince.IsZero() {
		lc.completeSince = now
	}
	lc.state = domain.TrackerDependencyRootQuiescent
	if o.rootRetireAfter < 0 || now.Sub(lc.completeSince) < o.rootRetireAfter {
		return
	}
	for issue := range snapshot.graph {
		if _, cached := cache.nodes[issue]; !cached {
			return // closure not fully verified-DONE history; keep observing
		}
	}
	frozen := snapshot
	lc.state, lc.frozen, lc.nextAudit = domain.TrackerDependencyRootRetired, &frozen, now.Add(o.rootAuditInterval)
	o.logger.Info("tracker dependency resolver: root retired", "root", snapshot.root, "children", len(snapshot.children), "nextAudit", lc.nextAudit)
}

func sortedGraphIssues(graph map[int]ports.GitHubDependencyObservation) []int {
	set := make(map[int]bool, len(graph))
	for issue := range graph {
		set[issue] = true
	}
	return sortedIssueNumbers(set)
}

// frontierRoot summarizes one root for status.
func (c *projectObservationCache) frontierRoot(snapshot rootSnapshot, counts map[State]int) domain.TrackerDependencyRootFrontier {
	lc := c.lifecycleFor(snapshot.root)
	root := domain.TrackerDependencyRootFrontier{
		Root: snapshot.root, Lifecycle: lc.state, Children: len(snapshot.children),
		Ready: counts[StateReady], Running: counts[StateRunning], Blocked: counts[StateBlocked],
		Done: counts[StateDone], Error: counts[StateError],
		LastVerifiedAt: lc.verifiedAt, ReactivationReason: lc.reason,
	}
	if lc.state == domain.TrackerDependencyRootRetired {
		next := lc.nextAudit
		root.NextAuditAt = &next
	}
	if !lc.reactivatedAt.IsZero() {
		at := lc.reactivatedAt
		root.ReactivatedAt = &at
	}
	return root
}

// overlappingIssues returns children claimed by more than one snapshot.
func overlappingIssues(snapshots []rootSnapshot) map[int]bool {
	seen, overlap := make(map[int]bool), make(map[int]bool)
	for _, snapshot := range snapshots {
		for issue := range snapshot.children {
			if seen[issue] {
				overlap[issue] = true
			}
			seen[issue] = true
		}
	}
	return overlap
}
