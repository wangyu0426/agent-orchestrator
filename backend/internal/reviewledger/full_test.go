package reviewledger

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	c "github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func fullFixture(t *testing.T, late bool) CommitInput {
	t.Helper()
	policy := ledgerTestPolicy()
	one := 1
	policy.PerPRAllowances = c.Allowances{LateRepairPackets: &one, LateRepairFindingIDs: &one}
	auth, run := ledgerTestRun(policy, "run-full", strings.Repeat("a", 40))
	run.TriggerSource = domain.ReviewTriggerAuto
	a := ledgerTestAssessment(t, auth)
	repair := ledgerTestSpan("repair", run.TargetSHA, c.EvidenceRepair, 40)
	a.Evidence = append(a.Evidence, repair)
	auth.Policy.RepairBoundaries = []c.RepairBoundary{{ID: "local", RuleIDs: []c.RuleID{c.RuleAcceptanceViolation}, PathPatterns: []string{repair.Path}, MaxFiles: 1, MaxChangedLines: 10, Verification: "verify boundary"}}
	f := ledgerTestFinding()
	f.RepairAuthorization = c.RepairBounded
	var rev int64
	if late {
		rev = 1
		f.RepairAuthorization = c.RepairLateBounded
	}
	f.RepairScope = &c.RepairScope{Files: []string{repair.Path}, ChangedLines: 2}
	f.RepairBoundaryID = "local"
	f.EvidenceIDs = append(f.EvidenceIDs, repair.ID)
	adv := ledgerTestFinding()
	adv.RuleID, adv.Obligation, adv.AcceptanceClauseID, adv.Disposition = c.RuleCorrectness, c.ObligationOptionalGoal, "", c.ApprovalAdvisory
	adv.Claim = c.SemanticClaim{Title: "Optional polish"}
	a.Findings = []c.Finding{f, adv}
	in := ledgerTestInput(t, auth, run, a, "approved", rev, rev+1)
	in.AutoInjectReview = true
	in.Full = &FullRecord{Scope: "full", At: time.Unix(100, 0).UTC(), Witnesses: []Witness{{Key: "a", Material: true}, {Key: "b"}}}
	return in
}

func pinFull(t *testing.T, in *CommitInput) {
	t.Helper()
	pin, err := in.Authority.Policy.Pin()
	require.NoError(t, err)
	in.Assessment.Policy = pin
	in.CurrentPolicyDigest = pin.Digest
	digest := FullPlanDigest(*in)
	in.Run.StrictPlanDigest, in.Authority.PlanDigest, in.Assessment.PlanDigest = digest, digest, digest
	in.Full.VerifiedAssessment = c.TextDigest(marshalString(in.Assessment))
	in.Full.QualificationVersion = 1
	in.Full.EvidencePlanID = in.Run.EvidencePlan.EvidenceID
	in.Full.PolicyDigest = in.Assessment.Policy.Digest
	in.Full.VerifiedEvidence = make([]EvidenceQualification, 0, len(in.Assessment.Evidence))
	for _, ref := range in.Assessment.Evidence {
		in.Full.VerifiedEvidence = append(in.Full.VerifiedEvidence, EvidenceQualification{ID: ref.ID, Digest: c.TextDigest(marshalString(ref))})
	}
	in.Full.VerifiedCoverage = append([]string(nil), in.Authority.RequiredCoverage...)
	in.Full = ptrFullRecord(SealFullRecord(*in.Full))
}

func ptrFullRecord(record FullRecord) *FullRecord { return &record }

func TestFullAdmission(t *testing.T) {
	for _, level := range []c.Consequence{"S0", "S1", "S2", "S3", "S4"} {
		in := fullFixture(t, false)
		in.Assessment.Findings[0].Consequence = level
		pinFull(t, &in)
		before := marshalString(in)
		p, err := EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 2})
		require.NoError(t, err)
		require.Equal(t, "changes_requested", p.Verdict)
		require.Contains(t, p.Decision.Feedback, p.AssignedIDs[0])
		require.Contains(t, p.Decision.Feedback, "acceptance_violation")
		require.NotContains(t, p.Decision.Feedback, "Optional polish")
		require.Contains(t, p.Decision.Summary, "Optional polish")
		again, err := EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 2})
		require.NoError(t, err)
		require.Equal(t, p, again)
		require.Equal(t, before, marshalString(in))
	}
	in := fullFixture(t, false)
	in.Assessment.Findings = in.Assessment.Findings[1:]
	in.Full.Witnesses = in.Full.Witnesses[1:]
	pinFull(t, &in)
	p, err := EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 1})
	require.NoError(t, err)
	require.Equal(t, "approved", p.Verdict)
	require.Empty(t, p.Decision.Feedback)
}

