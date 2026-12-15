package review

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestReviewTextsIncludesMultiPRQueue(t *testing.T) {
	spec := launchSpec()
	spec.RunID = "run-2"
	spec.PRURL = "https://github.com/o/r/pull/2"
	spec.TargetSHA = "sha2"
	spec.ReviewIndex = 1
	first := reviewTaskFixture("run-1", "https://github.com/o/r/pull/1", "sha1", 1)
	second := reviewTaskFixture("run-2", "https://github.com/o/r/pull/2", "sha2", 2)
	spec.ReviewQueue = []ports.ReviewTask{
		first,
		second,
	}

	prompt, _ := reviewTexts(spec)
	for _, want := range []string{
		"AO created 2 review tasks",
		"Review every queued PR, then submit all results together",
		"Complete every review task in the queue autonomously",
		"Do not ask the user whether to continue to the next PR",
		"* 1. https://github.com/o/r/pull/1 (repository github.com/o/r, source repository o/r, workspace repository ., PR 1, base base-1, merge base merge-1, head commit sha1, tree tree-1, evidence evidence-run-1, run run-1; source snapshot /ao/review-evidence/evidence-run-1/snapshot; pinned diff /ao/review-evidence/evidence-run-1/patch.diff)",
		"* 2. https://github.com/o/r/pull/2 (repository github.com/o/r, source repository o/r, workspace repository ., PR 2, base base-2, merge base merge-2, head commit sha2, tree tree-2, evidence evidence-run-2, run run-2; source snapshot /ao/review-evidence/evidence-run-2/snapshot; pinned diff /ao/review-evidence/evidence-run-2/patch.diff)",
		"After every PR has its own GitHub review from step 1",
		"printf '%s'",
		"do not use a heredoc",
		"as its own shell call, in exactly the shape shown",
		"ao review submit --session mer-1 --reviews -",
		`"reviews": [`,
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func reviewTaskFixture(runID, prURL, targetSHA string, number int) ports.ReviewTask {
	return ports.ReviewTask{
		RunID: runID, PRURL: prURL, TargetSHA: targetSHA,
		Evidence: domain.ReviewEvidencePlan{
			Version: 1, RunID: runID, RunPRURL: prURL, PRURL: prURL, Provider: "github", Host: "github.com",
			Repository: "o/r", HeadRepository: "o/r", WorkspaceRepositoryPath: ".", PRNumber: number, BaseSHA: fmt.Sprintf("base-%d", number),
			MergeBaseSHA: fmt.Sprintf("merge-%d", number), TargetSHA: targetSHA, TargetTreeSHA: fmt.Sprintf("tree-%d", number),
			EvidenceID: fmt.Sprintf("evidence-%s", runID),
		},
		SnapshotPath: fmt.Sprintf("/ao/review-evidence/evidence-%s/snapshot", runID),
		PatchPath:    fmt.Sprintf("/ao/review-evidence/evidence-%s/patch.diff", runID),
	}
}

// The worker hears about a review only through the reviewer's inline GitHub
// comments, each forwarded as a required change. Required findings must be
// inline, and optional suggestions must not be.
func TestReviewPromptRequiresInlineCommentsForRequiredChanges(t *testing.T) {
	prompt, system := reviewTexts(LaunchSpec{WorkerID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", RunID: "run-1"})
	if !strings.Contains(prompt, "implementation pull request(s) owned by worker session mer-1") || !strings.Contains(system, "implementation PRs owned by a worker") {
		t.Fatalf("native review prompts must identify their owned implementation scope:\n%s\n%s", prompt, system)
	}
	for _, want := range []string{
		"The worker receives only your inline comments, never the summary",
		"Put every finding that requires a change in \"comments\" as its own inline comment",
		"including design-level findings",
		"Leave optional or nice-to-have suggestions out of \"comments\"",
		"Omit \"comments\" only when nothing needs to change.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, prompt)
		}
	}
	if !strings.Contains(system, "Every finding that requires a change must be its own inline comment") {
		t.Fatalf("reviewer system prompt must require inline findings:\n%s", system)
	}
	if strings.Contains(prompt, "omit the field for a review with no inline comments") {
		t.Fatalf("review prompt still makes inline comments optional:\n%s", prompt)
	}
}

func TestNativeReviewPromptRoutesOnlyStructuredAOResult(t *testing.T) {
	spec := launchSpec()
	spec.NativeReviewSubmission = true
	spec.ReviewQueue = []ports.ReviewTask{reviewTaskFixture("run-1", "https://github.com/o/r/pull/1", "sha1", 1)}
	prompt, system := reviewTexts(spec)
	for _, want := range []string{
		"repository github.com/o/r, source repository o/r, workspace repository ., PR 1, base base-1, merge base merge-1, head commit sha1, tree tree-1",
		"source snapshot /ao/review-evidence/evidence-run-1/snapshot",
		"pinned diff /ao/review-evidence/evidence-run-1/patch.diff",
		"Never call gh, gh api, git credential helpers, or any provider mutation API",
		"pair approved with APPROVE and changes_requested with REQUEST_CHANGES",
		`"side": "RIGHT"`,
		"AO-REVIEW: REQUEST_CHANGES",
		"Automated approvals are not human approval",
		"ao review submit --session mer-1 --reviews -",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("native review prompt missing %q:\n%s", want, prompt)
		}
	}
	if !strings.Contains(system, "Never post a provider review or comment yourself") || strings.Contains(system, "Post your review as a comment on the pull request") {
		t.Fatalf("native reviewer system prompt retains provider-post instruction:\n%s", system)
	}
}

func TestReviewPromptIncludesDurableFullFallbackPlan(t *testing.T) {
	task := reviewTaskFixture("fallback-run", "https://github.com/o/r/pull/1", "head-2", 1)
	task.ReviewPlan = &domain.ReviewPlan{
		Version: 1, Mode: domain.ReviewPlanModeFullFallback, BaselineRunID: "baseline-run", BaselineSHA: "head-1",
		BaseSHA: "base", MergeBaseSHA: "merge-base", TargetSHA: "head-2", PolicyHash: "policy-1",
		FallbackReason: "incremental_selection_disabled", CoverageOutcome: domain.ReviewPlanCoveragePending,
	}
	launch := launchSpec()
	launch.NativeReviewSubmission = true
	launch.ReviewQueue = []ports.ReviewTask{task}
	prompt, _ := reviewTexts(launch)
	for _, want := range []string{
		"AO review plan: mode full_fallback; fallback reason incremental_selection_disabled; baseline run baseline-run at head-1; policy hash policy-1; coverage outcome pending.",
		"Inspect the complete pinned merge-base-to-target diff.",
		"thread resolution or absence is not proof of repair",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestReviewPromptCarriesBoundedImpactPlanAndRetainedFindingIDs(t *testing.T) {
	task := reviewTaskFixture("incremental-run", "https://github.com/o/r/pull/1", "head-2", 1)
	impact := domain.ReviewImpactPlan{
		Version: 1, Algorithm: "go-impact-v1", BaselineRunID: "baseline-run", BaselineEvidenceID: "baseline-evidence",
		BaselineSHA: "head-1", TargetSHA: "head-2", CurrentEvidenceID: task.Evidence.EvidenceID,
		ChangedPaths: []string{"pkg/changed.go"}, ChangedSymbols: []string{"Changed"},
		ImpactedPaths: []string{"pkg/caller.go"}, ContractPaths: []string{"pkg/contract.go"},
		TestPaths: []string{"pkg/caller_test.go", "pkg/testdata/case.json"}, InvariantPaths: []string{"pkg/caller_test.go"},
		SelectedPaths:         []string{"pkg/caller.go", "pkg/caller_test.go", "pkg/changed.go", "pkg/contract.go", "pkg/testdata/case.json"},
		OutstandingFindingIDs: []string{"F-open", "F-held"}, RelevantResolvedIDs: []string{"F-resolved"},
		SelectedFileCount: 5, SelectedBytes: 120,
		DeltaPatchSHA256: "sha256:" + strings.Repeat("a", 64), ScopeDigest: "sha256:" + strings.Repeat("b", 64),
	}
	impact.Digest, _ = domain.ReviewImpactPlanDigest(impact)
	task.SnapshotPath = "/ao/impact/target"
	task.PatchPath = "/ao/impact/delta.patch"
	task.BaselineSnapshotPath = "/ao/impact/baseline"
	task.ReviewPlan = &domain.ReviewPlan{
		Version: 1, Mode: domain.ReviewPlanModeIncremental, BaselineRunID: "baseline-run", BaselineSHA: "head-1",
		BaseSHA: "base", MergeBaseSHA: "merge-base", TargetSHA: "head-2", PolicyHash: "policy-1",
		CoverageOutcome: domain.ReviewPlanCoveragePending, Impact: &impact,
	}
	launch := launchSpec()
	launch.ReviewQueue = []ports.ReviewTask{task}
	prompt, _ := reviewTexts(launch)
	for _, want := range []string{
		"AO bounded impact plan: v1 go-impact-v1; digest " + impact.Digest,
		"baseline snapshot /ao/impact/baseline",
		"selected paths (5 files, 120 bytes): pkg/caller.go, pkg/caller_test.go, pkg/changed.go, pkg/contract.go, pkg/testdata/case.json",
		"Changed symbols: Changed. Changed paths: pkg/changed.go. Impacted callers/callees: pkg/caller.go.",
		"Retained outstanding finding IDs: F-open, F-held. Relevant resolved IDs eligible for evidence-backed reopening: F-resolved.",
		"Late material risks remain governed by the pinned policy and finding ledger; do not filter them to changed lines.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("incremental prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestStrictAssessmentContextUsesStructuredTransportAndIsIncludedInPrompt(t *testing.T) {
	task := reviewTaskFixture("strict-run", "https://github.com/o/r/pull/1", "sha1", 1)
	task.AssessmentContext = &reviewcontract.AssessmentContext{
		Version: 1, RunID: "strict-run", TargetSHA: "sha1", PlanDigest: "sha256:plan",
		RequiredCoverage: []string{"acceptance:AC-1"},
	}
	legacyTask := reviewTaskFixture("legacy-run", "https://github.com/o/r/pull/2", "sha2", 2)
	spec := reviewLaunchSpec(domain.SessionRecord{ID: "mer-1"}, domain.ReviewerCodex, domain.AgentConfig{}, domain.ReviewRun{
		ID: task.RunID, SessionID: "mer-1", PRURL: task.PRURL, TargetSHA: task.TargetSHA,
	}, []ports.ReviewTask{task, legacyTask}, "", "", false)
	if spec.NativeReviewSubmission {
		t.Fatal("strict context must not change the legacy provider-submission setting")
	}
	prompt, _ := reviewTexts(spec)
	for _, want := range []string{
		"Strict assessment context (AO-issued; echo identity values exactly)",
		`"runId":"strict-run"`, `"targetSha":"sha1"`, `"planDigest":"sha256:plan"`,
		"Semantic claims and evidence references are reviewer judgments and coordinates for server verification, not proof",
		"server qualification and the full-review reducer commit",
		"incomplete or unverifiable coverage",
		"For every task without strict assessment context, post a separate review",
		"For each task with a strict assessment context, do not call gh or post a provider review",
		"https://github.com/o/r/pull/2",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("strict prompt missing %q:\n%s", want, prompt)
		}
	}
	_, system := reviewTexts(spec)
	if !strings.Contains(system, "for tasks without strict assessment context") || !strings.Contains(system, "For strict tasks, never post a provider review") {
		t.Fatalf("mixed queue system policy does not preserve per-task submission mode:\n%s", system)
	}
}
