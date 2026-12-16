package reviewledger

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestPrepareKeepsStableIDAcrossMoveResolveAndReopen(t *testing.T) {
	policy := ledgerTestPolicy()
	firstAuth, firstRun := ledgerTestRun(policy, "run-1", strings.Repeat("a", 40))
	first := ledgerTestAssessment(t, firstAuth)
	a, b := ledgerTestFinding(), ledgerTestFinding()
	a.Claim.Title, b.Claim.Title = "Finding A", "Finding B"
	a.ID, b.ID = "", ""
	first.Findings = []reviewcontract.Finding{a, b}
	p1, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, firstAuth, firstRun, first, "changes_requested", 0, 1))
	if err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if len(p1.AssignedIDs) != 2 {
		t.Fatalf("daemon IDs = %v", p1.AssignedIDs)
	}
	aID, bID := p1.AssignedIDs[0], p1.AssignedIDs[1]
	if aID == "" || bID == "" || aID == bID {
		t.Fatalf("invalid daemon IDs: %q, %q", aID, bID)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, p1)

	secondAuth, secondRun := ledgerTestRun(policy, "run-2", strings.Repeat("b", 40))
	secondAuth.PriorFindings = []reviewcontract.PriorFindingAuthority{
		{ID: aID, RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalBlocking},
		{ID: bID, RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalBlocking},
	}
	second := ledgerTestAssessment(t, secondAuth)
	second.Prior = []reviewcontract.PriorFinding{
		{ID: aID, Transition: reviewcontract.PriorRetained},
		{ID: bID, Transition: reviewcontract.PriorResolved, EvidenceIDs: []string{"entry"}, Reason: "Current target confirms the fix."},
	}
	moved := ledgerTestFinding()
	moved.ID, moved.PriorID = aID, aID
	moved.Origin = reviewcontract.OriginLateDiscovery // untrusted; the reducer restores the original origin.
	moved.EvidenceIDs = []string{"entry", "branch", "output"}
	second.Evidence = ledgerTestEvidence(secondAuth.TargetSHA, 100)
	second.Findings = []reviewcontract.Finding{moved}
	p2, err := Prepare(current, ledgerTestInput(t, secondAuth, secondRun, second, "changes_requested", current.Revision, 2))
	if err != nil {
		t.Fatalf("retain A and resolve B: %v", err)
	}
	current = applyPrepared(current, p2)
	if current.Findings[aID].Origin != reviewcontract.OriginFirstPass || current.Findings[aID].State != StateOpen {
		t.Fatalf("moved A = %+v", current.Findings[aID])
	}
	if current.Findings[aID].EvidenceJSON == p1.Findings[0].EvidenceJSON {
		t.Fatal("line-moved finding did not retain new exact evidence coordinates")
	}
	if current.Findings[bID].State != StateResolved {
		t.Fatalf("B state = %q, want resolved", current.Findings[bID].State)
	}

	thirdAuth, thirdRun := ledgerTestRun(policy, "run-3", strings.Repeat("c", 40))
	thirdAuth.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: aID, RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalBlocking}}
	third := ledgerTestAssessment(t, thirdAuth)
	third.Prior = []reviewcontract.PriorFinding{{ID: aID, Transition: reviewcontract.PriorResolved, EvidenceIDs: []string{"entry"}, Reason: "Rechecked after the fix."}}
	p3, err := Prepare(current, ledgerTestInput(t, thirdAuth, thirdRun, third, "approved", current.Revision, 3))
	if err != nil {
		t.Fatalf("resolve A: %v", err)
	}
	current = applyPrepared(current, p3)
	if current.Findings[aID].State != StateResolved {
		t.Fatalf("A state = %q", current.Findings[aID].State)
	}

	fourthAuth, fourthRun := ledgerTestRun(policy, "run-4", strings.Repeat("d", 40))
	fourthAuth.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: aID, RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalBlocking}}
	fourth := ledgerTestAssessment(t, fourthAuth)
	fourth.Prior = []reviewcontract.PriorFinding{{ID: aID, Transition: reviewcontract.PriorReopened, EvidenceIDs: []string{"entry"}, Reason: "The same violation recurred."}}
	reopened := ledgerTestFinding()
	reopened.ID, reopened.PriorID = aID, aID
	reopened.EvidenceIDs = []string{"entry", "branch", "output"}
	fourth.Findings = []reviewcontract.Finding{reopened}
	p4, err := Prepare(current, ledgerTestInput(t, fourthAuth, fourthRun, fourth, "changes_requested", current.Revision, 4))
	if err != nil {
		t.Fatalf("reopen A: %v", err)
	}
	current = applyPrepared(current, p4)
	if current.Findings[aID].ID != aID || current.Findings[aID].Origin != reviewcontract.OriginFirstPass ||
		current.Findings[aID].State != StateOpen || current.Findings[aID].RecurrenceCount != 1 {
		t.Fatalf("reopened A = %+v", current.Findings[aID])
	}
}