func TestFullFences(t *testing.T) {
	for _, name := range []string{"late", "spent", "batch", "overflow", "combined", "alias", "disputed", "final", "stale", "policy", "incremental", "invalid", "failed", "omitted", "regression", "downgrade", "unverified", "expired"} {
		t.Run(name, func(t *testing.T) {
			in := fullFixture(t, true)
			l := Ledger{Revision: 1}
			u := Usage{RoundsLeft: 2}
			zero := 0
			switch name {
			case "spent":
				u.LatePackets = 1
			case "batch":
				in.Authority.Policy.PerPRAllowances.LateRepairPackets = nil
			case "overflow":
				in.Authority.Policy.PerPRAllowances.PacketObligations = &zero
			case "combined":
				in.Full.Witnesses[1].CombinedRisk = true
			case "alias":
				in.Full.Witnesses[1].Key = "a"
			case "disputed":
				in.Full.Witnesses[0].Disputed = true
			case "final":
				u.RoundsLeft = 1
			case "stale":
				in.LatestHeadSHA = "old"
			case "policy":
				in.CurrentPolicyRevision = "old"
			case "incremental":
				in.Full.Scope = "impact"
			case "invalid":
				in.Assessment.Findings[0].EvidenceIDs = nil
			case "failed":
				in.Assessment.Completion = c.CompletionFailed
			case "omitted":
				l.Findings = map[string]Finding{"id": {ID: "id", State: StateOpen}}
			case "regression":
				in.Assessment.Findings[0].RuleID = c.RuleRegression
			case "downgrade":
				in.Authority.Mode = c.RunModeLegacy
			case "expired":
				f := &in.Assessment.Findings[1]
				exception := in.Authority.Policy.Deferrals[0]
				f.Deferrability, f.DeferralPolicyID, f.DeferralPredicate, f.Containment, f.AccountableRole, f.DeferralExpiry = c.DeferralAllowed, exception.ID, exception.Predicate, exception.Containment, exception.AccountableRole, exception.ExpiryEvent
				f.Claim.DeferralApplicability = "disabled"
				in.Full.Witnesses[1].ExpiresAt = in.Full.At
			}
			pinFull(t, &in)
			if name == "unverified" {
				in.Assessment.Findings = nil
			}
			p, err := EvaluateFull(l, in, u)
			switch name {
			case "late":
				require.NoError(t, err)
				require.Len(t, p.Decision.LateIDs, 1)
				require.NotEmpty(t, p.Decision.Feedback)
			case "final":
				require.NoError(t, err)
				require.Equal(t, "changes_requested", p.Verdict)
				require.Empty(t, p.Decision.Feedback)
			case "expired", "spent", "batch", "overflow", "combined", "alias", "disputed", "failed":
				require.NoError(t, err)
				require.True(t, p.HoldActive)
				require.Empty(t, p.Verdict)
				require.Empty(t, p.Decision.Feedback)
			default:
				require.Error(t, err)
			}
		})
	}
}

func TestFullRetainedAndReopened(t *testing.T) {
	for _, transition := range []c.PriorTransition{c.PriorRetained, c.PriorReopened} {
		in := fullFixture(t, false)
		in.ExpectedRevision, in.CoverageRevision = 1, 2
		f := &in.Assessment.Findings[0]
		f.PriorID = "stable"
		old := Finding{ID: "stable", RuleID: f.RuleID, Origin: c.OriginFirstPass, Disposition: c.ApprovalBlocking, State: StateOpen, FindingJSON: marshalString(f), LatestHeadSHA: strings.Repeat("b", 40)}
		if transition == c.PriorReopened {
			old.State = StateResolved
			old.ResolutionEvidenceJSON = marshalString(ledgerTestEvidence(old.LatestHeadSHA, 10))
		}
		in.Authority.PriorFindings = []c.PriorFindingAuthority{{ID: old.ID, RuleID: f.RuleID, Disposition: old.Disposition}}
		in.Assessment.Prior = []c.PriorFinding{{ID: old.ID, Transition: transition, EvidenceIDs: []string{"output"}, Reason: "Current witness persists"}}
		pinFull(t, &in)
		p, err := EvaluateFull(Ledger{Revision: 1, Findings: map[string]Finding{old.ID: old}}, in, Usage{RoundsLeft: 2})
		require.NoError(t, err)
		require.Equal(t, []string{"stable"}, p.Decision.IDs)
		require.Contains(t, p.Decision.Feedback, "stable")
	}
}

