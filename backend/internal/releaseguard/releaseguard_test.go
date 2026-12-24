package releaseguard

import (
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/dependencyresolver"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

var now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func good() Evidence {
	return Evidence{
		Issue: 7, Roots: []int{1}, ManifestHash: "h1", ApprovedHash: "h1",
		Eligibility:   dependencyresolver.Eligibility{State: dependencyresolver.StateReady},
		Policy:        domain.TrackerNoPRCompletionNever,
		PolicyVersion: "p1",
		Base:          []BaseEvidence{{Issue: 3, Merge: MergeMerged, MergeCommit: "abc"}},
		Now:           now,
	}
}

func released(t *testing.T) Binding {
	t.Helper()
	b, v := CheckRelease(good())
	if !v.Allowed {
		t.Fatalf("release held: %+v", v)
	}
	return b
}

var (
	confirmed = Assignment{Confirmed: true}
	committed = ScheduleState{Scheduled: true, Committed: true}
)

func TestLaunchAllowedWhenEvidenceMatches(t *testing.T) {
	if v := CheckLaunch(released(t), good(), confirmed, committed); !v.Allowed {
		t.Fatalf("held: %+v", v)
	}
}

func TestUnsafeSpawnIsPrevented(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Evidence)
		a      Assignment
		s      ScheduleState
		want   Reason
	}{
		{"mid-release hash edit", func(e *Evidence) { e.ManifestHash = "h2" }, confirmed, committed, ReasonHashChanged},
		{"reapproved to another hash", func(e *Evidence) { e.ManifestHash, e.ApprovedHash = "h2", "h2" }, confirmed, committed, ReasonHashChanged},
		{"cross-root ambiguity", func(e *Evidence) { e.Roots = []int{1, 2} }, confirmed, committed, ReasonCrossRootAmbiguity},
		{"missing commit", func(e *Evidence) { e.Base[0].MergeCommit = "" }, confirmed, committed, ReasonMissingCommit},
		{"base commit changed", func(e *Evidence) { e.Base[0].MergeCommit = "zzz" }, confirmed, committed, ReasonMissingCommit},
		{"bound base omitted", func(e *Evidence) { e.Base = nil }, confirmed, committed, ReasonMissingCommit},
		{"closed unmerged PR", func(e *Evidence) { e.Base[0].Merge = MergeClosedUnmerged }, confirmed, committed, ReasonUnmergedPR},
		{"unknown merge", func(e *Evidence) { e.Base[0].Merge = MergeUnknown }, confirmed, committed, ReasonUnknownMerge},
		{"open prerequisite", func(e *Evidence) { e.Base[0].Merge = MergeOpen }, confirmed, committed, ReasonUnknownMerge},
		{"assignment timeout", func(*Evidence) {}, Assignment{}, committed, ReasonAssignmentPending},
		{"assignment conflict", func(*Evidence) {}, Assignment{Conflict: true}, committed, ReasonAssignmentConflict},
		{"uncommitted schedule", func(*Evidence) {}, confirmed, ScheduleState{Scheduled: true}, ReasonScheduleUncommitted},
		{"policy changed", func(e *Evidence) { e.Policy = domain.TrackerNoPRCompletionClosedCompleted }, confirmed, committed, ReasonPolicyChanged},
		{"no longer ready", func(e *Evidence) { e.Eligibility.State = dependencyresolver.StateBlocked }, confirmed, committed, ReasonNotReady},
		{"stale quota", func(e *Evidence) {
			e.RequireFresh = true
			e.Windows = []workerquota.Window{{ObservedAt: now.Add(-48 * time.Hour), ValidUntil: now.Add(-24 * time.Hour)}}
		}, confirmed, committed, ReasonQuotaStale},
		{"no quota evidence when required", func(e *Evidence) { e.RequireFresh = true }, confirmed, committed, ReasonQuotaStale},
	}
	bind := released(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := good()
			e.Base = append([]BaseEvidence(nil), e.Base...)
			tc.mutate(&e)
			v := CheckLaunch(bind, e, tc.a, tc.s)
			if v.Allowed || v.Reason != tc.want {
				t.Fatalf("got %+v, want hold %s", v, tc.want)
			}
		})
	}
}