func TestPrepareRejectsUnknownAliasesOmissionAndStaleAuthority(t *testing.T) {
	policy := ledgerTestPolicy()
	auth, run := ledgerTestRun(policy, "run-1", strings.Repeat("a", 40))
	assessment := ledgerTestAssessment(t, auth)
	finding := ledgerTestFinding()
	finding.ID = "reviewer-invented"
	assessment.Findings = []reviewcontract.Finding{finding}
	if _, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, auth, run, assessment, "changes_requested", 0, 1)); err == nil {
		t.Fatal("accepted a reviewer-invented ID")
	}

	existing := Finding{ID: "finding-server-1", RuleID: reviewcontract.RuleAcceptanceViolation, Origin: reviewcontract.OriginFirstPass, State: StateOpen, Disposition: reviewcontract.ApprovalBlocking}
	current := Ledger{Key: Key{Provider: "github", Host: "github.com", Repository: "acme/repo", Number: 41}, Revision: 1,
		TargetSHA: strings.Repeat("a", 40), PolicyRevision: policy.Revision, PolicyDigest: mustPolicyDigest(t, policy), Findings: map[string]Finding{existing.ID: existing}}
	currentAuth, currentRun := ledgerTestRun(policy, "run-2", strings.Repeat("b", 40))
	currentAuth.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: existing.ID, RuleID: existing.RuleID, Disposition: existing.Disposition}}
	currentAssessment := ledgerTestAssessment(t, currentAuth)
	currentAssessment.Prior = []reviewcontract.PriorFinding{{ID: existing.ID, Transition: reviewcontract.PriorRetained}}
	alias := ledgerTestFinding()
	alias.ID, alias.PriorID = "finding-other", existing.ID
	currentAssessment.Findings = []reviewcontract.Finding{alias}
	if _, err := Prepare(current, ledgerTestInput(t, currentAuth, currentRun, currentAssessment, "changes_requested", 1, 2)); !errors.Is(err, ErrConflict) {
		t.Fatalf("alias error = %v, want conflict", err)
	}

	currentAssessment.Findings = nil
	currentAssessment.Prior = nil
	if _, err := Prepare(current, ledgerTestInput(t, currentAuth, currentRun, currentAssessment, "changes_requested", 1, 2)); err == nil {
		t.Fatal("accepted an omitted outstanding prior ID")
	}

	currentAssessment.Prior = []reviewcontract.PriorFinding{{ID: existing.ID, Transition: reviewcontract.PriorRetained}}
	input := ledgerTestInput(t, currentAuth, currentRun, currentAssessment, "changes_requested", 1, 2)
	input.LatestHeadSHA = strings.Repeat("c", 40)
	if _, err := Prepare(current, input); !errors.Is(err, ErrStale) {
		t.Fatalf("stale head error = %v", err)
	}
	input = ledgerTestInput(t, currentAuth, currentRun, currentAssessment, "changes_requested", 1, 2)
	input.CurrentPolicyRevision = "old-policy"
	if _, err := Prepare(current, input); !errors.Is(err, ErrStale) {
		t.Fatalf("policy drift error = %v", err)
	}
}

func TestPreparePreservesOpenFindingAcrossPolicyRevisionAndLegacyUnknown(t *testing.T) {
	policy := ledgerTestPolicy()
	firstAuth, firstRun := ledgerTestRun(policy, "policy-run-1", strings.Repeat("a", 40))
	first := ledgerTestAssessment(t, firstAuth)
	first.Findings = []reviewcontract.Finding{ledgerTestFinding()}
	created, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, firstAuth, firstRun, first, "changes_requested", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, created)
	var findingID string
	for findingID = range current.Findings {
		break
	}

	newPolicy := ledgerTestPolicy()
	newPolicy.Revision = "policy-v2"
	secondAuth, secondRun := ledgerTestRun(newPolicy, "policy-run-2", strings.Repeat("b", 40))
	secondAuth.PriorFindings = []reviewcontract.PriorFindingAuthority{{
		ID: findingID, RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalBlocking,
	}}
	second := ledgerTestAssessment(t, secondAuth)
	second.Prior = []reviewcontract.PriorFinding{{ID: findingID, Transition: reviewcontract.PriorRetained}}
	moved := ledgerTestFinding()
	moved.ID, moved.PriorID = findingID, findingID
	moved.EvidenceIDs = []string{"entry", "branch", "output"}
	second.Evidence = ledgerTestEvidence(secondAuth.TargetSHA, 140)
	second.Findings = []reviewcontract.Finding{moved}
	updated, err := Prepare(current, ledgerTestInput(t, secondAuth, secondRun, second, "changes_requested", current.Revision, 2))
	if err != nil {
		t.Fatalf("retain across policy revision: %v", err)
	}
	current = applyPrepared(current, updated)
	finding := current.Findings[findingID]
	if finding.OriginPolicyRevision != policy.Revision || finding.LatestPolicyRevision != newPolicy.Revision || finding.State != StateOpen {
		t.Fatalf("policy migration changed or lost obligation lineage: %+v", finding)
	}

	legacyAuth, legacyRun := ledgerTestRun(policy, "legacy-run", strings.Repeat("c", 40))
	legacy := ledgerTestAssessment(t, legacyAuth)
	legacy.Findings = []reviewcontract.Finding{ledgerTestFinding()}
	unknown, err := Prepare(Ledger{LegacyHistoryUnknown: true, Findings: map[string]Finding{}},
		ledgerTestInput(t, legacyAuth, legacyRun, legacy, "changes_requested", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if unknown.Findings[0].Origin != reviewcontract.OriginUnknown || !unknown.LegacyHistoryUnknown {
		t.Fatalf("legacy history was inferred: %+v", unknown)
	}
}

func TestPrepareKeepsHoldAndAdvisoryNonBlocking(t *testing.T) {
	policy := ledgerTestPolicy()
	advAuth, advRun := ledgerTestRun(policy, "advisory-run", strings.Repeat("e", 40))
	adv := ledgerTestAssessment(t, advAuth)
	finding := ledgerTestFinding()
	finding.ID, finding.RuleID, finding.CoverageUnitID = "", reviewcontract.RuleCorrectness, "component:review-contract"
	finding.AcceptanceClauseID, finding.Obligation = "", reviewcontract.ObligationContract
	finding.Disposition = reviewcontract.ApprovalAdvisory
	finding.RepairAuthorization = reviewcontract.RepairNone
	finding.EvidenceIDs = []string{"entry", "branch", "output"}
	adv.Findings = []reviewcontract.Finding{finding}
	p, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, advAuth, advRun, adv, "approved", 0, 1))
	if err != nil {
		t.Fatalf("advisory assessment: %v", err)
	}
	if p.HoldActive || p.Verdict != "approved" || len(p.Findings) != 1 || p.Findings[0].State != StateAdvisory {
		t.Fatalf("advisory result = %+v", p)
	}

	holdAuth, holdRun := ledgerTestRun(policy, "hold-run", strings.Repeat("f", 40))
	hold := ledgerTestAssessment(t, holdAuth)
	hold.Consistency = reviewcontract.ConsistencyUncertain
	holdFinding := ledgerTestFinding()
	holdFinding.ID, holdFinding.Disposition = "", reviewcontract.ApprovalHold
	holdFinding.EvidenceStrength = reviewcontract.EvidenceAnchoredIncomplete
	holdFinding.Claim.UncertaintyReason = "Current evidence is incomplete."
	hold.Findings = []reviewcontract.Finding{holdFinding}
	hold.Uncertainty = []string{"Could not establish whether the guard is reachable."}
	held, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, holdAuth, holdRun, hold, "", 0, 1))
	if err != nil {
		t.Fatalf("hold assessment: %v", err)
	}
	if !held.HoldActive || held.Verdict != "" || held.Status != "held" {
		t.Fatalf("hold result = %+v", held)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, held)

	nextAuth, nextRun := ledgerTestRun(policy, "hold-run-2", strings.Repeat("1", 40))
	holdID := held.AssignedIDs[0]
	nextAuth.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: holdID, RuleID: reviewcontract.RuleAcceptanceViolation, Disposition: reviewcontract.ApprovalHold}}
	next := ledgerTestAssessment(t, nextAuth)
	next.Prior = []reviewcontract.PriorFinding{{ID: holdID, Transition: reviewcontract.PriorHeld, Reason: "The uncertainty remains."}}
	continued, err := Prepare(current, ledgerTestInput(t, nextAuth, nextRun, next, "", current.Revision, 2))
	if err != nil {
		t.Fatalf("preserve hold: %v", err)
	}
	if !continued.HoldActive || continued.Verdict != "" {
		t.Fatalf("continued hold = %+v", continued)
	}
}

