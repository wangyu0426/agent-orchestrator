package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// Older readers see no valid top-level evidence plan and refuse submission.
type strictEvidence struct {
	StrictPlanDigest         string                       `json:"strictPlanDigest"`
	StrictAuthorityPinDigest string                       `json:"strictAuthorityPinDigest,omitempty"`
	Plan                     *domain.ReviewEvidencePlan   `json:"fullEvidence"`
	ReviewPlan               *domain.ReviewPlan           `json:"reviewPlan,omitempty"`
	Authority                *reviewcontract.RunAuthority `json:"assessmentAuthority,omitempty"`
}

// nativeEvidence is the envelope of an ordinary native run's scope plan. It
// shares the fullEvidence/reviewPlan keys with strictEvidence but never has a
// strict marker.
type nativeEvidence struct {
	Plan       *domain.ReviewEvidencePlan `json:"fullEvidence"`
	ReviewPlan *domain.ReviewPlan         `json:"reviewPlan,omitempty"`
}

func reviewEvidenceJSON(run domain.ReviewRun) (string, error) {
	if run.EvidencePlan == nil {
		if run.StrictPlanDigest != "" || run.AssessmentAuthority != nil || run.ReviewPlan != nil {
			return "", fmt.Errorf("strict review run %s has no immutable evidence plan", run.ID)
		}
		return "", nil
	}
	if run.ReviewPlan != nil {
		if err := validateReviewPlan(run); err != nil {
			return "", err
		}
	}
	var value any = run.EvidencePlan
	if authority := run.AssessmentAuthority; authority != nil {
		if run.StrictPlanDigest == "" || authority.Mode != reviewcontract.RunModeStrict || authority.RunID != run.ID ||
			authority.TargetSHA != run.TargetSHA || authority.PlanDigest != run.StrictPlanDigest {
			return "", fmt.Errorf("strict review run %s has mismatched assessment authority", run.ID)
		}
		if !run.EvidencePlan.MatchesRun(run) {
			return "", fmt.Errorf("strict review run %s has a mismatched immutable evidence plan", run.ID)
		}
		value = strictEvidence{StrictPlanDigest: run.StrictPlanDigest, Plan: run.EvidencePlan, ReviewPlan: run.ReviewPlan, Authority: authority}
	} else if run.StrictPlanDigest != "" {
		// Keep the pre-assessment strict evidence envelope readable for
		// existing qualifier flows. New typed ingress requires persisted
		// AssessmentAuthority and fails closed when it is absent.
		value = strictEvidence{StrictPlanDigest: run.StrictPlanDigest, Plan: run.EvidencePlan, ReviewPlan: run.ReviewPlan}
	} else if run.ReviewPlan != nil && run.ReviewPlan.Native != nil {
		// Native envelopes must not carry a strictPlanDigest key at all: strict
		// continuity and round-budget queries treat the key's presence as strict.
		value = nativeEvidence{Plan: run.EvidencePlan, ReviewPlan: run.ReviewPlan}
	} else if run.ReviewPlan != nil {
		value = strictEvidence{Plan: run.EvidencePlan, ReviewPlan: run.ReviewPlan}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode review evidence for run %s: %w", run.ID, err)
	}
	return string(encoded), nil
}

