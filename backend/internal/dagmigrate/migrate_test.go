package dagmigrate

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/dagmanifest"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type fakeReader struct {
	children map[int][]int
	blocked  map[int][]ports.GitHubIssueReference
	issues   map[int]ports.GitHubDependencyIssue
	failList map[int]bool
	calls    int
	// evidence overrides the completion evidence for an issue; otherwise a
	// closed-as-completed issue is complete with no linked PR (the shape
	// "never" must reject) unless merged lists it.
	evidence map[int]ports.GitHubCompletionEvidence
	merged   map[int]bool
	failObs  map[int]bool
}

func (f *fakeReader) ref(n int) ports.GitHubIssueReference {
	return ports.GitHubIssueReference{Repository: "acme/demo", Number: n}
}
func (f *fakeReader) ListSubIssues(_ context.Context, _ domain.TrackerRepo, parent int) ([]ports.GitHubIssueReference, error) {
	f.calls++
	if f.failList[parent] {
		return nil, errors.New("boom")
	}
	var out []ports.GitHubIssueReference
	for _, c := range f.children[parent] {
		out = append(out, f.ref(c))
	}
	return out, nil
}
func (f *fakeReader) ListNativeBlockedBy(_ context.Context, _ domain.TrackerRepo, n int) ([]ports.GitHubIssueReference, error) {
	f.calls++
	return f.blocked[n], nil
}
func (f *fakeReader) GetParentIssue(context.Context, domain.TrackerRepo, int) (*ports.GitHubIssueReference, error) {
	return nil, nil
}
func (f *fakeReader) GetDependencyIssue(_ context.Context, _ domain.TrackerRepo, n int) (ports.GitHubDependencyIssue, error) {
	issue, ok := f.issues[n]
	if !ok {
		return ports.GitHubDependencyIssue{}, errors.New("missing")
	}
	return issue, nil
}

func (f *fakeReader) DefaultBranch(context.Context, domain.TrackerRepo) (string, error) {
	return "main", nil
}

func (f *fakeReader) ObserveDependencyIssue(_ context.Context, _ domain.TrackerRepo, n int, _ string) (ports.GitHubDependencyObservation, error) {
	if f.failObs[n] {
		return ports.GitHubDependencyObservation{}, errors.New("observe failed")
	}
	issue, ok := f.issues[n]
	if !ok {
		return ports.GitHubDependencyObservation{}, errors.New("missing")
	}
	completion := ports.GitHubCompletionEvidence{}
	if ev, ok := f.evidence[n]; ok {
		completion = ev
	} else if issue.State == "closed" && issue.StateReason == "completed" {
		completion = ports.GitHubCompletionEvidence{Completed: true, Reason: "closed as completed"}
		if f.merged[n] {
			completion.PRNumber = 1000 + n
			completion.MergeCommitSHA = strings.Repeat("ab", 20)
		}
	}
	return ports.GitHubDependencyObservation{Issue: issue, Completion: completion}, nil
}

var repo = domain.TrackerRepo{Provider: domain.TrackerProviderGitHub, Native: "acme/demo"}

// fixture394 is a #394-style graph: three lanes under one root plus a
// prerequisite owned by nobody (350) and one owned by another root (213's 214).
func fixture394() *fakeReader {
	f := &fakeReader{
		children: map[int][]int{394: {395, 396, 397, 398, 399, 400}, 213: {214}},
		blocked:  map[int][]ports.GitHubIssueReference{},
		issues:   map[int]ports.GitHubDependencyIssue{},
	}
	for _, n := range []int{213, 214, 350, 394, 395, 396, 397, 398, 399, 400} {
		f.issues[n] = ports.GitHubDependencyIssue{Number: n, State: "open"}
	}
	f.merged = map[int]bool{395: true}
	done := f.issues[395]
	done.State, done.StateReason = "closed", "completed"
	f.issues[395] = done
	f.blocked[396] = []ports.GitHubIssueReference{f.ref(395)}
	f.blocked[398] = []ports.GitHubIssueReference{f.ref(397), f.ref(350)}
	f.blocked[400] = []ports.GitHubIssueReference{f.ref(399), f.ref(214)}
	return f
}