func TestPrepareClearsAssessmentOnlyHoldAfterCompleteRecheck(t *testing.T) {
	policy := ledgerTestPolicy()
	firstAuth, firstRun := ledgerTestRun(policy, "uncertain-run", strings.Repeat("a", 40))
	first := ledgerTestAssessment(t, firstAuth)
	firstResult, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, firstAuth, firstRun, first, "approved", 0, 1))
	if err != nil {
		t.Fatalf("seed completed assessment: %v", err)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, firstResult)
	// Older persisted review rows could hold the PR without a structured held
	// finding. A complete recheck must be able to release that uncertainty.
	current.HoldActive, current.HoldReason = true, "Could not verify the earlier target."
	if len(current.Findings) != 0 {
		t.Fatalf("seed unexpectedly contains findings: %+v", current)
	}

	secondAuth, secondRun := ledgerTestRun(policy, "verified-run", strings.Repeat("b", 40))
	second := ledgerTestAssessment(t, secondAuth)
	cleared, err := Prepare(current, ledgerTestInput(t, secondAuth, secondRun, second, "approved", current.Revision, 2))
	if err != nil {
		t.Fatalf("complete recheck: %v", err)
	}
	if cleared.HoldActive || cleared.HoldReason != "" || cleared.Verdict != "approved" {
		t.Fatalf("complete recheck did not clear assessment-only hold: %+v", cleared)
	}
}