func TestFullAttentionRequiresVerifiedExposure(t *testing.T) {
	in := fullFixture(t, false)
	f := &in.Assessment.Findings[0]
	f.OwnerAttention, f.Urgency, f.AttentionRuleID = c.AttentionUrgent, c.UrgencyActiveExposure, "active"
	in.Authority.Policy.AttentionRules = []c.AttentionRule{{ID: "active", Level: c.AttentionUrgent, Trigger: "active harm", AccountableRole: "owner", RuleIDs: []c.RuleID{f.RuleID}, RequiredEvidence: []string{c.AttentionEvidenceSourceSpan}}}
	pinFull(t, &in)
	for _, want := range []c.Attention{c.AttentionGrouped, c.AttentionUrgent} {
		in.Full.Witnesses[0].ActiveUncontained = want == c.AttentionUrgent
		in.Full = ptrFullRecord(SealFullRecord(*in.Full))
		p, err := EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 2})
		require.NoError(t, err)
		require.Equal(t, want, p.Decision.Attention)
		require.Empty(t, p.Decision.Feedback)
		require.Empty(t, p.Verdict)
	}
}

func TestFullUrgentAttentionSurvivesOtherQualificationHolds(t *testing.T) {
	in := fullFixture(t, false)
	f := &in.Assessment.Findings[0]
	f.OwnerAttention, f.Urgency, f.AttentionRuleID = c.AttentionUrgent, c.UrgencyActiveExposure, "active"
	in.Authority.Policy.AttentionRules = []c.AttentionRule{{ID: "active", Level: c.AttentionUrgent, Trigger: "active harm", AccountableRole: "owner", RuleIDs: []c.RuleID{f.RuleID}, RequiredEvidence: []string{c.AttentionEvidenceSourceSpan}}}
	pinFull(t, &in)
	in.Full.HoldReasons = []string{"another_evidence_item_is_uncertain"}
	in.Full.Witnesses[0].ActiveUncontained = true
	in.Full = ptrFullRecord(SealFullRecord(*in.Full))

	p, err := EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.True(t, p.HoldActive)
	require.Empty(t, p.Verdict)
	require.Equal(t, c.AttentionUrgent, p.Decision.Attention)
	require.Equal(t, "verified active exposure", p.Decision.Reason)
	require.Empty(t, p.Decision.Feedback)
}

func TestFullRegressionRequiresCoveredBaseline(t *testing.T) {
	in := fullFixture(t, true)
	f := &in.Assessment.Findings[0]
	f.RuleID, f.Obligation, f.AcceptanceClauseID = c.RuleRegression, c.ObligationContract, ""
	in.Authority.Policy.RepairBoundaries[0].RuleIDs = []c.RuleID{c.RuleRegression}
	in.Authority.Policy.PerPRAllowances = c.Allowances{}
	f.RepairAuthorization, f.EvidenceStrength = c.RepairBounded, c.EvidencePairedRegression
	baseline := strings.Repeat("b", 40)
	f.Comparison = &c.ComparisonEvidence{Kind: c.ComparisonStaticPair, BaselineSHA: baseline, TargetSHA: in.Run.TargetSHA, InputSHA256: c.TextDigest("input"), FixtureSHA256: c.TextDigest("fixture"), EnvironmentSHA256: c.TextDigest("env"), OracleSHA256: c.TextDigest("oracle")}
	f.EvidenceIDs = append(f.EvidenceIDs, "before")
	in.Assessment.Evidence = append(in.Assessment.Evidence, ledgerTestSpan("before", baseline, c.EvidenceBranch, 20))
	pinFull(t, &in)
	// Paired evidence alone cannot authorize an ordinary late repair.
	ordinary := in
	ordinary.Full, ordinary.Run.StrictPlanDigest, ordinary.Verdict = nil, "", "changes_requested"
	_, err := Prepare(Ledger{Revision: 1}, ordinary)
	require.ErrorIs(t, err, ErrInvalid)
	require.Equal(t, c.CodeAuthorityMismatch, c.ErrorCode(err))

	l := Ledger{Revision: 1, CoverageRevision: 1, TargetSHA: baseline}
	p, err := EvaluateFull(l, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.NotEmpty(t, p.Decision.Feedback)
	require.Empty(t, p.Decision.LateIDs)
	l.TargetSHA = strings.Repeat("c", 40)
	p, err = EvaluateFull(l, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.True(t, p.HoldActive)
	require.Empty(t, p.Decision.Feedback)
}
