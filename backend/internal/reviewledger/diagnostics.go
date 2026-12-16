package reviewledger

import (
	"sort"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

// DiagnosticTransition is the bounded aggregate form used when summarizing
// append-only transition rows for one review run.
type DiagnosticTransition struct {
	Kind    string
	ToState string
	Count   int
}

// DiagnosticsInput contains persisted, server-observed facts. Missing inputs
// stay explicit; the reducer does not infer a clean outcome from absent rows.
type DiagnosticsInput struct {
	Run                      domain.ReviewRun
	Assessment               *reviewcontract.Assessment
	QualificationRecord      *FullRecord
	QualificationRecordState string
	Ledger                   *Ledger
	LedgerFindingStates      *domain.ReviewFindingStateCounts
	LegacyHistoryUnknown     bool
	LedgerMissingReason      string
	Transitions              []DiagnosticTransition
	PlanMissingReason        string
	AssessmentMissingReason  string
	RoundNumber              int
	EscalationReason         string
	UsageState               string
	UsageMissingReason       string
}

// BuildDiagnostics creates a stable API summary from one run's durable facts.
func BuildDiagnostics(in DiagnosticsInput) domain.ReviewRunDiagnostics {
	out := domain.ReviewRunDiagnostics{
		Version: 1, RunID: in.Run.ID, ReviewedHeadSHA: in.Run.TargetSHA,
		AssessmentState: "missing", AssessmentReason: in.AssessmentMissingReason,
		ReviewerHarness: in.Run.Harness, ExecutionContextState: "partial",
		ExecutionContextMissingReasons: []string{"model_and_effort_not_persisted", "review_task_digest_not_persisted"},
		RuleIDs:                        []string{}, RoundNumber: in.RoundNumber,
		EscalationReason:     in.EscalationReason,
		LegacyHistoryUnknown: in.LegacyHistoryUnknown,
		UsageEvidence:        domain.ReviewUsageEvidence{State: in.UsageState, MissingReason: in.UsageMissingReason},
	}
	if in.Run.AssessmentAuthority != nil {
		out.QualificationProfile = reviewcontract.EffectiveQualificationProfile(in.Run.AssessmentAuthority.QualificationProfile)
	} else if in.Run.ReviewPlan != nil {
		out.QualificationProfile = reviewcontract.EffectiveQualificationProfile(in.Run.ReviewPlan.QualificationProfile)
	}
	out.CoverageEvidenceState = in.QualificationRecordState
	if out.CoverageEvidenceState == "" {
		out.CoverageEvidenceState = "missing"
	}
	out.DeclaredCoverage = []string{}
	out.VerifiedCoverage = []string{}
	if in.QualificationRecord != nil && ValidFullRecordDigest(*in.QualificationRecord) {
		out.CoverageEvidenceState = "recorded"
		out.DeclaredCoverage = append([]string(nil), in.QualificationRecord.DeclaredCoverage...)
		out.VerifiedCoverage = append([]string(nil), in.QualificationRecord.VerifiedCoverage...)
		if len(out.DeclaredCoverage) == 0 && out.QualificationProfile == reviewcontract.QualificationProfileReceiptQualified {
			out.DeclaredCoverage = append([]string(nil), out.VerifiedCoverage...)
		}
		sort.Strings(out.DeclaredCoverage)
		sort.Strings(out.VerifiedCoverage)
	}
	if in.Run.Harness == "" {
		out.ExecutionContextState = "missing"
		out.ExecutionContextMissingReasons = append(out.ExecutionContextMissingReasons, "reviewer_harness_not_persisted")
	}
	if in.Run.ReviewPlan == nil {
		out.PlanState = "missing"
		out.PlanMissingReason = in.PlanMissingReason
		if out.PlanMissingReason == "" {
			out.PlanMissingReason = "no_server_selected_plan"
		}
	} else {
		plan := in.Run.ReviewPlan
		out.PlanState = "recorded"
		out.PolicyDigest = plan.PolicyHash
		out.BaselineRunID = plan.BaselineRunID
		out.BaselineSHA = plan.BaselineSHA
		out.BaselineQualificationProfile = plan.BaselineQualificationProfile
		out.BaselineCoverageOutcome = plan.BaselineCoverageOutcome
		out.BaseSHA = plan.BaseSHA
		out.MergeBaseSHA = plan.MergeBaseSHA
		out.Mode = plan.Mode
		out.CoverageOutcome = plan.CoverageOutcome
		out.FallbackReason = plan.FallbackReason
	}
	if in.Run.Verdict != "" {
		out.Verdict = in.Run.Verdict
	}
	if in.Ledger == nil {
		out.LedgerState = "missing"
		out.LedgerMissingReason = in.LedgerMissingReason
		if out.LedgerMissingReason == "" {
			out.LedgerMissingReason = "no_structured_finding_ledger"
		}
	} else {
		out.LedgerState = "recorded"
		out.LedgerRevision = in.Ledger.Revision
		out.FindingHistoryTruncated = in.Ledger.FindingsTruncated
		out.LegacyHistoryUnknown = out.LegacyHistoryUnknown || in.Ledger.LegacyHistoryUnknown
		out.ReviewHoldActive = in.Ledger.HoldActive
		if in.Ledger.HoldActive {
			out.HoldReason = in.Ledger.HoldReason
		}
		if in.LedgerFindingStates != nil {
			out.FindingStates = *in.LedgerFindingStates
		} else {
			for _, finding := range in.Ledger.Findings {
				incrementFindingState(&out.FindingStates, finding.State, 1)
			}
		}
		out.OutstandingFindings = out.FindingStates.Open + out.FindingStates.Held + out.FindingStates.Confirmed + out.FindingStates.Deferred
	}

	rules := make(map[string]struct{})
	if in.Assessment != nil {
		out.AssessmentState = "recorded"
		out.AssessmentReason = ""
		for _, finding := range in.Assessment.Findings {
			if finding.RuleID != "" {
				rules[string(finding.RuleID)] = struct{}{}
			}
			switch finding.Disposition {
			case reviewcontract.ApprovalBlocking:
				out.BlockingFindings++
			case reviewcontract.ApprovalAdvisory:
				out.AdvisoryFindings++
			case reviewcontract.ApprovalHold:
				out.HeldFindings++
			}
		}
	} else if out.AssessmentReason == "" {
		out.AssessmentReason = "no_persisted_assessment"
	}
	for rule := range rules {
		out.RuleIDs = append(out.RuleIDs, rule)
	}
	sort.Strings(out.RuleIDs)

	for _, transition := range in.Transitions {
		if transition.Count < 1 {
			continue
		}
		switch transition.Kind {
		case "new":
			out.Transitions.New += transition.Count
		case "resolved":
			out.Transitions.Resolved += transition.Count
		case "reopened":
			out.Transitions.Reopened += transition.Count
		case "retained", "advisory", "held", "confirmed", "rejected", "deferred":
			// These are finding transitions, but not new/resolved/reopened counts.
		default:
			continue
		}
		incrementFindingState(&out.TransitionStates, FindingState(transition.ToState), transition.Count)
	}
	if out.UsageEvidence.State != "observed" && out.UsageEvidence.State != "partial" {
		out.UsageEvidence.State = "missing"
		if out.UsageEvidence.MissingReason == "" {
			out.UsageEvidence.MissingReason = "review_run_usage_not_attributed"
		}
	}
	return out
}

func incrementFindingState(counts *domain.ReviewFindingStateCounts, state FindingState, n int) {
	switch state {
	case StateOpen:
		counts.Open += n
	case StateHeld:
		counts.Held += n
	case StateResolved:
		counts.Resolved += n
	case StateAdvisory:
		counts.Advisory += n
	case StateConfirmed:
		counts.Confirmed += n
	case StateRejected:
		counts.Rejected += n
	case StateDeferred:
		counts.Deferred += n
	}
}
