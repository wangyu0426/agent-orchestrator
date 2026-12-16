package reviewcontract

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestPolicyDigestAndRegistry(t *testing.T) {
	policy := testPolicy()
	pin, err := policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pin.Digest, "sha256:") {
		t.Fatalf("digest = %q", pin.Digest)
	}

	changed := testPolicy()
	changed.Acceptance[0].Text = "The owner-approved acceptance clause was edited."
	changed.Acceptance[0].TextSHA256 = TextDigest(changed.Acceptance[0].Text)
	changedPin, err := changed.Pin()
	if err != nil {
		t.Fatal(err)
	}
	if pin.Digest == changedPin.Digest {
		t.Fatal("policy digest did not change when accepted text changed")
	}

	configured := testPolicy()
	initialPackets, initialFindings, latePackets, lateFindingIDs, packetSize := 1, 3, 1, 3, 4096
	configured.PerPRAllowances = Allowances{
		InitialPackets:       &initialPackets,
		InitialFindings:      &initialFindings,
		LateRepairPackets:    &latePackets,
		LateRepairFindingIDs: &lateFindingIDs,
		PacketSize:           &packetSize,
	}
	configuredPin, err := configured.Pin()
	if err != nil {
		t.Fatal(err)
	}
	if configuredPin.Digest == pin.Digest {
		t.Fatal("owner-configured allowance metadata was not included in the policy digest")
	}

	policy.Rules = append(policy.Rules, RuleDefinition{ID: "reviewer_invented", Description: "Unapproved rule"})
	if got := ErrorCode(policy.Validate()); got != CodeUnknownRule {
		t.Fatalf("unknown policy rule code = %q", got)
	}

	policy = testPolicy()
	policy.Rules = nil
	if got := ErrorCode(policy.Validate()); got != CodeMissingRule {
		t.Fatalf("missing policy rule code = %q", got)
	}

	policy = testPolicy()
	for i, rule := range policy.Rules {
		if rule.ID == RuleAcceptanceViolation {
			policy.Rules = append(policy.Rules[:i], policy.Rules[i+1:]...)
			break
		}
	}
	if got := ErrorCode(policy.Validate()); got != CodeMissingRule {
		t.Fatalf("missing acceptance rule code = %q", got)
	}

	policy = testPolicy()
	policy.SourceKind = PolicySourceKind("pull_request")
	if got := ErrorCode(policy.Validate()); got != CodeInvalidPolicy {
		t.Fatalf("mutable PR policy source code = %q", got)
	}
}

