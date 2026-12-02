package subissuetree

import (
	"context"
	"errors"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const testRepository = "acme/demo"

func TestWalkTreePolicies(t *testing.T) {
	tests := []struct {
		name      string
		children  map[int][]ports.GitHubIssueReference
		policy    Policy
		wantNodes int
		wantEdges int
		wantErr   error
	}{
		{
			name: "ordinary tree",
			children: map[int][]ports.GitHubIssueReference{
				1: {local(2), local(3)},
				2: {local(4)},
			},
			policy:    resolverPolicy(8, 500),
			wantNodes: 4,
			wantEdges: 3,
		},
		{
			name: "root cycle wins over depth",
			children: map[int][]ports.GitHubIssueReference{
				1: {local(2)},
				2: {local(1)},
			},
			policy:  resolverPolicy(1, 500),
			wantErr: ErrRootCycle,
		},
		{
			name: "cycle below root is multiple parents",
			children: map[int][]ports.GitHubIssueReference{
				1: {local(2)},
				2: {local(3)},
				3: {local(2)},
			},
			policy:  resolverPolicy(8, 500),
			wantErr: ErrMultipleParents,
		},
		{
			name: "multiple parents rejected",
			children: map[int][]ports.GitHubIssueReference{
				1: {local(2), local(3)},
				2: {local(4)},
				3: {local(4)},
			},
			policy:  resolverPolicy(8, 500),
			wantErr: ErrMultipleParents,
		},
		{
			name: "foreign repository rejected",
			children: map[int][]ports.GitHubIssueReference{
				1: {{Repository: "other/repo", Number: 2}},
			},
			policy:  resolverPolicy(8, 500),
			wantErr: ErrInvalidReference,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, calls, err := runWalk(test.policy, []int{1}, test.children, nil)
			want, wantCalls, wantErr := legacyTreeWalk(test.policy, []int{1}, test.children, nil)
			assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, test.policy.RejectMultipleParents)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("walk error = %v, want %v", err, test.wantErr)
			}
			if err == nil && (len(got.Nodes) != test.wantNodes || edgeCount(got.Edges) != test.wantEdges) {
				t.Fatalf("graph nodes/edges = %d/%d, want %d/%d", len(got.Nodes), edgeCount(got.Edges), test.wantNodes, test.wantEdges)
			}
		})
	}
}

func TestWalkDepthBoundaryIncludingDepthNine(t *testing.T) {
	for _, depth := range []int{domain.MaxTrackerDependencyDepth, domain.MaxTrackerDependencyDepth + 1} {
		children := chain(depth)
		policy := resolverPolicy(domain.MaxTrackerDependencyDepth, domain.MaxTrackerDependencyIssuesPerRoot)
		got, calls, err := runWalk(policy, []int{1}, children, nil)
		want, wantCalls, wantErr := legacyTreeWalk(policy, []int{1}, children, nil)
		assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, true)
		if depth == domain.MaxTrackerDependencyDepth && err != nil {
			t.Fatalf("depth %d walk error = %v, want success", depth, err)
		}
		if depth == domain.MaxTrackerDependencyDepth+1 && !errors.Is(err, ErrDepthLimit) {
			t.Fatalf("depth %d walk error = %v, want depth limit", depth, err)
		}
	}
}

func TestWalkResolverNodeLimitBoundary(t *testing.T) {
	for _, childCount := range []int{
		domain.MaxTrackerDependencyIssuesPerRoot - 1,
		domain.MaxTrackerDependencyIssuesPerRoot,
	} {
		children := map[int][]ports.GitHubIssueReference{1: make([]ports.GitHubIssueReference, 0, childCount)}
		for issue := 2; issue < childCount+2; issue++ {
			children[1] = append(children[1], local(issue))
		}
		policy := resolverPolicy(domain.MaxTrackerDependencyDepth, domain.MaxTrackerDependencyIssuesPerRoot)
		got, calls, err := runWalk(policy, []int{1}, children, nil)
		want, wantCalls, wantErr := legacyTreeWalk(policy, []int{1}, children, nil)
		assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, true)
		if childCount == domain.MaxTrackerDependencyIssuesPerRoot-1 {
			if err != nil || len(got.Nodes) != domain.MaxTrackerDependencyIssuesPerRoot {
				t.Fatalf("at cap: nodes=%d error=%v", len(got.Nodes), err)
			}
		} else if !errors.Is(err, ErrNodeLimit) {
			t.Fatalf("above cap error = %v, want node limit", err)
		}
	}
}

