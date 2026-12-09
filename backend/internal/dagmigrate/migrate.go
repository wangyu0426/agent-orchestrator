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
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/dependencyresolver"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Reader is the read-only GitHub surface the audit needs.
type Reader interface {
	ports.GitHubNativeGraphReader
	GetDependencyIssue(ctx context.Context, repo domain.TrackerRepo, number int) (ports.GitHubDependencyIssue, error)
	// ObserveDependencyIssue and DefaultBranch are the production evidence
	// reads (merged PR, merge SHA, expected base), so the audit judges
	// completion exactly as the scheduler does.
	ObserveDependencyIssue(ctx context.Context, repo domain.TrackerRepo, issue int, expectedBase string) (ports.GitHubDependencyObservation, error)
	DefaultBranch(ctx context.Context, repo domain.TrackerRepo) (string, error)
}

// Input is one audit run. Sessions maps an issue number to the AO session IDs
// that currently own it; it is optional and only used for the ownership check.
type Input struct {
	Repo  domain.TrackerRepo
	Roots []int
	// Sessions maps an issue to its live AO session IDs. Those issues are
	// RUNNING for the eligibility comparison, as in the scheduler.
	Sessions map[int][]string
	// ExpectedBase is the branch merge evidence must target; empty uses the
	// repository default branch.
	ExpectedBase string
	// NoPRPolicy is the project's explicit noPRCompletionPolicy (PoR uses
	// "never"). It is required: eligibility cannot be judged without it.
	NoPRPolicy domain.TrackerNoPRCompletionPolicy
	// ReleaseAssignee is the login the scheduler would add; required.
	// ReleaseAssignees overrides it per root.
	ReleaseAssignee  string
	ReleaseAssignees map[int]string
	// ApprovedHashes maps each root to the owner-approved manifest revision
	// configured in AO (trackerIntake.dependencyRoots[].approvedManifestHash).
	// The scheduler runs a root only while its published manifest hashes to this
	// value, so cutover is verified only when every root's is approved.
	ApprovedHashes map[int]string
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
	// ApprovedHash is the owner-approved revision supplied for this root and
	// Approved is true when the published manifest hashes to it. An unapproved
	// root schedules nothing, so it cannot be cutover-verified.
	ApprovedHash string `json:"approvedHash,omitempty"`
	Approved     bool   `json:"approved"`
	// Diff is the semantic difference current -> proposed. When the root has
	// no manifest every member and edge is an addition.
	Diff DiffReport `json:"diff"`
	// Matches is true when the root already declares exactly the native graph.
	Matches bool `json:"matches"`
	// ManifestSource says which manifest the eligibility comparison judged:
	// "published" (the valid manifest already in the root body, i.e. what the
	// scheduler would run) or "proposed" (the manifest derived from the native
	// graph, a pre-publication preview).
	ManifestSource string `json:"manifestSource"`
	// NativeStates and ManifestStates are the production classifier's state for
	// each member under the native graph and under the judged manifest, both
	// evaluated with identical evidence, policy, base and ownership.
	NativeStates   map[int]string `json:"nativeStates,omitempty"`
	ManifestStates map[int]string `json:"manifestStates,omitempty"`
	// NativeReleasable and ManifestReleasable are the members the scheduler
	// would release now: READY, open, with no other owner.
	NativeReleasable   []int `json:"nativeReleasable"`
	ManifestReleasable []int `json:"manifestReleasable"`
	// EligibilityDiffs lists every member whose state or release disposition
	// differs between the two graphs. Any entry blocks verification.
	EligibilityDiffs []string `json:"eligibilityDiffs,omitempty"`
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
	// ExpectedBase and NoPRPolicy are the inputs eligibility was judged under.
	ExpectedBase string `json:"expectedBase,omitempty"`
	NoPRPolicy   string `json:"noPRPolicy,omitempty"`
	// Complete is true only when every read succeeded, including the
	// completion evidence for every member and prerequisite.
	Complete bool `json:"complete"`
	// PreviewReady is a pre-publication result: the report is complete, has no
	// unsupported shapes or conflicts, every proposed manifest validates and the
	// eligibility comparison (using the proposed manifests where nothing is
	// published yet) matches. It does NOT authorize cutover.
	PreviewReady bool `json:"previewReady"`
	// CutoverVerified is true only when, in addition, every root already
	// publishes a valid manifest identical to the native graph and the
	// scheduler's own release eligibility is identical under both graphs.
	CutoverVerified bool `json:"cutoverVerified"`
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
	allValid := len(report.Errors) == 0
	unsupported := false
	proposed := map[int]dagmanifest.Manifest{}
	judged := map[int]dagmanifest.Manifest{}
	for _, root := range roots {
		rr, proposal := auditRoot(root, nativeByRoot[root], bodies[root])
		if len(rr.Native.Unsupported) > 0 {
			unsupported = true
		}
		if rr.ProposedManifest == "" {
			allValid = false
		} else {
			proposed[root] = proposal
			judged[root] = proposal
			rr.ManifestSource = "proposed"
		}
		if rr.CurrentState == "valid" {
			// What the scheduler would actually run, whatever it says.
			if current, err := dagmanifest.Extract(bodies[root], root); err == nil {
				judged[root] = current
				rr.ManifestSource = "published"
			}
		}
		report.Roots = append(report.Roots, rr)
	}
	eligibilityEqual := compareEligibility(ctx, reader, input, &report, proposed, judged)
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
	report.PreviewReady = report.Complete && allValid && !unsupported && len(report.Conflicts) == 0 && eligibilityEqual
	report.CutoverVerified = report.PreviewReady
	for i := range report.Roots {
		rr := &report.Roots[i]
		rr.ApprovedHash = input.ApprovedHashes[rr.Native.Root]
		rr.Approved = rr.CurrentState == "valid" && rr.ApprovedHash != "" && rr.CurrentHash == rr.ApprovedHash
		if rr.CurrentState != "valid" || !rr.Matches || !rr.Approved {
			report.CutoverVerified = false
		}
	}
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

func auditRoot(root int, native NativeRoot, body string) (RootReport, dagmanifest.Manifest) {
	rr := RootReport{Native: native, CurrentState: "none", ManifestSource: "none", NativeReleasable: []int{}, ManifestReleasable: []int{}}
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
	return rr, proposed
}

// compareEligibility judges both graphs with the production classifier and
// release disposition, under identical fresh evidence, expected base, project
// completion policy, release assignee and active-session ownership. It returns
// true only when every member has the same state and disposition under both.
// Any missing input or unreadable evidence is recorded as an error and fails
// closed (false): an unverified comparison is never a pass.
func compareEligibility(ctx context.Context, reader Reader, input Input, report *Report, native, judged map[int]dagmanifest.Manifest) bool {
	roots := dedupeSorted(input.Roots)
	if input.NoPRPolicy != domain.TrackerNoPRCompletionNever && input.NoPRPolicy != domain.TrackerNoPRCompletionClosedCompleted {
		report.Errors = append(report.Errors, "eligibility: project noPRCompletionPolicy must be given explicitly (closed_completed or never)")
		return false
	}
	if strings.TrimSpace(input.ReleaseAssignee) == "" {
		report.Errors = append(report.Errors, "eligibility: the release assignee login is required to judge ownership")
		return false
	}
	report.NoPRPolicy = string(input.NoPRPolicy)
	if len(native) != len(roots) {
		// A root with no valid proposal (unsupported shape): nothing to compare.
		return false
	}
	base := input.ExpectedBase
	if base == "" {
		var err error
		if base, err = reader.DefaultBranch(ctx, input.Repo); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("eligibility: read default branch: %v", err))
			return false
		}
	}
	report.ExpectedBase = base
	// One fresh observation per issue, shared by both graphs.
	need := map[int]bool{}
	for _, manifests := range []map[int]dagmanifest.Manifest{native, judged} {
		for _, manifest := range manifests {
			for member, deps := range manifest.Nodes {
				need[member] = true
				for _, dep := range deps {
					need[dep] = true
				}
			}
		}
	}
	evidence := make(map[int]ports.GitHubDependencyObservation, len(need))
	evidenceOK := true
	for _, issue := range sortedKeys(need) {
		observation, err := reader.ObserveDependencyIssue(ctx, input.Repo, issue, base)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("eligibility: observe #%d: %v", issue, err))
			evidenceOK = false
			continue
		}
		evidence[issue] = observation
	}
	if !evidenceOK {
		return false
	}
	active := map[string]bool{}
	for issue, ids := range input.Sessions {
		if len(ids) > 0 {
			active[dependencyresolver.ActiveKey(input.Repo.Native, issue)] = true
		}
	}
	in := dependencyresolver.EvaluateInput{
		Repo: input.Repo, Evidence: evidence, NoPRPolicy: input.NoPRPolicy, Active: active,
		ReleaseAssignee: input.ReleaseAssignee, ReleaseAssignees: input.ReleaseAssignees,
	}
	in.Roots = native
	nativeResult, err := dependencyresolver.Evaluate(ctx, in)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("eligibility: native graph: %v", err))
		return false
	}
	in.Roots = judged
	manifestResult, err := dependencyresolver.Evaluate(ctx, in)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("eligibility: manifest graph: %v", err))
		return false
	}
	equal := true
	for i := range report.Roots {
		rr := &report.Roots[i]
		members := map[int]bool{}
		for _, member := range native[rr.Native.Root].Members() {
			members[member] = true
		}
		for _, member := range judged[rr.Native.Root].Members() {
			members[member] = true
		}
		rr.NativeStates, rr.ManifestStates = map[int]string{}, map[int]string{}
		for _, member := range sortedKeys(members) {
			n, nok := nativeResult[member]
			m, mok := manifestResult[member]
			if nok {
				rr.NativeStates[member] = string(n.State)
				if n.Disposition == dependencyresolver.DispositionRelease {
					rr.NativeReleasable = append(rr.NativeReleasable, member)
				}
			}
			if mok {
				rr.ManifestStates[member] = string(m.State)
				if m.Disposition == dependencyresolver.DispositionRelease {
					rr.ManifestReleasable = append(rr.ManifestReleasable, member)
				}
			}
			if nok != mok || n.State != m.State || n.Disposition != m.Disposition {
				equal = false
				rr.EligibilityDiffs = append(rr.EligibilityDiffs, fmt.Sprintf("#%d: native=%s/%s (%s) manifest=%s/%s (%s)", member, n.State, n.Disposition, n.Reason, m.State, m.Disposition, m.Reason))
			}
		}
	}
	return equal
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
