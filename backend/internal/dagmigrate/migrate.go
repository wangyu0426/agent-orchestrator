// Package dagmigrate is the one-time, read-only migration audit from GitHub's
// native sub-issue and blocked-by relationships to the ao-dag root manifest.
//
// It is the only code that may read the native relationships. It never writes
// to GitHub, never edits a root and never deletes a native relationship: it
// exports what GitHub currently says, derives the manifest that would
// reproduce that graph, and diffs it against what each root body already
// declares. Anything it cannot read completely makes the report incomplete,
// and an incomplete or unsupported report must not be used to cut over.
package dagmigrate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Reader is the read-only GitHub surface the audit needs.
type Reader interface {
	ports.GitHubNativeGraphReader
	GetDependencyIssue(ctx context.Context, repo domain.TrackerRepo, number int) (ports.GitHubDependencyIssue, error)
}

// Input is one audit run. Sessions maps an issue number to the AO session IDs
// that currently own it; it is optional and only used for the ownership check.
type Input struct {
	Repo     domain.TrackerRepo
	Roots    []int
	Sessions map[int][]string
}

// NativeRoot is what GitHub's native graph currently says about one root.
type NativeRoot struct {
	Root int `json:"root"`
	// Members are the root's direct native sub-issues.
	Members []int `json:"members"`
	// Edges maps a member to its native blocked-by prerequisites (members and
	// outsiders alike). Edge order is sorted.
	Edges map[int][]int `json:"edges"`
	// Externals are prerequisites that are not members of this root.
	Externals []int `json:"externals"`
	// Unsupported lists native shapes the manifest cannot represent. Each one
	// blocks cutover until a human resolves it.
	Unsupported []string `json:"unsupported,omitempty"`
}

// RootReport is the audit of one root.
type RootReport struct {
	Native NativeRoot `json:"native"`
	// Proposed is the manifest block that reproduces the native graph.
	ProposedManifest string `json:"proposedManifest,omitempty"`
	ProposedHash     string `json:"proposedHash,omitempty"`
	// ProposedBody is the full root body after embedding the manifest (human
	// prose preserved). It is a preview only and is never written.
	ProposedBody string `json:"proposedBody,omitempty"`
	// Current describes the manifest already in the root body.
	CurrentState string `json:"currentState"` // "none", "valid" or "invalid"
	CurrentError string `json:"currentError,omitempty"`
	CurrentHash  string `json:"currentHash,omitempty"`
	// CurrentMembers are the members the current valid manifest lists.
	CurrentMembers []int `json:"currentMembers,omitempty"`
	// Diff is the semantic difference current -> proposed. When the root has
	// no manifest every member and edge is an addition.
	Diff DiffReport `json:"diff"`
	// Matches is true when the root already declares exactly the native graph.
	Matches bool `json:"matches"`
	// NativeStructurallyReleasable and ManifestStructurallyReleasable list the
	// open members whose prerequisites are all complete, transitively, under
	// the native graph and under the current manifest. This is a structural
	// comparison only, NOT runtime release eligibility: "complete" here means an
	// issue closed as completed whose own prerequisites are complete, whereas the
	// resolver also requires the project's no-PR completion policy, verified
	// merge evidence into the expected base and a valid assignee/ownership
	// state. Use it to spot graph differences, not to predict releases.
	NativeStructurallyReleasable   []int `json:"nativeStructurallyReleasable"`
	ManifestStructurallyReleasable []int `json:"manifestStructurallyReleasable"`
}

// DiffReport is a JSON-friendly dagmanifest.Diff.
type DiffReport struct {
	AddedNodes      []int    `json:"addedNodes"`
	RemovedNodes    []int    `json:"removedNodes"`
	AddedEdges      [][2]int `json:"addedEdges"`
	RemovedEdges    [][2]int `json:"removedEdges"`
	AddedExternal   []int    `json:"addedExternal"`
	RemovedExternal []int    `json:"removedExternal"`
}

// Report is the whole audit.
type Report struct {
	Repository string       `json:"repository"`
	Roots      []RootReport `json:"roots"`
	// Conflicts lists issues natively owned by more than one root, and
	// sessions whose issue changes ownership.
	Conflicts []string `json:"conflicts,omitempty"`
	// Errors are reads that failed; any error makes the report incomplete.
	Errors []string `json:"errors,omitempty"`
	// Complete is true only when every read succeeded.
	Complete bool `json:"complete"`
	// Ready is true when the report is complete, has no unsupported shapes or
	// conflicts, and every proposed manifest validates.
	Ready bool `json:"ready"`
}

