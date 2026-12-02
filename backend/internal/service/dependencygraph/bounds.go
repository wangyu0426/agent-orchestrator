package dependencygraph

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/subissuetree"
)

var errResolverBounds = errors.New("projected dependency graph exceeds resolver bounds")

type resolverRootUsage struct {
	projectIssues int
	projectEdges  int
}

func resolverBoundsError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errResolverBounds, fmt.Sprintf(format, args...))
}

// validateProjectedResolverBounds accounts for the existing configured roots
// and the root this plan will add. Existing roots are read with the same depth,
// issue, and edge ceilings used by the resolver, so Preview never approves a
// graph that the next project scan cannot observe.
func (p *Planner) validateProjectedResolverBounds(
	ctx context.Context,
	repo domain.TrackerRepo,
	roots []domain.TrackerDependencyRoot,
	expectedBase string,
	plan domain.TrackerDependencyGraphPlanRequest,
	issueNumbers map[string]int,
	blockers map[int][]int,
	plannedIssueNumbers []int,
) error {
	if len(roots)+1 > domain.MaxTrackerDependencyRoots {
		return resolverBoundsError("project would have %d dependency roots; maximum is %d", len(roots)+1, domain.MaxTrackerDependencyRoots)
	}
	existing, err := p.configuredResolverUsage(ctx, repo, roots, expectedBase)
	if err != nil {
		return err
	}
	for _, number := range plannedIssueNumbers {
		if _, overlaps := existing.issues[number]; overlaps {
			return resolverBoundsError("planned issue #%d is already observed under another configured root", number)
		}
	}
	projectIssues := existing.projectIssues
	projectEdges := existing.projectEdges
	planned, err := projectedPlanResolverUsage(plan, issueNumbers, blockers)
	if err != nil {
		return err
	}
	projectIssues += planned.projectIssues
	projectEdges += planned.projectEdges
	if projectIssues > domain.MaxTrackerDependencyIssuesPerProject {
		return resolverBoundsError("project would observe %d issues; maximum is %d", projectIssues, domain.MaxTrackerDependencyIssuesPerProject)
	}
	if projectEdges > domain.MaxTrackerDependencyEdgesPerProject {
		return resolverBoundsError("project would observe %d dependency edges; maximum is %d", projectEdges, domain.MaxTrackerDependencyEdgesPerProject)
	}
	return nil
}

type configuredResolverUsage struct {
	resolverRootUsage
	issues map[int]struct{}
}

func (p *Planner) configuredResolverUsage(
	ctx context.Context,
	repo domain.TrackerRepo,
	roots []domain.TrackerDependencyRoot,
	expectedBase string,
) (configuredResolverUsage, error) {
	usage := configuredResolverUsage{issues: make(map[int]struct{})}
	if len(roots) > domain.MaxTrackerDependencyRoots {
		return usage, resolverBoundsError("project has %d configured roots; maximum is %d", len(roots), domain.MaxTrackerDependencyRoots)
	}
	seenRoots := make(map[int]struct{}, len(roots))
	for _, configuredRoot := range roots {
		root := configuredRoot.Issue
		if root <= 0 {
			return usage, resolverBoundsError("configured dependency root #%d is invalid", root)
		}
		if _, duplicate := seenRoots[root]; duplicate {
			return usage, resolverBoundsError("configured dependency root #%d is duplicated", root)
		}
		seenRoots[root] = struct{}{}
		rootUsage, observed, err := p.configuredResolverRoot(ctx, repo, root, expectedBase)
		if err != nil {
			return usage, err
		}
		usage.projectIssues += rootUsage.projectIssues
		usage.projectEdges += rootUsage.projectEdges
		if usage.projectIssues > domain.MaxTrackerDependencyIssuesPerProject {
			return usage, resolverBoundsError("configured roots would observe more than %d issues per project", domain.MaxTrackerDependencyIssuesPerProject)
		}
		if usage.projectEdges > domain.MaxTrackerDependencyEdgesPerProject {
			return usage, resolverBoundsError("configured roots would observe more than %d edges per project", domain.MaxTrackerDependencyEdgesPerProject)
		}
		for issue := range observed {
			usage.issues[issue] = struct{}{}
		}
	}
	return usage, nil
}

