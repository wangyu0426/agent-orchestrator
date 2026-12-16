package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

type acceptedReviewDecisionBasis struct {
	Authority reviewcontract.RunAuthority `json:"Authority"`
	Submitted reviewcontract.Assessment   `json:"Submitted"`
	Record    reviewledger.FullRecord     `json:"Record"`
	Decision  reviewledger.FullDecision   `json:"Decision"`
}

func decodeAcceptedReviewDecisionBasis(encoded string) (acceptedReviewDecisionBasis, bool) {
	var basis acceptedReviewDecisionBasis
	if err := json.Unmarshal([]byte(encoded), &basis); err != nil {
		return acceptedReviewDecisionBasis{}, false
	}
	return basis, true
}

// GetLatestAcceptedReviewBaseline finds the run that produced the ledger's
// current accepted coverage revision. Structural-only baselines retain their
// declared label and qualify only when the required exact-head CI receipts are
// still represented by the append-only trusted receipt store.
func (s *Store) GetLatestAcceptedReviewBaseline(ctx context.Context, ledger reviewledger.Ledger) (domain.ReviewRun, bool, error) {
	if ledger.HoldActive || ledger.Revision < 1 || ledger.PolicyDigest == "" || ledger.Key == (reviewledger.Key{}) {
		return domain.ReviewRun{}, false, nil
	}
	var runID, decisionBasisJSON, targetSHA, submissionPolicyDigest string
	var ledgerRevision, coverageRevision int64
	err := s.readDB.QueryRowContext(ctx, `SELECT s.run_id, t.decision_basis_json, s.ledger_revision, s.coverage_revision, s.target_sha, s.policy_digest
		FROM pr_review_finding_submission s
		JOIN pr_review_finding_transition t
			ON t.provider = s.provider
			AND t.host = s.host
			AND t.repository = s.repository
			AND t.pr_number = s.pr_number
			AND t.ledger_revision = s.ledger_revision
			AND t.ordinal = 0
			AND t.transition = 'assessment'
			AND t.run_id = s.run_id
		JOIN review_run r ON r.id = s.run_id
		WHERE s.provider = ? AND s.host = ? AND s.repository = ? AND s.pr_number = ?
			AND ((s.ledger_revision = ? AND s.target_sha = ?) OR
				(s.coverage_revision = ? AND s.target_sha = ? AND ? != ''))
			AND s.result_status = 'accepted'
			AND s.result_verdict IN ('approved', 'changes_requested')
			AND s.plan_digest != ''
			AND t.head_sha = s.target_sha
			AND r.target_sha = s.target_sha
			AND r.status IN ('complete', 'delivered')
			AND r.verdict = s.result_verdict
			AND json_valid(r.review_evidence_json) = 1
			AND json_extract(r.review_evidence_json, '$.strictPlanDigest') = s.plan_digest
			AND json_valid(t.decision_basis_json) = 1
			AND json_extract(t.decision_basis_json, '$.Authority.planDigest') = s.plan_digest
			AND json_extract(t.decision_basis_json, '$.Record.Scope') = 'full'
			AND json_extract(t.decision_basis_json, '$.Record.QualificationVersion') = 1
			AND COALESCE(json_extract(t.decision_basis_json, '$.Record.QualificationDigest'), '') != ''
			AND json_extract(t.decision_basis_json, '$.Record.PolicyDigest') = s.policy_digest
			AND (
				(json_type(t.decision_basis_json, '$.Record.VerifiedCoverage') = 'array'
					AND json_array_length(t.decision_basis_json, '$.Record.VerifiedCoverage') > 0)
				OR (COALESCE(json_extract(t.decision_basis_json, '$.Authority.qualificationProfile'), '') = 'structural_only'
					AND COALESCE(json_array_length(t.decision_basis_json, '$.Authority.requiredReceiptRequirements'), 0) = 0
					AND COALESCE(json_array_length(t.decision_basis_json, '$.Record.VerifiedCoverage'), 0) = 0)
			)
			AND COALESCE(json_array_length(t.decision_basis_json, '$.Record.HoldReasons'), 0) = 0
			AND json_extract(t.decision_basis_json, '$.Decision.Verdict') = s.result_verdict
		ORDER BY CASE WHEN s.ledger_revision = ? AND s.target_sha = ? THEN 0 ELSE 1 END,
			s.ledger_revision DESC, s.run_id DESC LIMIT 1`,
		ledger.Key.Provider, ledger.Key.Host, ledger.Key.Repository, ledger.Key.Number,
		ledger.Revision, ledger.TargetSHA, ledger.CoverageRevision, ledger.VerifiedCoverageHeadSHA, ledger.VerifiedCoverageHeadSHA,
		ledger.Revision, ledger.TargetSHA).Scan(&runID, &decisionBasisJSON, &ledgerRevision, &coverageRevision, &targetSHA, &submissionPolicyDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReviewRun{}, false, nil
	}
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("find accepted review baseline: %w", err)
	}
	run, found, err := s.GetReviewRun(ctx, runID)
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("load accepted review baseline %s: %w", runID, err)
	}
	if !found {
		return domain.ReviewRun{}, false, fmt.Errorf("accepted review baseline %s is missing", runID)
	}
	basis, validBasis := decodeAcceptedReviewDecisionBasis(decisionBasisJSON)
	if !validBasis || !validAcceptedReviewBaseline(run, basis, submissionPolicyDigest) {
		return domain.ReviewRun{}, false, nil
	}
	profile := reviewcontract.EffectiveQualificationProfile(basis.Authority.QualificationProfile)
	switch profile {
	case reviewcontract.QualificationProfileReceiptQualified:
		if ledger.VerifiedCoverageHeadSHA != run.TargetSHA || targetSHA != ledger.VerifiedCoverageHeadSHA ||
			coverageRevision != ledger.CoverageRevision || run.ReviewPlan != nil && run.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageComplete {
			return domain.ReviewRun{}, false, nil
		}
	case reviewcontract.QualificationProfileStructuralOnly:
		if ledgerRevision != ledger.Revision || targetSHA != ledger.TargetSHA || run.ReviewPlan == nil || run.ReviewPlan.CoverageOutcome != domain.ReviewPlanCoverageDeclared ||
			!s.structuralBaselineReceiptsValid(ctx, run, basis) {
			return domain.ReviewRun{}, false, nil
		}
	default:
		return domain.ReviewRun{}, false, nil
	}
	return run, true, nil
}

