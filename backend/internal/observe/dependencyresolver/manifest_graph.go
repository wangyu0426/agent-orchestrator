package dependencyresolver

import (
	"context"
	"fmt"
	"sort"
	"strings"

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
	// unapproved holds the parsed manifest of a root whose revision is not the
	// owner-approved one. It is also in invalid, so every fail-closed path
	// applies; this only lets status show the revision awaiting approval.
	unapproved map[int]rootManifest
	// approved is each root's owner-approved revision hash ("" when none).
	approved map[int]string
	// nonMember is an admission candidate shown to belong to no invalid root
	// (0 when none). It exempts that issue alone from unverifiedExternal.
	nonMember int
}

func newManifestSet() manifestSet {
	return manifestSet{valid: make(map[int]rootManifest), invalid: make(map[int]string), unapproved: make(map[int]rootManifest), approved: make(map[int]string)}
}

// add parses a root issue body into the set and authorizes it. Valid YAML is
// not authority: the manifest is accepted only if its hash is exactly the
// owner-approved revision, so anyone able to edit the root body cannot add a
// member, drop a prerequisite or otherwise expand dispatch without an owner
// approval. An unapproved revision claims nothing, like an invalid one.
func (s manifestSet) add(root int, body, approvedHash string) {
	s.approved[root] = approvedHash
	manifest, err := dagmanifest.Extract(body, root)
	if err != nil {
		s.invalid[root] = err.Error()
		return
	}
	rm := rootManifest{root: root, manifest: manifest, hash: manifest.Hash()}
	if approvedHash == "" || rm.hash != approvedHash {
		s.unapproved[root] = rm
		s.invalid[root] = unapprovedReason(rm.hash, approvedHash)
		return
	}
	s.valid[root] = rm
}

// unapprovedReason explains why a syntactically valid manifest is not run.
func unapprovedReason(hash, approved string) string {
	if approved == "" {
		return fmt.Sprintf("manifest revision %s is not approved: no approved revision is configured for this root; the owner must approve it before it schedules anything", hash)
	}
	return fmt.Sprintf("manifest revision %s is not the owner-approved revision %s; the root issue was edited without approval and schedules nothing until the owner approves it", hash, approved)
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
		if reason := s.unverifiedExternal(issue); reason != "" {
			// No trusted manifest owns this issue, and some configured root is
			// unapproved, malformed or missing: that root might own it, and its
			// untrusted body cannot say with which prerequisites. Treating it as an
			// edge-less external would let a dependent root's approved graph release
			// work whose real prerequisites were hidden by an unauthorized edit, so
			// it is an evidence conflict (ERROR) until the owner's graph is trusted.
			observation.BlockedBy = nil
			observation.Completion.Error = reason
			return observation, nil
		}
		observation.BlockedBy = s.prerequisites(root, issue, repository)
		return observation, nil
	}
}

// unverifiedExternalReason is recorded on an issue no trusted manifest owns
// while a configured root cannot be trusted.
const unverifiedExternalReason = "prerequisite ownership cannot be verified"

// unverifiedExternal returns a non-empty reason when issue is not owned by any
// valid (approved) root and at least one configured root is invalid or
// unapproved, so it cannot be treated as an unrestricted evidence-only
// external. A configured root issue itself is never a member and keeps its
// evidence-only treatment. With every root valid this is always empty, so
// declared externals keep working and independent healthy roots are unaffected.
func (s manifestSet) unverifiedExternal(issue int) string {
	if len(s.invalid) == 0 || issue == s.nonMember || len(s.owners(issue)) > 0 {
		return ""
	}
	if _, root := s.valid[issue]; root {
		return ""
	}
	if _, root := s.invalid[issue]; root {
		return ""
	}
	invalid := s.invalidRootNumbers()
	return fmt.Sprintf("%s: %s", unverifiedExternalReason, manifestFailure(invalid[0], s.invalid[invalid[0]]))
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

const maxInlineInvalidRoots = 5

// formatInvalidRoots lists the blocking root numbers and reasons for scan error
// messages so lastScanError identifies the exact root(s) withholding a snapshot.
func formatInvalidRoots(roots []int, reasons map[int]string) string {
	limit := len(roots)
	if limit > maxInlineInvalidRoots {
		limit = maxInlineInvalidRoots
	}
	parts := make([]string, 0, limit+1)
	for _, root := range roots[:limit] {
		parts = append(parts, fmt.Sprintf("root #%d (%s)", root, reasons[root]))
	}
	if len(roots) > limit {
		parts = append(parts, fmt.Sprintf("and %d more", len(roots)-limit))
	}
	return strings.Join(parts, ", ")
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
		entry := domain.TrackerDependencySchedulerManifest{Root: root.Issue, ApprovedHash: root.ApprovedManifestHash}
		if rm, ok := s.valid[root.Issue]; ok {
			entry.Hash, entry.Nodes, entry.Edges = rm.hash, len(rm.manifest.Nodes), rm.manifest.EdgeCount()
		} else if rm, ok := s.unapproved[root.Issue]; ok {
			entry.Hash, entry.Nodes, entry.Edges = rm.hash, len(rm.manifest.Nodes), rm.manifest.EdgeCount()
			entry.Error = limitedText(s.invalid[root.Issue], maxGraphTextBytes)
		} else {
			entry.Error = limitedText(s.invalid[root.Issue], maxGraphTextBytes)
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Root < out[j].Root })
	return out
}