func TestOwnerDecisionIsBoundToRequestRevisionAndCurrentEvidence(t *testing.T) {
	policy := ledgerTestPolicy()
	authority, run := ledgerTestRun(policy, "decision-run", strings.Repeat("9", 40))
	assessment := ledgerTestAssessment(t, authority)
	finding := ledgerTestFinding()
	finding.ID = ""
	assessment.Findings = []reviewcontract.Finding{finding}
	prepared, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, authority, run, assessment, "changes_requested", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, prepared)
	payload := []byte(`{"findingIds":["` + prepared.AssignedIDs[0] + `"],"options":["confirm","resolve"]}`)
	request, err := PrepareDecisionRequest(current, DecisionRequestInput{ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID, PolicyRevision: current.PolicyRevision,
		PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision, PlanDigest: current.PlanDigest,
		Payload: payload, DecisionBasisJSON: `{"basis":"owner checkpoint"}`})
	if err != nil {
		t.Fatalf("prepare grouped request: %v", err)
	}
	unknownRequest := DecisionRequestInput{ExpectedRevision: current.Revision, TargetSHA: current.TargetSHA,
		PolicyOwnerID: current.PolicyOwnerID, PolicyRevision: current.PolicyRevision, PolicyDigest: current.PolicyDigest,
		CoverageRevision: current.CoverageRevision, PlanDigest: current.PlanDigest,
		Payload: []byte(`{"findingIds":["finding-unknown"]}`), DecisionBasisJSON: `{"basis":"owner checkpoint"}`}
	if _, err := PrepareDecisionRequest(current, unknownRequest); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown grouped request ID error = %v", err)
	}
	if request.Revision != 1 || request.LedgerRevision != current.Revision+1 {
		t.Fatalf("request revision = %+v", request)
	}
	current.Revision = request.LedgerRevision
	current.OwnerRequestRevision, current.OwnerRequestPayloadDigest = request.Revision, request.PayloadDigest
	input := OwnerDispositionInput{DispositionID: "owner-choice-1", FindingID: prepared.AssignedIDs[0],
		RequestRevision: request.Revision, RequestDigest: request.PayloadDigest, ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, CurrentHeadSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID,
		PolicyRevision: current.PolicyRevision, PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision,
		PlanDigest: current.PlanDigest, Disposition: "confirmed", Evidence: []reviewcontract.EvidenceReference{
			ledgerTestSpan("owner-witness", current.TargetSHA, reviewcontract.EvidenceOutput, 50)},
		DecisionBasisJSON: `{"basis":"tested the current fix"}`, Reason: "The evidence confirms the blocker.",
		Actor: "project-owner", Now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}
	ownerDecision, err := PrepareOwnerDisposition(current, current.Findings[input.FindingID], request, input)
	if err != nil {
		t.Fatalf("prepare owner disposition: %v", err)
	}
	if ownerDecision.LedgerRevision != current.Revision+1 || ownerDecision.RequestDigest == "" {
		t.Fatalf("owner disposition = %+v", ownerDecision)
	}
	outOfGroup := input
	outOfGroup.FindingID = "finding-outside-request"
	if _, err := PrepareOwnerDisposition(current, current.Findings[input.FindingID], request, outOfGroup); !errors.Is(err, ErrInvalid) {
		t.Fatalf("out-of-group owner disposition error = %v", err)
	}
	stale := input
	stale.ExpectedRevision++
	if _, err := PrepareOwnerDisposition(current, current.Findings[input.FindingID], request, stale); !errors.Is(err, ErrStale) {
		t.Fatalf("stale owner disposition error = %v", err)
	}
}

func TestOwnerDispositionAppliesV1EvidenceValidation(t *testing.T) {
	policy := ledgerTestPolicy()
	authority, run := ledgerTestRun(policy, "evidence-run", strings.Repeat("9", 40))
	assessment := ledgerTestAssessment(t, authority)
	finding := ledgerTestFinding()
	finding.ID = ""
	assessment.Findings = []reviewcontract.Finding{finding}
	prepared, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, authority, run, assessment, "changes_requested", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, prepared)
	findingID := prepared.AssignedIDs[0]
	request, err := PrepareDecisionRequest(current, DecisionRequestInput{ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID, PolicyRevision: current.PolicyRevision,
		PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision, PlanDigest: current.PlanDigest,
		Payload: []byte(`{"findingIds":["` + findingID + `"]}`), DecisionBasisJSON: `{"basis":"owner checkpoint"}`})
	if err != nil {
		t.Fatal(err)
	}
	current.Revision, current.OwnerRequestRevision, current.OwnerRequestPayloadDigest = request.LedgerRevision, request.Revision, request.PayloadDigest
	input := OwnerDispositionInput{DispositionID: "evidence-decision", FindingID: findingID,
		RequestRevision: request.Revision, RequestDigest: request.PayloadDigest, ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, CurrentHeadSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID,
		PolicyRevision: current.PolicyRevision, PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision,
		PlanDigest: current.PlanDigest, Disposition: "confirmed", Evidence: []reviewcontract.EvidenceReference{
			ledgerTestSpan("owner-witness", current.TargetSHA, reviewcontract.EvidenceOutput, 50)},
		DecisionBasisJSON: `{"basis":"current evidence"}`, Reason: "Confirmed against current evidence.",
		Actor: "project-owner", Now: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}
	validSource := input.Evidence[0]
	invalidSources := []struct {
		name string
		edit func(*reviewcontract.EvidenceReference)
	}{
		{"invalid head object ID", func(ref *reviewcontract.EvidenceReference) { ref.HeadSHA = "not-an-object-id" }},
		{"invalid blob object ID", func(ref *reviewcontract.EvidenceReference) { ref.BlobSHA = strings.Repeat("g", 40) }},
		{"malformed content digest", func(ref *reviewcontract.EvidenceReference) { ref.ContentSHA256 = "sha256:bad" }},
		{"unsafe repository path", func(ref *reviewcontract.EvidenceReference) { ref.Path = "../outside.go" }},
		{"missing evidence role", func(ref *reviewcontract.EvidenceReference) { ref.Role = "" }},
		{"unknown evidence role", func(ref *reviewcontract.EvidenceReference) { ref.Role = "owner-assertion" }},
		{"source span with receipt fields", func(ref *reviewcontract.EvidenceReference) { ref.ProducerID = "go-tests" }},
	}
	for _, test := range invalidSources {
		t.Run(test.name, func(t *testing.T) {
			bad := input
			bad.Evidence = []reviewcontract.EvidenceReference{validSource}
			test.edit(&bad.Evidence[0])
			if _, err := PrepareOwnerDisposition(current, current.Findings[findingID], request, bad); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid evidence accepted: %v", err)
			}
		})
	}
	duplicate := input
	duplicate.Evidence = []reviewcontract.EvidenceReference{validSource, validSource}
	if _, err := PrepareOwnerDisposition(current, current.Findings[findingID], request, duplicate); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate evidence IDs accepted: %v", err)
	}
	validReceipt := reviewcontract.EvidenceReference{ID: "trusted-receipt", Kind: reviewcontract.EvidenceReceipt,
		Role: reviewcontract.EvidenceOutput, HeadSHA: current.TargetSHA, ProducerID: "go-tests",
		ReceiptSHA256: "sha256:" + strings.Repeat("a", 64), SubjectSHA256: "sha256:" + strings.Repeat("b", 64)}
	if _, err := PrepareOwnerDisposition(current, current.Findings[findingID], request, withOwnerEvidence(input, validReceipt)); err != nil {
		t.Fatalf("policy-approved receipt rejected: %v", err)
	}
	invalidReceipts := []struct {
		name string
		edit func(*reviewcontract.EvidenceReference)
	}{
		{"unapproved producer", func(ref *reviewcontract.EvidenceReference) { ref.ProducerID = "unknown-tests" }},
		{"malformed receipt digest", func(ref *reviewcontract.EvidenceReference) { ref.ReceiptSHA256 = "fabricated" }},
		{"receipt with source path", func(ref *reviewcontract.EvidenceReference) { ref.Path = "backend/test.go" }},
	}
	for _, test := range invalidReceipts {
		t.Run(test.name, func(t *testing.T) {
			badReceipt := validReceipt
			test.edit(&badReceipt)
			if _, err := PrepareOwnerDisposition(current, current.Findings[findingID], request, withOwnerEvidence(input, badReceipt)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid receipt accepted: %v", err)
			}
		})
	}
	withoutPolicy := current
	withoutPolicy.PolicyJSON = ""
	if _, err := PrepareOwnerDisposition(withoutPolicy, withoutPolicy.Findings[findingID], request, withOwnerEvidence(input, validReceipt)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("receipt without current pinned policy error = %v", err)
	}
}