func validAcceptedReviewBaseline(run domain.ReviewRun, basis acceptedReviewDecisionBasis, submissionPolicyDigest string) bool {
	if run.StrictPlanDigest == "" || run.EvidencePlan == nil || !run.EvidencePlan.MatchesRun(run) ||
		run.AssessmentAuthority == nil || run.ReviewPlan == nil ||
		basis.Authority.RunID != run.ID || basis.Authority.TargetSHA != run.TargetSHA || basis.Authority.PlanDigest != run.StrictPlanDigest ||
		reviewcontract.EffectiveQualificationProfile(run.AssessmentAuthority.QualificationProfile) != reviewcontract.EffectiveQualificationProfile(basis.Authority.QualificationProfile) ||
		reviewcontract.EffectiveQualificationProfile(run.ReviewPlan.QualificationProfile) != reviewcontract.EffectiveQualificationProfile(basis.Authority.QualificationProfile) ||
		basis.Record.Scope != "full" || basis.Record.QualificationVersion != 1 || basis.Record.EvidencePlanID != run.EvidencePlan.EvidenceID ||
		basis.Record.PolicyDigest != submissionPolicyDigest || len(basis.Record.HoldReasons) != 0 || !reviewledger.ValidFullRecordDigest(basis.Record) ||
		basis.Decision.Verdict == "" || basis.Decision.Verdict != run.Verdict ||
		basis.Submitted.RunID != run.ID || basis.Submitted.TargetSHA != run.TargetSHA || basis.Submitted.PlanDigest != run.StrictPlanDigest {
		return false
	}
	policyPin, err := basis.Authority.Policy.Pin()
	if err != nil || policyPin.Digest != submissionPolicyDigest || run.ReviewPlan.PolicyHash != submissionPolicyDigest || basis.Submitted.Policy.Digest != submissionPolicyDigest {
		return false
	}
	assessmentJSON, err := json.Marshal(basis.Submitted)
	if err != nil || basis.Record.VerifiedAssessment != reviewcontract.TextDigest(string(assessmentJSON)) {
		return false
	}
	profile := reviewcontract.EffectiveQualificationProfile(basis.Authority.QualificationProfile)
	if reviewcontract.EffectiveQualificationProfile(basis.Record.QualificationProfile) != profile {
		return false
	}
	if profile == reviewcontract.QualificationProfileStructuralOnly {
		return run.ReviewPlan.CoverageOutcome == domain.ReviewPlanCoverageDeclared
	}
	return run.ReviewPlan.CoverageOutcome == domain.ReviewPlanCoverageComplete
}