// Run exports and audits the roots. It returns a Report even when incomplete
// so the operator can see what failed; callers must check Complete and Ready.
func Run(ctx context.Context, reader Reader, input Input) Report {
	report := Report{Repository: input.Repo.Native}
	roots := dedupeSorted(input.Roots)
	if len(roots) == 0 {
		report.Errors = append(report.Errors, "no roots configured to audit")
		return report
	}
	owners := map[int][]int{}
	nativeByRoot := map[int]NativeRoot{}
	bodies := map[int]string{}
	for _, root := range roots {
		native, err := exportRoot(ctx, reader, input.Repo, root)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("root #%d: %v", root, err))
		}
		nativeByRoot[root] = native
		for _, member := range native.Members {
			owners[member] = append(owners[member], root)
		}
		issue, err := reader.GetDependencyIssue(ctx, input.Repo, root)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("root #%d body: %v", root, err))
			continue
		}
		bodies[root] = issue.Body
	}
	// The old resolver followed blockers transitively; a manifest treats an
	// external prerequisite as completion evidence only. An external that no
	// audited root owns and that has native blockers of its own would silently
	// lose them at cutover, so the shape is unsupported (and an unreadable one
	// leaves the audit incomplete).
	externalBlockers := map[int][]ports.GitHubIssueReference{}
	for _, root := range roots {
		native := nativeByRoot[root]
		for _, external := range native.Externals {
			if len(owners[external]) > 0 {
				continue // covered by its owning root's manifest edges
			}
			blockers, seen := externalBlockers[external]
			if !seen {
				var err error
				blockers, err = reader.ListNativeBlockedBy(ctx, input.Repo, external)
				if err != nil {
					report.Errors = append(report.Errors, fmt.Sprintf("root #%d external #%d: list native blocked-by: %v", root, external, err))
					continue
				}
				externalBlockers[external] = blockers
			}
			if len(blockers) > 0 {
				native.Unsupported = append(native.Unsupported, fmt.Sprintf("external prerequisite #%d has %d native prerequisite(s) of its own that a manifest would ignore (completion evidence only); add #%d to a root as a member or remove the dependency", external, len(blockers), external))
			}
		}
		nativeByRoot[root] = native
	}
	for _, issue := range sortedKeys(owners) {
		if len(owners[issue]) > 1 {
			report.Conflicts = append(report.Conflicts, fmt.Sprintf("#%d is a native member of roots %v; a manifest member must belong to exactly one root", issue, owners[issue]))
		}
	}
	done := map[int]bool{}
	for _, root := range roots {
		if err := collectDone(ctx, reader, input.Repo, nativeByRoot[root], done); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("root #%d states: %v", root, err))
		}
	}
	nativeAll := map[int][]int{}
	manifestAll := map[int][]int{}
	for _, root := range roots {
		for member, deps := range nativeByRoot[root].Edges {
			nativeAll[member] = deps
		}
		if current, err := dagmanifest.Extract(bodies[root], root); err == nil {
			for member, deps := range current.Nodes {
				manifestAll[member] = deps
			}
		}
	}
	allValid := len(report.Errors) == 0
	unsupported := false
	for _, root := range roots {
		rr := auditRoot(root, nativeByRoot[root], bodies[root], done, nativeAll, manifestAll)
		if len(rr.Native.Unsupported) > 0 {
			unsupported = true
		}
		if rr.ProposedManifest == "" {
			allValid = false
		}
		report.Roots = append(report.Roots, rr)
	}
	// A live session must keep the same owner. The post-cutover owners of an
	// issue are the roots whose current manifest lists it, plus, for a root with
	// no manifest yet, the roots whose proposed (native) manifest would. Any
	// difference from the native owners, including a valid manifest that still
	// lists the issue after it moved to a root without a manifest, is reported.
	for _, issue := range sortedSessionIssues(input.Sessions) {
		var after []int
		for _, rr := range report.Roots {
			switch {
			case rr.CurrentState == "valid" && containsInt(rr.CurrentMembers, issue):
				after = append(after, rr.Native.Root)
			case rr.CurrentState == "none" && containsInt(rr.Native.Members, issue):
				after = append(after, rr.Native.Root)
			case rr.CurrentState == "invalid":
				report.Conflicts = append(report.Conflicts, fmt.Sprintf("#%d has sessions %v and root #%d has an invalid manifest, so its owner after cutover cannot be determined", issue, input.Sessions[issue], rr.Native.Root))
			}
		}
		sort.Ints(after)
		before := append([]int(nil), owners[issue]...)
		sort.Ints(before)
		if !reflect.DeepEqual(after, before) {
			report.Conflicts = append(report.Conflicts, fmt.Sprintf("#%d has sessions %v and would change owner on cutover: native roots %v, manifest roots %v", issue, input.Sessions[issue], before, after))
		}
	}
	report.Complete = len(report.Errors) == 0
	report.Ready = report.Complete && allValid && !unsupported && len(report.Conflicts) == 0
	return report
}