func input(roots ...int) Input {
	return Input{Repo: repo, Roots: roots, NoPRPolicy: domain.TrackerNoPRCompletionClosedCompleted, ReleaseAssignee: "bot"}
}

func publish(f *fakeReader, report Report) {
	for _, rr := range report.Roots {
		root := f.issues[rr.Native.Root]
		root.Body = rr.ProposedBody
		f.issues[rr.Native.Root] = root
	}
}

func rootReport(report Report, root int) RootReport {
	for _, rr := range report.Roots {
		if rr.Native.Root == root {
			return rr
		}
	}
	return RootReport{}
}

func TestExportsNativeGraphAndProposesEquivalentManifest(t *testing.T) {
	f := fixture394()
	report := Run(context.Background(), f, input(394, 213))
	if !report.Complete || !report.PreviewReady {
		t.Fatalf("report = %#v", report)
	}
	if report.CutoverVerified {
		t.Fatal("a pre-publication preview must not be verified for cutover")
	}
	rr := rootReport(report, 394)
	wantMembers := []int{395, 396, 397, 398, 399, 400}
	if !reflect.DeepEqual(rr.Native.Members, wantMembers) || !reflect.DeepEqual(rr.Native.Externals, []int{214, 350}) {
		t.Fatalf("native = %#v", rr.Native)
	}
	m, err := dagmanifest.Extract("prose\n"+rr.ProposedManifest, 394)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.Nodes[398], []int{350, 397}) || !reflect.DeepEqual(m.Nodes[396], []int{395}) || len(m.Nodes[395]) != 0 {
		t.Fatalf("manifest = %#v", m)
	}
	if rr.CurrentState != "none" || rr.ManifestSource != "proposed" || len(rr.Diff.AddedNodes) != 6 || rr.Matches || !strings.Contains(rr.ProposedBody, dagmanifest.BeginMarker) {
		t.Fatalf("diff/preview = %#v", rr)
	}
	// 396 follows #395 (merged PR into main); 397 and 399 have no prerequisites.
	// Identical under both graphs, judged by the production classifier.
	if !reflect.DeepEqual(rr.NativeReleasable, []int{396, 397, 399}) || !reflect.DeepEqual(rr.ManifestReleasable, rr.NativeReleasable) {
		t.Fatalf("releasable native=%v manifest=%v", rr.NativeReleasable, rr.ManifestReleasable)
	}
}

func TestCutoverRequiresTheOwnerApprovedRevision(t *testing.T) {
	f := fixture394()
	publish(f, Run(context.Background(), f, input(394, 213)))
	in := input(394, 213)
	unapproved := Run(context.Background(), f, in)
	if !unapproved.PreviewReady || unapproved.CutoverVerified {
		t.Fatalf("an unapproved published manifest schedules nothing and must not verify cutover: %#v", unapproved)
	}
	in.ApprovedHashes = map[int]string{394: rootReport(unapproved, 394).CurrentHash, 213: rootReport(unapproved, 213).CurrentHash}
	if r := Run(context.Background(), f, in); !r.CutoverVerified || !rootReport(r, 394).Approved {
		t.Fatalf("approved revisions not verified: %#v", r)
	}
	in.ApprovedHashes[213] = strings.Repeat("0", 64) // stale approval of an older revision
	if r := Run(context.Background(), f, in); r.CutoverVerified || rootReport(r, 213).Approved {
		t.Fatalf("a stale approval verified cutover: %#v", r)
	}
}

func TestPublishedMatchingManifestIsVerifiedForCutover(t *testing.T) {
	f := fixture394()
	publish(f, Run(context.Background(), f, input(394, 213)))
	first := Run(context.Background(), f, input(394, 213))
	approvedInput := input(394, 213)
	approvedInput.ApprovedHashes = map[int]string{394: rootReport(first, 394).CurrentHash, 213: rootReport(first, 213).CurrentHash}
	second := Run(context.Background(), f, approvedInput)
	for _, rr := range second.Roots {
		if rr.CurrentState != "valid" || !rr.Matches || rr.ManifestSource != "published" || !reflect.DeepEqual(rr.NativeReleasable, rr.ManifestReleasable) {
			t.Fatalf("root %d = %#v", rr.Native.Root, rr)
		}
	}
	if !second.PreviewReady || !second.CutoverVerified {
		t.Fatalf("not verified: %#v", second)
	}
}