func TestOwnerDeferralUsesCurrentPolicyAfterRetainedFinding(t *testing.T) {
	oldPolicy := ledgerTestPolicy()
	firstAuth, firstRun := ledgerTestRun(oldPolicy, "deferral-policy-v1", strings.Repeat("a", 40))
	first := ledgerTestAssessment(t, firstAuth)
	finding := ledgerTestFinding()
	finding.ID, finding.RuleID = "", reviewcontract.RuleCorrectness
	finding.CoverageUnitID, finding.AcceptanceClauseID = "component:review-contract", ""
	finding.Obligation, finding.Deferrability = reviewcontract.ObligationOptionalGoal, reviewcontract.DeferralAllowed
	finding.Disposition, finding.EvidenceIDs = reviewcontract.ApprovalBlocking, []string{"entry", "branch", "output"}
	finding.DeferralPolicyID = "bounded-preview-deferral"
	finding.DeferralPredicate = oldPolicy.Deferrals[0].Predicate
	finding.Containment, finding.DeferralExpiry, finding.AccountableRole = oldPolicy.Deferrals[0].Containment, oldPolicy.Deferrals[0].ExpiryEvent, oldPolicy.Deferrals[0].AccountableRole
	finding.Claim.DeferralApplicability = "The preview feature remains disabled in this plan."
	first.Findings = []reviewcontract.Finding{finding}
	created, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, firstAuth, firstRun, first, "changes_requested", 0, 1))
	if err != nil {
		t.Fatalf("create deferrable finding: %v", err)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, created)
	findingID := created.AssignedIDs[0]
	oldFindingJSON := current.Findings[findingID].FindingJSON

	newPolicy := oldPolicy
	newPolicy.Revision = "policy-v2"
	newPolicy.Deferrals = append([]reviewcontract.DeferralPolicy(nil), oldPolicy.Deferrals...)
	newPolicy.Deferrals[0].Predicate = "The owner has disabled preview through the current policy."
	secondAuth, secondRun := ledgerTestRun(newPolicy, "deferral-policy-v2", strings.Repeat("b", 40))
	secondAuth.PriorFindings = []reviewcontract.PriorFindingAuthority{{ID: findingID, RuleID: reviewcontract.RuleCorrectness,
		Disposition: reviewcontract.ApprovalBlocking}}
	second := ledgerTestAssessment(t, secondAuth)
	second.Prior = []reviewcontract.PriorFinding{{ID: findingID, Transition: reviewcontract.PriorRetained}}
	updated, err := Prepare(current, ledgerTestInput(t, secondAuth, secondRun, second, "changes_requested", current.Revision, 2))
	if err != nil {
		t.Fatalf("retain finding after policy update: %v", err)
	}
	current = applyPrepared(current, updated)
	if current.Findings[findingID].FindingJSON != oldFindingJSON || current.PolicyRevision != newPolicy.Revision {
		t.Fatalf("test did not retain old finding details under current policy: finding=%+v policy=%s", current.Findings[findingID], current.PolicyRevision)
	}
	request, err := PrepareDecisionRequest(current, DecisionRequestInput{ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID, PolicyRevision: current.PolicyRevision,
		PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision, PlanDigest: current.PlanDigest,
		Payload: []byte(`{"findingIds":["` + findingID + `"]}`), DecisionBasisJSON: `{"basis":"owner checkpoint"}`})
	if err != nil {
		t.Fatal(err)
	}
	current.Revision, current.OwnerRequestRevision, current.OwnerRequestPayloadDigest = request.LedgerRevision, request.Revision, request.PayloadDigest
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	input := OwnerDispositionInput{DispositionID: "current-policy-deferral", FindingID: findingID,
		RequestRevision: request.Revision, RequestDigest: request.PayloadDigest, ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, CurrentHeadSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID,
		PolicyRevision: current.PolicyRevision, PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision,
		PlanDigest: current.PlanDigest, Disposition: "deferred", Evidence: []reviewcontract.EvidenceReference{
			ledgerTestSpan("owner-witness", current.TargetSHA, reviewcontract.EvidenceOutput, 70)},
		DecisionBasisJSON: `{"basis":"current owner policy"}`, Reason: "The current deferral terms apply.", Actor: "project-owner",
		DeferralPolicyID: "bounded-preview-deferral", DeferralPredicate: oldPolicy.Deferrals[0].Predicate,
		Containment: oldPolicy.Deferrals[0].Containment, DeferralExpiry: oldPolicy.Deferrals[0].ExpiryEvent,
		AccountableRole: oldPolicy.Deferrals[0].AccountableRole, Now: now, ExpiresAt: now.Add(time.Hour)}
	if _, err := PrepareOwnerDisposition(current, current.Findings[findingID], request, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("obsolete policy terms error = %v", err)
	}
	input.DeferralPredicate = newPolicy.Deferrals[0].Predicate
	if _, err := PrepareOwnerDisposition(current, current.Findings[findingID], request, input); err != nil {
		t.Fatalf("current owner policy terms rejected: %v", err)
	}
	withoutPolicy := current
	withoutPolicy.PolicyJSON = ""
	if _, err := PrepareOwnerDisposition(withoutPolicy, withoutPolicy.Findings[findingID], request, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("deferral without current policy snapshot error = %v", err)
	}
}