func validateReviewPlan(run domain.ReviewRun) error {
	plan, evidence := run.ReviewPlan, run.EvidencePlan
	if plan == nil || evidence == nil || plan.Version != 1 || plan.Mode == "" ||
		plan.BaseSHA != evidence.BaseSHA || plan.MergeBaseSHA != evidence.MergeBaseSHA || plan.TargetSHA != evidence.TargetSHA ||
		plan.CoverageOutcome == "" || !evidence.MatchesRun(run) ||
		(plan.BaselineRunID == "") != (plan.BaselineSHA == "") {
		return fmt.Errorf("review run %s has an incomplete review plan", run.ID)
	}
	switch plan.Mode {
	case domain.ReviewPlanModeFull:
		if plan.FallbackReason != "" || plan.Impact != nil {
			return fmt.Errorf("review run %s has a fallback reason for a full plan", run.ID)
		}
	case domain.ReviewPlanModeIncremental:
		if plan.BaselineRunID == "" || plan.BaselineSHA == "" || plan.FallbackReason != "" || plan.Impact == nil ||
			!domain.ValidReviewImpactPlan(*plan.Impact) || plan.Impact.BaselineRunID != plan.BaselineRunID ||
			plan.Impact.BaselineSHA != plan.BaselineSHA || plan.Impact.TargetSHA != evidence.TargetSHA ||
			plan.Impact.CurrentEvidenceID != evidence.EvidenceID {
			return fmt.Errorf("review run %s has an incomplete incremental plan", run.ID)
		}
	case domain.ReviewPlanModeFullFallback:
		if plan.FallbackReason == "" || plan.Impact != nil {
			return fmt.Errorf("review run %s has no full-fallback reason", run.ID)
		}
	default:
		return fmt.Errorf("review run %s has an unknown review-plan mode", run.ID)
	}
	switch plan.CoverageOutcome {
	case domain.ReviewPlanCoveragePending, domain.ReviewPlanCoverageComplete, domain.ReviewPlanCoverageDeclared, domain.ReviewPlanCoverageRecorded, domain.ReviewPlanCoverageHeld,
		domain.ReviewPlanCoverageUnqualified, domain.ReviewPlanCoverageFailed, domain.ReviewPlanCoverageCancelled:
	default:
		return fmt.Errorf("review run %s has an unknown coverage outcome", run.ID)
	}
	if plan.Native != nil {
		if run.StrictPlanDigest != "" || run.AssessmentAuthority != nil || plan.QualificationProfile != "" {
			return fmt.Errorf("review run %s mixes native and strict review plans", run.ID)
		}
		if err := validateNativePlan(run); err != nil {
			return err
		}
	}
	if plan.CoverageOutcome == domain.ReviewPlanCoverageRecorded && plan.Native == nil {
		return fmt.Errorf("review run %s records native coverage without a native plan", run.ID)
	}
	if run.StrictPlanDigest != "" {
		if run.AssessmentAuthority == nil || plan.PolicyHash == "" {
			return fmt.Errorf("strict review run %s has no review-plan policy authority", run.ID)
		}
		profile := reviewcontract.EffectiveQualificationProfile(run.AssessmentAuthority.QualificationProfile)
		if !reviewcontract.ValidQualificationProfile(profile) || reviewcontract.EffectiveQualificationProfile(plan.QualificationProfile) != profile {
			return fmt.Errorf("strict review run %s has a mismatched qualification profile", run.ID)
		}
		if _, err := run.AssessmentAuthority.ReviewerContext(); err != nil {
			return fmt.Errorf("strict review run %s has an invalid qualification authority: %w", run.ID, err)
		}
		pin, err := run.AssessmentAuthority.Policy.Pin()
		if err != nil || pin.Digest != plan.PolicyHash {
			return fmt.Errorf("strict review run %s has a mismatched review-plan policy hash", run.ID)
		}
		if plan.Mode == domain.ReviewPlanModeIncremental {
			if run.AssessmentAuthority == nil {
				return fmt.Errorf("strict incremental review run %s has no assessment authority", run.ID)
			}
			expected := append(append([]string{}, plan.Impact.OutstandingFindingIDs...), plan.Impact.RelevantResolvedIDs...)
			actual := make([]string, 0, len(run.AssessmentAuthority.PriorFindings))
			for _, finding := range run.AssessmentAuthority.PriorFindings {
				actual = append(actual, finding.ID)
			}
			sort.Strings(expected)
			sort.Strings(actual)
			if !sameReviewIDSlice(expected, actual) {
				return fmt.Errorf("strict incremental review run %s has mismatched prior finding authority", run.ID)
			}
		}
	}
	return nil
}