func exportRoot(ctx context.Context, reader Reader, repo domain.TrackerRepo, root int) (NativeRoot, error) {
	native := NativeRoot{Root: root, Edges: map[int][]int{}}
	children, err := reader.ListSubIssues(ctx, repo, root)
	if err != nil {
		return native, fmt.Errorf("list native sub-issues: %w", err)
	}
	memberSet := map[int]bool{}
	for _, child := range children {
		if !strings.EqualFold(child.Repository, repo.Native) {
			native.Unsupported = append(native.Unsupported, fmt.Sprintf("sub-issue %s#%d is in another repository; manifests hold bare same-repo numbers only", child.Repository, child.Number))
			continue
		}
		memberSet[child.Number] = true
	}
	native.Members = sortedKeys(memberSet)
	externals := map[int]bool{}
	var firstErr error
	for _, member := range native.Members {
		nested, err := reader.ListSubIssues(ctx, repo, member)
		if err != nil {
			firstErr = fmt.Errorf("list native sub-issues of #%d: %w", member, err)
			continue
		}
		if len(nested) > 0 {
			native.Unsupported = append(native.Unsupported, fmt.Sprintf("#%d has %d nested native sub-issues; manifest membership is flat", member, len(nested)))
		}
		blockers, err := reader.ListNativeBlockedBy(ctx, repo, member)
		if err != nil {
			firstErr = fmt.Errorf("list native blocked-by of #%d: %w", member, err)
			continue
		}
		prerequisites := map[int]bool{}
		for _, blocker := range blockers {
			switch {
			case !strings.EqualFold(blocker.Repository, repo.Native):
				native.Unsupported = append(native.Unsupported, fmt.Sprintf("#%d is blocked by %s#%d in another repository", member, blocker.Repository, blocker.Number))
			case blocker.Number == root:
				native.Unsupported = append(native.Unsupported, fmt.Sprintf("#%d is blocked by its own root #%d; the root cannot be a prerequisite", member, root))
			case blocker.Number == member:
				native.Unsupported = append(native.Unsupported, fmt.Sprintf("#%d is blocked by itself", member))
			default:
				prerequisites[blocker.Number] = true
				if !memberSet[blocker.Number] {
					externals[blocker.Number] = true
				}
			}
		}
		native.Edges[member] = sortedKeys(prerequisites)
	}
	native.Externals = sortedKeys(externals)
	return native, firstErr
}

// collectDone records which issues are completed so release eligibility can be
// compared. State comes from the issue itself, never from the graph.
func collectDone(ctx context.Context, reader Reader, repo domain.TrackerRepo, native NativeRoot, done map[int]bool) error {
	var firstErr error
	issues := map[int]bool{}
	for _, member := range native.Members {
		issues[member] = true
	}
	for _, external := range native.Externals {
		issues[external] = true
	}
	for _, number := range sortedKeys(issues) {
		if _, seen := done[number]; seen {
			continue
		}
		issue, err := reader.GetDependencyIssue(ctx, repo, number)
		if err != nil {
			firstErr = fmt.Errorf("read #%d: %w", number, err)
			continue
		}
		done[number] = strings.EqualFold(issue.State, "closed") && strings.EqualFold(issue.StateReason, "completed")
	}
	return firstErr
}

