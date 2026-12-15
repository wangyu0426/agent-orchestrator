package review

import (
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// PlanSelectionInput contains only server-observed evidence. Reviewer output is
// never used to select or widen a plan.
type PlanSelectionInput struct {
	Run                  domain.ReviewRun
	Evidence             *domain.ReviewEvidencePlan
	PolicyHash           string
	Baseline             *domain.ReviewRun
	BaselineExpected     bool
	BaselineLookupFailed bool
	OutstandingHold      bool
	IncrementalEnabled   bool
	ExplicitFull         bool
	BaselineIsAncestor   bool
	MissingObjects       bool
	CrossCutting         bool
	ImpactUncertain      bool
}

// SelectReviewPlan chooses a deterministic review mode. Incremental selection
// is available to the planner for qualification tests, but production callers
// keep it disabled until owner-approved evidence qualifies impact selection.
func SelectReviewPlan(in PlanSelectionInput) domain.ReviewPlan {
	plan := domain.ReviewPlan{
		Version:         1,
		Mode:            domain.ReviewPlanModeFull,
		PolicyHash:      in.PolicyHash,
		CoverageOutcome: domain.ReviewPlanCoveragePending,
	}
	if in.Evidence != nil {
		plan.BaseSHA = in.Evidence.BaseSHA
		plan.MergeBaseSHA = in.Evidence.MergeBaseSHA
		plan.TargetSHA = in.Evidence.TargetSHA
	}
	fallback := func(reason string) domain.ReviewPlan {
		plan.Mode = domain.ReviewPlanModeFullFallback
		plan.FallbackReason = reason
		return plan
	}
	if in.Baseline != nil {
		plan.BaselineRunID = in.Baseline.ID
		plan.BaselineSHA = in.Baseline.TargetSHA
	}
	if in.Evidence == nil || !in.Evidence.MatchesRun(in.Run) {
		return fallback("current_evidence_untrusted")
	}
	if strings.TrimSpace(in.PolicyHash) == "" {
		return fallback("policy_unavailable")
	}
	if in.ExplicitFull {
		return fallback("operator_requested_full")
	}
	if in.OutstandingHold {
		return fallback("existing_hold")
	}
	if in.BaselineLookupFailed {
		return fallback("baseline_lookup_failed")
	}
	if in.Baseline == nil {
		if in.BaselineExpected {
			return fallback("baseline_unavailable")
		}
		return plan
	}
	baseline := in.Baseline
	if baseline.Status != domain.ReviewRunComplete && baseline.Status != domain.ReviewRunDelivered {
		return fallback("baseline_run_incomplete")
	}
	if baseline.ReviewPlan == nil || baseline.EvidencePlan == nil ||
		baseline.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageComplete ||
		!baseline.EvidencePlan.MatchesRun(*baseline) {
		return fallback("baseline_coverage_untrusted")
	}
	if baseline.ReviewPlan.Mode != domain.ReviewPlanModeFull && baseline.ReviewPlan.Mode != domain.ReviewPlanModeFullFallback && baseline.ReviewPlan.Mode != domain.ReviewPlanModeIncremental {
		return fallback("baseline_plan_untrusted")
	}
	if !sameCanonicalReviewPlanPR(in.Evidence, baseline.EvidencePlan) {
		return fallback("canonical_pr_changed")
	}
	if !strings.EqualFold(in.Evidence.HeadRepository, baseline.EvidencePlan.HeadRepository) ||
		!strings.EqualFold(in.Evidence.WorkspaceRepositoryPath, baseline.EvidencePlan.WorkspaceRepositoryPath) {
		return fallback("source_repository_changed")
	}
	if baseline.ReviewPlan.PolicyHash == "" || baseline.ReviewPlan.PolicyHash != in.PolicyHash {
		return fallback("policy_changed")
	}
	if in.Evidence.BaseSHA != baseline.EvidencePlan.BaseSHA {
		return fallback("base_changed")
	}
	if in.Evidence.MergeBaseSHA != baseline.EvidencePlan.MergeBaseSHA {
		return fallback("merge_base_changed")
	}
	if in.MissingObjects {
		return fallback("missing_objects")
	}
	if in.ImpactUncertain {
		return fallback("impact_uncertain")
	}
	if !in.BaselineIsAncestor {
		return fallback("baseline_not_ancestor")
	}
	if in.CrossCutting {
		return fallback("cross_cutting_change")
	}
	if !in.IncrementalEnabled {
		return fallback("incremental_selection_disabled")
	}
	plan.Mode = domain.ReviewPlanModeIncremental
	return plan
}

func sameCanonicalReviewPlanPR(left, right *domain.ReviewEvidencePlan) bool {
	if left == nil || right == nil {
		return false
	}
	leftPR, leftErr := domain.ParseChangeRequestURL(left.PRURL)
	rightPR, rightErr := domain.ParseChangeRequestURL(right.PRURL)
	return leftErr == nil && rightErr == nil && leftPR.Key() == rightPR.Key()
}