func (s *Store) structuralBaselineReceiptsValid(ctx context.Context, run domain.ReviewRun, basis acceptedReviewDecisionBasis) bool {
	requirements := basis.Authority.RequiredReceiptRequirements
	if len(basis.Authority.RequiredCoverage) == 0 || basis.Record.DeclaredCoverage == nil {
		return false
	}
	declared := stringSet(basis.Record.DeclaredCoverage)
	verified := stringSet(basis.Record.VerifiedCoverage)
	for _, coverageID := range basis.Authority.RequiredCoverage {
		if !declared[coverageID] {
			return false
		}
	}

	assessmentEvidence := make(map[string]reviewcontract.EvidenceReference, len(basis.Submitted.Evidence))
	for _, ref := range basis.Submitted.Evidence {
		assessmentEvidence[ref.ID] = ref
	}
	qualifiedEvidence := make(map[string]string, len(basis.Record.VerifiedEvidence))
	for _, evidence := range basis.Record.VerifiedEvidence {
		qualifiedEvidence[evidence.ID] = evidence.Digest
	}
	receipts, err := s.ListTrustedReviewReceiptsByRun(ctx, run.ID)
	if err != nil {
		return false
	}
	for _, requirement := range requirements {
		if requirement.ProducerID == "" || requirement.ProducerKind == "" || len(requirement.Coverage) == 0 {
			return false
		}
		for _, coverageID := range requirement.Coverage {
			if !verified[coverageID] || !declared[coverageID] {
				return false
			}
			unitFound := false
			for _, unit := range basis.Submitted.Coverage {
				if unit.ID == coverageID && unit.Status == reviewcontract.CoverageChecked {
					unitFound = true
					break
				}
			}
			if !unitFound {
				return false
			}
			receiptFound := false
			for _, ref := range assessmentEvidence {
				if ref.Kind != reviewcontract.EvidenceReceipt || ref.HeadSHA != run.TargetSHA || ref.ProducerID != requirement.ProducerID || ref.ReceiptSHA256 == "" {
					continue
				}
				refJSON, marshalErr := json.Marshal(ref)
				qualifiedDigest, ok := qualifiedEvidence[ref.ID]
				if marshalErr != nil || !ok || qualifiedDigest != reviewcontract.TextDigest(string(refJSON)) {
					continue
				}
				for _, receipt := range receipts {
					var receiptCoverage, receiptEvidence []string
					if json.Unmarshal([]byte(receipt.CoverageUnitIDsJSON), &receiptCoverage) != nil ||
						json.Unmarshal([]byte(receipt.EvidenceIDsJSON), &receiptEvidence) != nil {
						continue
					}
					if receipt.RunID == run.ID && receipt.Provider == run.EvidencePlan.Provider && receipt.Host == run.EvidencePlan.Host &&
						receipt.Repository == run.EvidencePlan.Repository && receipt.PRNumber == run.EvidencePlan.PRNumber && receipt.PRURL == run.PRURL &&
						receipt.BaseSHA == run.EvidencePlan.BaseSHA && receipt.TargetSHA == run.TargetSHA &&
						receipt.PlanDigest == run.StrictPlanDigest && receipt.PolicyDigest == basis.Submitted.Policy.Digest &&
						receipt.EvidencePlanID == run.EvidencePlan.EvidenceID && receipt.ProducerID == requirement.ProducerID &&
						receipt.ProducerKind == requirement.ProducerKind && receipt.SourceKind == "github_checks" &&
						receipt.ReceiptSHA256 == ref.ReceiptSHA256 && receipt.SubjectSHA256 == ref.SubjectSHA256 &&
						containsReviewString(receiptCoverage, coverageID) && containsReviewString(receiptEvidence, ref.ID) {
						receiptFound = true
						break
					}
				}
				if receiptFound {
					break
				}
			}
			if !receiptFound {
				return false
			}
		}
	}
	return true
}

func stringSet(values []string) map[string]bool {
	result := make(map[string]bool, len(values))
	for _, value := range values {
		result[value] = true
	}
	return result
}

func containsReviewString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
