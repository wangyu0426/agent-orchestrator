package dependencygraph

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

var errResolverBounds = errors.New("projected dependency graph exceeds resolver bounds")

func resolverBoundsError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errResolverBounds, fmt.Sprintf(format, args...))
}

// validateProjectedResolverBounds accounts for the existing configured roots
// and the root this plan will add. Existing roots are measured from their
// ao-dag manifests with the resolver's own accounting, so Preview never
// approves a graph that the next project scan cannot observe. A configured
// root with a missing or invalid manifest cannot be measured and fails closed.
func (p *Planner) validateProjectedResolverBounds(
	ctx context.Context,
	repo domain.TrackerRepo,
	roots []domain.TrackerDependencyRoot,
	plan domain.TrackerDependencyGraphPlanRequest,
	issueNumbers map[string]int,
	plannedIssueNumbers []int,
) error {
	if len(roots)+1 > domain.MaxTrackerDependencyRoots {
		return resolverBoundsError("project would have %d dependency roots; maximum is %d", len(roots)+1, domain.MaxTrackerDependencyRoots)
	}
	manifests := make(map[int]dagmanifest.Manifest, len(roots))
	order := make([]int, 0, len(roots))
	owners := make(map[int][]int)
	seenRoots := make(map[int]struct{}, len(roots))
	for _, configured := range roots {
		root := configured.Issue
		if root <= 0 {
			return resolverBoundsError("configured dependency root #%d is invalid", root)
		}
		if _, duplicate := seenRoots[root]; duplicate {
			return resolverBoundsError("configured dependency root #%d is duplicated", root)
		}
		seenRoots[root] = struct{}{}
		issue, err := p.tracker.GetDependencyIssue(ctx, repo, root)
		if err != nil {
			return fmt.Errorf("read configured resolver root #%d: %w", root, err)
		}
		if issue.Number != root || issue.IsPullRequest {
			return resolverBoundsError("configured root #%d is not a resolvable issue", root)
		}
		manifest, err := dagmanifest.Extract(issue.Body, root)
		if err != nil {
			return resolverBoundsError("configured root #%d has no valid ao-dag manifest: %v", root, err)
		}
		manifests[root] = manifest
		order = append(order, root)
		for member := range manifest.Nodes {
			owners[member] = append(owners[member], root)
		}
	}
	owned := make(map[int]int, len(owners))
	for member, rootsOwning := range owners {
		owned[member] = rootsOwning[0]
	}
	// The resolver follows a prerequisite that is a member of another root
	// through that root's manifest, so each root's observed graph is the
	// transitive closure of its members across roots, not just its own nodes.
	projectIssues, projectEdges := 0, 0
	for _, root := range order {
		issues, edges := rootClosure(root, manifests, owners)
		if issues > domain.MaxTrackerDependencyIssuesPerRoot {
			return resolverBoundsError("configured root #%d would observe %d issues across its prerequisites; maximum is %d per root", root, issues, domain.MaxTrackerDependencyIssuesPerRoot)
		}
		if edges > domain.MaxTrackerDependencyEdgesPerRoot {
			return resolverBoundsError("configured root #%d would observe %d dependency edges; maximum is %d per root", root, edges, domain.MaxTrackerDependencyEdgesPerRoot)
		}
		projectIssues += issues + 1
		projectEdges += len(manifests[root].Nodes) + edges
		if projectIssues > domain.MaxTrackerDependencyIssuesPerProject {
			return resolverBoundsError("configured roots would observe more than %d issues per project", domain.MaxTrackerDependencyIssuesPerProject)
		}
		if projectEdges > domain.MaxTrackerDependencyEdgesPerProject {
			return resolverBoundsError("configured roots would observe more than %d edges per project", domain.MaxTrackerDependencyEdgesPerProject)
		}
	}
	for _, number := range plannedIssueNumbers {
		if other, overlaps := owned[number]; overlaps {
			return resolverBoundsError("planned issue #%d is already a member of configured root #%d", number, other)
		}
	}
	members := len(plan.Nodes) - 1
	if members > domain.MaxTrackerDependencyIssuesPerRoot {
		return resolverBoundsError("planned root would observe %d issues; maximum is %d per root", members, domain.MaxTrackerDependencyIssuesPerRoot)
	}
	if members > dagmanifest.MaxNodes {
		return resolverBoundsError("planned root would have %d members; maximum is %d", members, dagmanifest.MaxNodes)
	}
	projectIssues += members + 1
	projectEdges += members + planPrerequisiteEdges(plan)
	if projectIssues > domain.MaxTrackerDependencyIssuesPerProject {
		return resolverBoundsError("project would observe %d issues; maximum is %d", projectIssues, domain.MaxTrackerDependencyIssuesPerProject)
	}
	if projectEdges > domain.MaxTrackerDependencyEdgesPerProject {
		return resolverBoundsError("project would observe %d dependency edges; maximum is %d", projectEdges, domain.MaxTrackerDependencyEdgesPerProject)
	}
	_ = issueNumbers
	return nil
}

// rootClosure counts the issues and prerequisite edges the resolver observes
// for one root: its members and everything reachable through prerequisites,
// where a prerequisite owned by exactly one other root contributes that root's
// edges (an issue owned by several roots, or by none, contributes none).
func rootClosure(root int, manifests map[int]dagmanifest.Manifest, owners map[int][]int) (issues, edges int) {
	prerequisites := func(issue int) []int {
		if deps, ok := manifests[root].Nodes[issue]; ok {
			return deps
		}
		if rootsOwning := owners[issue]; len(rootsOwning) == 1 {
			return manifests[rootsOwning[0]].Nodes[issue]
		}
		return nil
	}
	visited := make(map[int]bool, len(manifests[root].Nodes))
	queue := make([]int, 0, len(manifests[root].Nodes))
	for member := range manifests[root].Nodes {
		visited[member] = true
		queue = append(queue, member)
	}
	for len(queue) > 0 {
		issue := queue[0]
		queue = queue[1:]
		for _, dep := range prerequisites(issue) {
			edges++
			if !visited[dep] {
				visited[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	return len(visited), edges
}