func auditRoot(root int, native NativeRoot, body string, done map[int]bool, nativeAll, manifestAll map[int][]int) RootReport {
	rr := RootReport{Native: native, CurrentState: "none"}
	proposed := dagmanifest.Manifest{Nodes: map[int][]int{}, External: native.Externals}
	for _, member := range native.Members {
		prerequisites := native.Edges[member]
		if prerequisites == nil {
			prerequisites = []int{}
		}
		proposed.Nodes[member] = prerequisites
	}
	if len(native.Unsupported) == 0 {
		if err := proposed.Validate(root); err != nil {
			rr.Native.Unsupported = append(rr.Native.Unsupported, "native graph does not form a valid manifest: "+err.Error())
		} else {
			rr.ProposedManifest = proposed.Block()
			rr.ProposedHash = proposed.Hash()
		}
	}
	current, err := dagmanifest.Extract(body, root)
	switch {
	case err == nil:
		rr.CurrentState = "valid"
		rr.CurrentHash = current.Hash()
		rr.CurrentMembers = current.Members()
	case errors.Is(err, dagmanifest.ErrNoManifest):
		rr.CurrentState = "none"
	default:
		rr.CurrentState = "invalid"
		rr.CurrentError = err.Error()
	}
	if rr.ProposedManifest != "" {
		if rr.CurrentState == "valid" {
			rr.Diff = toDiffReport(dagmanifest.Compare(current, proposed))
			rr.Matches = dagmanifest.Compare(current, proposed).Empty()
		} else {
			rr.Diff = toDiffReport(dagmanifest.Compare(dagmanifest.Manifest{Nodes: map[int][]int{}}, proposed))
		}
		if rr.CurrentState != "invalid" {
			if embedded, err := dagmanifest.Embed(body, proposed); err == nil && rr.CurrentState == "none" {
				rr.ProposedBody = embedded
			}
		}
	}
	rr.NativeStructurallyReleasable = releasable(native.Members, nativeAll, done)
	if rr.CurrentState == "valid" {
		rr.ManifestStructurallyReleasable = releasable(current.Members(), manifestAll, done)
	} else {
		rr.ManifestStructurallyReleasable = []int{}
	}
	return rr
}

// releasable lists the open members whose prerequisites are all complete. An
// issue is complete only if it is closed as completed and every one of its own
// prerequisites (looked up across all roots) is complete, so a closed issue
// that still has an open blocker is not complete, as at runtime.
func releasable(members []int, edges map[int][]int, closed map[int]bool) []int {
	memo := map[int]bool{}
	var complete func(issue int, visiting map[int]bool) bool
	complete = func(issue int, visiting map[int]bool) bool {
		if value, ok := memo[issue]; ok {
			return value
		}
		if !closed[issue] || visiting[issue] {
			return false
		}
		visiting[issue] = true
		defer delete(visiting, issue)
		for _, prerequisite := range edges[issue] {
			if !complete(prerequisite, visiting) {
				memo[issue] = false
				return false
			}
		}
		memo[issue] = true
		return true
	}
	out := []int{}
	for _, member := range members {
		if closed[member] {
			continue
		}
		ready := true
		for _, prerequisite := range edges[member] {
			if !complete(prerequisite, map[int]bool{member: true}) {
				ready = false
				break
			}
		}
		if ready {
			out = append(out, member)
		}
	}
	sort.Ints(out)
	return out
}

func toDiffReport(diff dagmanifest.Diff) DiffReport {
	return DiffReport{
		AddedNodes: nonNil(diff.AddedNodes), RemovedNodes: nonNil(diff.RemovedNodes),
		AddedEdges: nonNilPairs(diff.AddedEdges), RemovedEdges: nonNilPairs(diff.RemovedEdges),
		AddedExternal: nonNil(diff.AddedExternal), RemovedExternal: nonNil(diff.RemovedExternal),
	}
}

func nonNil(values []int) []int {
	if values == nil {
		return []int{}
	}
	return values
}

func nonNilPairs(values [][2]int) [][2]int {
	if values == nil {
		return [][2]int{}
	}
	return values
}

func dedupeSorted(values []int) []int {
	seen := map[int]bool{}
	for _, value := range values {
		if value > 0 {
			seen[value] = true
		}
	}
	return sortedKeys(seen)
}

func sortedKeys[V any](m map[int]V) []int {
	out := make([]int, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Ints(out)
	return out
}

func sortedSessionIssues(sessions map[int][]string) []int { return sortedKeys(sessions) }

func containsInt(values []int, want int) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
