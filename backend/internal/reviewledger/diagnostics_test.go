package reviewledger

import (
	"reflect"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestBuildDiagnosticsIsDeterministicAndRetainsConvergenceFacts(t *testing.T) {
	run := domain.ReviewRun{
		ID: "run-3", TargetSHA: "head-3", Harness: domain.ReviewerCodex, Verdict: domain.VerdictChangesRequested,
		ReviewPlan: &domain.ReviewPlan{
			Version: 1, Mode: domain.ReviewPlanModeFullFallback, BaselineRunID: "run-2", BaselineSHA: "head-2",
			BaseSHA: "base", MergeBaseSHA: "merge-base", TargetSHA: "head-3", PolicyHash: "policy-digest",
			FallbackReason: "policy_changed",
		},
	}
	assessment := &reviewcontract.Assessment{
		Policy: reviewcontract.PolicyPin{Digest: "policy-digest"},
		Findings: []reviewcontract.Finding{
			{RuleID: reviewcontract.RuleRegression, Disposition: reviewcontract.ApprovalBlocking},
			{RuleID: reviewcontract.RuleCorrectness, Disposition: reviewcontract.ApprovalAdvisory},
			{RuleID: reviewcontract.RuleRegression, Disposition: reviewcontract.ApprovalBlocking},
		},
	}
	in := DiagnosticsInput{
		Run: run, Assessment: assessment, RoundNumber: 3, EscalationReason: "automatic review round limit reached",
		Ledger: &Ledger{Revision: 7, Findings: map[string]Finding{
			"old-open": {ID: "old-open", State: StateOpen, LatestRunID: "run-1"},
			"held-now": {ID: "held-now", State: StateHeld, LatestRunID: "run-2"},
		}},
		Transitions: []DiagnosticTransition{
			{Kind: "new", ToState: string(StateOpen), Count: 2},
			{Kind: "resolved", ToState: string(StateResolved), Count: 1},
			{Kind: "reopened", ToState: string(StateOpen), Count: 1},
			{Kind: "held", ToState: string(StateHeld), Count: 1},
			{Kind: "assessment", ToState: "held", Count: 1},
			{Kind: "owner_request", ToState: "held", Count: 1},
		},
		UsageState: "missing", UsageMissingReason: "reviewer_run_usage_not_joined",
	}

	first := BuildDiagnostics(in)
	second := BuildDiagnostics(in)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("diagnostics changed across replay:\nfirst:  %+v\nsecond: %+v", first, second)
	}
	if first.Version != 1 || first.RunID != "run-3" || first.PlanState != "recorded" || first.PolicyDigest != "policy-digest" ||
		first.BaselineRunID != "run-2" || first.BaselineSHA != "head-2" || first.ReviewedHeadSHA != "head-3" ||
		first.Mode != domain.ReviewPlanModeFullFallback || first.FallbackReason != "policy_changed" || first.RoundNumber != 3 {
		t.Fatalf("plan/round diagnostics = %+v", first)
	}
	if !reflect.DeepEqual(first.RuleIDs, []string{string(reviewcontract.RuleCorrectness), string(reviewcontract.RuleRegression)}) ||
		first.BlockingFindings != 2 || first.AdvisoryFindings != 1 || first.HeldFindings != 0 {
		t.Fatalf("assessment diagnostics = %+v", first)
	}
	if first.Transitions != (domain.ReviewFindingTransitionCounts{New: 2, Resolved: 1, Reopened: 1}) ||
		first.TransitionStates.Open != 3 || first.TransitionStates.Resolved != 1 || first.TransitionStates.Held != 1 {
		t.Fatalf("finding diagnostics = %+v", first)
	}
	if first.LedgerState != "recorded" || first.LedgerRevision != 7 || first.FindingStates.Open != 1 ||
		first.FindingStates.Held != 1 || first.OutstandingFindings != 2 {
		t.Fatalf("current finding obligations were omitted: %+v", first)
	}
	if first.EscalationReason != "automatic review round limit reached" || first.UsageEvidence.State != "missing" ||
		first.UsageEvidence.MissingReason != "reviewer_run_usage_not_joined" || first.ExecutionContextState != "partial" ||
		len(first.ExecutionContextMissingReasons) != 2 {
		t.Fatalf("escalation/usage diagnostics = %+v", first)
	}
}

func TestBuildDiagnosticsKeepsLegacyAndUsageMissingnessExplicit(t *testing.T) {
	diagnostics := BuildDiagnostics(DiagnosticsInput{Run: domain.ReviewRun{ID: "legacy", TargetSHA: "head"}})
	if diagnostics.PlanState != "missing" || diagnostics.PlanMissingReason != "no_server_selected_plan" ||
		diagnostics.AssessmentState != "missing" || diagnostics.AssessmentReason == "" ||
		diagnostics.LedgerState != "missing" || diagnostics.LedgerMissingReason == "" ||
		diagnostics.UsageEvidence.State != "missing" || diagnostics.UsageEvidence.MissingReason == "" {
		t.Fatalf("missing evidence was treated as a clean result: %+v", diagnostics)
	}
	claimedPolicy := BuildDiagnostics(DiagnosticsInput{
		Run:        domain.ReviewRun{ID: "legacy", TargetSHA: "head"},
		Assessment: &reviewcontract.Assessment{Policy: reviewcontract.PolicyPin{Digest: "reviewer-claimed-policy"}},
	})
	if claimedPolicy.PolicyDigest != "" {
		t.Fatalf("reviewer assessment supplied policy authority without a server plan: %+v", claimedPolicy)
	}
}