func TestReleaseHoldsOnIncompleteEvidence(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*Evidence)
		want   Reason
	}{
		"no approved hash":  {func(e *Evidence) { e.ApprovedHash = "" }, ReasonNoApprovedHash},
		"edited unapproved": {func(e *Evidence) { e.ManifestHash = "x" }, ReasonHashChanged},
		"no root":           {func(e *Evidence) { e.Roots = nil }, ReasonCrossRootAmbiguity},
		"no policy version": {func(e *Evidence) { e.PolicyVersion = "" }, ReasonInvalid},
		"unknown merge":     {func(e *Evidence) { e.Base[0].Merge = MergeUnknown }, ReasonUnknownMerge},
	} {
		t.Run(name, func(t *testing.T) {
			e := good()
			e.Base = append([]BaseEvidence(nil), e.Base...)
			tc.mutate(&e)
			if b, v := CheckRelease(e); v.Allowed || v.Reason != tc.want || b.ApprovedHash != "" {
				t.Fatalf("got %+v %+v", b, v)
			}
		})
	}
}

func TestIndependentLanesProgress(t *testing.T) {
	bind := released(t)
	var lanes []Lane
	for issue := 10; issue > 0; issue-- {
		e := good()
		e.Issue = issue
		b := bind
		b.Issue = issue
		if issue%3 == 0 { // every third lane is unsafe
			e.Base = []BaseEvidence{{Issue: 3, Merge: MergeUnknown}}
		}
		lanes = append(lanes, Lane{Issue: issue, Verdict: CheckLaunch(b, e, confirmed, committed)})
	}
	got := Admit(lanes)
	want := []int{1, 2, 4, 5, 7, 8, 10}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestAssignmentIntentKeyIsStable(t *testing.T) {
	a := AssignmentIntentKey("p", 7, 1, "h1")
	if a != AssignmentIntentKey("p", 7, 1, "h1") {
		t.Fatal("key is not deterministic")
	}
	if a == AssignmentIntentKey("p", 7, 1, "h2") || a == AssignmentIntentKey("p", 8, 1, "h1") {
		t.Fatal("key must change with hash or issue")
	}
}

func TestReconcileAssignmentNeverUnassigns(t *testing.T) {
	if got := ReconcileAssignment([]string{"Owner"}, "owner"); !got.Confirmed || got.Conflict {
		t.Fatalf("got %+v", got)
	}
	if got := ReconcileAssignment(nil, "owner"); got.Confirmed || got.Conflict {
		t.Fatalf("timeout must stay pending: %+v", got)
	}
	if got := ReconcileAssignment([]string{"other"}, "owner"); got.Confirmed || !got.Conflict {
		t.Fatalf("got %+v", got)
	}
}

func TestClassifyLegacyRows(t *testing.T) {
	complete := LegacyRow{Issue: 7, Status: domain.TrackerScheduledIntakeScheduled, Assigned: true,
		ApprovedHash: "h1", PolicyVersion: "p1", Commits: map[int]string{3: "abc"}}
	if ClassifyLegacy(complete) != LegacyAdopt {
		t.Fatal("complete row should be adopted")
	}
	for name, mutate := range map[string]func(*LegacyRow){
		"no hash":   func(r *LegacyRow) { r.ApprovedHash = "" },
		"no policy": func(r *LegacyRow) { r.PolicyVersion = "" },
		"no commit": func(r *LegacyRow) { r.Commits = map[int]string{3: ""} },
		"deferred":  func(r *LegacyRow) { r.Status = domain.TrackerScheduledIntakePendingQuota; r.ApprovedHash = "" },
	} {
		r := complete
		mutate(&r)
		if ClassifyLegacy(r) != LegacyQuarantine {
			t.Fatalf("%s should be quarantined", name)
		}
		if r.Assigned != complete.Assigned {
			t.Fatalf("%s: classification must not alter assignment", name)
		}
	}
}