func (p *Planner) configuredResolverRoot(
	ctx context.Context,
	repo domain.TrackerRepo,
	root int,
	expectedBase string,
) (resolverRootUsage, map[int]struct{}, error) {
	rootUsage := resolverRootUsage{}
	observedIssues := map[int]struct{}{root: {}}
	rootIssue, err := p.tracker.GetDependencyIssue(ctx, repo, root)
	if err != nil {
		return rootUsage, nil, fmt.Errorf("read configured resolver root #%d: %w", root, err)
	}
	if rootIssue.Number != root || rootIssue.IsPullRequest {
		return rootUsage, nil, resolverBoundsError("configured root #%d is not a resolvable issue", root)
	}
	walker := subissuetree.New(subissuetree.Policy{
		Repository:            repo.Native,
		MatchesRepository:     strings.EqualFold,
		MaxNodes:              domain.MaxTrackerDependencyIssuesPerRoot,
		MaxDepth:              domain.MaxTrackerDependencyDepth,
		RejectRootAsChild:     true,
		RejectMultipleParents: true,
	})
	if err := walker.Walk(ctx, []int{root}, func(ctx context.Context, parent int) ([]ports.GitHubIssueReference, error) {
		refs, err := p.tracker.ListSubIssues(ctx, repo, parent)
		if err != nil {
			return nil, fmt.Errorf("list configured root #%d sub-issues under #%d: %w", root, parent, err)
		}
		return refs, nil
	}); err != nil {
		var violation *subissuetree.Violation
		if !errors.As(err, &violation) {
			return rootUsage, nil, err
		}
		switch {
		case errors.Is(violation, subissuetree.ErrInvalidReference), errors.Is(violation, subissuetree.ErrRootCycle):
			return rootUsage, nil, resolverBoundsError("configured root #%d has an invalid child reference %q#%d", root, violation.Repository, violation.Child)
		case errors.Is(violation, subissuetree.ErrDepthLimit):
			return rootUsage, nil, resolverBoundsError("configured root #%d exceeds maximum tree depth %d", root, domain.MaxTrackerDependencyDepth)
		case errors.Is(violation, subissuetree.ErrMultipleParents):
			return rootUsage, nil, resolverBoundsError("issue #%d appears under multiple parents in configured root #%d", violation.Child, root)
		case errors.Is(violation, subissuetree.ErrNodeLimit):
			return rootUsage, nil, resolverBoundsError("configured root #%d exceeds maximum of %d tree issues", root, domain.MaxTrackerDependencyIssuesPerRoot)
		default:
			return rootUsage, nil, err
		}
	}
	tree := walker.Graph()
	children := make(map[int]struct{}, len(tree.Nodes)-1)
	for issue := range tree.Nodes {
		if issue != root {
			children[issue] = struct{}{}
		}
	}
	for issue := range children {
		observedIssues[issue] = struct{}{}
	}

	blockerQueue := make([]int, 0, len(children))
	queued := make(map[int]struct{}, len(children))
	for issue := range children {
		blockerQueue = append(blockerQueue, issue)
		queued[issue] = struct{}{}
	}
	sort.Ints(blockerQueue)
	observedBlockers := make(map[[2]int]struct{})
	graph := make(map[int]struct{})
	blockerEdgeCount := 0
	for index := 0; index < len(blockerQueue); index++ {
		issue := blockerQueue[index]
		if _, exists := graph[issue]; exists {
			continue
		}
		if len(graph) >= domain.MaxTrackerDependencyIssuesPerRoot {
			return rootUsage, nil, resolverBoundsError("configured root #%d exceeds maximum of %d blocker-closure issues", root, domain.MaxTrackerDependencyIssuesPerRoot)
		}
		observation, err := p.tracker.ObserveDependencyIssue(ctx, repo, issue, expectedBase)
		if err != nil {
			return rootUsage, nil, fmt.Errorf("observe configured root #%d issue #%d prerequisites: %w", root, issue, err)
		}
		if observation.Issue.Number != issue || observation.Issue.IsPullRequest {
			return rootUsage, nil, resolverBoundsError("configured root #%d returned an invalid blocker-closure issue #%d", root, issue)
		}
		graph[issue] = struct{}{}
		refs := make([]int, 0, len(observation.BlockedBy))
		for _, ref := range observation.BlockedBy {
			if ref.Number <= 0 || !strings.EqualFold(ref.Repository, repo.Native) {
				return rootUsage, nil, resolverBoundsError("configured root #%d has an invalid prerequisite reference %q#%d", root, ref.Repository, ref.Number)
			}
			edge := [2]int{issue, ref.Number}
			if _, exists := observedBlockers[edge]; exists {
				continue
			}
			observedBlockers[edge] = struct{}{}
			refs = append(refs, ref.Number)
			blockerEdgeCount++
			if blockerEdgeCount > domain.MaxTrackerDependencyEdgesPerRoot {
				return rootUsage, nil, resolverBoundsError("configured root #%d exceeds maximum of %d blocker edges", root, domain.MaxTrackerDependencyEdgesPerRoot)
			}
			if _, exists := queued[ref.Number]; !exists {
				queued[ref.Number] = struct{}{}
				blockerQueue = append(blockerQueue, ref.Number)
			}
		}
		for _, blocker := range refs {
			observedIssues[blocker] = struct{}{}
		}
	}
	rootUsage.projectIssues = len(graph) + 1
	rootUsage.projectEdges = len(children) + blockerEdgeCount
	return rootUsage, observedIssues, nil
}

