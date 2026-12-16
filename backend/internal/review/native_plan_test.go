package review

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func nativeBaselineRun(id, head string, verdict domain.ReviewVerdict) domain.ReviewRun {
	run := plannedRun(id, head, "base", "merge-base", nativeScopePolicyHash)
	run.Harness = domain.ReviewerCodex
	run.Verdict = verdict
	run.GithubReviewRequestFingerprint = "fp-" + id
	run.ReviewPlan.CoverageOutcome = domain.ReviewPlanCoverageRecorded
	run.ReviewPlan.QualificationProfile = ""
	run.ReviewPlan.Native = &domain.NativeReviewPlan{Version: 1, Provenance: domain.NativeReviewProvenanceReviewerDeclared}
	return run
}

func nativeEligibleInput(t *testing.T, verdict domain.ReviewVerdict) NativePlanInput {
	t.Helper()
	current := plannedRun("current", "head-2", "base", "merge-base", nativeScopePolicyHash)
	current.Harness = domain.ReviewerCodex
	baseline := nativeBaselineRun("baseline", "head-1", verdict)
	carried, err := nativeCarriedFindings(baseline)
	if err != nil {
		t.Fatal(err)
	}
	impact := testImpactPlan(current, baseline)
	for _, finding := range carried {
		impact.OutstandingFindingIDs = append(impact.OutstandingFindingIDs, finding.ID)
	}
	impact.Digest, _ = domain.ReviewImpactPlanDigest(*impact)
	return NativePlanInput{Run: current, Evidence: current.EvidencePlan, Baseline: &baseline, Carried: carried,
		BaselineIsAncestor: true, ImpactPlan: impact}
}

func TestSelectNativeReviewPlanNeedsNoStrictState(t *testing.T) {
	first := plannedRun("first", "head-1", "base", "merge-base", "")
	plan := SelectNativeReviewPlan(NativePlanInput{Run: first, Evidence: first.EvidencePlan})
	if plan.Mode != domain.ReviewPlanModeFull || plan.QualificationProfile != "" || plan.Native == nil ||
		plan.CoverageOutcome != domain.ReviewPlanCoveragePending || plan.PolicyHash != nativeScopePolicyHash {
		t.Fatalf("first plan = %+v, want a native full plan with no strict state", plan)
	}

	for _, verdict := range []domain.ReviewVerdict{domain.VerdictApproved, domain.VerdictChangesRequested} {
		in := nativeEligibleInput(t, verdict)
		plan := SelectNativeReviewPlan(in)
		if plan.Mode != domain.ReviewPlanModeIncremental || plan.Impact == nil || plan.Native.ChainDepth != 1 ||
			plan.Native.BaselineVerdict != verdict || plan.BaselineCoverageOutcome != domain.ReviewPlanCoverageRecorded {
			t.Fatalf("%s baseline plan = %+v, want incremental", verdict, plan)
		}
		wantCarried := 0
		if verdict == domain.VerdictChangesRequested {
			wantCarried = 1
		}
		if len(plan.Native.Carried) != wantCarried {
			t.Fatalf("%s baseline carried %d findings, want %d", verdict, len(plan.Native.Carried), wantCarried)
		}
	}
}

func TestSelectNativeReviewPlanFallsBackFull(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*NativePlanInput)
		want   string
	}{
		{"operator full", func(in *NativePlanInput) { in.ExplicitFull = true }, "operator_requested_full"},
		{"untrusted evidence", func(in *NativePlanInput) { in.Evidence = nil }, "current_evidence_untrusted"},
		{"baseline lookup rejected", func(in *NativePlanInput) { in.BaselineFallback = "baseline_not_native" }, "baseline_not_native"},
		{"running baseline", func(in *NativePlanInput) { in.Baseline.Status = domain.ReviewRunRunning }, "baseline_run_incomplete"},
		{"no verdict", func(in *NativePlanInput) { in.Baseline.Verdict = domain.VerdictNone }, "baseline_verdict_missing"},
		{"strict baseline", func(in *NativePlanInput) { in.Baseline.StrictPlanDigest = "digest" }, "baseline_not_native"},
		{"plain legacy baseline", func(in *NativePlanInput) { in.Baseline.ReviewPlan.Native = nil }, "baseline_not_native"},
		{"unauthorized submission", func(in *NativePlanInput) { in.Baseline.GithubReviewRequestFingerprint = "" }, "baseline_submission_unauthorized"},
		{"unrecorded coverage", func(in *NativePlanInput) {
			in.Baseline.ReviewPlan.CoverageOutcome = domain.ReviewPlanCoverageDeclared
		}, "baseline_coverage_untrusted"},
		{"scope policy changed", func(in *NativePlanInput) { in.Baseline.ReviewPlan.PolicyHash = "sha256:other" }, "policy_changed"},
		{"reviewer changed", func(in *NativePlanInput) { in.Baseline.Harness = domain.ReviewerClaudeCode }, "reviewer_harness_changed"},
		{"same head", func(in *NativePlanInput) {
			in.Baseline.TargetSHA = in.Run.TargetSHA
			in.Baseline.EvidencePlan.TargetSHA, in.Baseline.ReviewPlan.TargetSHA = in.Run.TargetSHA, in.Run.TargetSHA
		}, "baseline_same_head"},
		{"base moved", func(in *NativePlanInput) {
			in.Baseline.EvidencePlan.BaseSHA = "other"
			in.Baseline.ReviewPlan.BaseSHA = "other"
		}, "base_changed"},
		{"missing objects", func(in *NativePlanInput) { in.MissingObjects = true }, "missing_objects"},
		{"ancestry unknown", func(in *NativePlanInput) { in.AncestryUnknown = true }, "impact_uncertain"},
		{"not ancestor", func(in *NativePlanInput) { in.BaselineIsAncestor = false }, "baseline_not_ancestor"},
		{"chain limit", func(in *NativePlanInput) { in.Baseline.ReviewPlan.Native.ChainDepth = domain.MaxNativeIncrementalChain }, "incremental_chain_limit"},
		{"impact fallback", func(in *NativePlanInput) { in.ImpactFallbackReason = "cross_cutting_change" }, "cross_cutting_change"},
		{"no impact plan", func(in *NativePlanInput) { in.ImpactPlan = nil }, "impact_plan_unavailable"},
		{"impact drops finding", func(in *NativePlanInput) { in.ImpactPlan.OutstandingFindingIDs = nil }, "impact_plan_stale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := nativeEligibleInput(t, domain.VerdictChangesRequested)
			baseline := *in.Baseline
			plan := *baseline.ReviewPlan
			native := *plan.Native
			plan.Native = &native
			evidence := *baseline.EvidencePlan
			baseline.ReviewPlan, baseline.EvidencePlan = &plan, &evidence
			in.Baseline = &baseline
			impact := *in.ImpactPlan
			in.ImpactPlan = &impact
			tt.mutate(&in)
			got := SelectNativeReviewPlan(in)
			if got.Mode != domain.ReviewPlanModeFullFallback || got.FallbackReason != tt.want || got.Impact != nil {
				t.Fatalf("plan = %+v, want full fallback %q", got, tt.want)
			}
			if len(got.Native.Carried) != len(in.Carried) {
				t.Fatalf("fallback dropped carried findings: %d of %d", len(got.Native.Carried), len(in.Carried))
			}
		})
	}
}

