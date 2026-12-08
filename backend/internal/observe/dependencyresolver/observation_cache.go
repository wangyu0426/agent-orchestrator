package dependencyresolver

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// feedSkew widens each change-feed window to tolerate clock skew between AO
// and GitHub. Re-reporting a change is harmless: issue evictions compare the
// reported update time with the cached copy's.
const feedSkew = 2 * time.Minute

// projectObservationCache holds verified terminal (DONE) observations for one
// project so completed history is not re-read from GitHub every cycle.
//
// Scope: only the observation phase reads this cache. Strict release
// revalidation and tracker-intake admission never consult it, so a cached
// observation can nominate a READY candidate but can never authorize an
// assignment or a session.
//
// Eligibility: an issue is cached only after a complete live observation shows
// it closed as completed with conflict-free completion evidence: a merged
// linked pull request into the expected base with a valid merge commit, or a
// no-PR completion that the project's policy permits.
//
// Invalidation (every path re-reads from GitHub; none trusts updated_at as a
// guarantee):
//   - Rolling recheck: each cycle evicts the RollingRechecks least recently
//     verified entries, so every entry, including its sub-issue list, is fully
//     re-observed at least every ceil(entries/RollingRechecks) cycles.
//   - Change-feed hint: issues GitHub reports as updated after the cached copy,
//     issues a changed pull request claims to close, and issues whose evidence
//     names a changed pull request are evicted early. A missing hint never
//     extends an entry's life beyond the rolling bound.
//   - Strict release reads write through: a fresh terminal observation
//     replaces the cached copy; a fresh non-terminal one evicts it.
//   - Structure: a sub-issue walk that fails a tree policy while using cached
//     child lists is retried once with live lists.
//   - Scope: a repository, expected-base, or no-PR-policy change flushes the
//     project; entries absent from a complete observation are pruned.
type projectObservationCache struct {
	key       observationCacheKey
	nodes     map[int]*cachedObservation
	feedSince time.Time
	stats     cacheCycleStats
	// dirty holds issues the change feed touched this cycle and overflow
	// reports a flushed feed window; both reactivate retired roots (frontier.go).
	dirty     map[int]bool
	overflow  bool
	lifecycle map[int]*rootLifecycle
}

type observationCacheKey struct {
	repository   string
	expectedBase string
	policy       domain.TrackerNoPRCompletionPolicy
}

type cachedObservation struct {
	observation ports.GitHubDependencyObservation
	children    []ports.GitHubIssueReference
	hasChildren bool
	verifiedAt  time.Time
}

// cacheCycleStats describes one cycle's cache use for scheduler status.
type cacheCycleStats struct {
	entries         int
	hits            int
	misses          int
	rollingEvicted  int
	feedEvicted     int
	releaseEvicted  int
	feedStatus      string
	structureRetry  bool
	flushedByChange bool
	// Root lifecycle (frontier.go): retired roots served without root reads,
	// roots reactivated, and history nodes re-verified live this cycle.
	retained    int
	reactivated int
	refreshed   int
}

const (
	feedStatusOK          = "ok"
	feedStatusUnavailable = "unavailable"
	feedStatusFailed      = "failed"
	feedStatusOverflow    = "overflow"
	feedStatusSkipped     = "skipped"
)

func (o *Observer) observationCache(project string, key observationCacheKey) *projectObservationCache {
	cache := o.caches[project]
	if cache == nil || cache.key != key {
		flushed := cache != nil
		cache = &projectObservationCache{key: key, nodes: make(map[int]*cachedObservation)}
		cache.stats.flushedByChange = flushed
		o.caches[project] = cache
	}
	return cache
}

// terminalObservation reports whether a live observation is verified DONE
// evidence that may be cached for observation.
func terminalObservation(observation ports.GitHubDependencyObservation, policy domain.TrackerNoPRCompletionPolicy) bool {
	completion := observation.Completion
	if observation.Issue.IsPullRequest || !completion.Completed || completion.Running || completion.Error != "" {
		return false
	}
	if !strings.EqualFold(observation.Issue.State, "closed") {
		return false
	}
	if observation.Issue.StateReason != "" && !strings.EqualFold(observation.Issue.StateReason, "completed") {
		return false
	}
	if completion.PRNumber > 0 {
		return validCommitSHA(completion.MergeCommitSHA)
	}
	return policy != domain.TrackerNoPRCompletionNever
}

// beginCycle applies the change-feed hint and the rolling recheck before the
// observation phase reads anything. It returns an error only when the caller
// must abort observation (rate limit or expired budget).
func (c *projectObservationCache) beginCycle(ctx context.Context, dependencies ports.GitHubDependencyTracker, repo domain.TrackerRepo, rolling int, now time.Time) error {
	flushed := c.stats.flushedByChange
	c.stats = cacheCycleStats{flushedByChange: flushed, feedStatus: feedStatusSkipped}
	c.dirty, c.overflow = make(map[int]bool), false
	if len(c.nodes) > 0 && !c.feedSince.IsZero() {
		feed, ok := dependencies.(ports.GitHubIssueChangeFeed)
		if !ok {
			c.stats.feedStatus = feedStatusUnavailable
		} else {
			changes, err := feed.ListIssueChangesSince(ctx, repo, c.feedSince.Add(-feedSkew))
			switch {
			case err == nil:
				c.applyChanges(changes)
				c.feedSince = now
				c.stats.feedStatus = feedStatusOK
			case errors.Is(err, ports.ErrIssueChangeFeedOverflow):
				c.stats.feedEvicted += len(c.nodes)
				c.overflow = true
				c.nodes = make(map[int]*cachedObservation)
				c.feedSince = now
				c.stats.feedStatus = feedStatusOverflow
			case errors.Is(err, ports.ErrIssueChangeFeedUnsupported):
				c.stats.feedStatus = feedStatusUnavailable
			default:
				if _, limited := rateLimitResume(err, now); limited || ctx.Err() != nil {
					return err
				}
				// A failed hint leaves the window open for the next feed;
				// entries stay bounded by the rolling recheck.
				c.stats.feedStatus = feedStatusFailed
			}
		}
	}
	if c.feedSince.IsZero() {
		c.feedSince = now
	}
	c.stats.rollingEvicted = c.evictOldest(rolling)
	return nil
}

