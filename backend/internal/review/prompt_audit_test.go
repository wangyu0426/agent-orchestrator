package review

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

// TestReviewPromptFixedInputSizeAudit records reproducible UTF-8 file sizes
// for the task and system prompts. Run with -v to print the audit rows.
func TestReviewPromptFixedInputSizeAudit(t *testing.T) {
	type promptMode struct {
		name   string
		native bool
		strict []bool
	}
	modes := []promptMode{
		{name: "legacy", strict: []bool{false}},
		{name: "strict-aware-legacy", strict: []bool{true}},
		{name: "native", native: true, strict: []bool{false}},
		{name: "mixed-legacy", strict: []bool{false, true}},
		{name: "mixed-native", native: true, strict: []bool{false, true}},
	}
	plans := []struct {
		name string
		mode domain.ReviewPlanMode
	}{
		{name: "full", mode: domain.ReviewPlanModeFull},
		{name: "delta", mode: domain.ReviewPlanModeIncremental},
		{name: "fallback", mode: domain.ReviewPlanModeFullFallback},
	}

	for _, mode := range modes {
		for _, plan := range plans {
			tasks := make([]ports.ReviewTask, len(mode.strict))
			for i, strict := range mode.strict {
				runID := fmt.Sprintf("run-%d", i+1)
				task := reviewTaskFixture(runID, fmt.Sprintf("https://github.com/o/r/pull/%d", i+1), fmt.Sprintf("sha-%d", i+1), i+1)
				task.ReviewPlan = auditReviewPlan(t, task, plan.mode)
				if strict {
					task.AssessmentContext = auditAssessmentContext(task)
				}
				tasks[i] = task
			}
			spec := LaunchSpec{
				WorkerID:               "worker-7",
				RunID:                  tasks[0].RunID,
				PRURL:                  tasks[0].PRURL,
				TargetSHA:              tasks[0].TargetSHA,
				ReviewQueue:            tasks,
				NativeReviewSubmission: mode.native,
			}
			prompt, systemPrompt := reviewTexts(spec)
			taskFile := strings.TrimRight(prompt, "\n") + "\n"
			// Keep this value in sync with reviewerTaskFileSystemInstruction in launcher.go.
			systemFile := strings.TrimRight(systemPrompt, "\n") + "\n\n" +
				"Orchestrator stores each review task in an immutable file. Whenever Orchestrator asks you to start a review task, " +
				"read the exact file path in that request first and follow it completely.\n"
			t.Logf("PROMPT_AUDIT mode=%s plan=%s task_file_bytes=%d system_file_bytes=%d combined_bytes=%d",
				mode.name, plan.name, len([]byte(taskFile)), len([]byte(systemFile)), len([]byte(taskFile))+len([]byte(systemFile)))
		}
	}
}

func auditReviewPlan(t *testing.T, task ports.ReviewTask, mode domain.ReviewPlanMode) *domain.ReviewPlan {
	t.Helper()
	plan := &domain.ReviewPlan{
		Version: 1, Mode: mode, BaselineRunID: "baseline-run-1", BaselineSHA: "baseline-sha-1",
		BaseSHA: "base-sha-1", MergeBaseSHA: "merge-base-sha-1", TargetSHA: task.TargetSHA,
		PolicyHash: "policy-hash-1", CoverageOutcome: domain.ReviewPlanCoveragePending,
	}
	switch mode {
	case domain.ReviewPlanModeFullFallback:
		plan.FallbackReason = "incremental_selection_disabled"
	case domain.ReviewPlanModeIncremental:
		impact := domain.ReviewImpactPlan{
			Version: 1, Algorithm: "go-impact-v1", BaselineRunID: "baseline-run-1", BaselineEvidenceID: "baseline-evidence-1",
			BaselineSHA: "baseline-sha-1", TargetSHA: task.TargetSHA, CurrentEvidenceID: task.Evidence.EvidenceID,
			ChangedPaths: []string{"pkg/changed.go"}, ChangedSymbols: []string{"Changed"},
			ImpactedPaths: []string{"pkg/caller.go"}, ContractPaths: []string{"pkg/contract.go"},
			TestPaths: []string{"pkg/caller_test.go"}, InvariantPaths: []string{"pkg/caller_test.go"},
			SelectedPaths:         []string{"pkg/caller.go", "pkg/caller_test.go", "pkg/changed.go", "pkg/contract.go"},
			OutstandingFindingIDs: []string{"F-open"}, RelevantResolvedIDs: []string{"F-resolved"},
			SelectedFileCount: 4, SelectedBytes: 120,
			DeltaPatchSHA256: "sha256:" + strings.Repeat("a", 64), ScopeDigest: "sha256:" + strings.Repeat("b", 64),
		}
		var err error
		impact.Digest, err = domain.ReviewImpactPlanDigest(impact)
		if err != nil {
			t.Fatalf("ReviewImpactPlanDigest: %v", err)
		}
		plan.Impact = &impact
	}
	return plan
}

func auditAssessmentContext(task ports.ReviewTask) *reviewcontract.AssessmentContext {
	return &reviewcontract.AssessmentContext{
		Version: 1, RunID: task.RunID, TargetSHA: task.TargetSHA,
		Policy: reviewcontract.PolicyPin{
			OwnerID: "owner-1", Revision: "revision-1", SourceKind: reviewcontract.PolicySourceOwnerConfig,
			SourceID: "repo-policy-1", Digest: "sha256:" + strings.Repeat("c", 64),
		},
		Acceptance:       []reviewcontract.AcceptanceClause{{ID: "AC-1", Text: "Preserve pinned review evidence.", TextSHA256: "sha256:" + strings.Repeat("d", 64)}},
		AcceptanceDigest: "sha256:" + strings.Repeat("e", 64), PlanDigest: "sha256:" + strings.Repeat("f", 64),
		QualificationProfile: "structural_only", RequiredCoverage: []string{"acceptance:AC-1"},
	}
}
