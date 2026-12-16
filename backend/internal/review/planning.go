package review

import (
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

// PlanSelectionInput contains only server-observed evidence. Reviewer output is
// never used to select or widen a plan.
type PlanSelectionInput struct {
	Run                  domain.ReviewRun
	Evidence             *domain.ReviewEvidencePlan
	PolicyHash           string
	QualificationProfile reviewcontract.QualificationProfile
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
	ImpactPlan           *domain.ReviewImpactPlan
	ImpactFallbackReason string
}

// SelectReviewPlan chooses a deterministic review mode. Incremental selection
// remains default-off and production callers enable it only for the explicitly
// opted-in bounded structural-only cohort.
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
		if in.Baseline.ReviewPlan != nil {
			plan.BaselineQualificationProfile = reviewcontract.EffectiveQualificationProfile(in.Baseline.ReviewPlan.QualificationProfile)
			plan.BaselineCoverageOutcome = in.Baseline.ReviewPlan.CoverageOutcome
		}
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
		!incrementalBaselineCoverageEligible(*baseline.ReviewPlan, in.QualificationProfile) ||
		!baseline.EvidencePlan.MatchesRun(*baseline) || !reviewPlanMatchesEvidence(*baseline.ReviewPlan, *baseline.EvidencePlan) {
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
	if in.Evidence.GitlinksSHA256 != baseline.EvidencePlan.GitlinksSHA256 {
		return fallback("gitlinks_changed")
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
	if reviewcontract.EffectiveQualificationProfile(in.QualificationProfile) != reviewcontract.QualificationProfileStructuralOnly ||
		reviewcontract.EffectiveQualificationProfile(baseline.ReviewPlan.QualificationProfile) != reviewcontract.QualificationProfileStructuralOnly {
		return fallback("incremental_profile_not_enabled")
	}
	if in.ImpactFallbackReason != "" {
		return fallback(in.ImpactFallbackReason)
	}
	if in.ImpactPlan == nil {
		return fallback("impact_plan_unavailable")
	}
	if !domain.ValidReviewImpactPlan(*in.ImpactPlan) || in.ImpactPlan.BaselineRunID != baseline.ID ||
		in.ImpactPlan.BaselineEvidenceID != baseline.EvidencePlan.EvidenceID || in.ImpactPlan.BaselineSHA != baseline.TargetSHA ||
		in.ImpactPlan.CurrentEvidenceID != in.Evidence.EvidenceID || in.ImpactPlan.TargetSHA != in.Run.TargetSHA {
		return fallback("impact_plan_stale")
	}
	plan.Mode = domain.ReviewPlanModeIncremental
	plan.Impact = in.ImpactPlan
	return plan
}

func incrementalBaselineCandidate(current, baseline domain.ReviewRun, policyHash string, profile reviewcontract.QualificationProfile) bool {
	if current.EvidencePlan == nil || !current.EvidencePlan.MatchesRun(current) ||
		(baseline.Status != domain.ReviewRunComplete && baseline.Status != domain.ReviewRunDelivered) || baseline.EvidencePlan == nil ||
		!baseline.EvidencePlan.MatchesRun(baseline) || baseline.ReviewPlan == nil ||
		!incrementalBaselineCoverageEligible(*baseline.ReviewPlan, profile) ||
		!reviewPlanMatchesEvidence(*baseline.ReviewPlan, *baseline.EvidencePlan) ||
		baseline.ReviewPlan.PolicyHash != policyHash || baseline.EvidencePlan.BaseSHA != current.EvidencePlan.BaseSHA ||
		baseline.EvidencePlan.MergeBaseSHA != current.EvidencePlan.MergeBaseSHA {
		return false
	}
	return sameCanonicalReviewPlanPR(current.EvidencePlan, baseline.EvidencePlan) &&
		strings.EqualFold(current.EvidencePlan.HeadRepository, baseline.EvidencePlan.HeadRepository) &&
		strings.EqualFold(current.EvidencePlan.WorkspaceRepositoryPath, baseline.EvidencePlan.WorkspaceRepositoryPath) &&
		current.EvidencePlan.GitlinksSHA256 == baseline.EvidencePlan.GitlinksSHA256
}

func incrementalBaselineCoverageEligible(plan domain.ReviewPlan, profile reviewcontract.QualificationProfile) bool {
	if reviewcontract.EffectiveQualificationProfile(plan.QualificationProfile) != reviewcontract.EffectiveQualificationProfile(profile) {
		return false
	}
	switch reviewcontract.EffectiveQualificationProfile(profile) {
	case reviewcontract.QualificationProfileReceiptQualified:
		return plan.CoverageOutcome == domain.ReviewPlanCoverageComplete
	case reviewcontract.QualificationProfileStructuralOnly:
		return plan.CoverageOutcome == domain.ReviewPlanCoverageDeclared
	default:
		return false
	}
}

func reviewPlanMatchesEvidence(plan domain.ReviewPlan, evidence domain.ReviewEvidencePlan) bool {
	return plan.BaseSHA == evidence.BaseSHA && plan.MergeBaseSHA == evidence.MergeBaseSHA &&
		plan.TargetSHA == evidence.TargetSHA
}

func impactPriorAuthority(ledger reviewledger.Ledger, active []reviewcontract.PriorFindingAuthority, resolvedIDs []string) []reviewcontract.PriorFindingAuthority {
	byID := make(map[string]reviewcontract.PriorFindingAuthority, len(active)+len(resolvedIDs))
	for _, prior := range active {
		byID[prior.ID] = prior
	}
	for _, id := range resolvedIDs {
		finding, ok := ledger.Findings[id]
		if !ok || finding.State != reviewledger.StateResolved {
			continue
		}
		byID[id] = reviewcontract.PriorFindingAuthority{ID: id, Disposition: finding.Disposition, RuleID: finding.RuleID}
	}
	result := make([]reviewcontract.PriorFindingAuthority, 0, len(byID))
	for _, prior := range byID {
		result = append(result, prior)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

func sameCanonicalReviewPlanPR(left, right *domain.ReviewEvidencePlan) bool {
	if left == nil || right == nil {
		return false
	}
	leftPR, leftErr := domain.ParseChangeRequestURL(left.PRURL)
	rightPR, rightErr := domain.ParseChangeRequestURL(right.PRURL)
	return leftErr == nil && rightErr == nil && leftPR.Key() == rightPR.Key()
}
