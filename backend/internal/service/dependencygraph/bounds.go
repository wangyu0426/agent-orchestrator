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
	projectIssues, projectEdges := 0, 0
	owned := make(map[int]int)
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
		for member := range manifest.Nodes {
			owned[member] = root
		}
		projectIssues += len(manifest.Nodes) + len(manifest.External) + 1
		projectEdges += len(manifest.Nodes) + manifest.EdgeCount()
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