func projectedPlanResolverUsage(
	plan domain.TrackerDependencyGraphPlanRequest,
	issueNumbers map[string]int,
	currentBlockers map[int][]int,
) (resolverRootUsage, error) {
	usage := resolverRootUsage{}
	nodeIDs := make(map[string]string, len(plan.Nodes))
	for _, node := range plan.Nodes {
		number := issueNumbers[node.Key]
		if number > 0 {
			nodeIDs[node.Key] = "issue:" + strconv.Itoa(number)
		} else {
			nodeIDs[node.Key] = "plan:" + node.Key
		}
	}
	rootID := nodeIDs[plan.RootKey]
	if rootID == "" {
		return usage, resolverBoundsError("plan root is not available for resolver projection")
	}
	children := make(map[string][]string, len(plan.Nodes))
	blockers := make(map[string]map[string]struct{}, len(plan.Nodes)+len(currentBlockers))
	for key, existing := range currentBlockers {
		issueID := "issue:" + strconv.Itoa(key)
		for _, blocker := range existing {
			addResolverEdge(blockers, issueID, "issue:"+strconv.Itoa(blocker))
		}
	}
	treeEdgeCount := 0
	for _, node := range plan.Nodes {
		if node.ParentKey != "" {
			parentID := nodeIDs[node.ParentKey]
			childID := nodeIDs[node.Key]
			children[parentID] = append(children[parentID], childID)
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			addResolverEdge(blockers, nodeIDs[node.Key], nodeIDs[prerequisite])
		}
	}

	treeNodes := map[string]int{rootID: 0}
	queue := []string{rootID}
	for index := 0; index < len(queue); index++ {
		parentID := queue[index]
		for _, childID := range children[parentID] {
			depth := treeNodes[parentID] + 1
			if depth > domain.MaxTrackerDependencyDepth {
				return usage, resolverBoundsError("planned parent tree exceeds maximum depth %d", domain.MaxTrackerDependencyDepth)
			}
			if _, exists := treeNodes[childID]; exists {
				continue
			}
			treeNodes[childID] = depth
			queue = append(queue, childID)
			treeEdgeCount++
			if len(treeNodes) > domain.MaxTrackerDependencyIssuesPerRoot {
				return usage, resolverBoundsError("planned root tree exceeds maximum of %d issues", domain.MaxTrackerDependencyIssuesPerRoot)
			}
		}
	}
	for _, node := range plan.Nodes {
		if node.ParentKey != "" {
			if _, inTree := treeNodes[nodeIDs[node.Key]]; !inTree {
				return usage, resolverBoundsError("planned parent edge for node %q is outside the configured root's tree", node.Key)
			}
		}
	}

	graphNodes := make(map[string]struct{})
	blockerEdges := make(map[string]struct{})
	blockerQueue := make([]string, 0, len(treeNodes)-1)
	for issueID := range treeNodes {
		if issueID != rootID {
			blockerQueue = append(blockerQueue, issueID)
		}
	}
	sort.Strings(blockerQueue)
	queued := make(map[string]struct{}, len(blockerQueue))
	for _, issueID := range blockerQueue {
		queued[issueID] = struct{}{}
	}
	for index := 0; index < len(blockerQueue); index++ {
		issueID := blockerQueue[index]
		if _, exists := graphNodes[issueID]; exists {
			continue
		}
		graphNodes[issueID] = struct{}{}
		if len(graphNodes) > domain.MaxTrackerDependencyIssuesPerRoot {
			return usage, resolverBoundsError("planned prerequisite closure exceeds maximum of %d issues", domain.MaxTrackerDependencyIssuesPerRoot)
		}
		for blockerID := range blockers[issueID] {
			edgeID := issueID + "->" + blockerID
			blockerEdges[edgeID] = struct{}{}
			if len(blockerEdges) > domain.MaxTrackerDependencyEdgesPerRoot {
				return usage, resolverBoundsError("planned prerequisite closure exceeds maximum of %d edges", domain.MaxTrackerDependencyEdgesPerRoot)
			}
			if _, exists := queued[blockerID]; !exists {
				queued[blockerID] = struct{}{}
				blockerQueue = append(blockerQueue, blockerID)
			}
		}
	}
	for key, id := range nodeIDs {
		if key == plan.RootKey {
			continue
		}
		if _, observed := graphNodes[id]; !observed {
			return usage, resolverBoundsError("planned node %q is outside the root tree and prerequisite closure", key)
		}
	}
	usage.projectIssues = len(graphNodes) + 1
	usage.projectEdges = treeEdgeCount + len(blockerEdges)
	return usage, nil
}

func addResolverEdge(edges map[string]map[string]struct{}, from, to string) {
	if edges[from] == nil {
		edges[from] = make(map[string]struct{})
	}
	edges[from][to] = struct{}{}
}