func withOwnerEvidence(input OwnerDispositionInput, evidence reviewcontract.EvidenceReference) OwnerDispositionInput {
	input.Evidence = []reviewcontract.EvidenceReference{evidence}
	return input
}

func TestExpiredDeferralCannotBeRecorded(t *testing.T) {
	policy := ledgerTestPolicy()
	authority, run := ledgerTestRun(policy, "defer-run", strings.Repeat("a", 40))
	assessment := ledgerTestAssessment(t, authority)
	finding := ledgerTestFinding()
	finding.ID, finding.RuleID = "", reviewcontract.RuleCorrectness
	finding.CoverageUnitID, finding.AcceptanceClauseID = "component:review-contract", ""
	finding.Obligation, finding.Deferrability = reviewcontract.ObligationOptionalGoal, reviewcontract.DeferralAllowed
	finding.Disposition, finding.EvidenceIDs = reviewcontract.ApprovalBlocking, []string{"entry", "branch", "output"}
	finding.DeferralPolicyID = "bounded-preview-deferral"
	finding.DeferralPredicate = "The feature remains disabled by default."
	finding.Containment, finding.DeferralExpiry, finding.AccountableRole = "Keep the preview path disabled.", "Recheck when preview support is enabled.", "desktop-owner"
	finding.Claim.DeferralApplicability = "The preview feature remains disabled in this plan."
	assessment.Findings = []reviewcontract.Finding{finding}
	prepared, err := Prepare(Ledger{Findings: map[string]Finding{}}, ledgerTestInput(t, authority, run, assessment, "changes_requested", 0, 1))
	if err != nil {
		t.Fatalf("prepare optional finding: %v", err)
	}
	current := applyPrepared(Ledger{LegacyHistoryUnknown: false}, prepared)
	request, err := PrepareDecisionRequest(current, DecisionRequestInput{ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID, PolicyRevision: current.PolicyRevision,
		PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision, PlanDigest: current.PlanDigest,
		Payload: []byte(`{"findingIds":["` + prepared.AssignedIDs[0] + `"]}`), DecisionBasisJSON: `{"basis":"defer review"}`})
	if err != nil {
		t.Fatal(err)
	}
	current.Revision, current.OwnerRequestRevision, current.OwnerRequestPayloadDigest = request.LedgerRevision, request.Revision, request.PayloadDigest
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	input := OwnerDispositionInput{DispositionID: "expired-choice", FindingID: prepared.AssignedIDs[0],
		RequestRevision: request.Revision, RequestDigest: request.PayloadDigest, ExpectedRevision: current.Revision,
		TargetSHA: current.TargetSHA, CurrentHeadSHA: current.TargetSHA, PolicyOwnerID: current.PolicyOwnerID,
		PolicyRevision: current.PolicyRevision, PolicyDigest: current.PolicyDigest, CoverageRevision: current.CoverageRevision,
		PlanDigest: current.PlanDigest, Disposition: "deferred", Evidence: []reviewcontract.EvidenceReference{ledgerTestSpan("owner", current.TargetSHA, reviewcontract.EvidenceOutput, 70)},
		DecisionBasisJSON: `{"basis":"expired"}`, Reason: "The exception elapsed.", Actor: "project-owner",
		DeferralPolicyID: "bounded-preview-deferral", DeferralPredicate: "The feature remains disabled by default.",
		Containment: "Keep the preview path disabled.", DeferralExpiry: "Recheck when preview support is enabled.", AccountableRole: "desktop-owner",
		Now: now, ExpiresAt: now.Add(-time.Minute)}
	if _, err := PrepareOwnerDisposition(current, current.Findings[input.FindingID], request, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired deferral error = %v", err)
	}
	input.ExpiresAt = now.Add(time.Hour)
	if _, err := PrepareOwnerDisposition(current, current.Findings[input.FindingID], request, input); err != nil {
		t.Fatalf("valid owner-approved deferral: %v", err)
	}
	input.DeferralPredicate = "A different predicate."
	if _, err := PrepareOwnerDisposition(current, current.Findings[input.FindingID], request, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("policy-mismatched deferral error = %v", err)
	}
}