func TestWalkPlannerPolicyKeepsDistinctCapsAndCycleAuthority(t *testing.T) {
	children := map[int][]ports.GitHubIssueReference{
		1: {local(2), local(3)},
		2: {local(4)},
		3: {local(4)},
		4: {local(1)},
	}
	policy := plannerPolicy(domain.MaxTrackerDependencyPlanNodes, domain.MaxTrackerDependencyPlanEdges)
	got, calls, err := runWalk(policy, []int{1}, children, nil)
	want, wantCalls, wantErr := legacyPlannerWalk(policy, []int{1}, children, nil)
	assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, false)
	if err != nil || len(got.Nodes) != 4 || edgeCount(got.Edges) != 5 {
		t.Fatalf("planner traversal graph = nodes %d, edges %d, error %v; want 4 nodes and 5 edges", len(got.Nodes), edgeCount(got.Edges), err)
	}

	rootPolicy := resolverPolicy(domain.MaxTrackerDependencyDepth, domain.MaxTrackerDependencyIssuesPerRoot)
	if _, _, err := runWalk(rootPolicy, []int{1}, children, nil); !errors.Is(err, ErrMultipleParents) {
		t.Fatalf("resolver traversal error = %v, want multi-parent rejection", err)
	}
}

func TestWalkPlannerNodeAndEdgeLimitBoundaries(t *testing.T) {
	maxNodes := domain.MaxTrackerDependencyPlanNodes
	nodeChain := chain(maxNodes - 1)
	policy := plannerPolicy(maxNodes, domain.MaxTrackerDependencyPlanEdges)
	got, calls, err := runWalk(policy, []int{1}, nodeChain, nil)
	want, wantCalls, wantErr := legacyPlannerWalk(policy, []int{1}, nodeChain, nil)
	assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, false)
	if err != nil || len(got.Nodes) != maxNodes {
		t.Fatalf("at node cap: nodes=%d error=%v", len(got.Nodes), err)
	}
	nodeChain[maxNodes] = []ports.GitHubIssueReference{local(maxNodes + 1)}
	got, calls, err = runWalk(policy, []int{1}, nodeChain, nil)
	want, wantCalls, wantErr = legacyPlannerWalk(policy, []int{1}, nodeChain, nil)
	assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, false)
	if !errors.Is(err, ErrNodeLimit) {
		t.Fatalf("above node cap error = %v, want node limit", err)
	}

	maxEdges := domain.MaxTrackerDependencyPlanEdges
	edgesAtCap := denseGraphWithEdges(34, maxEdges)
	got, calls, err = runWalk(policy, []int{1}, edgesAtCap, nil)
	want, wantCalls, wantErr = legacyPlannerWalk(policy, []int{1}, edgesAtCap, nil)
	assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, false)
	if err != nil || edgeCount(got.Edges) != maxEdges {
		t.Fatalf("at edge cap: edges=%d error=%v", edgeCount(got.Edges), err)
	}
	edgesAboveCap := denseGraphWithEdges(34, maxEdges+1)
	got, calls, err = runWalk(policy, []int{1}, edgesAboveCap, nil)
	want, wantCalls, wantErr = legacyPlannerWalk(policy, []int{1}, edgesAboveCap, nil)
	assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, false)
	if !errors.Is(err, ErrEdgeLimit) {
		t.Fatalf("above edge cap error = %v, want edge limit", err)
	}
}