func TestDriftedManifestShowsExactDiffAndDifferentEligibility(t *testing.T) {
	f := fixture394()
	root := f.issues[394]
	// The published manifest drops #398's prerequisite #397 (open): the
	// scheduler would release #398 early (350 is open too, so drop it as well).
	root.Body = "x\n" + dagmanifest.Manifest{Nodes: map[int][]int{395: {}, 396: {395}, 397: {}, 398: {}, 399: {}, 400: {399}}, External: []int{214, 350}}.Block()
	f.issues[394] = root
	report := Run(context.Background(), f, input(394))
	rr := report.Roots[0]
	if rr.Matches || len(rr.Diff.AddedEdges) == 0 {
		t.Fatalf("diff = %#v", rr.Diff)
	}
	if len(rr.EligibilityDiffs) == 0 || !containsInt(rr.ManifestReleasable, 398) || containsInt(rr.NativeReleasable, 398) {
		t.Fatalf("eligibility not compared: %#v", rr)
	}
	if report.PreviewReady || report.CutoverVerified {
		t.Fatalf("drift reported ready: %#v", report)
	}
}

func TestUnsupportedShapesBlockCutover(t *testing.T) {
	tests := map[string]func(*fakeReader){
		"nested":        func(f *fakeReader) { f.children[396] = []int{500} },
		"own root":      func(f *fakeReader) { f.blocked[397] = []ports.GitHubIssueReference{f.ref(394)} },
		"cross repo":    func(f *fakeReader) { f.blocked[397] = []ports.GitHubIssueReference{{Repository: "o/other", Number: 1}} },
		"cycle":         func(f *fakeReader) { f.blocked[395] = []ports.GitHubIssueReference{f.ref(396)} },
		"shared member": func(f *fakeReader) { f.children[213] = append(f.children[213], 397) },
	}
	for name, edit := range tests {
		t.Run(name, func(t *testing.T) {
			f := fixture394()
			edit(f)
			report := Run(context.Background(), f, input(394, 213))
			if report.PreviewReady || report.CutoverVerified {
				t.Fatalf("unsupported shape reported ready: %#v", report)
			}
		})
	}
}

func TestIncompleteReadFailsClosed(t *testing.T) {
	f := fixture394()
	f.failList = map[int]bool{396: true}
	report := Run(context.Background(), f, input(394))
	if report.Complete || report.PreviewReady || len(report.Errors) == 0 {
		t.Fatalf("report = %#v", report)
	}
	missing := Run(context.Background(), fixture394(), input(999))
	if missing.Complete || missing.PreviewReady {
		t.Fatalf("missing root report = %#v", missing)
	}
	if empty := Run(context.Background(), fixture394(), Input{Repo: repo}); empty.PreviewReady || empty.Complete {
		t.Fatalf("empty = %#v", empty)
	}
	// Unreadable completion evidence is incomplete evidence, never a pass.
	g := fixture394()
	g.failObs = map[int]bool{397: true}
	if r := Run(context.Background(), g, input(394)); r.Complete || r.PreviewReady || r.CutoverVerified {
		t.Fatalf("evidence failure reported ready: %#v", r)
	}
}

func TestEligibilityInputsAreRequired(t *testing.T) {
	for name, edit := range map[string]func(*Input){
		"no policy":   func(in *Input) { in.NoPRPolicy = "" },
		"no assignee": func(in *Input) { in.ReleaseAssignee = "" },
	} {
		t.Run(name, func(t *testing.T) {
			in := input(394)
			edit(&in)
			report := Run(context.Background(), fixture394(), in)
			if report.Complete || report.PreviewReady || report.CutoverVerified {
				t.Fatalf("missing input accepted: %#v", report)
			}
		})
	}
}