func sameReviewIDSlice(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func persistReviewPlanOutcomeTx(ctx context.Context, tx *sql.Tx, run domain.ReviewRun, outcome domain.ReviewPlanCoverageOutcome) error {
	if run.ReviewPlan == nil {
		return nil
	}
	run.ReviewPlan.CoverageOutcome = outcome
	evidenceJSON, err := reviewEvidenceJSON(run)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE review_run SET review_evidence_json = ? WHERE id = ?`, evidenceJSON, run.ID)
	if err != nil {
		return fmt.Errorf("persist review plan outcome: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check persisted review plan outcome: %w", err)
	}
	if updated != 1 {
		return fmt.Errorf("review run %s disappeared while recording plan outcome", run.ID)
	}
	return nil
}

func unqualifiedPlanOutcome(status domain.ReviewRunStatus) domain.ReviewPlanCoverageOutcome {
	switch status {
	case domain.ReviewRunFailed:
		return domain.ReviewPlanCoverageFailed
	case domain.ReviewRunCancelled:
		return domain.ReviewPlanCoverageCancelled
	case domain.ReviewRunComplete, domain.ReviewRunDelivered:
		return domain.ReviewPlanCoverageUnqualified
	default:
		return domain.ReviewPlanCoveragePending
	}
}

func persistReviewPlanOutcomesForRunsTx(ctx context.Context, tx *sql.Tx, q *gen.Queries, ids []string, status domain.ReviewRunStatus) error {
	for _, id := range ids {
		row, err := q.GetReviewRun(ctx, id)
		if err != nil {
			return fmt.Errorf("load terminated review run %s: %w", id, err)
		}
		run := reviewRunFromRow(row)
		if run.ReviewPlan == nil {
			continue
		}
		if err := persistReviewPlanOutcomeTx(ctx, tx, run, unqualifiedPlanOutcome(status)); err != nil {
			return err
		}
	}
	return nil
}

func reviewRunIDsTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

func fullUsage(ctx context.Context, tx *sql.Tx, run domain.ReviewRun, k reviewledger.Key) (reviewledger.Usage, error) {
	var u reviewledger.Usage
	err := tx.QueryRowContext(ctx, `SELECT effective_limit-rounds_used FROM pr_review_round_budget b JOIN pr ON pr.url=b.pr_url
 WHERE pr.url=? AND pr.session_id=? AND pr.pr_state IN ('open','draft') AND pr.head_sha=? AND active_run_id=? AND active_head_sha=pr.head_sha AND exhausted=0`, run.PRURL, run.SessionID, run.TargetSHA, run.ID).Scan(&u.RoundsLeft)
	if err != nil {
		return u, fmt.Errorf("%w: missing current round reservation: %w", reviewledger.ErrStale, err)
	}
	err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE allowance_id='late-packet'),count(*) FILTER(WHERE allowance_id='late-id'),
 count(*) FILTER(WHERE allowance_id='initial-packet'),count(*) FILTER(WHERE allowance_id='initial-id')
 FROM pr_review_finding_admission WHERE provider=? AND host=? AND repository=? AND pr_number=?`, k.Provider, k.Host, k.Repository, k.Number).Scan(&u.LatePackets, &u.LateIDs, &u.InitialPackets, &u.InitialIDs)
	return u, err
}