func TestWalkRepositoryPoliciesAndTrackerFailure(t *testing.T) {
	children := map[int][]ports.GitHubIssueReference{1: {{Repository: " /ACME/DEMO/ ", Number: 2}}}
	resolver := resolverPolicy(8, 500)
	if _, _, err := runWalk(resolver, []int{1}, children, nil); err != nil {
		t.Fatalf("resolver repository policy error = %v, want trimmed identity accepted", err)
	}
	bounds := plannerPolicy(200, 1000)
	if _, _, err := runWalk(bounds, []int{1}, children, nil); !errors.Is(err, ErrInvalidReference) {
		t.Fatalf("planner repository policy error = %v, want strict identity rejection", err)
	}

	readErr := errors.New("tracker unavailable")
	failureGraph := map[int][]ports.GitHubIssueReference{1: {local(2)}}
	failures := map[int]error{2: readErr}
	policy := resolverPolicy(8, 500)
	got, calls, err := runWalk(policy, []int{1}, failureGraph, failures)
	want, wantCalls, wantErr := legacyTreeWalk(policy, []int{1}, failureGraph, failures)
	assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, true)
	if !errors.Is(err, readErr) {
		t.Fatalf("tracker failure = %v, want original error %v", err, readErr)
	}
}

func TestWalkMatchesLegacyImplementationsOnGeneratedGraphs(t *testing.T) {
	random := rand.New(rand.NewSource(139))
	for graphNumber := 0; graphNumber < 100; graphNumber++ {
		children := make(map[int][]ports.GitHubIssueReference, 8)
		for parent := 1; parent <= 8; parent++ {
			count := random.Intn(6)
			for index := 0; index < count; index++ {
				repository := testRepository
				if random.Intn(9) == 0 {
					repository = "other/repo"
				}
				children[parent] = append(children[parent], ports.GitHubIssueReference{Repository: repository, Number: random.Intn(8) + 1})
			}
			if len(children[parent]) > 0 && random.Intn(8) == 0 {
				children[parent] = append(children[parent], children[parent][0])
			}
		}

		for _, policy := range []Policy{
			resolverPolicy(3, 6),
			plannerPolicy(6, 10),
		} {
			got, calls, err := runWalk(policy, []int{1}, children, nil)
			var want Graph
			var wantErr error
			var wantCalls []int
			if policy.RejectMultipleParents {
				want, wantCalls, wantErr = legacyTreeWalk(policy, []int{1}, children, nil)
			} else {
				want, wantCalls, wantErr = legacyPlannerWalk(policy, []int{1}, children, nil)
			}
			assertEquivalent(t, got, err, calls, want, wantErr, wantCalls, policy.RejectMultipleParents)
		}
	}
}

func TestEquivalentResolverAndBoundsPoliciesMatchOnGeneratedGraphs(t *testing.T) {
	random := rand.New(rand.NewSource(138139))
	for graphNumber := 0; graphNumber < 100; graphNumber++ {
		children := make(map[int][]ports.GitHubIssueReference, 8)
		for parent := 1; parent <= 8; parent++ {
			for edge := random.Intn(5); edge > 0; edge-- {
				repository := testRepository
				if random.Intn(8) == 0 {
					repository = "other/repo"
				}
				children[parent] = append(children[parent], ports.GitHubIssueReference{Repository: repository, Number: random.Intn(8) + 1})
			}
		}

		resolverGraph, resolverCalls, resolverErr := runWalk(resolverPolicy(8, domain.MaxTrackerDependencyIssuesPerRoot), []int{1}, children, nil)
		boundsGraph, boundsCalls, boundsErr := runWalk(boundsPolicy(), []int{1}, children, nil)
		assertEquivalent(t, resolverGraph, resolverErr, resolverCalls, boundsGraph, boundsErr, boundsCalls, true)
	}
}

func resolverPolicy(maxDepth, maxNodes int) Policy {
	return Policy{
		Repository:            testRepository,
		MatchesRepository:     sameRepository,
		MaxNodes:              maxNodes,
		MaxDepth:              maxDepth,
		RejectRootAsChild:     true,
		RejectMultipleParents: true,
	}
}

func plannerPolicy(maxNodes, maxEdges int) Policy {
	return Policy{
		Repository:                        testRepository,
		MatchesRepository:                 strings.EqualFold,
		MaxNodes:                          maxNodes,
		MaxEdges:                          maxEdges,
		SortChildren:                      true,
		ValidateReferencesBeforeTraversal: true,
	}
}

