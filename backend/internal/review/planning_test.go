package review

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestSelectReviewPlanUsesFullForFirstRunAndGatedFallbackForRework(t *testing.T) {
	current := plannedRun("current-run", "head-2", "base", "merge-base", "policy-1")
	first := SelectReviewPlan(PlanSelectionInput{Run: current, Evidence: current.EvidencePlan, PolicyHash: "policy-1"})
	if first.Mode != domain.ReviewPlanModeFull || first.FallbackReason != "" || first.CoverageOutcome != domain.ReviewPlanCoveragePending {
		t.Fatalf("first plan = %+v; want pending full review", first)
	}

	baseline := plannedRun("baseline-run", "head-1", "base", "merge-base", "policy-1")
	input := eligiblePlanInput(current, baseline)
	input.IncrementalEnabled = false
	fallback := SelectReviewPlan(input)
	if fallback.Mode != domain.ReviewPlanModeFullFallback || fallback.FallbackReason != "incremental_selection_disabled" ||
		fallback.BaselineRunID != baseline.ID || fallback.BaselineSHA != baseline.TargetSHA {
		t.Fatalf("gated plan = %+v; want a full fallback tied to the baseline", fallback)
	}

	input.IncrementalEnabled = true
	input.ImpactPlan = testImpactPlan(current, baseline)
	selected := SelectReviewPlan(input)
	if selected.Mode != domain.ReviewPlanModeIncremental || selected.FallbackReason != "" || selected.Impact == nil || !domain.ValidReviewImpactPlan(*selected.Impact) {
		t.Fatalf("eligible plan = %+v; want incremental", selected)
	}
	if selected.BaselineQualificationProfile != reviewcontract.QualificationProfileStructuralOnly || selected.BaselineCoverageOutcome != domain.ReviewPlanCoverageDeclared {
		t.Fatalf("incremental baseline provenance = (%q, %q), want structural_only/declared", selected.BaselineQualificationProfile, selected.BaselineCoverageOutcome)
	}

	input.Baseline.Verdict = domain.VerdictChangesRequested
	input.Baseline.ReviewPlan.Mode = domain.ReviewPlanModeIncremental
	if got := SelectReviewPlan(input); got.Mode != domain.ReviewPlanModeIncremental {
		t.Fatalf("accepted changes-requested incremental baseline = %+v", got)
	}

	receiptQualified := eligiblePlanInput(current, plannedRun("receipt-baseline", "head-1", "base", "merge-base", "policy-1"))
	receiptQualified.IncrementalEnabled = true
	receiptQualified.QualificationProfile = reviewcontract.QualificationProfileReceiptQualified
	receiptQualified.Baseline.ReviewPlan.QualificationProfile = reviewcontract.QualificationProfileReceiptQualified
	receiptQualified.Baseline.ReviewPlan.CoverageOutcome = domain.ReviewPlanCoverageComplete
	receiptQualified.ImpactPlan = testImpactPlan(current, *receiptQualified.Baseline)
	if got := SelectReviewPlan(receiptQualified); got.Mode != domain.ReviewPlanModeFullFallback || got.FallbackReason != "incremental_profile_not_enabled" {
		t.Fatalf("receipt-qualified selection = %+v; want structural-only gate", got)
	}
}

func TestSelectReviewPlanFailsClosedForUntrustedOrDriftingInputs(t *testing.T) {
	baseCurrent := plannedRun("current-run", "head-2", "base", "merge-base", "policy-1")
	baseBaseline := plannedRun("baseline-run", "head-1", "base", "merge-base", "policy-1")
	tests := []struct {
		name   string
		mutate func(*PlanSelectionInput)
		want   string
	}{
		{name: "lookup error", mutate: func(in *PlanSelectionInput) { in.BaselineLookupFailed = true }, want: "baseline_lookup_failed"},
		{name: "missing previous baseline", mutate: func(in *PlanSelectionInput) { in.Baseline = nil; in.BaselineExpected = true }, want: "baseline_unavailable"},
		{name: "failed previous run", mutate: func(in *PlanSelectionInput) { in.Baseline.Status = domain.ReviewRunFailed }, want: "baseline_run_incomplete"},
		{name: "coverage was held", mutate: func(in *PlanSelectionInput) { in.Baseline.ReviewPlan.CoverageOutcome = domain.ReviewPlanCoverageHeld }, want: "baseline_coverage_untrusted"},
		{name: "baseline review plan target drift", mutate: func(in *PlanSelectionInput) { in.Baseline.ReviewPlan.TargetSHA = "stale-target" }, want: "baseline_coverage_untrusted"},
		{name: "missing immutable evidence", mutate: func(in *PlanSelectionInput) { in.Baseline.EvidencePlan = nil }, want: "baseline_coverage_untrusted"},
		{name: "policy drift", mutate: func(in *PlanSelectionInput) { in.PolicyHash = "policy-2" }, want: "policy_changed"},
		{name: "base drift", mutate: func(in *PlanSelectionInput) {
			changed := *in.Evidence
			changed.BaseSHA = "new-base"
			in.Evidence = &changed
		}, want: "base_changed"},
		{name: "merge base drift", mutate: func(in *PlanSelectionInput) {
			changed := *in.Evidence
			changed.MergeBaseSHA = "new-merge-base"
			in.Evidence = &changed
		}, want: "merge_base_changed"},
		{name: "rewritten history", mutate: func(in *PlanSelectionInput) { in.BaselineIsAncestor = false }, want: "baseline_not_ancestor"},
		{name: "missing objects", mutate: func(in *PlanSelectionInput) { in.MissingObjects = true }, want: "missing_objects"},
		{name: "cross cutting change", mutate: func(in *PlanSelectionInput) { in.CrossCutting = true }, want: "cross_cutting_change"},
		{name: "unknown impact", mutate: func(in *PlanSelectionInput) { in.ImpactUncertain = true }, want: "impact_uncertain"},
		{name: "explicit operator full review", mutate: func(in *PlanSelectionInput) { in.ExplicitFull = true }, want: "operator_requested_full"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := eligiblePlanInput(baseCurrent, baseBaseline)
			input.IncrementalEnabled = true
			tt.mutate(&input)
			got := SelectReviewPlan(input)
			if got.Mode != domain.ReviewPlanModeFullFallback || got.FallbackReason != tt.want {
				t.Fatalf("plan = %+v; want full fallback %q", got, tt.want)
			}
		})
	}
}