func (c *projectObservationCache) applyChanges(changes []ports.GitHubIssueChange) {
	for _, change := range changes {
		if !change.IsPullRequest {
			c.dirty[change.Number] = true
		}
		if change.IsPullRequest {
			for _, issue := range change.ClosesIssues {
				c.evictFeed(issue)
			}
			for issue, node := range c.nodes {
				if node.observation.Completion.PRNumber == change.Number {
					c.evictFeed(issue)
				}
			}
			continue
		}
		if node, ok := c.nodes[change.Number]; ok && change.UpdatedAt.After(node.observation.Issue.UpdatedAt) {
			c.evictFeed(change.Number)
		}
		// The changed issue may have moved between parents; re-list any
		// cached parent that currently claims it.
		for _, node := range c.nodes {
			if node.hasChildren && containsReference(node.children, change.Number) {
				c.dirty[change.Number] = true
				node.children, node.hasChildren = nil, false
			}
		}
	}
}

func (c *projectObservationCache) evictFeed(issue int) {
	c.dirty[issue] = true
	if _, ok := c.nodes[issue]; ok {
		delete(c.nodes, issue)
		c.stats.feedEvicted++
	}
}

func (c *projectObservationCache) evictOldest(limit int) int {
	if limit <= 0 || len(c.nodes) == 0 {
		return 0
	}
	issues := make([]int, 0, len(c.nodes))
	for issue := range c.nodes {
		issues = append(issues, issue)
	}
	sort.Slice(issues, func(i, j int) bool {
		left, right := c.nodes[issues[i]].verifiedAt, c.nodes[issues[j]].verifiedAt
		if !left.Equal(right) {
			return left.Before(right)
		}
		return issues[i] < issues[j]
	})
	if limit > len(issues) {
		limit = len(issues)
	}
	for _, issue := range issues[:limit] {
		delete(c.nodes, issue)
	}
	return limit
}

func (c *projectObservationCache) observation(issue int) (ports.GitHubDependencyObservation, bool) {
	node, ok := c.nodes[issue]
	if !ok {
		c.stats.misses++
		return ports.GitHubDependencyObservation{}, false
	}
	c.stats.hits++
	return node.observation, true
}

func (c *projectObservationCache) children(parent int) ([]ports.GitHubIssueReference, bool) {
	node, ok := c.nodes[parent]
	if !ok || !node.hasChildren {
		return nil, false
	}
	return append([]ports.GitHubIssueReference(nil), node.children...), true
}

func (c *projectObservationCache) setChildren(parent int, children []ports.GitHubIssueReference) {
	if node, ok := c.nodes[parent]; ok {
		node.children = append([]ports.GitHubIssueReference(nil), children...)
		node.hasChildren = true
	}
}

func (c *projectObservationCache) dropChildren() {
	for _, node := range c.nodes {
		node.children, node.hasChildren = nil, false
	}
}

// put caches a complete live observation when it is verified terminal and
// evicts any cached copy otherwise.
func (c *projectObservationCache) put(issue int, observation ports.GitHubDependencyObservation, children []ports.GitHubIssueReference, hasChildren bool, now time.Time) {
	if !terminalObservation(observation, c.key.policy) {
		delete(c.nodes, issue)
		return
	}
	c.nodes[issue] = &cachedObservation{
		observation: observation,
		children:    append([]ports.GitHubIssueReference(nil), children...),
		hasChildren: hasChildren,
		verifiedAt:  now,
	}
}

// refreshFromRelease writes strict release reads through to the cache. The
// rolling verification time is kept so child lists are still re-listed on
// schedule.
func (c *projectObservationCache) refreshFromRelease(fresh map[int]ports.GitHubDependencyObservation) {
	for issue, observation := range fresh {
		node, cached := c.nodes[issue]
		switch {
		case !terminalObservation(observation, c.key.policy):
			if cached {
				delete(c.nodes, issue)
				c.stats.releaseEvicted++
			}
		case cached:
			node.observation = observation
		}
	}
}

// prune drops entries no longer present in a complete observation so the
// cache stays bounded by the project's observed graph.
func (c *projectObservationCache) prune(observed map[int]bool) {
	for issue := range c.nodes {
		if !observed[issue] {
			delete(c.nodes, issue)
		}
	}
	c.stats.entries = len(c.nodes)
}

func containsReference(refs []ports.GitHubIssueReference, issue int) bool {
	for _, ref := range refs {
		if ref.Number == issue {
			return true
		}
	}
	return false
}
