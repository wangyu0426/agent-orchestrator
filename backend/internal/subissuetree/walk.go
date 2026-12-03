// Package subissuetree contains the bounded breadth-first traversal shared by
// dependency resolver and planner callers.
package subissuetree

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var (
	// ErrInvalidReference identifies a nonpositive issue or a foreign repository.
	ErrInvalidReference = errors.New("invalid sub-issue reference")
	// ErrRootCycle identifies a child reference back to a traversal start.
	ErrRootCycle = errors.New("sub-issue tree contains its root")
	// ErrDepthLimit identifies a child deeper than the caller's configured limit.
	ErrDepthLimit = errors.New("sub-issue tree exceeds its depth limit")
	// ErrMultipleParents identifies a child discovered under distinct parents.
	ErrMultipleParents = errors.New("sub-issue appears under multiple parents")
	// ErrNodeLimit identifies a traversal that exceeds its node cap.
	ErrNodeLimit = errors.New("sub-issue graph exceeds its node limit")
	// ErrEdgeLimit identifies a traversal that exceeds its edge cap.
	ErrEdgeLimit = errors.New("sub-issue graph exceeds its edge limit")
)

// Policy keeps caller-specific repository identity and graph limits explicit.
// A zero limit is unbounded. ValidateReferencesBeforeTraversal preserves
// callers that reject an entire provider response before following any child.
type Policy struct {
	Repository                        string
	MatchesRepository                 func(candidate, expected string) bool
	MaxNodes                          int
	MaxEdges                          int
	MaxDepth                          int
	RejectRootAsChild                 bool
	RejectMultipleParents             bool
	SortChildren                      bool
	ValidateReferencesBeforeTraversal bool
}

// Violation describes a policy failure so callers can retain their own error
// messages and API error mapping.
type Violation struct {
	Kind        error
	Parent      int
	Child       int
	PriorParent int
	Depth       int
	Limit       int
	Repository  string
}

func (v *Violation) Error() string {
	if v == nil || v.Kind == nil {
		return "sub-issue traversal failed"
	}
	return v.Kind.Error()
}

// Is matches the violation's category sentinel.
func (v *Violation) Is(target error) bool { return v != nil && errors.Is(v.Kind, target) }

// Graph is a snapshot of the vertices and directed parent-to-child edges
// observed by a Walker. Edge slices are sorted by child number.
type Graph struct {
	Nodes         map[int]struct{}
	Edges         map[int][]int
	ParentByChild map[int]int
}

// ChildrenFunc loads native sub-issues for one parent. Tracker errors pass
// through unchanged for the caller to wrap or map.
type ChildrenFunc func(context.Context, int) ([]ports.GitHubIssueReference, error)

type visit struct {
	issue int
	depth int
}

// Walker builds one bounded sub-issue graph under a caller policy.
type Walker struct {
	policy        Policy
	roots         map[int]struct{}
	nodes         map[int]struct{}
	edges         map[int][]int
	seenEdges     map[[2]int]struct{}
	parentByChild map[int]int
	queue         []visit
}

// New creates an empty traversal builder with the supplied caller policy.
func New(policy Policy) *Walker {
	return &Walker{
		policy:        policy,
		roots:         make(map[int]struct{}),
		nodes:         make(map[int]struct{}),
		edges:         make(map[int][]int),
		seenEdges:     make(map[[2]int]struct{}),
		parentByChild: make(map[int]int),
	}
}

// ValidateReference applies this walker's common issue identity policy.
func (w *Walker) ValidateReference(reference ports.GitHubIssueReference) error {
	if reference.Number <= 0 || !w.matchesRepository(reference.Repository) {
		return &Violation{Kind: ErrInvalidReference, Repository: reference.Repository, Child: reference.Number}
	}
	return nil
}