func commitFull(ctx context.Context, tx *sql.Tx, q *gen.Queries, run domain.ReviewRun, p reviewledger.Prepared, in reviewledger.CommitInput, u reviewledger.Usage) error {
	d, k := p.Decision, p.Key
	run.GithubReviewExpectedActor, run.GithubReviewPRAuthor = in.Full.Reviewer, in.Full.Author
	if run.GithubReviewExpectedActor == "" || run.GithubReviewPRAuthor == "" || strings.EqualFold(strings.TrimSuffix(in.Full.Reviewer, "[bot]"), strings.TrimSuffix(in.Full.Author, "[bot]")) {
		return reviewledger.ErrInvalid
	}
	run.Verdict, run.Body = d.Verdict, d.Summary
	run.GithubReviewEvent, run.WorkerHandoff = "APPROVE", "not_required"
	if d.Verdict == domain.VerdictChangesRequested {
		run.GithubReviewEvent, run.WorkerHandoff = "REQUEST_CHANGES", "disabled"
		if u.RoundsLeft == 1 {
			run.WorkerHandoff = "round_limit_exhausted"
		} else if d.Feedback != "" {
			run.WorkerHandoff = "pending"
		}
	}
	fingerprint := reviewledger.FullFingerprint(run, d.Feedback)
	n, err := q.CommitNativeReviewVerdict(ctx, gen.CommitNativeReviewVerdictParams{ID: run.ID, Verdict: run.Verdict, Body: run.Body, Fingerprint: fingerprint, GithubReviewEvent: run.GithubReviewEvent, GithubReviewComments: "[]", GithubReviewExpectedActor: in.Full.Reviewer, GithubReviewPRAuthor: in.Full.Author, AutoInjectReview: in.AutoInjectReview, WorkerHandoff: run.WorkerHandoff})
	if err != nil {
		return err
	}
	if n != 1 {
		return reviewledger.ErrStale
	}
	if err := recordAutomaticReviewVerdictTx(ctx, tx, run, domain.ReviewRunComplete, run.Verdict); err != nil {
		return err
	}
	// Admitted repairs spend allowances even when worker delivery is disabled or exhausted.
	limits := in.Authority.Policy.PerPRAllowances
	for _, group := range []struct {
		name                 string
		ids                  []string
		packets, count       int
		packetLimit, idLimit *int
	}{
		{"late", d.LateIDs, u.LatePackets, u.LateIDs, limits.LateRepairPackets, limits.LateRepairFindingIDs},
		{"initial", d.InitialIDs, u.InitialPackets, u.InitialIDs, limits.InitialPackets, limits.InitialFindings},
	} {
		if len(group.ids) == 0 {
			continue
		}
		for i, id := range append([]string{""}, group.ids...) {
			name, ordinal, limit := group.name+"-id", group.count+i, group.idLimit
			if i == 0 {
				name, ordinal, limit = group.name+"-packet", group.packets+1, group.packetLimit
			}
			bound := math.MaxInt
			if limit != nil {
				bound = *limit
			}
			digest := reviewledger.DigestPayload([]byte(fingerprint + id))
			_, err = tx.ExecContext(ctx, `INSERT INTO pr_review_finding_admission(reservation_id,provider,host,repository,pr_number,allowance_id,ordinal,configured_limit,run_id,target_sha,policy_owner_id,policy_revision,policy_digest,packet_digest,state,ledger_revision) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,'reserved',?)`, name+"-"+digest, k.Provider, k.Host, k.Repository, k.Number, name, ordinal, bound, run.ID, run.TargetSHA, p.PolicyOwnerID, p.PolicyRevision, p.PolicyDigest, digest, p.NextRevision)
			if err != nil {
				return err
			}
		}
	}
	outcome := domain.ReviewPlanCoverageComplete
	if reviewcontract.EffectiveQualificationProfile(in.Authority.QualificationProfile) == reviewcontract.QualificationProfileStructuralOnly {
		outcome = domain.ReviewPlanCoverageDeclared
	}
	return persistReviewPlanOutcomeTx(ctx, tx, run, outcome)
}

// FullReviewFeedback checks the durable decision is still current before either effect.
func (s *Store) FullReviewFeedback(ctx context.Context, run domain.ReviewRun) (string, error) {
	var feedback string
	err := s.readDB.QueryRowContext(ctx, `SELECT json_extract(t.decision_basis_json,'$.Decision.Feedback')
 FROM pr_review_finding_submission s JOIN pr_review_finding_ledger l USING(provider,host,repository,pr_number)
 JOIN pr_review_finding_transition t ON t.run_id=s.run_id AND t.ordinal=0 AND t.ledger_revision=s.ledger_revision
 WHERE s.run_id=? AND l.revision=s.ledger_revision AND l.hold_active=0 AND l.policy_digest=s.policy_digest AND l.plan_digest=? AND l.target_sha=? AND s.result_verdict=?
 AND NOT EXISTS(SELECT 1 FROM pr_review_finding f WHERE f.provider=s.provider AND f.host=s.host
 AND f.repository=s.repository AND f.pr_number=s.pr_number AND f.state='deferred'
 AND (julianday(f.deferral_expires_at) IS NULL OR julianday(f.deferral_expires_at)<=julianday('now')))`, run.ID, run.StrictPlanDigest, run.TargetSHA, run.Verdict).Scan(&feedback)
	if err != nil {
		return "", err
	}
	if run.GithubReviewComments != "[]" || reviewledger.FullFingerprint(run, feedback) != run.GithubReviewRequestFingerprint {
		return "", reviewledger.ErrInvalid
	}
	return feedback, nil
}