func TestSessionOwnershipChangeIsReported(t *testing.T) {
	f := fixture394()
	root := f.issues[394]
	root.Body = dagmanifest.Manifest{Nodes: map[int][]int{395: {}}}.Block()
	f.issues[394] = root
	in := input(394)
	in.Sessions = map[int][]string{397: {"s-1"}}
	report := Run(context.Background(), f, in)
	if report.PreviewReady || len(report.Conflicts) == 0 {
		t.Fatalf("report = %#v", report)
	}
}

// An external prerequisite that has native blockers of its own would lose them
// at cutover.
func TestExternalPrerequisiteWithNativeBlockersBlocksCutover(t *testing.T) {
	f := fixture394()
	f.issues[300] = ports.GitHubDependencyIssue{Number: 300, State: "open"}
	f.blocked[350] = []ports.GitHubIssueReference{f.ref(300)}
	closed := f.issues[350]
	closed.State, closed.StateReason = "closed", "completed"
	f.issues[350] = closed
	report := Run(context.Background(), f, input(394, 213))
	if report.PreviewReady {
		t.Fatalf("audit approved a cutover that drops #350's blocker #300: %#v", report)
	}
	var found bool
	for _, rr := range report.Roots {
		for _, problem := range rr.Native.Unsupported {
			if strings.Contains(problem, "#350") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no unsupported finding names #350: %#v", report.Roots)
	}
	// An external owned by another audited root is covered by that root's edges.
	g := fixture394()
	g.blocked[214] = []ports.GitHubIssueReference{g.ref(350)}
	if r := Run(context.Background(), g, input(394, 213)); !r.PreviewReady {
		t.Fatalf("an external owned by an audited root was rejected: %#v", r)
	}
}

func TestSessionOwnerTransferToRootWithoutManifestIsReported(t *testing.T) {
	f := fixture394()
	root := f.issues[213]
	root.Body = dagmanifest.Manifest{Nodes: map[int][]int{214: {}, 397: {}}}.Block()
	f.issues[213] = root
	in := input(394, 213)
	in.Sessions = map[int][]string{397: {"s-1"}}
	report := Run(context.Background(), f, in)
	if report.PreviewReady || len(report.Conflicts) == 0 {
		t.Fatalf("owner transfer not reported: %#v", report)
	}
	if r := Run(context.Background(), f, input(394, 213)); len(r.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts without sessions: %v", r.Conflicts)
	}
}

// --- release equivalence uses the production classifier -------------------

// Closed/completed with no linked PR satisfies a dependency under
// closed_completed but must not under the project policy "never" (PoR).
func TestNoPRCompletionPolicyNeverIsHonored(t *testing.T) {
	f := fixture394()
	f.merged = nil // #395 is closed/completed with no linked PR
	loose := Run(context.Background(), f, input(394))
	if !containsInt(rootReport(loose, 394).ManifestReleasable, 396) {
		t.Fatalf("closed_completed should release #396: %#v", rootReport(loose, 394))
	}
	strict := input(394)
	strict.NoPRPolicy = domain.TrackerNoPRCompletionNever
	report := Run(context.Background(), f, strict)
	rr := rootReport(report, 394)
	if containsInt(rr.NativeReleasable, 396) || containsInt(rr.ManifestReleasable, 396) || rr.ManifestStates[396] != "ERROR" {
		t.Fatalf("closed/completed without a PR released under never: %#v", rr)
	}
	if report.NoPRPolicy != "never" {
		t.Fatalf("policy not reported: %q", report.NoPRPolicy)
	}
}

// Merge evidence for the wrong base (or otherwise invalid) is a semantic
// conflict, not completion.
func TestWrongBaseMergeEvidenceIsNotCompletion(t *testing.T) {
	f := fixture394()
	f.evidence = map[int]ports.GitHubCompletionEvidence{395: {Error: "linked pull request merged into \"release\", expected \"main\""}}
	report := Run(context.Background(), f, input(394))
	rr := rootReport(report, 394)
	if containsInt(rr.ManifestReleasable, 396) || rr.ManifestStates[396] != "ERROR" || rr.NativeStates[396] != "ERROR" {
		t.Fatalf("wrong-base evidence released a dependent: %#v", rr)
	}
}

// A prerequisite closed as completed whose own prerequisite is still open is
// BLOCKED, so its dependent is not releasable.
func TestEligibilityIsTransitive(t *testing.T) {
	f := fixture394()
	f.blocked[395] = []ports.GitHubIssueReference{f.ref(397)}
	report := Run(context.Background(), f, input(394))
	rr := rootReport(report, 394)
	if containsInt(rr.NativeReleasable, 396) || !containsInt(rr.NativeReleasable, 397) {
		t.Fatalf("native releasable = %v", rr.NativeReleasable)
	}
	if !reflect.DeepEqual(rr.NativeReleasable, rr.ManifestReleasable) {
		t.Fatalf("native %v != manifest %v", rr.NativeReleasable, rr.ManifestReleasable)
	}
}

// Cross-root prerequisites are classified through the owning root's graph.
func TestCrossRootBlockedPrerequisite(t *testing.T) {
	f := fixture394()
	// #214 (root 213) is closed/completed with a merged PR but blocked by the
	// open #399 in root 394; #400 depends on both #399 and #214.
	closed := f.issues[214]
	closed.State, closed.StateReason = "closed", "completed"
	f.issues[214] = closed
	f.merged[214] = true
	f.blocked[214] = []ports.GitHubIssueReference{f.ref(399)}
	f.blocked[400] = []ports.GitHubIssueReference{f.ref(214)}
	report := Run(context.Background(), f, input(394, 213))
	for _, rr := range report.Roots {
		if containsInt(rr.NativeReleasable, 400) || containsInt(rr.ManifestReleasable, 400) {
			t.Fatalf("#400 released behind a cross-root blocked prerequisite: %#v", rr)
		}
	}
	if !report.PreviewReady {
		t.Fatalf("identical graphs should be preview ready: %#v", report)
	}
}

// Assigned or claimed candidates are not releasable: another assignee is an
// ownership conflict, the release assignee is already assigned, and a live
// session makes the issue RUNNING.
func TestCandidateOwnershipIsRespected(t *testing.T) {
	f := fixture394()
	other := f.issues[397]
	other.Assignees = []string{"someone-else"}
	f.issues[397] = other
	mine := f.issues[399]
	mine.Assignees = []string{"BOT"}
	f.issues[399] = mine
	in := input(394)
	in.Sessions = map[int][]string{396: {"s-9"}}
	report := Run(context.Background(), f, in)
	rr := rootReport(report, 394)
	for _, issue := range []int{396, 397, 399} {
		if containsInt(rr.NativeReleasable, issue) || containsInt(rr.ManifestReleasable, issue) {
			t.Fatalf("#%d is claimed/assigned but reported releasable: %#v", issue, rr)
		}
	}
	if rr.ManifestStates[396] != "RUNNING" {
		t.Fatalf("session did not make #396 RUNNING: %v", rr.ManifestStates)
	}
}

// The scheduler never releases an issue that is itself a configured root, so a
// root listed as another root's member must not be reported releasable.
func TestConfiguredRootListedAsMemberIsNotReleasable(t *testing.T) {
	f := fixture394()
	f.issues[500] = ports.GitHubDependencyIssue{Number: 500, State: "open"}
	f.children[394] = append(f.children[394], 500)
	report := Run(context.Background(), f, input(394, 500))
	rr := rootReport(report, 394)
	if !containsInt(rr.Native.Members, 500) {
		t.Fatalf("fixture did not list #500 as a member: %#v", rr.Native.Members)
	}
	if containsInt(rr.NativeReleasable, 500) || containsInt(rr.ManifestReleasable, 500) {
		t.Fatalf("configured root #500 reported releasable: native=%v manifest=%v", rr.NativeReleasable, rr.ManifestReleasable)
	}
	if !containsInt(rr.NativeReleasable, 397) {
		t.Fatalf("ordinary ready member #397 missing: %v", rr.NativeReleasable)
	}
}