func boundsPolicy() Policy {
	return Policy{
		Repository:            testRepository,
		MatchesRepository:     strings.EqualFold,
		MaxNodes:              domain.MaxTrackerDependencyIssuesPerRoot,
		MaxDepth:              domain.MaxTrackerDependencyDepth,
		RejectRootAsChild:     true,
		RejectMultipleParents: true,
	}
}

func sameRepository(candidate, expected string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(candidate), "/"), strings.Trim(strings.TrimSpace(expected), "/"))
}

func local(issue int) ports.GitHubIssueReference {
	return ports.GitHubIssueReference{Repository: testRepository, Number: issue}
}

func chain(depth int) map[int][]ports.GitHubIssueReference {
	children := make(map[int][]ports.GitHubIssueReference, depth)
	for issue := 1; issue <= depth; issue++ {
		children[issue] = []ports.GitHubIssueReference{local(issue + 1)}
	}
	return children
}

func denseGraphWithEdges(nodes, edges int) map[int][]ports.GitHubIssueReference {
	children := make(map[int][]ports.GitHubIssueReference, nodes)
	added := 0
	for parent := 1; parent <= nodes && added < edges; parent++ {
		for child := 1; child <= nodes && added < edges; child++ {
			if child == parent {
				continue
			}
			children[parent] = append(children[parent], local(child))
			added++
		}
	}
	return children
}

func runWalk(policy Policy, starts []int, children map[int][]ports.GitHubIssueReference, failures map[int]error) (Graph, []int, error) {
	var calls []int
	walker := New(policy)
	err := walker.Walk(context.Background(), starts, func(_ context.Context, parent int) ([]ports.GitHubIssueReference, error) {
		calls = append(calls, parent)
		if err := failures[parent]; err != nil {
			return nil, err
		}
		return append([]ports.GitHubIssueReference(nil), children[parent]...), nil
	})
	return walker.Graph(), calls, err
}

func legacyTreeWalk(policy Policy, starts []int, children map[int][]ports.GitHubIssueReference, failures map[int]error) (Graph, []int, error) {
	graph := Graph{
		Nodes:         make(map[int]struct{}),
		Edges:         make(map[int][]int),
		ParentByChild: make(map[int]int),
	}
	type legacyVisit struct{ issue, depth int }
	queue := make([]legacyVisit, 0, len(starts))
	roots := make(map[int]struct{}, len(starts))
	for _, start := range starts {
		graph.Nodes[start] = struct{}{}
		graph.Edges[start] = nil
		roots[start] = struct{}{}
		queue = append(queue, legacyVisit{issue: start})
	}
	var calls []int
	for index := 0; index < len(queue); index++ {
		parent := queue[index]
		calls = append(calls, parent.issue)
		if err := failures[parent.issue]; err != nil {
			return graph, calls, err
		}
		for _, reference := range children[parent.issue] {
			if reference.Number <= 0 || !matches(policy, reference.Repository) {
				return graph, calls, ErrInvalidReference
			}
			if _, root := roots[reference.Number]; root && policy.RejectRootAsChild {
				return graph, calls, ErrRootCycle
			}
			depth := parent.depth + 1
			if policy.MaxDepth > 0 && depth > policy.MaxDepth {
				return graph, calls, ErrDepthLimit
			}
			if prior, exists := graph.ParentByChild[reference.Number]; exists && prior != parent.issue && policy.RejectMultipleParents {
				return graph, calls, ErrMultipleParents
			}
			if _, seen := graph.Nodes[reference.Number]; seen {
				continue
			}
			graph.Nodes[reference.Number] = struct{}{}
			graph.Edges[reference.Number] = nil
			graph.Edges[parent.issue] = append(graph.Edges[parent.issue], reference.Number)
			graph.ParentByChild[reference.Number] = parent.issue
			if policy.MaxNodes > 0 && len(graph.Nodes) > policy.MaxNodes {
				return graph, calls, ErrNodeLimit
			}
			queue = append(queue, legacyVisit{issue: reference.Number, depth: depth})
		}
	}
	sortGraph(&graph)
	return graph, calls, nil
}