func TestSelectReviewPlanRejectsChangedPRAndSourceRepository(t *testing.T) {
	current := plannedRun("current-run", "head-2", "base", "merge-base", "policy-1")
	baseline := plannedRun("baseline-run", "head-1", "base", "merge-base", "policy-1")
	input := eligiblePlanInput(current, baseline)
	input.IncrementalEnabled = true
	changedPR := *baseline.EvidencePlan
	changedPR.PRURL = "https://github.com/other/repo/pull/1"
	changedPR.RunPRURL = changedPR.PRURL
	changedPR.Repository = "other/repo"
	changedPR.HeadRepository = "other/repo"
	input.Baseline.PRURL = changedPR.PRURL
	input.Baseline.EvidencePlan = &changedPR
	if got := SelectReviewPlan(input); got.FallbackReason != "canonical_pr_changed" {
		t.Fatalf("changed PR plan = %+v", got)
	}

	input = eligiblePlanInput(current, baseline)
	input.IncrementalEnabled = true
	changedSource := *baseline.EvidencePlan
	changedSource.HeadRepository = "fork/repo"
	input.Baseline.EvidencePlan = &changedSource
	if got := SelectReviewPlan(input); got.FallbackReason != "source_repository_changed" {
		t.Fatalf("changed source plan = %+v", got)
	}
}

func eligiblePlanInput(current, baseline domain.ReviewRun) PlanSelectionInput {
	baselineCopy := baseline
	if baseline.EvidencePlan != nil {
		evidence := *baseline.EvidencePlan
		baselineCopy.EvidencePlan = &evidence
	}
	if baseline.ReviewPlan != nil {
		plan := *baseline.ReviewPlan
		baselineCopy.ReviewPlan = &plan
	}
	return PlanSelectionInput{
		Run: current, Evidence: current.EvidencePlan, PolicyHash: "policy-1", QualificationProfile: reviewcontract.QualificationProfileStructuralOnly, Baseline: &baselineCopy,
		BaselineExpected: true, BaselineIsAncestor: true,
		ImpactPlan: testImpactPlan(current, baselineCopy),
	}
}

func testImpactPlan(current, baseline domain.ReviewRun) *domain.ReviewImpactPlan {
	plan := domain.ReviewImpactPlan{
		Version: 1, Algorithm: "go-impact-v1", BaselineRunID: baseline.ID,
		BaselineEvidenceID: baseline.EvidencePlan.EvidenceID, BaselineSHA: baseline.TargetSHA,
		TargetSHA: current.TargetSHA, CurrentEvidenceID: current.EvidencePlan.EvidenceID,
		ChangedPaths: []string{"pkg/changed.go"}, ChangedSymbols: []string{"Changed"},
		ImpactedPaths: []string{}, ContractPaths: []string{}, TestPaths: []string{}, InvariantPaths: []string{},
		SelectedPaths: []string{"pkg/changed.go"}, OutstandingFindingIDs: []string{}, RelevantResolvedIDs: []string{},
		SelectedFileCount: 1, SelectedBytes: 10,
		DeltaPatchSHA256: "sha256:" + strings.Repeat("a", 64), ScopeDigest: "sha256:" + strings.Repeat("b", 64),
	}
	plan.Digest, _ = domain.ReviewImpactPlanDigest(plan)
	return &plan
}

func plannedRun(id, head, base, mergeBase, policy string) domain.ReviewRun {
	run := domain.ReviewRun{
		ID: id, PRURL: "https://github.com/o/r/pull/1", TargetSHA: head,
		Status: domain.ReviewRunComplete,
	}
	run.EvidencePlan = &domain.ReviewEvidencePlan{
		Version: 1, RunID: id, RunPRURL: run.PRURL, PRURL: run.PRURL, Provider: "github", Host: "github.com",
		Repository: "o/r", HeadRepository: "o/r", WorkspaceRepositoryPath: ".", PRNumber: 1,
		BaseSHA: base, MergeBaseSHA: mergeBase, TargetSHA: head, TargetTreeSHA: "tree-" + head,
		ArchiveSHA256: "archive", SnapshotSHA256: "snapshot", PatchSHA256: "patch", EvidenceID: "evidence-" + id,
	}
	run.ReviewPlan = &domain.ReviewPlan{
		Version: 1, Mode: domain.ReviewPlanModeFull, BaseSHA: base, MergeBaseSHA: mergeBase,
		TargetSHA: head, PolicyHash: policy, CoverageOutcome: domain.ReviewPlanCoverageDeclared,
		QualificationProfile: reviewcontract.QualificationProfileStructuralOnly,
	}
	return run
}