// A missing planner after restart must not release an enrolled PR to legacy
// automation. Keep the fence even when the first attempt failed before T2.
func checkStrictContinuity(ctx context.Context, tx *sql.Tx, run domain.ReviewRun) error {
	k, err := reviewledger.CanonicalPR(run.PRURL)
	if err != nil || k.Provider != "github" {
		if run.StrictPlanDigest != "" {
			return reviewledger.ErrInvalid
		}
		return nil
	}
	var held, prior bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT hold_active FROM pr_review_finding_ledger
 WHERE provider=? AND host=? AND repository=? AND pr_number=?),0),
 EXISTS(SELECT 1 FROM review_run WHERE pr_url=? AND review_evidence_json LIKE '%"strictPlanDigest":%')
 OR EXISTS(SELECT 1 FROM pr_review_finding_ledger WHERE provider=? AND host=? AND repository=? AND pr_number=?)
 OR EXISTS(SELECT 1 FROM owner_review_run_authority_pin WHERE pr_url=?)`,
		k.Provider, k.Host, k.Repository, k.Number, run.PRURL, k.Provider, k.Host, k.Repository, k.Number, run.PRURL).Scan(&held, &prior)
	if err != nil {
		return err
	}
	if held || prior && run.StrictPlanDigest == "" {
		return fmt.Errorf("%w: strict review requires current authority and a cleared hold", reviewledger.ErrConflict)
	}
	if run.StrictPlanDigest != "" && (run.EvidencePlan == nil || !run.EvidencePlan.MatchesRun(run)) {
		return reviewledger.ErrInvalid
	}
	return nil
}

func groupFullHold(ctx context.Context, tx *sql.Tx, p reviewledger.Prepared) error {
	var ids []string
	for _, f := range p.Findings {
		switch f.State {
		case reviewledger.StateHeld, reviewledger.StateOpen, reviewledger.StateConfirmed, reviewledger.StateDeferred:
			ids = append(ids, f.ID)
		}
	}
	// Coverage-only holds are already recorded on the assessment.
	if len(ids) == 0 {
		return nil
	}
	current, _, err := loadReviewFindingLedger(ctx, tx, p.Key)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"findingIds": ids, "attention": p.Decision.Attention, "reason": p.HoldReason})
	if err != nil {
		return err
	}
	req, err := reviewledger.PrepareDecisionRequest(current, reviewledger.DecisionRequestInput{ExpectedRevision: p.NextRevision, TargetSHA: p.TargetSHA, PolicyOwnerID: p.PolicyOwnerID, PolicyRevision: p.PolicyRevision, PolicyDigest: p.PolicyDigest, CoverageRevision: current.CoverageRevision, PlanDigest: p.PlanDigest, Payload: payload, DecisionBasisJSON: p.DecisionBasisJSON})
	if err != nil {
		return err
	}
	return writeDecisionRequest(ctx, tx, p.Key, current, req, "full-owner-"+p.RunID)
}

// validateNativePlan checks the immutable shape of an ordinary native plan.
func validateNativePlan(run domain.ReviewRun) error {
	plan := run.ReviewPlan
	native := plan.Native
	if native.Version != 1 || native.Provenance != domain.NativeReviewProvenanceReviewerDeclared ||
		native.ChainDepth < 0 || native.ChainDepth > domain.MaxNativeIncrementalChain ||
		len(native.Carried) > domain.MaxNativeCarriedFindings || plan.PolicyHash == "" {
		return fmt.Errorf("review run %s has an invalid native review plan", run.ID)
	}
	ids := make([]string, 0, len(native.Carried))
	for _, finding := range native.Carried {
		if finding.ID == "" || (finding.Path != "" && finding.Line < 1) {
			return fmt.Errorf("review run %s has an invalid carried finding", run.ID)
		}
		ids = append(ids, finding.ID)
	}
	if plan.Mode == domain.ReviewPlanModeIncremental {
		if native.ChainDepth < 1 {
			return fmt.Errorf("review run %s has an incremental native plan without a baseline chain", run.ID)
		}
		sort.Strings(ids)
		expected := append([]string{}, plan.Impact.OutstandingFindingIDs...)
		sort.Strings(expected)
		if len(plan.Impact.RelevantResolvedIDs) != 0 || !sameReviewIDSlice(ids, expected) {
			return fmt.Errorf("review run %s has mismatched native carried findings", run.ID)
		}
	}
	return nil
}