func legacyPlannerWalk(policy Policy, starts []int, children map[int][]ports.GitHubIssueReference, failures map[int]error) (Graph, []int, error) {
	graph := Graph{
		Nodes:         make(map[int]struct{}),
		Edges:         make(map[int][]int),
		ParentByChild: make(map[int]int),
	}
	seenEdges := make(map[[2]int]struct{})
	queue := make([]int, 0, len(starts))
	var calls []int
	addVertex := func(issue int, descend bool) error {
		if issue <= 0 {
			return ErrInvalidReference
		}
		if _, exists := graph.Nodes[issue]; exists {
			return nil
		}
		if policy.MaxNodes > 0 && len(graph.Nodes) >= policy.MaxNodes {
			return ErrNodeLimit
		}
		graph.Nodes[issue] = struct{}{}
		graph.Edges[issue] = nil
		if descend {
			queue = append(queue, issue)
		}
		return nil
	}
	addEdge := func(parent, child int) error {
		if err := addVertex(parent, false); err != nil {
			return err
		}
		if err := addVertex(child, true); err != nil {
			return err
		}
		edge := [2]int{parent, child}
		if _, exists := seenEdges[edge]; exists {
			return nil
		}
		if policy.MaxEdges > 0 && len(seenEdges) >= policy.MaxEdges {
			return ErrEdgeLimit
		}
		seenEdges[edge] = struct{}{}
		graph.Edges[parent] = append(graph.Edges[parent], child)
		return nil
	}
	for _, start := range starts {
		if err := addVertex(start, true); err != nil {
			return graph, calls, err
		}
	}
	for index := 0; index < len(queue); index++ {
		parent := queue[index]
		calls = append(calls, parent)
		if err := failures[parent]; err != nil {
			return graph, calls, err
		}
		references := append([]ports.GitHubIssueReference(nil), children[parent]...)
		childNumbers := make([]int, 0, len(references))
		for _, reference := range references {
			if reference.Number <= 0 || !matches(policy, reference.Repository) {
				return graph, calls, ErrInvalidReference
			}
			childNumbers = append(childNumbers, reference.Number)
		}
		sort.Ints(childNumbers)
		for index, child := range childNumbers {
			if index > 0 && child == childNumbers[index-1] {
				continue
			}
			if err := addEdge(parent, child); err != nil {
				return graph, calls, err
			}
		}
	}
	sortGraph(&graph)
	return graph, calls, nil
}

func matches(policy Policy, repository string) bool {
	if policy.MatchesRepository != nil {
		return policy.MatchesRepository(repository, policy.Repository)
	}
	return strings.EqualFold(repository, policy.Repository)
}

func assertEquivalent(t *testing.T, got Graph, gotErr error, gotCalls []int, want Graph, wantErr error, wantCalls []int, compareParents bool) {
	t.Helper()
	if !errors.Is(gotErr, errorKind(wantErr)) || !errors.Is(wantErr, errorKind(gotErr)) {
		t.Fatalf("error = %v, want %v", gotErr, wantErr)
	}
	if !reflect.DeepEqual(gotCalls, wantCalls) {
		t.Fatalf("tracker reads = %v, want %v", gotCalls, wantCalls)
	}
	if gotErr != nil {
		return
	}
	if !reflect.DeepEqual(got.Nodes, want.Nodes) || !reflect.DeepEqual(got.Edges, want.Edges) {
		t.Fatalf("graph = nodes %v edges %v, want nodes %v edges %v", got.Nodes, got.Edges, want.Nodes, want.Edges)
	}
	if compareParents && !reflect.DeepEqual(got.ParentByChild, want.ParentByChild) {
		t.Fatalf("parent map = %v, want %v", got.ParentByChild, want.ParentByChild)
	}
}

func errorKind(err error) error {
	for _, kind := range []error{ErrInvalidReference, ErrRootCycle, ErrDepthLimit, ErrMultipleParents, ErrNodeLimit, ErrEdgeLimit} {
		if errors.Is(err, kind) {
			return kind
		}
	}
	return err
}

func edgeCount(edges map[int][]int) int {
	count := 0
	for _, children := range edges {
		count += len(children)
	}
	return count
}

func sortGraph(graph *Graph) {
	for parent := range graph.Edges {
		sort.Ints(graph.Edges[parent])
	}
}