// Walk performs a breadth-first walk from starts. Child read order follows the
// list callback unless SortChildren is enabled. When sorting is enabled, each
// provider response is validated in its original order before traversal.
func (w *Walker) Walk(ctx context.Context, starts []int, list ChildrenFunc) error {
	for _, issue := range starts {
		if issue <= 0 {
			return &Violation{Kind: ErrInvalidReference, Child: issue}
		}
		if _, exists := w.nodes[issue]; exists {
			continue
		}
		if err := w.addNode(issue); err != nil {
			return err
		}
		w.roots[issue] = struct{}{}
		w.queue = append(w.queue, visit{issue: issue})
	}

	for index := 0; index < len(w.queue); index++ {
		parent := w.queue[index]
		references, err := list(ctx, parent.issue)
		if err != nil {
			return err
		}
		if w.policy.ValidateReferencesBeforeTraversal {
			for _, reference := range references {
				if err := w.ValidateReference(reference); err != nil {
					return err
				}
			}
		}
		if w.policy.SortChildren {
			references = append([]ports.GitHubIssueReference(nil), references...)
			sort.SliceStable(references, func(i, j int) bool {
				left, right := strings.ToLower(references[i].Repository), strings.ToLower(references[j].Repository)
				if left != right {
					return left < right
				}
				if references[i].Number != references[j].Number {
					return references[i].Number < references[j].Number
				}
				return references[i].Repository < references[j].Repository
			})
		}
		for _, reference := range references {
			if err := w.ValidateReference(reference); err != nil {
				return err
			}
			if _, isRoot := w.roots[reference.Number]; isRoot && w.policy.RejectRootAsChild {
				return &Violation{Kind: ErrRootCycle, Parent: parent.issue, Child: reference.Number, Repository: reference.Repository}
			}
			depth := parent.depth + 1
			if w.policy.MaxDepth > 0 && depth > w.policy.MaxDepth {
				return &Violation{Kind: ErrDepthLimit, Parent: parent.issue, Child: reference.Number, Depth: depth, Limit: w.policy.MaxDepth}
			}
			if err := w.addEdge(parent.issue, reference.Number, depth, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// AddObservedEdge adds a relationship discovered by another tracker read,
// such as a planned issue's native parent. It shares node and edge limit
// accounting with Walk but does not enqueue the child for descendant scans.
func (w *Walker) AddObservedEdge(parent, child int) error {
	if parent <= 0 || child <= 0 {
		return &Violation{Kind: ErrInvalidReference, Parent: parent, Child: child}
	}
	return w.addEdge(parent, child, -1, false)
}

func (w *Walker) addEdge(parent, child, depth int, descend bool) error {
	if w.policy.RejectMultipleParents {
		if priorParent, exists := w.parentByChild[child]; exists && priorParent != parent {
			return &Violation{Kind: ErrMultipleParents, Parent: parent, Child: child, PriorParent: priorParent}
		}
	}
	_, childExisted := w.nodes[child]
	if err := w.addNode(parent); err != nil {
		return err
	}
	if err := w.addNode(child); err != nil {
		return err
	}
	if _, exists := w.parentByChild[child]; !exists {
		w.parentByChild[child] = parent
	}
	edge := [2]int{parent, child}
	if _, exists := w.seenEdges[edge]; exists {
		return nil
	}
	if w.policy.MaxEdges > 0 && len(w.seenEdges) >= w.policy.MaxEdges {
		return &Violation{Kind: ErrEdgeLimit, Parent: parent, Child: child, Limit: w.policy.MaxEdges}
	}
	w.seenEdges[edge] = struct{}{}
	w.edges[parent] = append(w.edges[parent], child)
	if depth >= 0 && !childExisted {
		if descend {
			w.queue = append(w.queue, visit{issue: child, depth: depth})
		}
	}
	return nil
}

func (w *Walker) addNode(issue int) error {
	if _, exists := w.nodes[issue]; exists {
		return nil
	}
	if w.policy.MaxNodes > 0 && len(w.nodes) >= w.policy.MaxNodes {
		return &Violation{Kind: ErrNodeLimit, Child: issue, Limit: w.policy.MaxNodes}
	}
	w.nodes[issue] = struct{}{}
	if _, exists := w.edges[issue]; !exists {
		w.edges[issue] = nil
	}
	return nil
}

func (w *Walker) matchesRepository(candidate string) bool {
	if w.policy.MatchesRepository != nil {
		return w.policy.MatchesRepository(candidate, w.policy.Repository)
	}
	return strings.EqualFold(candidate, w.policy.Repository)
}

// Graph returns an independent snapshot with stable edge ordering.
func (w *Walker) Graph() Graph {
	graph := Graph{
		Nodes:         make(map[int]struct{}, len(w.nodes)),
		Edges:         make(map[int][]int, len(w.edges)),
		ParentByChild: make(map[int]int, len(w.parentByChild)),
	}
	for issue := range w.nodes {
		graph.Nodes[issue] = struct{}{}
	}
	for parent, children := range w.edges {
		graph.Edges[parent] = append([]int(nil), children...)
		sort.Ints(graph.Edges[parent])
	}
	for child, parent := range w.parentByChild {
		graph.ParentByChild[child] = parent
	}
	return graph
}