func TestAllowanceOrdinalUsesOwnerConfiguredLimit(t *testing.T) {
	current := Ledger{Revision: 4, TargetSHA: strings.Repeat("a", 40), PolicyOwnerID: "owner", PolicyRevision: "policy-2",
		PolicyDigest: strings.Repeat("b", 64), CoverageRevision: 3, PlanDigest: strings.Repeat("c", 64)}
	input := AdmissionInput{ReservationID: "reservation-2", AllowanceID: "late-packet", Ordinal: 2,
		ConfiguredLimit: 4, RunID: "run-2", TargetSHA: current.TargetSHA, CurrentHeadSHA: current.TargetSHA,
		PolicyOwnerID: current.PolicyOwnerID, PolicyRevision: current.PolicyRevision, PolicyDigest: current.PolicyDigest,
		CoverageRevision: current.CoverageRevision, PlanDigest: current.PlanDigest, PacketDigest: strings.Repeat("d", 64), ExpectedRevision: current.Revision}
	if err := current.ValidateAdmission(input); err != nil {
		t.Fatalf("configured allowance rejected: %v", err)
	}
	current.HoldActive = true
	if err := current.ValidateAdmission(input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("active hold admission error = %v", err)
	}
	current.HoldActive = false
	input.Ordinal = 5
	if err := current.ValidateAdmission(input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("excess allowance error = %v", err)
	}
}

func applyPrepared(current Ledger, p Prepared) Ledger {
	findings := make(map[string]Finding, len(p.Findings))
	for _, finding := range p.Findings {
		findings[finding.ID] = finding
	}
	return Ledger{Key: p.Key, Revision: p.NextRevision, TargetSHA: p.TargetSHA, PolicyOwnerID: p.PolicyOwnerID,
		PolicyRevision: p.PolicyRevision, PolicyDigest: p.PolicyDigest, PolicyJSON: p.PolicyJSON,
		CoverageRevision: p.VerifiedCoverageRevision, VerifiedCoverageHeadSHA: p.VerifiedCoverageHeadSHA,
		PlanDigest: p.PlanDigest, HoldActive: p.HoldActive, HoldReason: p.HoldReason,
		DecisionBasisJSON: p.DecisionBasisJSON, LegacyHistoryUnknown: p.LegacyHistoryUnknown, Findings: findings}
}

func ledgerTestInput(t *testing.T, authority reviewcontract.RunAuthority, run domain.ReviewRun, assessment reviewcontract.Assessment, verdict string, revision, coverageRevision int64) CommitInput {
	t.Helper()
	digest := sha256.Sum256([]byte(run.ID + assessment.TargetSHA))
	policyPin, err := authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	return CommitInput{Run: run, Authority: authority, Assessment: &assessment, ExpectedRevision: revision,
		CoverageRevision: coverageRevision, RequestDigest: hex.EncodeToString(digest[:]), Verdict: verdict,
		LatestHeadSHA: run.TargetSHA, CurrentPolicyRevision: authority.Policy.Revision, CurrentPolicyDigest: policyPin.Digest,
		DecisionBasisJSON: `{"basis":"synthetic-test"}`}
}

func ledgerTestRun(policy reviewcontract.Policy, runID, head string) (reviewcontract.RunAuthority, domain.ReviewRun) {
	prURL := "https://github.com/acme/repo/pull/41"
	authority := reviewcontract.RunAuthority{Mode: reviewcontract.RunModeStrict, RunID: runID, TargetSHA: head,
		Policy: policy, Acceptance: append([]reviewcontract.AcceptanceClause(nil), policy.Acceptance...),
		PlanDigest: reviewcontract.TextDigest("plan/" + runID), RequiredCoverage: []string{"acceptance:AC-1", "component:review-contract"}}
	run := domain.ReviewRun{ID: runID, PRURL: prURL, TargetSHA: head, SessionID: "worker", Status: domain.ReviewRunRunning}
	run.EvidencePlan = &domain.ReviewEvidencePlan{Version: 1, RunID: runID, RunPRURL: prURL, PRURL: prURL,
		Provider: "github", Host: "github.com", Repository: "acme/repo", HeadRepository: "contributor/repo",
		WorkspaceRepositoryPath: ".", PRNumber: 41, BaseSHA: strings.Repeat("1", 40), MergeBaseSHA: strings.Repeat("2", 40),
		TargetSHA: head, TargetTreeSHA: strings.Repeat("3", 40), ArchiveSHA256: strings.Repeat("4", 64),
		SnapshotSHA256: strings.Repeat("5", 64), PatchSHA256: strings.Repeat("6", 64), EvidenceID: "synthetic-evidence"}
	return authority, run
}