func TestReviewerContextContainsRunPinsButNoModeSelection(t *testing.T) {
	authority := testAuthority()
	context, err := authority.ReviewerContext()
	if err != nil {
		t.Fatalf("ReviewerContext(): %v", err)
	}
	if context.RunID != authority.RunID || context.TargetSHA != authority.TargetSHA || context.PlanDigest != authority.PlanDigest ||
		context.Policy.Digest == "" || context.AcceptanceDigest == "" || len(context.RequiredCoverage) != len(authority.RequiredCoverage) {
		t.Fatalf("reviewer context omitted run authority: %+v", context)
	}
	if len(context.PolicyDefinition.Rules) != len(authority.Policy.Rules) {
		t.Fatalf("reviewer context omitted the pinned policy definition: %+v", context.PolicyDefinition)
	}
	raw, err := json.Marshal(context)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"mode"`) || strings.Contains(string(raw), `"assessmentAuthority"`) {
		t.Fatalf("reviewer-visible context leaked authority selector: %s", raw)
	}
}

func TestValidateAssessmentRequiresCoherentStrictAuthority(t *testing.T) {
	assessment := testAssessment(t, testAuthority())
	authority := testAuthority()
	legacy := authority
	legacy.Mode = RunModeLegacy
	assertCode(t, ValidateAssessment(legacy, &assessment), CodeAuthorityMismatch)

	changedAcceptance := authority
	changedAcceptance.Acceptance = append([]AcceptanceClause(nil), authority.Acceptance...)
	changedAcceptance.Acceptance[0].Text = "Different server acceptance snapshot."
	changedAcceptance.Acceptance[0].TextSHA256 = TextDigest(changedAcceptance.Acceptance[0].Text)
	assertCode(t, ValidateAssessment(changedAcceptance, &assessment), CodeAuthorityMismatch)

	missingCoverage := authority
	missingCoverage.RequiredCoverage = nil
	assertCode(t, ValidateAssessment(missingCoverage, &assessment), CodeAuthorityMismatch)
}

func TestPolicyMandatoryRulesRequireMandatoryProjectMapping(t *testing.T) {
	for _, tt := range []struct {
		name    string
		ruleIDs []RuleID
	}{
		{name: "empty mapping"},
		{name: "ordinary rule only", ruleIDs: []RuleID{RuleCorrectness}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := testPolicy()
			policy.MandatoryRules[0].RuleIDs = tt.ruleIDs
			if got := ErrorCode(policy.Validate()); got != CodeInvalidPolicy {
				t.Fatalf("invalid mandatory rule mapping code = %q, want %q", got, CodeInvalidPolicy)
			}
		})
	}

	t.Run("mapping may include other supported rules", func(t *testing.T) {
		policy := testPolicy()
		policy.MandatoryRules[0].RuleIDs = []RuleID{RuleMandatoryProject, RuleCorrectness}
		if err := policy.Validate(); err != nil {
			t.Fatalf("mandatory project mapping with another supported rule was rejected: %v", err)
		}
	})
}

func TestAssessmentRejectsUnknownOrMissingRulesAndEvidence(t *testing.T) {
	t.Run("unknown rule", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		assessment.Findings[0].RuleID = "reviewer_created_rule"
		assertCode(t, ValidateAssessment(authority, &assessment), CodeUnknownRule)
	})

	t.Run("missing rule", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		assessment.Findings[0].RuleID = ""
		assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingRule)
	})

	t.Run("missing evidence", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		assessment.Findings[0].EvidenceIDs = nil
		assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)
	})

	t.Run("receipt cannot replace a pinned location", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Evidence[0] = testReceipt("entry", authority.TargetSHA, "go-tests", TextDigest("entry receipt"), TextDigest("entry subject"))
		assessment.Evidence[0].Role = EvidenceEntry
		assessment.Findings = []Finding{testBlocker()}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)
	})
}

func TestAcceptanceViolationRequiresAcceptanceObligationAndCannotBeAdvisory(t *testing.T) {
	t.Run("acceptance rule requires acceptance obligation", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		finding := testBlocker()
		finding.Obligation = ObligationContract
		finding.AcceptanceClauseID = ""
		assessment.Findings = []Finding{finding}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
	})

	t.Run("acceptance finding cannot be advisory", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		finding := testBlocker()
		finding.Disposition = ApprovalAdvisory
		assessment.Findings = []Finding{finding}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidClassification)
	})
}

func TestMandatoryProjectRuleCannotDowngradeToOrdinaryObligation(t *testing.T) {
	for _, obligation := range []Obligation{ObligationContract, ObligationDisputed} {
		t.Run(string(obligation), func(t *testing.T) {
			authority := testAuthority()
			assessment := testAssessment(t, authority)
			finding := testBlocker()
			finding.RuleID = RuleMandatoryProject
			finding.CoverageUnitID = "component:review-contract"
			finding.AcceptanceClauseID = ""
			finding.Obligation = obligation
			finding.Disposition = ApprovalAdvisory
			assessment.Findings = []Finding{finding}
			submission := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
			assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeAuthorityMismatch)
		})
	}
}

func TestAssessmentRequiresPinnedRunPolicyAndAcceptance(t *testing.T) {
	tests := []struct {
		name string
		edit func(*RunAuthority, *Assessment)
	}{
		{name: "policy hash", edit: func(_ *RunAuthority, assessment *Assessment) {
			assessment.Policy.Digest = TextDigest("edited PR rules")
		}},
		{name: "policy revision", edit: func(_ *RunAuthority, assessment *Assessment) { assessment.Policy.Revision = "mutable-pr-revision" }},
		{name: "run id", edit: func(_ *RunAuthority, assessment *Assessment) { assessment.RunID = "forged-run" }},
		{name: "target head", edit: func(_ *RunAuthority, assessment *Assessment) { assessment.TargetSHA = strings.Repeat("d", 40) }},
		{name: "plan digest", edit: func(_ *RunAuthority, assessment *Assessment) { assessment.PlanDigest = TextDigest("forged-plan") }},
		{name: "acceptance text", edit: func(_ *RunAuthority, assessment *Assessment) { assessment.Acceptance[0].Text = "rewritten by PR" }},
		{name: "acceptance digest", edit: func(_ *RunAuthority, assessment *Assessment) {
			assessment.AcceptanceDigest = TextDigest("rewritten by PR")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authority := testAuthority()
			assessment := testAssessment(t, authority)
			tt.edit(&authority, &assessment)
			assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
		})
	}
}

func TestMandatorySmallBreachAndConsequenceLabelsDoNotGrantAuthority(t *testing.T) {
	for _, consequence := range []Consequence{ConsequenceS0, ConsequenceS1, ConsequenceS2, ConsequenceS3, ConsequenceS4} {
		t.Run(string(consequence), func(t *testing.T) {
			authority := testAuthority()
			assessment := testAssessment(t, authority)
			finding := testBlocker()
			finding.Consequence = consequence
			assessment.Findings = []Finding{finding}
			if err := ValidateAssessment(authority, &assessment); err != nil {
				t.Fatalf("mandatory finding %s: %v", consequence, err)
			}
			if assessment.Findings[0].Disposition != ApprovalBlocking || assessment.Findings[0].RepairAuthorization != RepairNone || assessment.Findings[0].OwnerAttention != AttentionNone {
				t.Fatalf("consequence changed an authority axis: %+v", assessment.Findings[0])
			}
		})
	}
}

func TestAdvisoryOnlyAndMixedFindings(t *testing.T) {
	t.Run("advisory only", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		advisory := testContractAdvisory()
		advisory.ID = "suggestion-1"
		assessment.Findings = []Finding{advisory}
		if err := ValidateAssessment(authority, &assessment); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("advisory cannot authorize rework", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		advisory := testContractAdvisory()
		advisory.RepairAuthorization = RepairBounded
		advisory.RepairBoundaryID = "local-correction"
		assessment.Findings = []Finding{advisory}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidClassification)
	})

	t.Run("mixed blocker and advisory", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		blocker := testBlocker()
		advisory := testContractAdvisory()
		advisory.ID = "suggestion-1"
		assessment.Findings = []Finding{blocker, advisory}
		if err := ValidateAssessment(authority, &assessment); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unknown classification", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		finding := testBlocker()
		finding.Disposition = "approved"
		assessment.Findings = []Finding{finding}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidClassification)
	})
}

func TestEvidenceUncertaintyAndReachabilityRemainExplicit(t *testing.T) {
	authority := testAuthority()
	assessment := testAssessment(t, authority)
	assessment.Consistency = ConsistencyUncertain
	assessment.Findings = []Finding{{
		ID: "uncertain-1", RuleID: RuleCorrectness, CoverageUnitID: "component:review-contract",
		Origin:      OriginUnknown,
		Disposition: ApprovalHold, RepairAuthorization: RepairNone, OwnerAttention: AttentionNone,
		Obligation: ObligationDisputed, Consequence: ConsequenceS4, Reachability: ReachUnknown,
		EvidenceStrength: EvidenceIncomparable, Urgency: UrgencyNone, Deferrability: DeferralUnresolved,
		Claim:       SemanticClaim{Title: "Impact could not be compared", UncertaintyReason: "Baseline input and current input differ."},
		EvidenceIDs: []string{},
	}}
	if err := ValidateAssessment(authority, &assessment); err != nil {
		t.Fatal(err)
	}

	assessment.Findings[0].Disposition = ApprovalBlocking
	assessment.Findings[0].EvidenceIDs = []string{"entry", "branch", "output"}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)
}

func TestRegressionRequiresComparablePairedEvidence(t *testing.T) {
	authority := testAuthority()
	assessment := testAssessment(t, authority)
	assessment.Evidence = append(assessment.Evidence,
		testSpan("baseline-entry", strings.Repeat("a", 40), EvidenceEntry, 10),
		testReceipt("test-pair", authority.TargetSHA, "go-tests", TextDigest("comparison receipt"), comparisonDigest(t, ComparisonEvidence{
			Kind: ComparisonTrustedPair, BaselineSHA: strings.Repeat("a", 40), TargetSHA: authority.TargetSHA,
			InputSHA256: TextDigest("input"), OracleSHA256: TextDigest("oracle"), FixtureSHA256: TextDigest("fixture"), EnvironmentSHA256: TextDigest("environment"),
			ProducerID: "go-tests", ReceiptSHA256: TextDigest("comparison receipt"),
		})),
	)
	finding := testBlocker()
	finding.RuleID = RuleRegression
	finding.Obligation = ObligationContract
	finding.AcceptanceClauseID = ""
	finding.EvidenceStrength = EvidencePairedRegression
	finding.EvidenceIDs = []string{"entry", "branch", "output", "baseline-entry", "test-pair"}
	finding.Comparison = &ComparisonEvidence{
		Kind: ComparisonTrustedPair, BaselineSHA: strings.Repeat("a", 40), TargetSHA: authority.TargetSHA,
		InputSHA256: TextDigest("input"), OracleSHA256: TextDigest("oracle"), FixtureSHA256: TextDigest("fixture"), EnvironmentSHA256: TextDigest("environment"),
		ProducerID: "go-tests", ReceiptSHA256: TextDigest("comparison receipt"),
	}
	assessment.Findings = []Finding{finding}
	refs := map[string]EvidenceReference{}
	for _, ref := range assessment.Evidence {
		refs[ref.ID] = ref
	}
	if !hasComparisonReceipt(finding.EvidenceIDs, refs, finding.Comparison) {
		t.Fatalf("comparison receipt does not match: comparison=%+v receipt=%+v subject=%s", finding.Comparison, refs["test-pair"], comparisonDigest(t, *finding.Comparison))
	}
	if err := ValidateAssessment(authority, &assessment); err != nil {
		t.Fatal(err)
	}

	assessment.Findings[0].Comparison.InputSHA256 = TextDigest("different input")
	assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidReference)
}

func TestStaticRegressionPairUsesPinnedComparableTreeSpans(t *testing.T) {
	authority := testAuthority()
	baselineSHA := strings.Repeat("a", 40)
	assessment := testAssessment(t, authority)
	assessment.Evidence = append(assessment.Evidence, testSpan("baseline-entry", baselineSHA, EvidenceEntry, 10))
	finding := testBlocker()
	finding.RuleID = RuleRegression
	finding.Obligation = ObligationContract
	finding.AcceptanceClauseID = ""
	finding.EvidenceStrength = EvidencePairedRegression
	finding.EvidenceIDs = append(finding.EvidenceIDs, "baseline-entry")
	finding.Comparison = &ComparisonEvidence{
		Kind: ComparisonStaticPair, BaselineSHA: baselineSHA, TargetSHA: authority.TargetSHA,
		InputSHA256: TextDigest("input"), OracleSHA256: TextDigest("oracle"),
		FixtureSHA256: TextDigest("fixture"), EnvironmentSHA256: TextDigest("environment"),
	}
	assessment.Findings = []Finding{finding}
	if err := ValidateAssessment(authority, &assessment); err != nil {
		t.Fatalf("paired static regression was rejected: %v", err)
	}

	assessment.Findings[0].EvidenceIDs = []string{"entry", "branch", "output"}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)

	assessment.Findings[0] = finding
	assessment.Findings[0].Comparison.ProducerID = "go-tests"
	assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidSchema)
}

func TestHeldIncomparableRegressionDoesNotRequireComparison(t *testing.T) {
	authority := testAuthority()
	assessment := testAssessment(t, authority)
	finding := testBlocker()
	finding.RuleID = RuleRegression
	finding.Obligation = ObligationDisputed
	finding.AcceptanceClauseID = ""
	finding.Disposition = ApprovalHold
	finding.EvidenceStrength = EvidenceIncomparable
	finding.EvidenceIDs = []string{}
	finding.Claim.UncertaintyReason = "Baseline and target inputs could not be compared."
	assessment.Findings = []Finding{finding}
	if err := ValidateAssessment(authority, &assessment); err != nil {
		t.Fatalf("held incomparable regression was rejected: %v", err)
	}

	assessment.Findings[0].Disposition = ApprovalAdvisory
	assessment.Findings[0].EvidenceStrength = EvidenceCurrentStatic
	assessment.Findings[0].EvidenceIDs = []string{"entry", "branch", "output"}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidClassification)

	assessment.Findings[0].Disposition = ApprovalHold
	assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidClassification)

	assessment.Findings[0].Disposition = ApprovalBlocking
	assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)
}

func TestOwnerAttentionIsIndependentOfConsequence(t *testing.T) {
	for _, consequence := range []Consequence{ConsequenceS0, ConsequenceS4} {
		for _, attention := range []Attention{AttentionNone, AttentionGrouped, AttentionUrgent} {
			t.Run(string(consequence)+"/"+string(attention), func(t *testing.T) {
				authority := testAuthority()
				assessment := testAssessment(t, authority)
				finding := testSecurityBlocker()
				finding.Consequence = consequence
				finding.OwnerAttention = attention
				switch attention {
				case AttentionGrouped:
					finding.AttentionRuleID = "grouped-integrity"
				case AttentionUrgent:
					finding.AttentionRuleID = "active-integrity"
					assessment.Evidence = append(assessment.Evidence, testReceipt("active-exposure", authority.TargetSHA, "go-tests", TextDigest("active receipt"), TextDigest("active exposure subject")))
					finding.EvidenceIDs = append(finding.EvidenceIDs, "active-exposure")
				}
				assessment.Findings = []Finding{finding}
				if err := ValidateAssessment(authority, &assessment); err != nil {
					t.Fatal(err)
				}
				got := assessment.Findings[0]
				if got.Consequence != consequence || got.OwnerAttention != attention || got.RepairAuthorization != RepairNone || got.Disposition != ApprovalBlocking {
					t.Fatalf("decision axes became coupled: %+v", got)
				}
			})
		}
	}
}

func TestOwnerConfiguredDeferralAndRepairBoundaries(t *testing.T) {
	t.Run("allowed deferral names containment and expiry", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		finding := testBlocker()
		finding.RuleID = RuleCorrectness
		finding.Disposition = ApprovalAdvisory
		finding.Obligation = ObligationOptionalGoal
		finding.AcceptanceClauseID = ""
		finding.Deferrability = DeferralAllowed
		finding.DeferralPolicyID = "bounded-preview-deferral"
		finding.DeferralPredicate = "The feature remains disabled by default."
		finding.Containment = "Keep the preview path disabled."
		finding.DeferralExpiry = "Recheck when preview support is enabled."
		finding.AccountableRole = "desktop-owner"
		finding.Claim.DeferralApplicability = "The preview path remains disabled for this task."
		assessment.Findings = []Finding{finding}
		if err := ValidateAssessment(authority, &assessment); err != nil {
			t.Fatal(err)
		}

		for name, mutate := range map[string]func(*Finding){
			"predicate":   func(f *Finding) { f.DeferralPredicate = "Reviewer-chosen predicate." },
			"containment": func(f *Finding) { f.Containment = "No containment is needed." },
			"expiry":      func(f *Finding) { f.DeferralExpiry = "Never recheck." },
			"role":        func(f *Finding) { f.AccountableRole = "reviewer" },
		} {
			t.Run("substituted "+name, func(t *testing.T) {
				assessment.Findings[0] = finding
				mutate(&assessment.Findings[0])
				assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
			})
		}

		assessment.Findings[0] = finding
		assessment.Findings[0].Claim.DeferralApplicability = ""
		assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)
	})

	t.Run("unapproved repair boundary", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		finding := testBlocker()
		finding.RepairAuthorization = RepairBounded
		finding.RepairBoundaryID = "reviewer-invented"
		assessment.Findings = []Finding{finding}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
	})

	t.Run("owner-enumerated bounded repair", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
		finding := testBlocker()
		finding.RepairAuthorization = RepairBounded
		finding.RepairBoundaryID = "local-correction"
		finding.RepairScope = &RepairScope{Files: []string{"backend/internal/reviewcontract/v1.go"}, ChangedLines: 12}
		finding.EvidenceIDs = append(finding.EvidenceIDs, "repair")
		finding.Claim.RepairBoundary = "Only backend/internal/reviewcontract/ is in scope."
		assessment.Findings = []Finding{finding}
		if err := ValidateAssessment(authority, &assessment); err != nil {
			t.Fatal(err)
		}

		assessment.Findings[0].RepairScope.Files[0] = "backend/internal/httpd/router.go"
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

		assessment.Findings[0].RepairScope.Files[0] = "backend/internal/reviewcontract/v1.go"
		assessment.Findings[0].RepairScope.ChangedLines = 33
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
	})

	t.Run("late repair requires an explicit owner allowance", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
		finding := testBlocker()
		finding.RepairAuthorization = RepairLateBounded
		finding.RepairBoundaryID = "local-correction"
		finding.RepairScope = &RepairScope{Files: []string{"backend/internal/reviewcontract/v1.go"}, ChangedLines: 12}
		finding.EvidenceIDs = append(finding.EvidenceIDs, "repair")
		finding.Origin = OriginLateDiscovery
		assessment.Findings = []Finding{finding}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

		zero := 0
		authority.Policy.PerPRAllowances.LateRepairFindingIDs = &zero
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

		one, three := 1, 3
		authority.Policy.PerPRAllowances.LateRepairPackets = &one
		assessment = testAssessment(t, authority)
		assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
		assessment.Findings = []Finding{finding}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

		authority.Policy.PerPRAllowances.LateRepairFindingIDs = &three
		authority.Policy.PerPRAllowances.LateRepairPackets = nil
		assessment = testAssessment(t, authority)
		assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
		assessment.Findings = []Finding{finding}
		if err := ValidateAssessment(authority, &assessment); err != nil {
			t.Fatal(err)
		}

		firstPassLate := finding
		firstPassLate.Origin = OriginFirstPass
		assessment = testAssessment(t, authority)
		assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
		assessment.Findings = []Finding{firstPassLate}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

		for _, origin := range []FindingOrigin{OriginDemonstratedRepeat, OriginUnknown} {
			assessment = testAssessment(t, authority)
			assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
			late := finding
			late.Origin = origin
			assessment.Findings = []Finding{late}
			if err := ValidateAssessment(authority, &assessment); err != nil {
				t.Fatalf("late repair with %s origin was rejected: %v", origin, err)
			}
		}

		onlyOne := 1
		authority.Policy.PerPRAllowances.LateRepairFindingIDs = &onlyOne
		assessment = testAssessment(t, authority)
		assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
		second := finding
		second.ID = "candidate-2"
		assessment.Findings = []Finding{finding, second}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
	})

	t.Run("late and unknown origins cannot use ordinary bounded repair", func(t *testing.T) {
		zero := 0
		tests := []struct {
			name      string
			origin    FindingOrigin
			allowance *int
		}{
			{name: "late discovery without allowance", origin: OriginLateDiscovery},
			{name: "late discovery with zero allowance", origin: OriginLateDiscovery, allowance: &zero},
			{name: "demonstrated repeat", origin: OriginDemonstratedRepeat},
			{name: "unknown origin", origin: OriginUnknown},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				authority := testAuthority()
				authority.Policy.PerPRAllowances.LateRepairFindingIDs = tt.allowance
				assessment := testAssessment(t, authority)
				assessment.Evidence = append(assessment.Evidence, testSpan("repair", authority.TargetSHA, EvidenceRepair, 40))
				finding := testBlocker()
				finding.Origin = tt.origin
				finding.RepairAuthorization = RepairBounded
				finding.RepairBoundaryID = "local-correction"
				finding.RepairScope = &RepairScope{Files: []string{"backend/internal/reviewcontract/v1.go"}, ChangedLines: 12}
				finding.EvidenceIDs = append(finding.EvidenceIDs, "repair")
				finding.Claim.RepairBoundary = "Only backend/internal/reviewcontract/ is in scope."
				assessment.Findings = []Finding{finding}
				assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
			})
		}
	})
}

func TestIncompleteFailedAndUnverifiableReviewsAreTypedSeparately(t *testing.T) {
	for _, completion := range []Completion{CompletionIncomplete, CompletionFailed, CompletionUnverifiable} {
		t.Run(string(completion), func(t *testing.T) {
			authority := testAuthority()
			assessment := testAssessment(t, authority)
			assessment.Completion = completion
			assessment.Consistency = ConsistencyUncertain
			assessment.Coverage[0] = CoverageUnit{ID: "acceptance:AC-1", Status: CoverageUnknown, Reason: "Evidence was unavailable.", EvidenceIDs: []string{}}
			assessment.Findings = []Finding{}
			if err := ValidateAssessment(authority, &assessment); err != nil {
				t.Fatal(err)
			}
			approved := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
			assertCode(t, approved.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeIncomplete)

			changesRequested := Submission{RunID: authority.RunID, Verdict: "changes_requested", Assessment: ptr(assessment)}
			if err := changesRequested.Validate(map[string]RunAuthority{authority.RunID: authority}); err != nil {
				t.Fatalf("changes_requested with %s assessment was rejected: %v", completion, err)
			}
		})
	}

	authority := testAuthority()
	assessment := testAssessment(t, authority)
	assessment.Coverage[0].Status = CoverageGap
	assessment.Coverage[0].Reason = "Caller review did not complete."
	assessment.Coverage[0].EvidenceIDs = []string{}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeIncomplete)
}

func TestStrictModeCannotBeDowngradedByAnOldClient(t *testing.T) {
	authority := testAuthority()
	authority.Mode = RunModeStrict
	assertCode(t, ValidateAssessment(authority, nil), CodeIncomplete)

	legacy := authority
	legacy.Mode = RunModeLegacy
	if err := ValidateAssessment(legacy, nil); err != nil {
		t.Fatalf("legacy run without assessment: %v", err)
	}

	if _, err := DecodeSubmission(strings.NewReader(`{"runId":"run-1","verdict":"approved","strictMode":false}`)); err == nil {
		t.Fatal("client-controlled strictMode was accepted")
	}
}

func TestSubmissionValidatesProposedNativeFields(t *testing.T) {
	authority := testAuthority()
	assessment := testAssessment(t, authority)
	base := Submission{
		RunID: authority.RunID, Verdict: "changes_requested", Event: "request_changes", Body: "reviewer proposal",
		Comments:   []SubmissionComment{{Path: "backend/internal/review.go", Line: 10, Side: "right", Body: "reviewer comment"}},
		Assessment: ptr(assessment),
	}
	if err := base.Validate(map[string]RunAuthority{authority.RunID: authority}); err != nil {
		t.Fatalf("valid proposal fields rejected: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*Submission)
	}{
		{name: "event/verdict mismatch", mutate: func(s *Submission) { s.Event = "APPROVE" }},
		{name: "unknown event", mutate: func(s *Submission) { s.Event = "PUBLISH" }},
		{name: "invalid inline comment", mutate: func(s *Submission) { s.Comments[0].Line = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			submission := base
			submission.Comments = append([]SubmissionComment(nil), base.Comments...)
			tc.mutate(&submission)
			assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidSchema)
		})
	}
}

func TestSubmissionAndFindingMustMatchThePinnedRun(t *testing.T) {
	t.Run("outer run id", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		submission := Submission{RunID: "lookup-alias", Verdict: "approved", Assessment: ptr(assessment)}
		assertCode(t, submission.Validate(map[string]RunAuthority{"lookup-alias": authority}), CodeAuthorityMismatch)
	})

	t.Run("source span head", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		assessment.Evidence[1].HeadSHA = strings.Repeat("d", 40)
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
	})

	t.Run("task acceptance clause", func(t *testing.T) {
		authority := testAuthority()
		authority.Acceptance = []AcceptanceClause{{
			ID: "AC-2", Text: "A different acceptance clause applies to this run.",
			TextSHA256: TextDigest("A different acceptance clause applies to this run."),
		}}
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)
	})
}

func TestApprovedSubmissionCannotContainBlockingFinding(t *testing.T) {
	t.Run("single submission", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		submission := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
		assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidClassification)
	})

	t.Run("batch submission", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		submission := Submission{Reviews: []Submission{{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}}}
		assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidClassification)
	})

	t.Run("changes requested permits blocker", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Findings = []Finding{testBlocker()}
		submission := Submission{RunID: authority.RunID, Verdict: "changes_requested", Assessment: ptr(assessment)}
		if err := submission.Validate(map[string]RunAuthority{authority.RunID: authority}); err != nil {
			t.Fatalf("changes_requested verdict with a blocker was rejected: %v", err)
		}
	})

	t.Run("approved permits advisory", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		advisory := testContractAdvisory()
		assessment.Findings = []Finding{advisory}
		submission := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
		if err := submission.Validate(map[string]RunAuthority{authority.RunID: authority}); err != nil {
			t.Fatalf("approved verdict with advisory finding was rejected: %v", err)
		}
	})

	t.Run("approved rejects advisory acceptance finding", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		finding := testBlocker()
		finding.Disposition = ApprovalAdvisory
		assessment.Findings = []Finding{finding}
		submission := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
		assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidClassification)
	})

	t.Run("approved rejects hold", func(t *testing.T) {
		authority := testAuthority()
		assessment := testAssessment(t, authority)
		assessment.Consistency = ConsistencyUncertain
		assessment.Findings = []Finding{{
			ID: "uncertain-1", RuleID: RuleCorrectness, CoverageUnitID: "component:review-contract",
			Origin: OriginUnknown, Disposition: ApprovalHold, RepairAuthorization: RepairNone,
			OwnerAttention: AttentionNone, Obligation: ObligationDisputed, Consequence: ConsequenceS4,
			Reachability: ReachUnknown, EvidenceStrength: EvidenceIncomparable, Urgency: UrgencyNone,
			Deferrability: DeferralUnresolved,
			Claim:         SemanticClaim{Title: "Impact could not be compared", UncertaintyReason: "Baseline input differs."},
			EvidenceIDs:   []string{},
		}}
		if err := ValidateAssessment(authority, &assessment); err != nil {
			t.Fatalf("complete assessment with explicit hold was rejected: %v", err)
		}
		submission := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
		assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidClassification)
	})

	t.Run("legacy approved result without assessment", func(t *testing.T) {
		authority := testAuthority()
		authority.Mode = RunModeLegacy
		submission := Submission{RunID: authority.RunID, Verdict: "approved"}
		if err := submission.Validate(map[string]RunAuthority{authority.RunID: authority}); err != nil {
			t.Fatalf("legacy approved result without assessment was rejected: %v", err)
		}
	})
}

func TestApprovedSubmissionRejectsMandatoryAndProtectedAdvisories(t *testing.T) {
	findingCases := []struct {
		name    string
		finding func() Finding
	}{
		{name: "mandatory project rule", finding: testMandatoryProjectBlocker},
		{name: "protected invariant", finding: testSecurityBlocker},
	}
	modes := []struct {
		name  string
		batch bool
	}{{name: "single"}, {name: "batch", batch: true}}

	for _, findingCase := range findingCases {
		for _, mode := range modes {
			t.Run(findingCase.name+"/"+mode.name, func(t *testing.T) {
				authority := testAuthority()
				assessment := testAssessment(t, authority)
				advisory := findingCase.finding()
				advisory.Disposition = ApprovalAdvisory
				assessment.Findings = []Finding{advisory}
				item := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
				var submission Submission
				if mode.batch {
					submission = Submission{Reviews: []Submission{item}}
				} else {
					submission = item
				}
				assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidClassification)
			})
		}
	}
}

func TestAcceptanceProjectAndProtectedFindingsAllowBlockingAndHold(t *testing.T) {
	findingCases := []struct {
		name    string
		finding func() Finding
	}{
		{name: "acceptance", finding: testBlocker},
		{name: "mandatory project rule", finding: testMandatoryProjectBlocker},
		{name: "protected invariant", finding: testSecurityBlocker},
	}
	for _, findingCase := range findingCases {
		for _, disposition := range []ApprovalDisposition{ApprovalBlocking, ApprovalHold} {
			t.Run(findingCase.name+"/"+string(disposition), func(t *testing.T) {
				authority := testAuthority()
				assessment := testAssessment(t, authority)
				finding := findingCase.finding()
				finding.Disposition = disposition
				if disposition == ApprovalHold {
					assessment.Consistency = ConsistencyUncertain
					finding.EvidenceStrength = EvidenceAnchoredIncomplete
					finding.Claim.UncertaintyReason = "The evidence leaves a required behavior unresolved."
				}
				assessment.Findings = []Finding{finding}
				if err := ValidateAssessment(authority, &assessment); err != nil {
					t.Fatalf("valid %s finding was rejected: %v", disposition, err)
				}
				submission := Submission{RunID: authority.RunID, Verdict: "changes_requested", Assessment: ptr(assessment)}
				if err := submission.Validate(map[string]RunAuthority{authority.RunID: authority}); err != nil {
					t.Fatalf("changes_requested with valid %s finding was rejected: %v", disposition, err)
				}
			})
		}
	}
}

func TestBatchApprovedSubmissionRejectsAdvisoryAcceptanceFinding(t *testing.T) {
	authority := testAuthority()
	assessment := testAssessment(t, authority)
	finding := testBlocker()
	finding.Disposition = ApprovalAdvisory
	assessment.Findings = []Finding{finding}
	submission := Submission{Reviews: []Submission{{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}}}
	assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidClassification)
}

func TestApprovedSubmissionCannotRetainOrReopenPriorBlockerOrHold(t *testing.T) {
	for _, disposition := range []ApprovalDisposition{ApprovalBlocking, ApprovalHold} {
		for _, transition := range []PriorTransition{PriorRetained, PriorReopened, PriorHeld} {
			t.Run(string(disposition)+"/"+string(transition), func(t *testing.T) {
				authority := testAuthority()
				authority.PriorFindings = []PriorFindingAuthority{{ID: "F-19", Disposition: disposition, RuleID: RuleCorrectness}}
				assessment := testAssessment(t, authority)
				prior := PriorFinding{ID: "F-19", Transition: transition}
				switch transition {
				case PriorReopened:
					prior.EvidenceIDs = []string{"entry"}
				case PriorHeld:
					prior.Reason = "The prior obligation remains unresolved."
				}
				assessment.Prior = []PriorFinding{prior}
				if err := ValidateAssessment(authority, &assessment); err != nil {
					t.Fatalf("valid unresolved prior state was rejected before verdict validation: %v", err)
				}
				submission := Submission{RunID: authority.RunID, Verdict: "approved", Assessment: ptr(assessment)}
				assertCode(t, submission.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidClassification)
			})
		}
	}
}

func TestPriorBlockerCannotDisappearOrBecomeAdvisory(t *testing.T) {
	authority := testAuthority()
	authority.PriorFindings = []PriorFindingAuthority{{ID: "F-17", Disposition: ApprovalBlocking}}
	assessment := testAssessment(t, authority)
	assertCode(t, ValidateAssessment(authority, &assessment), CodeIncomplete)

	assessment.Prior = []PriorFinding{{ID: "F-17", Transition: PriorAdvisory, EvidenceIDs: []string{}, Reason: "Reviewer changed its mind."}}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

	assessment.Prior = []PriorFinding{{ID: "F-17", Transition: PriorResolved, EvidenceIDs: []string{"entry"}, Reason: "Rechecked current target."}}
	assessment.Findings = []Finding{}
	if err := ValidateAssessment(authority, &assessment); err != nil {
		t.Fatal(err)
	}
}

func TestPriorHoldCannotBecomeAdvisoryAndNeedsCurrentEvidenceToResolveOrReopen(t *testing.T) {
	authority := testAuthority()
	authority.PriorFindings = []PriorFindingAuthority{{ID: "F-18", Disposition: ApprovalHold, RuleID: RuleCorrectness}}
	assessment := testAssessment(t, authority)
	assessment.Prior = []PriorFinding{{ID: "F-18", Transition: PriorAdvisory, Reason: "Reviewer withdrew the uncertainty."}}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

	assessment.Evidence = append(assessment.Evidence, testSpan("stale", strings.Repeat("a", 40), EvidenceEntry, 40))
	for _, transition := range []PriorTransition{PriorResolved, PriorReopened} {
		t.Run(string(transition)+" requires target evidence", func(t *testing.T) {
			assessment.Prior = []PriorFinding{{ID: "F-18", Transition: transition, EvidenceIDs: []string{"stale"}}}
			assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)

			assessment.Prior[0].EvidenceIDs = []string{"entry"}
			if err := ValidateAssessment(authority, &assessment); err != nil {
				t.Fatalf("current-target %s transition was rejected: %v", transition, err)
			}
		})
	}

	assessment.Prior = []PriorFinding{{ID: "F-18", Transition: PriorHeld, Reason: "The evidence remains incomparable."}}
	if err := ValidateAssessment(authority, &assessment); err != nil {
		t.Fatalf("preserving the prior hold was rejected: %v", err)
	}
}

func TestPriorBlockerDeferralRequiresOwnerPolicyAndCurrentEvidence(t *testing.T) {
	authority := testAuthority()
	authority.PriorFindings = []PriorFindingAuthority{{ID: "F-17", Disposition: ApprovalBlocking, RuleID: RuleCorrectness}}
	assessment := testAssessment(t, authority)
	deferred := PriorFinding{
		ID: "F-17", Transition: PriorDeferred, EvidenceIDs: []string{"entry"},
		Reason: "The preview remains disabled for this task.", DeferralPolicyID: "bounded-preview-deferral",
		DeferralPredicate: "The feature remains disabled by default.",
		Containment:       "Keep the preview path disabled.",
		DeferralExpiry:    "Recheck when preview support is enabled.",
		AccountableRole:   "desktop-owner",
	}
	assessment.Prior = []PriorFinding{{
		ID: "F-17", Transition: PriorDeferred, EvidenceIDs: []string{"entry"},
		Reason: "The preview remains disabled for this task.",
	}}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

	assessment.Prior = []PriorFinding{deferred}
	if err := ValidateAssessment(authority, &assessment); err != nil {
		t.Fatalf("owner-authorized prior deferral was rejected: %v", err)
	}

	assessment.Prior[0].DeferralPolicyID = "reviewer-invented"
	assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

	assessment.Prior[0] = deferred
	assessment.Prior[0].DeferralExpiry = "Never recheck."
	assertCode(t, ValidateAssessment(authority, &assessment), CodeAuthorityMismatch)

	assessment.Prior[0] = deferred
	assessment.Prior[0].EvidenceIDs = []string{}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)
}

func TestPriorDeferralRequiresTargetEvidenceForEveryDisposition(t *testing.T) {
	for _, disposition := range []ApprovalDisposition{ApprovalAdvisory, ApprovalHold} {
		t.Run(string(disposition), func(t *testing.T) {
			authority := testAuthority()
			authority.PriorFindings = []PriorFindingAuthority{{ID: "F-17", Disposition: disposition, RuleID: RuleCorrectness}}
			assessment := testAssessment(t, authority)
			assessment.Evidence = append(assessment.Evidence, testSpan("stale", strings.Repeat("a", 40), EvidenceEntry, 40))
			deferred := PriorFinding{
				ID: "F-17", Transition: PriorDeferred, EvidenceIDs: []string{"stale"},
				Reason: "The preview remains disabled for this task.", DeferralPolicyID: "bounded-preview-deferral",
				DeferralPredicate: "The feature remains disabled by default.",
				Containment:       "Keep the preview path disabled.",
				DeferralExpiry:    "Recheck when preview support is enabled.",
				AccountableRole:   "desktop-owner",
			}
			assessment.Prior = []PriorFinding{deferred}
			assertCode(t, ValidateAssessment(authority, &assessment), CodeMissingEvidence)

			assessment.Prior[0].EvidenceIDs = []string{"entry"}
			if err := ValidateAssessment(authority, &assessment); err != nil {
				t.Fatalf("target-pinned deferral evidence was rejected: %v", err)
			}
		})
	}
}

func TestSubmissionV1SingleAndBatchJSONRoundTrip(t *testing.T) {
	firstAuthority := testAuthority()
	first := Submission{
		RunID: firstAuthority.RunID, Verdict: "changes_requested", Event: "REQUEST_CHANGES",
		Body: "Review requires changes.", GithubReviewID: "901",
		Comments: []SubmissionComment{{
			Path: "backend/internal/reviewcontract/v1.go", Line: 42, Side: "RIGHT", Body: "Please address this finding.",
		}},
		Assessment: ptr(testAssessment(t, firstAuthority)),
	}
	secondAuthority := testAuthority()
	secondAuthority.RunID = "run-2"
	secondAuthority.TargetSHA = strings.Repeat("d", 40)
	secondAuthority.PlanDigest = TextDigest("review-plan/run-2")
	second := Submission{
		RunID: secondAuthority.RunID, Verdict: "approved", Event: "APPROVE",
		Body: "Review approved.", GithubReviewID: "902",
		Comments:   []SubmissionComment{{Path: "docs/native-review-policy-v1.md", Line: 12, Side: "LEFT", Body: "Historical note."}},
		Assessment: ptr(testAssessment(t, secondAuthority)),
	}

	tests := []struct {
		name        string
		submission  Submission
		authorities map[string]RunAuthority
	}{
		{name: "single", submission: first, authorities: map[string]RunAuthority{first.RunID: firstAuthority}},
		{name: "batch", submission: Submission{Reviews: []Submission{first, second}}, authorities: map[string]RunAuthority{first.RunID: firstAuthority, second.RunID: secondAuthority}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded, err := json.Marshal(tt.submission)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := DecodeSubmission(bytes.NewReader(encoded))
			if err != nil {
				t.Fatal(err)
			}
			reencoded, err := json.Marshal(decoded)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(encoded, reencoded) {
				t.Fatalf("round trip changed payload:\n%s\n%s", encoded, reencoded)
			}
			if err := decoded.Validate(tt.authorities); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBatchRejectsTopLevelSingleSubmissionFields(t *testing.T) {
	tests := []struct {
		name  string
		apply func(*Submission)
	}{
		{name: "run id", apply: func(s *Submission) { s.RunID = "outer-run" }},
		{name: "verdict", apply: func(s *Submission) { s.Verdict = "approved" }},
		{name: "assessment", apply: func(s *Submission) { s.Assessment = &Assessment{} }},
		{name: "event", apply: func(s *Submission) { s.Event = "APPROVE" }},
		{name: "body", apply: func(s *Submission) { s.Body = "Outer review body." }},
		{name: "github review id", apply: func(s *Submission) { s.GithubReviewID = "901" }},
		{name: "comments", apply: func(s *Submission) {
			s.Comments = []SubmissionComment{{Path: "backend/internal/reviewcontract/v1.go", Line: 1, Side: "RIGHT", Body: "Outer comment."}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authority := testAuthority()
			batch := Submission{Reviews: []Submission{{
				RunID: authority.RunID, Verdict: "approved", Assessment: ptr(testAssessment(t, authority)),
			}}}
			tt.apply(&batch)
			encoded, err := json.Marshal(batch)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := DecodeSubmission(bytes.NewReader(encoded))
			if err != nil {
				t.Fatal(err)
			}
			assertCode(t, decoded.Validate(map[string]RunAuthority{authority.RunID: authority}), CodeInvalidSchema)
		})
	}
}

func TestUnsupportedEvidenceCannotBePresentedAsBlocker(t *testing.T) {
	authority := testAuthority()
	assessment := testAssessment(t, authority)
	finding := testBlocker()
	finding.EvidenceStrength = EvidenceUnsupported
	assessment.Findings = []Finding{finding}
	assertCode(t, ValidateAssessment(authority, &assessment), CodeInvalidClassification)
}

func TestSubmissionDecoderRejectsUnknownSchemaFields(t *testing.T) {
	_, err := DecodeSubmission(strings.NewReader(`{"runId":"run-1","verdict":"approved","assessment":{"version":1,"priority":"P0"}}`))
	if err == nil {
		t.Fatal("unknown schema field was accepted")
	}
	var validationErr *ValidationError
	if errors.As(err, &validationErr) {
		t.Fatalf("decode error unexpectedly became a semantic validation result: %v", err)
	}
}

func testPolicy() Policy {
	acceptance := AcceptanceClause{ID: "AC-1", Text: "A mandatory check rejects an invalid state.", TextSHA256: TextDigest("A mandatory check rejects an invalid state.")}
	ruleIDs := []RuleID{
		RuleAcceptanceViolation, RuleCorrectness, RuleRegression, RuleSecurityIntegrity,
		RuleAPIArchitecture, RuleEssentialTests, RuleMandatoryProject,
	}
	rules := make([]RuleDefinition, 0, len(ruleIDs))
	for _, id := range ruleIDs {
		rules = append(rules, RuleDefinition{ID: id, Description: "Owner-approved category " + string(id)})
	}
	return Policy{
		Version: Version, OwnerID: "project-owner", Revision: "review-v1.2", SourceKind: PolicySourceOwnerConfig,
		SourceID: "project-settings/review-policy", TaskClass: "backend-feature", Rules: rules,
		Acceptance:      []AcceptanceClause{acceptance},
		SupportedInputs: []PolicyEntry{{ID: "supported-go-backend", Text: "Go backend under backend/"}},
		ExcludedInputs:  []PolicyEntry{{ID: "generated-code", Text: "Generated code is checked against its source generator."}},
		ProtectedInvariants: []PolicyEntry{{
			ID: "integrity", Text: "Do not weaken durable integrity or authorization invariants.",
			TextSHA256: TextDigest("Do not weaken durable integrity or authorization invariants."), RuleIDs: []RuleID{RuleSecurityIntegrity},
		}},
		MandatoryRules: []PolicyEntry{{
			ID: "no-route-bypass", Text: "The CLI must keep using the daemon HTTP boundary.",
			TextSHA256: TextDigest("The CLI must keep using the daemon HTTP boundary."), RuleIDs: []RuleID{RuleMandatoryProject},
		}},
		EvidenceProducers: []EvidenceProducer{{ID: "go-tests", Kind: "go-test", Description: "Owner-approved Go test runner receipt."}},
		RepairBoundaries: []RepairBoundary{{
			ID: "local-correction", RuleIDs: []RuleID{RuleAcceptanceViolation, RuleCorrectness},
			PathPatterns: []string{"backend/internal/*/*"}, MaxFiles: 2, MaxChangedLines: 32,
			Verification: "go test ./internal/reviewcontract", ForbiddenScopes: []string{"backend/internal/httpd/*", "backend/internal/storage/*", "backend/internal/cli/*"},
		}},
		Deferrals: []DeferralPolicy{{
			ID: "bounded-preview-deferral", RuleIDs: []RuleID{RuleCorrectness},
			Predicate: "The feature remains disabled by default.", Containment: "Keep the preview path disabled.",
			ExpiryEvent: "Recheck when preview support is enabled.", AccountableRole: "desktop-owner",
		}},
		AttentionRules: []AttentionRule{
			{ID: "grouped-integrity", RuleIDs: []RuleID{RuleSecurityIntegrity}, Trigger: "Several unresolved integrity reports share one cause.", RequiredEvidence: []string{"pinned_source_span"}, AccountableRole: "security-owner", Level: AttentionGrouped},
			{ID: "active-integrity", RuleIDs: []RuleID{RuleSecurityIntegrity}, Trigger: "Credible active exposure has no verified containment.", RequiredEvidence: []string{"trusted_producer_receipt"}, AccountableRole: "security-owner", Level: AttentionUrgent},
		},
		// Nil allowances intentionally have no defaults.
	}
}

func testAuthority() RunAuthority {
	policy := testPolicy()
	return RunAuthority{
		Mode: RunModeStrict, RunID: "run-1", TargetSHA: strings.Repeat("b", 40), Policy: policy,
		Acceptance: append([]AcceptanceClause(nil), policy.Acceptance...), PlanDigest: TextDigest("review-plan/run-1"),
		RequiredCoverage: []string{"acceptance:AC-1", "component:review-contract"},
	}
}

func testAssessment(t *testing.T, authority RunAuthority) Assessment {
	t.Helper()
	pin, err := authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	acceptanceDigest, err := SnapshotDigest(authority.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	evidence := []EvidenceReference{
		testSpan("entry", authority.TargetSHA, EvidenceEntry, 10),
		testSpan("branch", authority.TargetSHA, EvidenceBranch, 20),
		testSpan("output", authority.TargetSHA, EvidenceOutput, 30),
	}
	return Assessment{
		Version: Version, RunID: authority.RunID, TargetSHA: authority.TargetSHA, Policy: pin,
		Acceptance: append([]AcceptanceClause{}, authority.Acceptance...), AcceptanceDigest: acceptanceDigest,
		PlanDigest: authority.PlanDigest, Completion: CompletionComplete, Consistency: ConsistencyChecked,
		Coverage: []CoverageUnit{
			{ID: "acceptance:AC-1", Status: CoverageChecked, EvidenceIDs: []string{"entry"}},
			{ID: "component:review-contract", Status: CoverageChecked, EvidenceIDs: []string{"output"}},
		},
		Evidence: evidence, Prior: []PriorFinding{}, Findings: []Finding{},
	}
}

func testContractAdvisory() Finding {
	finding := testBlocker()
	finding.RuleID = RuleCorrectness
	finding.CoverageUnitID = "component:review-contract"
	finding.AcceptanceClauseID = ""
	finding.Obligation = ObligationContract
	finding.Disposition = ApprovalAdvisory
	return finding
}

func testBlocker() Finding {
	return Finding{
		ID: "candidate-1", RuleID: RuleAcceptanceViolation, CoverageUnitID: "acceptance:AC-1",
		AcceptanceClauseID: "AC-1", Origin: OriginFirstPass, Disposition: ApprovalBlocking,
		RepairAuthorization: RepairNone, OwnerAttention: AttentionNone, Obligation: ObligationAcceptance,
		Consequence: ConsequenceS4, Reachability: ReachSupported, EvidenceStrength: EvidenceCurrentStatic,
		Urgency: UrgencyBeforeAcceptance, Deferrability: DeferralForbidden,
		Claim: SemanticClaim{
			Title: "The required guard accepts the invalid state.", Trigger: "Input value is empty.",
			Preconditions: "A supported caller reaches the validation function.",
			Expected:      "The invalid state is rejected.", Oracle: "The acceptance clause requires an error.",
			Actual: "The function returns success.", Impact: "Invalid data can be committed.",
			Affected: "All callers that pass an empty value.", ConsideredGuards: "No caller-side guard exists.",
			WhyDeferralFails: "The task has a mandatory acceptance clause and no containment.",
			ProposedRepair:   "Reject the empty value at the shared boundary.",
			RepairBoundary:   "No automatic repair requested.", Verification: "Add a focused rejecting case.",
		},
		EvidenceIDs: []string{"entry", "branch", "output"},
	}
}

func testMandatoryProjectBlocker() Finding {
	finding := testBlocker()
	finding.RuleID = RuleMandatoryProject
	finding.CoverageUnitID = "component:review-contract"
	finding.AcceptanceClauseID = ""
	finding.Obligation = ObligationProjectRule
	finding.PolicyEntryID = "no-route-bypass"
	finding.Claim.Title = "The CLI bypasses the daemon boundary."
	finding.Claim.Oracle = "The owner rule requires the daemon HTTP boundary."
	finding.Claim.WhyDeferralFails = "The owner-enumerated project rule is mandatory."
	return finding
}

func testSecurityBlocker() Finding {
	finding := testBlocker()
	finding.RuleID = RuleSecurityIntegrity
	finding.Obligation = ObligationProtected
	finding.PolicyEntryID = "integrity"
	finding.AcceptanceClauseID = ""
	finding.Claim.Title = "The integrity invariant can be bypassed."
	return finding
}

func testSpan(id, treeSHA string, role EvidenceRole, line int) EvidenceReference {
	return EvidenceReference{
		ID: id, Kind: EvidenceSourceSpan, Role: role, HeadSHA: treeSHA,
		Path: "backend/internal/reviewcontract/v1.go", BlobSHA: strings.Repeat("c", 40),
		StartLine: line, EndLine: line + 1, ContentSHA256: TextDigest("pinned source " + id),
	}
}

func testReceipt(id, headSHA, producer, receiptDigest, subjectDigest string) EvidenceReference {
	return EvidenceReference{
		ID: id, Kind: EvidenceReceipt, Role: EvidenceOther, HeadSHA: headSHA, ProducerID: producer,
		ReceiptSHA256: receiptDigest, SubjectSHA256: subjectDigest,
	}
}

func comparisonDigest(t *testing.T, comparison ComparisonEvidence) string {
	t.Helper()
	encoded, err := json.Marshal(comparison)
	if err != nil {
		t.Fatal(err)
	}
	return TextDigest(string(encoded))
}

func assertCode(t *testing.T, err error, want ValidationCode) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected validation code %q", want)
	}
	if got := ErrorCode(err); got != want {
		t.Fatalf("error code = %q, want %q (error: %v)", got, want, err)
	}
}

func ptr[T any](value T) *T {
	return &value
}

// CI/check receipts are a merge gate, not a review prerequisite: a structural-only
// authority with zero deterministic receipt requirements is valid, while a
// requirement carried by an already-pinned run is still validated.
func TestStructuralOnlyAuthorityDoesNotRequireCIReceipts(t *testing.T) {
	authority := testAuthority()
	authority.QualificationProfile = QualificationProfileStructuralOnly
	if _, err := authority.ReviewerContext(); err != nil {
		t.Fatalf("structural-only authority without receipt requirements = %v, want valid", err)
	}
	authority.RequiredReceiptRequirements = []DeterministicReceiptRequirement{{
		ProducerID: "not-in-policy", ProducerKind: "github-checks", Coverage: []string{"acceptance:AC-1"},
	}}
	if got := ErrorCode(func() error { _, err := authority.ReviewerContext(); return err }()); got != CodeAuthorityMismatch {
		t.Fatalf("pinned requirement with unknown producer code = %q, want authority mismatch", got)
	}
	authority.QualificationProfile = QualificationProfileReceiptQualified
	if got := ErrorCode(func() error { _, err := authority.ReviewerContext(); return err }()); got != CodeAuthorityMismatch {
		t.Fatalf("receipt-qualified authority with receipt requirements code = %q, want authority mismatch", got)
	}
}
