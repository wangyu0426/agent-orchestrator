package dependencyresolver

import (
	"context"
	"fmt"
	"sort"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// The scheduling graph is the ao-dag manifest embedded in each configured root
// issue body. Nothing here, or anywhere in the scheduler, reads GitHub's
// native sub-issue or blocked-by relationships.

// rootManifest is one root's validated manifest and its semantic revision.
type rootManifest struct {
	root     int
	manifest dagmanifest.Manifest
	hash     string
}

// manifestSet is every configured root's manifest for one observation. Roots
// whose manifest is missing or invalid are recorded in invalid and claim no
// issue: an unreadable root cannot expand dispatch authority.
type manifestSet struct {
	valid   map[int]rootManifest
	invalid map[int]string
}

func newManifestSet() manifestSet {
	return manifestSet{valid: make(map[int]rootManifest), invalid: make(map[int]string)}
}

// add parses a root issue body into the set.
func (s manifestSet) add(root int, body string) {
	manifest, err := dagmanifest.Extract(body, root)
	if err != nil {
		s.invalid[root] = err.Error()
		return
	}
	s.valid[root] = rootManifest{root: root, manifest: manifest, hash: manifest.Hash()}
}

// owners returns the sorted valid roots that list issue as a member.
func (s manifestSet) owners(issue int) []int {
	var out []int
	for root, rm := range s.valid {
		if _, ok := rm.manifest.Nodes[issue]; ok {
			out = append(out, root)
		}
	}
	sort.Ints(out)
	return out
}

// sharedOwnershipReason is the evidence conflict recorded on an issue that more
// than one valid root lists as a member. Its prerequisites are ambiguous, so it
// and every dependent are ERROR rather than being judged by one manifest.
const sharedOwnershipReason = "issue belongs to more than one configured root"

// prerequisites returns the prerequisite references of issue as seen from
// root: its own manifest for members, otherwise the manifest of the single
// other root that owns it. An issue no valid root owns is evidence-only and
// has no known prerequisites. Callers must first reject an issue owned by more
// than one valid root (see attach); this never chooses between manifests.
func (s manifestSet) prerequisites(root, issue int, repository string) []ports.GitHubIssueReference {
	deps, ok := s.valid[root].manifest.Nodes[issue]
	if !ok {
		if owners := s.owners(issue); len(owners) == 1 {
			deps = s.valid[owners[0]].manifest.Nodes[issue]
		}
	}
	refs := make([]ports.GitHubIssueReference, 0, len(deps))
	for _, dep := range deps {
		refs = append(refs, ports.GitHubIssueReference{Repository: repository, Number: dep})
	}
	return refs
}

// attach wraps a tracker observation so its BlockedBy comes from the manifest.
// An issue owned by more than one valid root carries an evidence conflict, which
// classifies it ERROR and propagates to every dependent in every root.
func (s manifestSet) attach(root int, repository string, observe observeFunc) observeFunc {
	return func(ctx context.Context, issue int) (ports.GitHubDependencyObservation, error) {
		observation, err := observe(ctx, issue)
		if err != nil {
			return observation, err
		}
		if len(s.owners(issue)) > 1 {
			observation.BlockedBy = nil
			observation.Completion.Error = sharedOwnershipReason
			return observation, nil
		}
		observation.BlockedBy = s.prerequisites(root, issue, repository)
		return observation, nil
	}
}

// membershipOf builds the flat parent map used by the graph read model.
func membershipOf(root int, manifest dagmanifest.Manifest) (children map[int]bool, parentByChild map[int]int) {
	children = make(map[int]bool, len(manifest.Nodes))
	parentByChild = make(map[int]int, len(manifest.Nodes))
	for issue := range manifest.Nodes {
		children[issue] = true
		parentByChild[issue] = root
	}
	return children, parentByChild
}

// manifestFailure formats a root-scoped manifest failure for logs and status.
func manifestFailure(root int, reason string) string {
	return fmt.Sprintf("root #%d manifest: %s", root, reason)
}

// invalidRootNumbers returns invalid roots in ascending order.
func (s manifestSet) invalidRootNumbers() []int {
	out := make([]int, 0, len(s.invalid))
	for root := range s.invalid {
		out = append(out, root)
	}
	sort.Ints(out)
	return out
}

// summaries reports each configured root's manifest state in root order.
func (s manifestSet) summaries(roots []domain.TrackerDependencyRoot) []domain.TrackerDependencySchedulerManifest {
	out := make([]domain.TrackerDependencySchedulerManifest, 0, len(roots))
	for _, root := range roots {
		entry := domain.TrackerDependencySchedulerManifest{Root: root.Issue}
		if rm, ok := s.valid[root.Issue]; ok {
			entry.Hash, entry.Nodes, entry.Edges = rm.hash, len(rm.manifest.Nodes), rm.manifest.EdgeCount()
		} else {
			entry.Error = limitedText(s.invalid[root.Issue], maxGraphTextBytes)
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Root < out[j].Root })
	return out
}