func ledgerTestAssessment(t *testing.T, authority reviewcontract.RunAuthority) reviewcontract.Assessment {
	t.Helper()
	pin, err := authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(authority.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	return reviewcontract.Assessment{Version: reviewcontract.Version, RunID: authority.RunID, TargetSHA: authority.TargetSHA,
		Policy: pin, Acceptance: append([]reviewcontract.AcceptanceClause{}, authority.Acceptance...),
		AcceptanceDigest: acceptanceDigest, PlanDigest: authority.PlanDigest, Completion: reviewcontract.CompletionComplete,
		Consistency: reviewcontract.ConsistencyChecked,
		Coverage: []reviewcontract.CoverageUnit{
			{ID: "acceptance:AC-1", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"entry"}},
			{ID: "component:review-contract", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"output"}},
		}, Evidence: ledgerTestEvidence(authority.TargetSHA, 10), Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{}}
}

func ledgerTestEvidence(head string, line int) []reviewcontract.EvidenceReference {
	return []reviewcontract.EvidenceReference{
		ledgerTestSpan("entry", head, reviewcontract.EvidenceEntry, line),
		ledgerTestSpan("branch", head, reviewcontract.EvidenceBranch, line+10),
		ledgerTestSpan("output", head, reviewcontract.EvidenceOutput, line+20),
	}
}

func ledgerTestSpan(id, head string, role reviewcontract.EvidenceRole, line int) reviewcontract.EvidenceReference {
	return reviewcontract.EvidenceReference{ID: id, Kind: reviewcontract.EvidenceSourceSpan, Role: role, HeadSHA: head,
		Path: "backend/internal/reviewledger/ledger.go", BlobSHA: strings.Repeat("7", 40), StartLine: line,
		EndLine: line + 2, ContentSHA256: "sha256:" + strings.Repeat("8", 64)}
}

func ledgerTestFinding() reviewcontract.Finding {
	return reviewcontract.Finding{RuleID: reviewcontract.RuleAcceptanceViolation, CoverageUnitID: "acceptance:AC-1",
		AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginFirstPass, Disposition: reviewcontract.ApprovalBlocking,
		RepairAuthorization: reviewcontract.RepairNone, OwnerAttention: reviewcontract.AttentionNone,
		Obligation: reviewcontract.ObligationAcceptance, Consequence: reviewcontract.ConsequenceS4,
		Reachability: reviewcontract.ReachSupported, EvidenceStrength: reviewcontract.EvidenceCurrentStatic,
		Urgency: reviewcontract.UrgencyBeforeAcceptance, Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{Title: "The required check fails.", Trigger: "The invalid input is passed.",
			Preconditions: "A supported caller reaches the check.", Expected: "The input is rejected.", Oracle: "The pinned acceptance clause.",
			Actual: "The check accepts the input.", Impact: "Invalid state can be stored.", Affected: "The affected caller.",
			ConsideredGuards: "No earlier guard applies.", WhyDeferralFails: "This is a mandatory acceptance clause.",
			ProposedRepair: "Reject the input at the shared boundary.", RepairBoundary: "Local validation.", Verification: "Add a rejecting regression case."},
		EvidenceIDs: []string{"entry", "branch", "output"}}
}

func ledgerTestPolicy() reviewcontract.Policy {
	text := "The invalid state is rejected."
	acceptance := reviewcontract.AcceptanceClause{ID: "AC-1", Text: text, TextSHA256: reviewcontract.TextDigest(text)}
	rules := []reviewcontract.RuleDefinition{}
	for _, id := range []reviewcontract.RuleID{reviewcontract.RuleAcceptanceViolation, reviewcontract.RuleCorrectness, reviewcontract.RuleRegression,
		reviewcontract.RuleSecurityIntegrity, reviewcontract.RuleAPIArchitecture, reviewcontract.RuleEssentialTests, reviewcontract.RuleMandatoryProject} {
		rules = append(rules, reviewcontract.RuleDefinition{ID: id, Description: "Owner-approved rule " + string(id)})
	}
	return reviewcontract.Policy{Version: reviewcontract.Version, OwnerID: "owner", Revision: "policy-v1", SourceKind: reviewcontract.PolicySourceOwnerConfig,
		SourceID: "settings/review-policy", TaskClass: "backend", Rules: rules, Acceptance: []reviewcontract.AcceptanceClause{acceptance},
		SupportedInputs: []reviewcontract.PolicyEntry{{ID: "go", Text: "Go backend."}},
		ExcludedInputs:  []reviewcontract.PolicyEntry{{ID: "generated", Text: "Generated output uses its source."}},
		ProtectedInvariants: []reviewcontract.PolicyEntry{{ID: "integrity", Text: "Durable integrity is preserved.",
			TextSHA256: reviewcontract.TextDigest("Durable integrity is preserved."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleSecurityIntegrity}}},
		MandatoryRules: []reviewcontract.PolicyEntry{{ID: "cli", Text: "CLI remains a thin daemon client.",
			TextSHA256: reviewcontract.TextDigest("CLI remains a thin daemon client."), RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleMandatoryProject}}},
		EvidenceProducers: []reviewcontract.EvidenceProducer{{ID: "go-tests", Kind: "go_test", Description: "Trusted Go test runner receipt."}}, RepairBoundaries: []reviewcontract.RepairBoundary{},
		Deferrals: []reviewcontract.DeferralPolicy{{ID: "bounded-preview-deferral", RuleIDs: []reviewcontract.RuleID{reviewcontract.RuleCorrectness},
			Predicate: "The feature remains disabled by default.", Containment: "Keep the preview path disabled.",
			ExpiryEvent: "Recheck when preview support is enabled.", AccountableRole: "desktop-owner"}},
		AttentionRules: []reviewcontract.AttentionRule{}}
}

func mustPolicyDigest(t *testing.T, policy reviewcontract.Policy) string {
	t.Helper()
	pin, err := policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	return pin.Digest
}