func TestNativeCarriedFindingsNeverInferResolution(t *testing.T) {
	approved := nativeBaselineRun("approved", "head-1", domain.VerdictApproved)
	if got, err := nativeCarriedFindings(approved); err != nil || len(got) != 0 {
		t.Fatalf("approved baseline carried %+v, %v; want none", got, err)
	}

	first := nativeBaselineRun("first", "head-1", domain.VerdictChangesRequested)
	first.GithubReviewComments = `[{"path":"a.go","line":3,"side":"RIGHT","body":"fix a"},{"path":"b.go","line":9,"side":"LEFT","body":"fix b"}]`
	carried, err := nativeCarriedFindings(first)
	if err != nil || len(carried) != 2 {
		t.Fatalf("first carried %+v, %v; want 2", carried, err)
	}

	// A later changes-requested run that mentions only one finding, or none,
	// must not clear the other: omission is not resolution.
	second := nativeBaselineRun("second", "head-2", domain.VerdictChangesRequested)
	second.ReviewPlan.Native.Carried = carried
	second.GithubReviewComments = `[{"path":"c.go","line":1,"side":"RIGHT","body":"new"}]`
	next, err := nativeCarriedFindings(second)
	if err != nil || len(next) != 3 {
		t.Fatalf("second carried %+v, %v; want 3", next, err)
	}
	second.GithubReviewComments = ""
	if next, err = nativeCarriedFindings(second); err != nil || len(next) != 2 {
		t.Fatalf("silent changes-requested run carried %+v, %v; want the 2 inherited findings", next, err)
	}

	// A body-only request is itself an obligation, and it has no source path,
	// so the impact planner cannot scope it and the run falls back to full.
	bodyOnly := nativeBaselineRun("body", "head-1", domain.VerdictChangesRequested)
	bodyOnly.Body = "Please restructure the module."
	bodyCarried, err := nativeCarriedFindings(bodyOnly)
	if err != nil || len(bodyCarried) != 1 || bodyCarried[0].Path != "" {
		t.Fatalf("body-only carried %+v, %v", bodyCarried, err)
	}
	if ledger := nativeImpactLedger(bodyCarried); ledger.Findings[bodyCarried[0].ID].EvidenceJSON != "" {
		t.Fatal("body-level finding must have no scope evidence")
	}

	// Unreadable stored findings fail closed instead of dropping obligations.
	broken := nativeBaselineRun("broken", "head-1", domain.VerdictChangesRequested)
	broken.GithubReviewComments = "{not json"
	if _, err := nativeCarriedFindings(broken); err == nil {
		t.Fatal("unreadable findings were accepted")
	}
	// Overflow fails closed too.
	many := nativeBaselineRun("many", "head-1", domain.VerdictChangesRequested)
	var comments []string
	for i := 0; i <= domain.MaxNativeCarriedFindings; i++ {
		comments = append(comments, `{"path":"a.go","line":`+string(rune('1'+i%9))+`,"side":"RIGHT","body":"f`+strings.Repeat("x", i)+`"}`)
	}
	many.GithubReviewComments = "[" + strings.Join(comments, ",") + "]"
	if _, err := nativeCarriedFindings(many); err == nil {
		t.Fatal("carryover overflow was accepted")
	}
}

func TestLatestRecordedRunPicksNewestRecordedForPR(t *testing.T) {
	current := plannedRun("current", "head-3", "base", "merge-base", "")
	old := nativeBaselineRun("old", "head-1", domain.VerdictApproved)
	newer := nativeBaselineRun("newer", "head-2", domain.VerdictChangesRequested)
	newer.CreatedAt = old.CreatedAt.Add(1)
	running := nativeBaselineRun("running", "head-2", domain.VerdictNone)
	running.Status = domain.ReviewRunRunning
	other := nativeBaselineRun("other", "head-9", domain.VerdictApproved)
	other.PRURL = "https://github.com/o/r/pull/2"
	got, ok := latestRecordedRun([]domain.ReviewRun{old, newer, running, other}, current)
	if !ok || got.ID != "newer" {
		t.Fatalf("latest = %+v, %v; want newer", got, ok)
	}
}
