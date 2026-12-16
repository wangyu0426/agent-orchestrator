package reviewledger

import (
	"sort"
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

func useIncrementalFixture(t *testing.T, in *CommitInput, ledger Ledger, resolvedIDs ...string) {
	t.Helper()
	active := make([]string, 0)
	for id, finding := range ledger.Findings {
		switch finding.State {
		case StateOpen, StateHeld, StateConfirmed, StateDeferred:
			active = append(active, id)
		}
	}
	sort.Strings(active)
	sort.Strings(resolvedIDs)
	pin, err := in.Authority.Policy.Pin()
	require.NoError(t, err)
	impact := domain.ReviewImpactPlan{
		Version: 1, Algorithm: "go-impact-v1", BaselineRunID: "covered-run", BaselineEvidenceID: "covered-evidence",
		BaselineSHA: strings.Repeat("b", 40), TargetSHA: in.Run.TargetSHA, CurrentEvidenceID: in.Run.EvidencePlan.EvidenceID,
		ChangedPaths: []string{"backend/internal/reviewledger/ledger.go"}, ChangedSymbols: []string{"Changed"},
		ImpactedPaths: []string{}, ContractPaths: []string{}, TestPaths: []string{}, InvariantPaths: []string{},
		SelectedPaths: []string{"backend/internal/reviewledger/ledger.go"}, OutstandingFindingIDs: active, RelevantResolvedIDs: resolvedIDs,
		SelectedFileCount: 1, SelectedBytes: 100,
		DeltaPatchSHA256: "sha256:" + strings.Repeat("a", 64), ScopeDigest: "sha256:" + strings.Repeat("b", 64),
	}
	impact.Digest, err = domain.ReviewImpactPlanDigest(impact)
	require.NoError(t, err)
	in.Run.ReviewPlan = &domain.ReviewPlan{
		Version: 1, Mode: domain.ReviewPlanModeIncremental, BaselineRunID: impact.BaselineRunID,
		BaselineSHA: impact.BaselineSHA, BaseSHA: in.Run.EvidencePlan.BaseSHA, MergeBaseSHA: in.Run.EvidencePlan.MergeBaseSHA,
		TargetSHA: in.Run.TargetSHA, PolicyHash: pin.Digest, CoverageOutcome: domain.ReviewPlanCoveragePending, Impact: &impact,
	}
}

func TestIncrementalUsesTheSameReducerObligationsAndBudget(t *testing.T) {
	full := fullFixture(t, false)
	pinFull(t, &full)
	fullDecision, err := EvaluateFull(Ledger{}, full, Usage{RoundsLeft: 2})
	require.NoError(t, err)

	bounded := fullFixture(t, false)
	useIncrementalFixture(t, &bounded, Ledger{})
	pinFull(t, &bounded)
	boundedDecision, err := EvaluateFull(Ledger{}, bounded, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.Equal(t, fullDecision.Decision, boundedDecision.Decision)
	require.Equal(t, fullDecision.Verdict, boundedDecision.Verdict)
	require.Equal(t, fullDecision.HoldActive, boundedDecision.HoldActive)

	fullSpent := fullFixture(t, true)
	pinFull(t, &fullSpent)
	fullHold, err := EvaluateFull(Ledger{Revision: 1}, fullSpent, Usage{RoundsLeft: 2, LatePackets: 1})
	require.NoError(t, err)

	boundedSpent := fullFixture(t, true)
	useIncrementalFixture(t, &boundedSpent, Ledger{})
	pinFull(t, &boundedSpent)
	boundedHold, err := EvaluateFull(Ledger{Revision: 1}, boundedSpent, Usage{RoundsLeft: 2, LatePackets: 1})
	require.NoError(t, err)
	require.Equal(t, fullHold.Decision, boundedHold.Decision)
	require.Equal(t, fullHold.Verdict, boundedHold.Verdict)
	require.Equal(t, fullHold.HoldActive, boundedHold.HoldActive)
	require.True(t, boundedHold.HoldActive)
	require.Empty(t, boundedHold.Verdict)
}

func TestEvaluateFullReplayIsDeterministicForFixedSyntheticEvidence(t *testing.T) {
	in := fullFixture(t, false)
	pinFull(t, &in)
	usage := Usage{InitialPackets: 1, InitialIDs: 2, RoundsLeft: 2}
	first, err := EvaluateFull(Ledger{}, in, usage)
	require.NoError(t, err)
	second, err := EvaluateFull(Ledger{}, in, usage)
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.Equal(t, domain.VerdictChangesRequested, first.Decision.Verdict)
	require.Equal(t, []string{first.AssignedIDs[0]}, first.Decision.InitialIDs)
}

func TestIncrementalReducerRejectsOmittedOutstandingFinding(t *testing.T) {
	in := fullFixture(t, false)
	oldAssessment := ledgerTestFinding()
	old := Finding{ID: "stable", RuleID: oldAssessment.RuleID, Disposition: oldAssessment.Disposition,
		State: StateOpen, FindingJSON: marshalString(oldAssessment), LatestHeadSHA: strings.Repeat("b", 40)}
	ledger := Ledger{Revision: 1, Findings: map[string]Finding{old.ID: old}}
	useIncrementalFixture(t, &in, ledger)
	in.Run.ReviewPlan.Impact.OutstandingFindingIDs = []string{}
	in.Run.ReviewPlan.Impact.Digest, _ = domain.ReviewImpactPlanDigest(*in.Run.ReviewPlan.Impact)
	in.ExpectedRevision, in.CoverageRevision = 1, 2
	pinFull(t, &in)
	_, err := EvaluateFull(ledger, in, Usage{RoundsLeft: 2})
	require.ErrorIs(t, err, ErrInvalid)
}

func TestIncrementalReducerRetainsAndReopensPriorFinding(t *testing.T) {
	for _, transition := range []c.PriorTransition{c.PriorRetained, c.PriorReopened} {
		t.Run(string(transition), func(t *testing.T) {
			prepare := func(bounded bool) (CommitInput, Ledger) {
				in := fullFixture(t, false)
				in.ExpectedRevision, in.CoverageRevision = 1, 2
				current := &in.Assessment.Findings[0]
				current.PriorID = "stable"
				oldState := StateOpen
				if transition == c.PriorReopened {
					oldState = StateResolved
				}
				oldHead := strings.Repeat("b", 40)
				old := Finding{ID: "stable", RuleID: current.RuleID, Origin: c.OriginFirstPass,
					Disposition: c.ApprovalBlocking, State: oldState, FindingJSON: marshalString(*current), LatestHeadSHA: oldHead}
				if oldState == StateResolved {
					old.ResolutionEvidenceJSON = marshalString(ledgerTestEvidence(oldHead, 10))
				}
				ledger := Ledger{Revision: 1, Findings: map[string]Finding{old.ID: old}}
				in.Authority.PriorFindings = []c.PriorFindingAuthority{{ID: old.ID, RuleID: old.RuleID, Disposition: old.Disposition}}
				in.Assessment.Prior = []c.PriorFinding{{ID: old.ID, Transition: transition, EvidenceIDs: []string{"output"}, Reason: "Current witness remains material"}}
				if bounded {
					resolved := []string(nil)
					if transition == c.PriorReopened {
						resolved = []string{old.ID}
					}
					useIncrementalFixture(t, &in, ledger, resolved...)
				}
				pinFull(t, &in)
				return in, ledger
			}
			full, fullLedger := prepare(false)
			fullDecision, err := EvaluateFull(fullLedger, full, Usage{RoundsLeft: 2})
			require.NoError(t, err)
			bounded, boundedLedger := prepare(true)
			boundedDecision, err := EvaluateFull(boundedLedger, bounded, Usage{RoundsLeft: 2})
			require.NoError(t, err)
			require.Equal(t, fullDecision.Decision, boundedDecision.Decision)
			require.Equal(t, []string{"stable"}, boundedDecision.Decision.IDs)
		})
	}
}

func TestIncrementalScopeViolationIsHeldByTheReducer(t *testing.T) {
	in := fullFixture(t, false)
	outside := ledgerTestSpan("outside", in.Run.TargetSHA, c.EvidenceBranch, 90)
	outside.Path = "pkg/outside.go"
	in.Assessment.Evidence = append(in.Assessment.Evidence, outside)
	in.Full.HoldReasons = []string{"impact_scope_violation"}
	useIncrementalFixture(t, &in, Ledger{})
	pinFull(t, &in)
	p, err := EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.True(t, p.HoldActive)
	require.Empty(t, p.Verdict)

	in.Full.HoldReasons = nil
	in.Full = ptrFullRecord(SealFullRecord(*in.Full))
	_, err = EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 2})
	require.ErrorIs(t, err, ErrInvalid)
}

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

	l := Ledger{Revision: 1, CoverageRevision: 1, TargetSHA: baseline, VerifiedCoverageHeadSHA: baseline}
	p, err := EvaluateFull(l, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.NotEmpty(t, p.Decision.Feedback)
	require.Empty(t, p.Decision.LateIDs)

	// A held/uncovered latest target SHA must not be treated as the covered baseline,
	// while comparisons against the actual verified coverage head remain admissible.
	l.TargetSHA = strings.Repeat("c", 40)
	p, err = EvaluateFull(l, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.False(t, p.HoldActive)
	require.NotEmpty(t, p.Decision.Feedback)

	// Unknown verified coverage head fails closed even when CoverageRevision > 0 and TargetSHA matches.
	unknown := Ledger{Revision: 1, CoverageRevision: 1, TargetSHA: baseline}
	p, err = EvaluateFull(unknown, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.True(t, p.HoldActive)
	require.Equal(t, "unverified regression baseline", p.HoldReason)
	require.Empty(t, p.Decision.Feedback)

	uncoveredIn := in
	uncoveredAssessment, err := cloneAssessment(in.Assessment)
	require.NoError(t, err)
	uncoveredIn.Assessment = uncoveredAssessment
	uncovered := *uncoveredIn.Assessment.Findings[0].Comparison
	uncovered.BaselineSHA = l.TargetSHA
	uncoveredIn.Assessment.Findings[0].Comparison = &uncovered
	uncoveredIn.Assessment.Evidence[len(uncoveredIn.Assessment.Evidence)-1] = ledgerTestSpan("before", l.TargetSHA, c.EvidenceBranch, 20)
	pinFull(t, &uncoveredIn)
	p, err = EvaluateFull(l, uncoveredIn, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.True(t, p.HoldActive)
	require.Equal(t, "unverified regression baseline", p.HoldReason)
	require.Empty(t, p.Decision.Feedback)
}

func TestPrepareUnqualifiedAcceptedDoesNotAdvanceVerifiedCoverage(t *testing.T) {
	// 1. Fresh ledger: an accepted non-full Prepare() submission must leave
	// VerifiedCoverageRevision = 0 and VerifiedCoverageHeadSHA = "".
	policy := ledgerTestPolicy()
	repairHeadA := strings.Repeat("a", 40)
	authA, runA := ledgerTestRun(policy, "run-unqualified-a", repairHeadA)
	aA := ledgerTestAssessment(t, authA)
	aA.Findings = []c.Finding{ledgerTestFinding()}
	inA := ledgerTestInput(t, authA, runA, aA, "changes_requested", 0, 1)
	prepA, err := Prepare(Ledger{}, inA)
	require.NoError(t, err)
	require.False(t, prepA.HoldActive)
	require.Equal(t, "accepted", prepA.Status)
	require.Equal(t, int64(0), prepA.VerifiedCoverageRevision)
	require.Empty(t, prepA.VerifiedCoverageHeadSHA)

	// A subsequent full review with a regression comparing against that unqualified
	// head must fail closed and refuse ordinary bounded repair authority.
	ledgerAfterUnqualified := Ledger{
		Revision:                prepA.NextRevision,
		TargetSHA:               prepA.TargetSHA,
		CoverageRevision:        prepA.VerifiedCoverageRevision,
		VerifiedCoverageHeadSHA: prepA.VerifiedCoverageHeadSHA,
		PolicyOwnerID:           prepA.PolicyOwnerID,
		PolicyRevision:          prepA.PolicyRevision,
		PolicyDigest:            prepA.PolicyDigest,
		PlanDigest:              prepA.PlanDigest,
	}
	regIn := fullFixture(t, true)
	regIn.Run.TargetSHA = strings.Repeat("c", 40)
	regIn.Run.EvidencePlan.RunID, regIn.Run.EvidencePlan.TargetSHA = regIn.Run.ID, regIn.Run.TargetSHA
	regIn.Authority.RunID, regIn.Authority.TargetSHA = regIn.Run.ID, regIn.Run.TargetSHA
	regIn.Assessment.RunID, regIn.Assessment.TargetSHA = regIn.Run.ID, regIn.Run.TargetSHA
	regIn.LatestHeadSHA = regIn.Run.TargetSHA
	for i := range regIn.Assessment.Evidence {
		regIn.Assessment.Evidence[i].HeadSHA = regIn.Run.TargetSHA
	}
	rf := &regIn.Assessment.Findings[0]
	rf.RuleID, rf.Obligation, rf.AcceptanceClauseID = c.RuleRegression, c.ObligationContract, ""
	regIn.Authority.Policy.RepairBoundaries[0].RuleIDs = []c.RuleID{c.RuleRegression}
	regIn.Authority.Policy.PerPRAllowances = c.Allowances{}
	rf.RepairAuthorization, rf.EvidenceStrength = c.RepairBounded, c.EvidencePairedRegression
	rf.Comparison = &c.ComparisonEvidence{
		Kind: c.ComparisonStaticPair, BaselineSHA: repairHeadA, TargetSHA: regIn.Run.TargetSHA,
		InputSHA256: c.TextDigest("in"), FixtureSHA256: c.TextDigest("fix"),
		EnvironmentSHA256: c.TextDigest("env"), OracleSHA256: c.TextDigest("ora"),
	}
	rf.EvidenceIDs = append(rf.EvidenceIDs, "before")
	regIn.Assessment.Evidence = append(regIn.Assessment.Evidence, ledgerTestSpan("before", repairHeadA, c.EvidenceBranch, 20))
	regIn.ExpectedRevision, regIn.CoverageRevision = ledgerAfterUnqualified.Revision, 1
	pinFull(t, &regIn)
	evalFromUnqualified, err := EvaluateFull(ledgerAfterUnqualified, regIn, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.True(t, evalFromUnqualified.HoldActive)
	require.Equal(t, "unverified regression baseline", evalFromUnqualified.HoldReason)
	require.Empty(t, evalFromUnqualified.Verdict)

	// 2. Existing qualified coverage at head A: a non-full Prepare() accepted
	// submission at head B must preserve (CoverageRevision=1, VerifiedCoverageHeadSHA=A)
	// while updating TargetSHA=B.
	headB := strings.Repeat("b", 40)
	authB, runB := ledgerTestRun(policy, "run-unqualified-b", headB)
	aB := ledgerTestAssessment(t, authB)
	aB.Findings = []c.Finding{ledgerTestFinding()}
	inB := ledgerTestInput(t, authB, runB, aB, "changes_requested", 1, 2)
	existingQualified := Ledger{
		Revision:                1,
		TargetSHA:               repairHeadA,
		CoverageRevision:        1,
		VerifiedCoverageHeadSHA: repairHeadA,
	}
	prepB, err := Prepare(existingQualified, inB)
	require.NoError(t, err)
	require.False(t, prepB.HoldActive)
	require.Equal(t, headB, prepB.TargetSHA)
	require.Equal(t, int64(1), prepB.VerifiedCoverageRevision)
	require.Equal(t, repairHeadA, prepB.VerifiedCoverageHeadSHA)
}

func TestStructuralOnlyRequiresPinnedReceiptButDoesNotAdvanceVerifiedBaseline(t *testing.T) {
	in := fullFixture(t, false)
	profile := c.QualificationProfileStructuralOnly
	in.Authority.QualificationProfile = profile
	in.Authority.RequiredReceiptRequirements = []c.DeterministicReceiptRequirement{{
		ProducerID: "go-tests", ProducerKind: "go_test", Coverage: []string{"acceptance:AC-1"},
	}}
	policyPin, err := in.Authority.Policy.Pin()
	require.NoError(t, err)
	in.Run.ReviewPlan = &domain.ReviewPlan{
		Version: 1, Mode: domain.ReviewPlanModeFull, BaseSHA: in.Run.EvidencePlan.BaseSHA,
		MergeBaseSHA: in.Run.EvidencePlan.MergeBaseSHA, TargetSHA: in.Run.TargetSHA,
		PolicyHash: policyPin.Digest, CoverageOutcome: domain.ReviewPlanCoveragePending,
		QualificationProfile: profile,
	}
	in.Full.QualificationProfile = profile
	pinFull(t, &in)
	in.Full.DeclaredCoverage = append([]string(nil), in.Authority.RequiredCoverage...)
	in.Full.VerifiedCoverage = []string{"acceptance:AC-1"}
	unit := &in.Assessment.Coverage[0]
	unit.EvidenceIDs = []string{"ci-receipt"}
	receipt := c.EvidenceReference{
		ID: "ci-receipt", Kind: c.EvidenceReceipt, Role: c.EvidenceOther,
		HeadSHA: in.Run.TargetSHA, ProducerID: "go-tests",
		ReceiptSHA256: c.TextDigest("real deterministic CI receipt"),
	}
	receipt.SubjectSHA256 = fullCoverageSubjectDigest(in, *unit)
	in.Assessment.Evidence = append(in.Assessment.Evidence, receipt)
	in.Full.VerifiedAssessment = c.TextDigest(marshalString(in.Assessment))
	in.Full.VerifiedEvidence = make([]EvidenceQualification, 0, len(in.Assessment.Evidence))
	for _, ref := range in.Assessment.Evidence {
		in.Full.VerifiedEvidence = append(in.Full.VerifiedEvidence, EvidenceQualification{ID: ref.ID, Digest: c.TextDigest(marshalString(ref))})
	}
	in.Full = ptrFullRecord(SealFullRecord(*in.Full))
	in.Run.AssessmentAuthority = &in.Authority
	in.ExpectedRevision, in.CoverageRevision = 0, 1
	in.Run.TriggerSource = domain.ReviewTriggerAuto
	in.LatestHeadSHA = in.Run.TargetSHA
	in.CurrentPolicyRevision, in.CurrentPolicyDigest = in.Authority.Policy.Revision, policyPin.Digest
	in.AutoInjectReview = true
	in.RequestDigest, err = SubmissionDigest(in)
	require.NoError(t, err)

	prepared, err := EvaluateFull(Ledger{}, in, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.False(t, prepared.HoldActive)
	require.Equal(t, domain.VerdictChangesRequested, prepared.Decision.Verdict)
	require.Equal(t, int64(0), prepared.VerifiedCoverageRevision)
	require.Empty(t, prepared.VerifiedCoverageHeadSHA)

	missingReceipt := in
	missingRecord := *in.Full
	missingRecord.VerifiedCoverage = nil
	missingReceipt.Full = ptrFullRecord(SealFullRecord(missingRecord))
	missingReceipt.RequestDigest, err = SubmissionDigest(missingReceipt)
	require.NoError(t, err)
	missing, err := EvaluateFull(Ledger{}, missingReceipt, Usage{RoundsLeft: 2})
	require.NoError(t, err)
	require.True(t, missing.HoldActive)
	require.Empty(t, missing.Verdict)
	require.Contains(t, missing.HoldReason, "deterministic receipt")

	forged := in
	forgedAssessment, err := cloneAssessment(in.Assessment)
	require.NoError(t, err)
	forged.Assessment = forgedAssessment
	forged.Assessment.Evidence = forged.Assessment.Evidence[:len(forged.Assessment.Evidence)-1]
	forged.Assessment.Coverage[0].EvidenceIDs = []string{"entry"}
	forgedRecord := *in.Full
	forgedRecord.VerifiedAssessment = c.TextDigest(marshalString(forged.Assessment))
	forgedRecord.VerifiedEvidence = forgedRecord.VerifiedEvidence[:len(forgedRecord.VerifiedEvidence)-1]
	forged.Full = ptrFullRecord(SealFullRecord(forgedRecord))
	forged.RequestDigest, err = SubmissionDigest(forged)
	require.NoError(t, err)
	_, err = EvaluateFull(Ledger{}, forged, Usage{RoundsLeft: 2})
	require.ErrorIs(t, err, ErrInvalid)
}

func TestEvaluateFullHoldReasonDeterministicAcrossMapOrders(t *testing.T) {
	runCase := func(deferredID, openID string, insertDeferredFirst bool) Prepared {
		in := fullFixture(t, false)
		in.ExpectedRevision, in.CoverageRevision = 1, 2
		// Advisory-only current assessment so decide() reaches the ledger p.Findings checks.
		in.Assessment.Findings = in.Assessment.Findings[1:]
		in.Full.Witnesses = in.Full.Witnesses[1:]

		defFinding := ledgerTestFinding()
		defFinding.RuleID = c.RuleCorrectness
		defFinding.Obligation = c.ObligationOptionalGoal
		defFinding.AcceptanceClauseID = ""
		defFinding.Disposition = c.ApprovalAdvisory
		defFinding.Deferrability = c.DeferralAllowed
		exception := in.Authority.Policy.Deferrals[0]
		defFinding.DeferralPolicyID = exception.ID
		defFinding.DeferralPredicate = exception.Predicate
		defFinding.Containment = exception.Containment
		defFinding.AccountableRole = exception.AccountableRole
		defFinding.DeferralExpiry = exception.ExpiryEvent

		openFinding := ledgerTestFinding()

		pin, err := in.Authority.Policy.Pin()
		require.NoError(t, err)
		defEntry := Finding{
			ID: deferredID, RuleID: defFinding.RuleID, Origin: c.OriginFirstPass,
			State: StateDeferred, Disposition: c.ApprovalAdvisory,
			FindingJSON: marshalString(defFinding), LatestHeadSHA: in.Run.TargetSHA,
			LatestPolicyDigest:      pin.Digest,
			DeferralPolicyID:        exception.ID,
			DeferralPredicate:       exception.Predicate,
			DeferralContainment:     exception.Containment,
			DeferralExpiry:          exception.ExpiryEvent,
			DeferralAccountableRole: exception.AccountableRole,
			DeferralExpiresAt:       in.Full.At.Add(-time.Minute).UTC().Format(time.RFC3339Nano),
		}
		openEntry := Finding{
			ID: openID, RuleID: openFinding.RuleID, Origin: c.OriginFirstPass,
			State: StateOpen, Disposition: c.ApprovalBlocking,
			FindingJSON: marshalString(openFinding), LatestHeadSHA: in.Run.TargetSHA,
			LatestPolicyDigest: pin.Digest,
		}

		// Populate Prior and PriorFindings in deterministic order matching canonical IDs.
		priors := []struct {
			id   string
			f    Finding
			tran c.PriorTransition
		}{
			{id: deferredID, f: defEntry, tran: c.PriorDeferred},
			{id: openID, f: openEntry, tran: c.PriorRetained},
		}
		sort.Slice(priors, func(i, j int) bool { return priors[i].id < priors[j].id })
		in.Authority.PriorFindings = make([]c.PriorFindingAuthority, 0, 2)
		in.Assessment.Prior = make([]c.PriorFinding, 0, 2)
		for _, item := range priors {
			in.Authority.PriorFindings = append(in.Authority.PriorFindings, c.PriorFindingAuthority{
				ID: item.id, RuleID: item.f.RuleID, Disposition: item.f.Disposition,
			})
			pf := c.PriorFinding{
				ID: item.id, Transition: item.tran, EvidenceIDs: []string{"output"},
				Reason: "Outstanding prior obligation.",
			}
			if item.tran == c.PriorDeferred {
				pf.DeferralPolicyID = item.f.DeferralPolicyID
				pf.DeferralPredicate = item.f.DeferralPredicate
				pf.Containment = item.f.DeferralContainment
				pf.DeferralExpiry = item.f.DeferralExpiry
				pf.AccountableRole = item.f.DeferralAccountableRole
			}
			in.Assessment.Prior = append(in.Assessment.Prior, pf)
		}
		pinFull(t, &in)

		findings := make(map[string]Finding, 2)
		if insertDeferredFirst {
			findings[deferredID] = defEntry
			findings[openID] = openEntry
		} else {
			findings[openID] = openEntry
			findings[deferredID] = defEntry
		}
		ledger := Ledger{Revision: 1, CoverageRevision: 1, TargetSHA: in.Run.TargetSHA, VerifiedCoverageHeadSHA: in.Run.TargetSHA, Findings: findings}
		prepared, err := EvaluateFull(ledger, in, Usage{RoundsLeft: 2})
		require.NoError(t, err)
		return prepared
	}

	// Case 1: deferred ID < open ID -> expired deferral always wins regardless of insertion order or repetitions.
	baseline := runCase("finding-a", "finding-b", true)
	require.True(t, baseline.HoldActive)
	require.Empty(t, baseline.Verdict)
	require.Equal(t, c.AttentionGrouped, baseline.Decision.Attention)
	require.Equal(t, "expired or unauthorized exception", baseline.Decision.Reason)
	for i := range 20 {
		again := runCase("finding-a", "finding-b", i%2 == 0)
		require.Equal(t, baseline.Verdict, again.Verdict)
		require.Equal(t, baseline.Decision, again.Decision)
		require.Equal(t, baseline.HoldReason, again.HoldReason)
		require.Equal(t, baseline.DecisionBasisJSON, again.DecisionBasisJSON)
		require.Equal(t, baseline.ReceiptJSON, again.ReceiptJSON)
	}

	// Case 2: open ID < deferred ID -> outstanding obligation without repair always wins.
	openFirst := runCase("finding-z", "finding-a", true)
	require.True(t, openFirst.HoldActive)
	require.Empty(t, openFirst.Verdict)
	require.Equal(t, c.AttentionGrouped, openFirst.Decision.Attention)
	require.Equal(t, "outstanding obligation lacks a current repair", openFirst.Decision.Reason)
	for i := range 20 {
		again := runCase("finding-z", "finding-a", i%2 == 0)
		require.Equal(t, openFirst.Verdict, again.Verdict)
		require.Equal(t, openFirst.Decision, again.Decision)
		require.Equal(t, openFirst.HoldReason, again.HoldReason)
		require.Equal(t, openFirst.DecisionBasisJSON, again.DecisionBasisJSON)
		require.Equal(t, openFirst.ReceiptJSON, again.ReceiptJSON)
	}
}
