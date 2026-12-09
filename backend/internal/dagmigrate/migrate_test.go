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
	done := f.issues[395]
	done.State, done.StateReason = "closed", "completed"
	f.issues[395] = done
	f.blocked[396] = []ports.GitHubIssueReference{f.ref(395)}
	f.blocked[398] = []ports.GitHubIssueReference{f.ref(397), f.ref(350)}
	f.blocked[400] = []ports.GitHubIssueReference{f.ref(399), f.ref(214)}
	return f
}

func TestExportsNativeGraphAndProposesEquivalentManifest(t *testing.T) {
	f := fixture394()
	report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394, 213}})
	if !report.Complete || !report.Ready {
		t.Fatalf("report = %#v", report)
	}
	var rr RootReport
	for _, candidate := range report.Roots {
		if candidate.Native.Root == 394 {
			rr = candidate
		}
	}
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
	if rr.CurrentState != "none" || len(rr.Diff.AddedNodes) != 6 || rr.Matches || !strings.Contains(rr.ProposedBody, dagmanifest.BeginMarker) {
		t.Fatalf("diff/preview = %#v", rr)
	}
	// 396 is releasable natively (395 done); 395 is done; 397 and 399 have no prerequisites.
	if !reflect.DeepEqual(rr.NativeStructurallyReleasable, []int{396, 397, 399}) {
		t.Fatalf("native releasable = %v", rr.NativeStructurallyReleasable)
	}
}

func TestMatchingManifestReportsNoDiffAndSameEligibility(t *testing.T) {
	f := fixture394()
	first := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394, 213}})
	for _, rr := range first.Roots {
		root := f.issues[rr.Native.Root]
		root.Body = rr.ProposedBody
		f.issues[rr.Native.Root] = root
	}
	second := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394, 213}})
	for _, rr := range second.Roots {
		if rr.CurrentState != "valid" || !rr.Matches || !reflect.DeepEqual(rr.NativeStructurallyReleasable, rr.ManifestStructurallyReleasable) {
			t.Fatalf("root %d = %#v", rr.Native.Root, rr)
		}
	}
	if !second.Ready {
		t.Fatalf("report not ready: %#v", second)
	}
}

func TestDriftedManifestShowsExactDiff(t *testing.T) {
	f := fixture394()
	root := f.issues[394]
	root.Body = "x\n" + dagmanifest.Manifest{Nodes: map[int][]int{395: {}, 396: {395}, 397: {}, 398: {397}, 399: {}, 400: {399}}, External: []int{214, 350}}.Block()
	f.issues[394] = root
	report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394}})
	rr := report.Roots[0]
	if rr.Matches || !reflect.DeepEqual(rr.Diff.AddedEdges, [][2]int{{398, 350}, {400, 214}}) || len(rr.Diff.RemovedEdges) != 0 {
		t.Fatalf("diff = %#v", rr.Diff)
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
			report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394, 213}})
			if report.Ready {
				t.Fatalf("unsupported shape reported ready: %#v", report)
			}
		})
	}
}

func TestIncompleteReadFailsClosed(t *testing.T) {
	f := fixture394()
	f.failList = map[int]bool{396: true}
	report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394}})
	if report.Complete || report.Ready || len(report.Errors) == 0 {
		t.Fatalf("report = %#v", report)
	}
	missing := Run(context.Background(), fixture394(), Input{Repo: repo, Roots: []int{999}})
	if missing.Complete || missing.Ready {
		t.Fatalf("missing root report = %#v", missing)
	}
	if empty := Run(context.Background(), fixture394(), Input{Repo: repo}); empty.Ready || empty.Complete {
		t.Fatalf("empty = %#v", empty)
	}
}

func TestSessionOwnershipChangeIsReported(t *testing.T) {
	f := fixture394()
	root := f.issues[394]
	root.Body = dagmanifest.Manifest{Nodes: map[int][]int{395: {}}}.Block()
	f.issues[394] = root
	report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394}, Sessions: map[int][]string{397: {"s-1"}}})
	if report.Ready || len(report.Conflicts) == 0 {
		t.Fatalf("report = %#v", report)
	}
}

// An external prerequisite that has native blockers of its own would lose them
// at cutover: its manifest edges do not exist, so a member could be released
// while the external's own prerequisite is still open.
func TestExternalPrerequisiteWithNativeBlockersBlocksCutover(t *testing.T) {
	f := fixture394()
	f.issues[300] = ports.GitHubDependencyIssue{Number: 300, State: "open"}
	f.blocked[350] = []ports.GitHubIssueReference{f.ref(300)}
	closed := f.issues[350]
	closed.State, closed.StateReason = "closed", "completed"
	f.issues[350] = closed
	report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394, 213}})
	if report.Ready {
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
	if r := Run(context.Background(), g, Input{Repo: repo, Roots: []int{394, 213}}); !r.Ready {
		t.Fatalf("an external owned by an audited root was rejected: %#v", r)
	}
}

// A session-bearing issue that moves from one root to another must be reported
// even when the destination root has no manifest yet and the source root's
// valid manifest still lists it.
func TestSessionOwnerTransferToRootWithoutManifestIsReported(t *testing.T) {
	f := fixture394()
	// Root 213's manifest still lists #397; natively #397 now belongs to 394.
	root := f.issues[213]
	root.Body = dagmanifest.Manifest{Nodes: map[int][]int{214: {}, 397: {}}}.Block()
	f.issues[213] = root
	report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394, 213}, Sessions: map[int][]string{397: {"s-1"}}})
	if report.Ready || len(report.Conflicts) == 0 {
		t.Fatalf("owner transfer not reported: %#v", report)
	}
	// Without sessions the same drift is only a diff, not an ownership conflict.
	if r := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394, 213}}); len(r.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts without sessions: %v", r.Conflicts)
	}
}

// A prerequisite that is closed as completed but still has an open blocker is
// not complete (the resolver classifies it BLOCKED), so its dependent must not
// be reported releasable just because the closed issue looks done.
func TestStructuralEligibilityIsTransitive(t *testing.T) {
	f := fixture394()
	// #395 is closed/completed but blocked by the open #397; #396 depends on #395.
	f.blocked[395] = []ports.GitHubIssueReference{f.ref(397)}
	report := Run(context.Background(), f, Input{Repo: repo, Roots: []int{394}})
	for _, rr := range report.Roots {
		if containsInt(rr.NativeStructurallyReleasable, 396) {
			t.Fatalf("#396 reported releasable behind a closed-but-blocked #395: %v", rr.NativeStructurallyReleasable)
		}
		if !containsInt(rr.NativeStructurallyReleasable, 397) {
			t.Fatalf("#397 (no prerequisites) missing from %v", rr.NativeStructurallyReleasable)
		}
	}
}
