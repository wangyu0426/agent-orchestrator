package reviewledger_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

func TestPrepareHoldRecoveryConditions(t *testing.T) {
	head := strings.Repeat("a", 40)
	nextHead := strings.Repeat("b", 40)
	acc := "Enforce validated token boundary."
	pol := reviewcontract.Policy{
		Version:    reviewcontract.Version,
		OwnerID:    "eval-owner",
		Revision:   "rev-1",
		SourceKind: reviewcontract.PolicySourceOwnerConfig,
		SourceID:   "owner-v1",
		TaskClass:  "backend",
		Rules: []reviewcontract.RuleDefinition{
			{ID: reviewcontract.RuleAcceptanceViolation, Description: "acceptance"},
			{ID: reviewcontract.RuleCorrectness, Description: "boundary"},
			{ID: reviewcontract.RuleRegression, Description: "regression"},
			{ID: reviewcontract.RuleSecurityIntegrity, Description: "security"},
			{ID: reviewcontract.RuleAPIArchitecture, Description: "api"},
			{ID: reviewcontract.RuleEssentialTests, Description: "tests"},
			{ID: reviewcontract.RuleMandatoryProject, Description: "mandatory"},
		},
		Acceptance: []reviewcontract.AcceptanceClause{{
			ID: "AC-1", Text: acc, TextSHA256: reviewcontract.TextDigest(acc),
		}},
		SupportedInputs: []reviewcontract.PolicyEntry{{ID: "go", Text: "Go backend"}},
		ExcludedInputs:  []reviewcontract.PolicyEntry{{ID: "rel", Text: "Release"}},
	}
	pin, err := pol.Pin()
	if err != nil {
		t.Fatal(err)
	}
	polJSON, err := json.Marshal(pol)
	if err != nil {
		t.Fatal(err)
	}
	baseLedger := reviewledger.Ledger{
		Revision:         4,
		TargetSHA:        head,
		PolicyOwnerID:    pin.OwnerID,
		PolicyRevision:   pin.Revision,
		PolicyDigest:     pin.Digest,
		CoverageRevision: 1,
		PlanDigest:       reviewcontract.TextDigest("plan"),
		PolicyJSON:       string(polJSON),
		HoldActive:       true,
		HoldReason:       "trusted_receipt_unavailable",
		Findings: map[string]reviewledger.Finding{
			"f-held": {ID: "f-held", State: reviewledger.StateHeld, RuleID: reviewcontract.RuleCorrectness},
			"f-conf": {ID: "f-conf", State: reviewledger.StateConfirmed, RuleID: reviewcontract.RuleCorrectness},
		},
	}
	sameHeadEvidence := []reviewcontract.EvidenceReference{{
		ID:            "span-repair",
		Kind:          reviewcontract.EvidenceSourceSpan,
		Role:          reviewcontract.EvidenceRepair,
		HeadSHA:       head,
		Path:          "backend/app.go",
		BlobSHA:       strings.Repeat("1", 40),
		StartLine:     1,
		EndLine:       2,
		ContentSHA256: reviewcontract.TextDigest("fixed"),
	}}
	nextHeadEvidence := []reviewcontract.EvidenceReference{{
		ID:            "span-repair",
		Kind:          reviewcontract.EvidenceSourceSpan,
		Role:          reviewcontract.EvidenceRepair,
		HeadSHA:       nextHead,
		Path:          "backend/app.go",
		BlobSHA:       strings.Repeat("2", 40),
		StartLine:     1,
		EndLine:       2,
		ContentSHA256: reviewcontract.TextDigest("fixed-next"),
	}}

	// Same head cannot recover while any StateHeld finding remains unadjudicated.
	_, err = reviewledger.PrepareHoldRecovery(baseLedger, head, reviewledger.HoldRecoveryInput{
		AdjudicationID:   "adj-1",
		ExpectedRevision: 4,
		TargetSHA:        head,
		PolicyOwnerID:    pin.OwnerID,
		PolicyRevision:   pin.Revision,
		PolicyDigest:     pin.Digest,
		CoverageRevision: 1,
		PlanDigest:       baseLedger.PlanDigest,
		Evidence:         sameHeadEvidence,
		Reason:           "retry",
		Actor:            "owner_capability",
	})
	if !errors.Is(err, reviewledger.ErrConflict) {
		t.Fatalf("same-head recovery with held finding err = %v, want ErrConflict", err)
	}

	// Pushing a new commit (nextHead) permits recover_for_rereview while preserving retained obligations.
	adj, err := reviewledger.PrepareHoldRecovery(baseLedger, nextHead, reviewledger.HoldRecoveryInput{
		AdjudicationID:   "adj-2",
		ExpectedRevision: 4,
		TargetSHA:        head,
		PolicyOwnerID:    pin.OwnerID,
		PolicyRevision:   pin.Revision,
		PolicyDigest:     pin.Digest,
		CoverageRevision: 1,
		PlanDigest:       baseLedger.PlanDigest,
		Evidence:         nextHeadEvidence,
		Reason:           "re-review newly pushed commit",
		Actor:            "owner_capability",
	})
	if err != nil || adj.CurrentHeadSHA != nextHead || adj.LedgerRevision != 5 {
		t.Fatalf("PrepareHoldRecovery(nextHead) = (%+v, %v)", adj, err)
	}

	// Verified active exposure requires explicit AcknowledgeActiveExposure.
	exposureLedger := baseLedger
	exposureLedger.HoldReason = "verified active exposure"
	exposureLedger.Findings = map[string]reviewledger.Finding{
		"f-conf": {ID: "f-conf", State: reviewledger.StateConfirmed, RuleID: reviewcontract.RuleCorrectness},
	}
	if _, err := reviewledger.PrepareHoldRecovery(exposureLedger, head, reviewledger.HoldRecoveryInput{
		AdjudicationID:   "adj-exp",
		ExpectedRevision: 4,
		TargetSHA:        head,
		PolicyOwnerID:    pin.OwnerID,
		PolicyRevision:   pin.Revision,
		PolicyDigest:     pin.Digest,
		CoverageRevision: 1,
		PlanDigest:       baseLedger.PlanDigest,
		Evidence:         sameHeadEvidence,
		Reason:           "ack needed",
		Actor:            "owner_capability",
	}); !errors.Is(err, reviewledger.ErrInvalid) {
		t.Fatalf("unacknowledged active exposure err = %v, want ErrInvalid", err)
	}
}
