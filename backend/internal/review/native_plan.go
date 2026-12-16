package review

import (
	stdctx "context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

// nativeScopePolicyHash identifies the ordinary-native scope contract. It is a
// fixed label, not a strict qualification policy. Changing the label
// invalidates every earlier native baseline, which then falls back to full.
var nativeScopePolicyHash = func() string {
	sum := sha256.Sum256([]byte("ao-native-review-scope/v1"))
	return "sha256:" + hex.EncodeToString(sum[:])
}()

const maxNativeCarriedBodyBytes = 2000

// NativePlanInput contains only server-observed evidence for an ordinary
// native review. Reviewer output never selects or widens a plan.
type NativePlanInput struct {
	Run                  domain.ReviewRun
	Evidence             *domain.ReviewEvidencePlan
	Baseline             *domain.ReviewRun
	Carried              []domain.NativeCarriedFinding
	ExplicitFull         bool
	BaselineFallback     string
	BaselineIsAncestor   bool
	MissingObjects       bool
	AncestryUnknown      bool
	ImpactPlan           *domain.ReviewImpactPlan
	ImpactFallbackReason string
}

// SelectNativeReviewPlan chooses full or incremental scope for an ordinary
// native review. It is independent of strict enrollment and qualification
// profiles: a missing or invalid baseline, uncertain ancestry or impact, or any
// incompatible scope falls back to a full review.
func SelectNativeReviewPlan(in NativePlanInput) domain.ReviewPlan {
	plan := domain.ReviewPlan{
		Version:         1,
		Mode:            domain.ReviewPlanModeFull,
		PolicyHash:      nativeScopePolicyHash,
		CoverageOutcome: domain.ReviewPlanCoveragePending,
		Native: &domain.NativeReviewPlan{
			Version: 1, Provenance: domain.NativeReviewProvenanceReviewerDeclared,
			Carried: append([]domain.NativeCarriedFinding{}, in.Carried...),
		},
	}
	if in.Evidence != nil {
		plan.BaseSHA, plan.MergeBaseSHA, plan.TargetSHA = in.Evidence.BaseSHA, in.Evidence.MergeBaseSHA, in.Evidence.TargetSHA
	}
	fallback := func(reason string) domain.ReviewPlan {
		plan.Mode = domain.ReviewPlanModeFullFallback
		plan.FallbackReason = reason
		return plan
	}
	baseline := in.Baseline
	if baseline != nil {
		plan.BaselineRunID, plan.BaselineSHA = baseline.ID, baseline.TargetSHA
		if baseline.ReviewPlan != nil {
			plan.BaselineCoverageOutcome = baseline.ReviewPlan.CoverageOutcome
		}
		plan.Native.BaselineVerdict = baseline.Verdict
	}
	if in.Evidence == nil || !in.Evidence.MatchesRun(in.Run) {
		return fallback("current_evidence_untrusted")
	}
	if in.ExplicitFull {
		return fallback("operator_requested_full")
	}
	if in.BaselineFallback != "" {
		return fallback(in.BaselineFallback)
	}
	if baseline == nil {
		return plan
	}
	if reason := nativeBaselineRejection(*baseline); reason != "" {
		return fallback(reason)
	}
	if baseline.TargetSHA == in.Run.TargetSHA {
		return fallback("baseline_same_head")
	}
	if baseline.Harness != in.Run.Harness {
		return fallback("reviewer_harness_changed")
	}
	if !sameCanonicalReviewPlanPR(in.Evidence, baseline.EvidencePlan) {
		return fallback("canonical_pr_changed")
	}
	if !strings.EqualFold(in.Evidence.HeadRepository, baseline.EvidencePlan.HeadRepository) ||
		!strings.EqualFold(in.Evidence.WorkspaceRepositoryPath, baseline.EvidencePlan.WorkspaceRepositoryPath) {
		return fallback("source_repository_changed")
	}
	if in.Evidence.BaseSHA != baseline.EvidencePlan.BaseSHA {
		return fallback("base_changed")
	}
	if in.Evidence.MergeBaseSHA != baseline.EvidencePlan.MergeBaseSHA {
		return fallback("merge_base_changed")
	}
	if in.Evidence.GitlinksSHA256 != baseline.EvidencePlan.GitlinksSHA256 {
		return fallback("gitlinks_changed")
	}
	if in.MissingObjects {
		return fallback("missing_objects")
	}
	if in.AncestryUnknown {
		return fallback("impact_uncertain")
	}
	if !in.BaselineIsAncestor {
		return fallback("baseline_not_ancestor")
	}
	depth := baseline.ReviewPlan.Native.ChainDepth + 1
	if depth > domain.MaxNativeIncrementalChain {
		return fallback("incremental_chain_limit")
	}
	if in.ImpactFallbackReason != "" {
		return fallback(in.ImpactFallbackReason)
	}
	if in.ImpactPlan == nil {
		return fallback("impact_plan_unavailable")
	}
	if !domain.ValidReviewImpactPlan(*in.ImpactPlan) || in.ImpactPlan.BaselineRunID != baseline.ID ||
		in.ImpactPlan.BaselineEvidenceID != baseline.EvidencePlan.EvidenceID || in.ImpactPlan.BaselineSHA != baseline.TargetSHA ||
		in.ImpactPlan.CurrentEvidenceID != in.Evidence.EvidenceID || in.ImpactPlan.TargetSHA != in.Run.TargetSHA ||
		len(in.ImpactPlan.RelevantResolvedIDs) != 0 || !sameCarriedIDs(in.Carried, in.ImpactPlan.OutstandingFindingIDs) {
		return fallback("impact_plan_stale")
	}
	plan.Mode = domain.ReviewPlanModeIncremental
	plan.Impact = in.ImpactPlan
	plan.Native.ChainDepth = depth
	return plan
}

// nativeBaselineRejection returns why a recorded run cannot anchor an
// incremental native review. An empty result means the baseline is a complete
// recorded native review committed through an authorized, head-bound daemon
// submission. Its provenance is reviewer-declared; nothing was independently
// verified, and no provider comment or approval is ever read as a baseline.
func nativeBaselineRejection(baseline domain.ReviewRun) string {
	plan := baseline.ReviewPlan
	switch {
	case baseline.Status != domain.ReviewRunComplete && baseline.Status != domain.ReviewRunDelivered:
		return "baseline_run_incomplete"
	case !baseline.Verdict.Valid():
		return "baseline_verdict_missing"
	case baseline.StrictPlanDigest != "" || baseline.AssessmentAuthority != nil:
		return "baseline_not_native"
	case plan == nil || plan.Native == nil:
		return "baseline_not_native"
	case baseline.GithubReviewRequestFingerprint == "":
		return "baseline_submission_unauthorized"
	case baseline.EvidencePlan == nil || !baseline.EvidencePlan.MatchesRun(baseline) || !reviewPlanMatchesEvidence(*plan, *baseline.EvidencePlan):
		return "baseline_coverage_untrusted"
	case plan.CoverageOutcome != domain.ReviewPlanCoverageRecorded:
		return "baseline_coverage_untrusted"
	case plan.Mode != domain.ReviewPlanModeFull && plan.Mode != domain.ReviewPlanModeFullFallback && plan.Mode != domain.ReviewPlanModeIncremental:
		return "baseline_plan_untrusted"
	case plan.PolicyHash != nativeScopePolicyHash || plan.Native.Provenance != domain.NativeReviewProvenanceReviewerDeclared:
		return "policy_changed"
	}
	return ""
}

func sameCarriedIDs(carried []domain.NativeCarriedFinding, ids []string) bool {
	left := make([]string, 0, len(carried))
	for _, finding := range carried {
		left = append(left, finding.ID)
	}
	right := append([]string{}, ids...)
	sort.Strings(left)
	sort.Strings(right)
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

// latestRecordedNativeCandidate returns the newest recorded (complete or
// delivered, verdict set) run for the PR other than current. Whether it can
// anchor an incremental review is decided by SelectNativeReviewPlan.
func latestRecordedRun(runs []domain.ReviewRun, current domain.ReviewRun) (domain.ReviewRun, bool) {
	var latest domain.ReviewRun
	found := false
	for _, run := range runs {
		if run.ID == current.ID || run.PRURL != current.PRURL ||
			(run.Status != domain.ReviewRunComplete && run.Status != domain.ReviewRunDelivered) || !run.Verdict.Valid() {
			continue
		}
		// CreatedAt keeps sub-second order; CompletedAt is stored at second
		// resolution and cannot order rapid consecutive rounds.
		if !found || run.CreatedAt.After(latest.CreatedAt) || (run.CreatedAt.Equal(latest.CreatedAt) && run.ID > latest.ID) {
			latest, found = run, true
		}
	}
	return latest, found
}

type storedNativeComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

func nativeFindingID(runID, path string, line int, side, body string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"ao-native-finding/v1", runID, path, fmt.Sprint(line), side, body}, "\x00")))
	return "nf-" + hex.EncodeToString(sum[:8])
}

func clipNativeBody(body string) string {
	body = strings.TrimSpace(body)
	if len(body) > maxNativeCarriedBodyBytes {
		return body[:maxNativeCarriedBodyBytes]
	}
	return body
}

// nativeCarriedFindings derives the obligations a new run inherits from its
// baseline. An approved baseline clears them: that verdict is the reviewer's
// explicit, recorded declaration. A changes-requested baseline keeps every
// finding it inherited and adds its own inline comments (or a body-level
// finding when it posted none). Omission, a closed thread, or silence never
// clears anything.
func nativeCarriedFindings(baseline domain.ReviewRun) ([]domain.NativeCarriedFinding, error) {
	if baseline.Verdict != domain.VerdictChangesRequested {
		return nil, nil
	}
	if baseline.ReviewPlan == nil || baseline.ReviewPlan.Native == nil {
		return nil, errors.New("native baseline has no native plan")
	}
	carried := append([]domain.NativeCarriedFinding{}, baseline.ReviewPlan.Native.Carried...)
	var comments []storedNativeComment
	if baseline.GithubReviewComments != "" {
		if err := json.Unmarshal([]byte(baseline.GithubReviewComments), &comments); err != nil {
			return nil, fmt.Errorf("native baseline %s findings are unreadable: %w", baseline.ID, err)
		}
	}
	if len(comments) == 0 && len(carried) == 0 {
		// A body-only request is the sole obligation when nothing else is open.
		body := clipNativeBody(baseline.Body)
		carried = append(carried, domain.NativeCarriedFinding{
			ID: nativeFindingID(baseline.ID, "", 0, "", body), RunID: baseline.ID, HeadSHA: baseline.TargetSHA, Body: body,
		})
	}
	for _, comment := range comments {
		body := clipNativeBody(comment.Body)
		carried = append(carried, domain.NativeCarriedFinding{
			ID:    nativeFindingID(baseline.ID, comment.Path, comment.Line, comment.Side, body),
			RunID: baseline.ID, HeadSHA: baseline.TargetSHA, Path: comment.Path, Line: comment.Line, Side: comment.Side, Body: body,
		})
	}
	seen := make(map[string]bool, len(carried))
	unique := carried[:0]
	for _, finding := range carried {
		if !seen[finding.ID] {
			seen[finding.ID] = true
			unique = append(unique, finding)
		}
	}
	sort.Slice(unique, func(i, j int) bool { return unique[i].ID < unique[j].ID })
	if len(unique) > domain.MaxNativeCarriedFindings {
		return nil, fmt.Errorf("native baseline %s leaves %d outstanding findings, above the carryover bound of %d", baseline.ID, len(unique), domain.MaxNativeCarriedFindings)
	}
	return unique, nil
}

// nativeImpactLedger presents carried findings to the existing impact planner
// as open obligations. A finding without a source path has no evidence, which
// makes the planner fall back to a full review.
func nativeImpactLedger(carried []domain.NativeCarriedFinding) reviewledger.Ledger {
	findings := make(map[string]reviewledger.Finding, len(carried))
	for _, finding := range carried {
		item := reviewledger.Finding{ID: finding.ID, State: reviewledger.StateOpen}
		if finding.Path != "" {
			refs := []reviewcontract.EvidenceReference{{
				ID: finding.ID, Kind: reviewcontract.EvidenceSourceSpan, Role: "other", Path: finding.Path,
			}}
			if raw, err := json.Marshal(refs); err == nil {
				item.EvidenceJSON = string(raw)
			}
		}
		findings[finding.ID] = item
	}
	return reviewledger.Ledger{Findings: findings}
}

// planNativeReview selects scope for an ordinary native review. The caller has
// already proved the PR is not strict-enrolled, held, or carrying strict
// continuity. On a derivation failure it returns an error so the trigger fails
// closed instead of dropping obligations.
func (e *Engine) planNativeReview(ctx stdctx.Context, workspacePath string, run *domain.ReviewRun, runs []domain.ReviewRun, explicitFull bool) error {
	input := NativePlanInput{Run: *run, Evidence: run.EvidencePlan, ExplicitFull: explicitFull}
	latest, found := latestRecordedRun(runs, *run)
	if found {
		input.Baseline = &latest
		if reason := nativeBaselineRejection(latest); reason != "" {
			// Keep the rejected run visible in the plan, but never use it.
			input.BaselineFallback = reason
		} else {
			carried, err := nativeCarriedFindings(latest)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrConflict, err)
			}
			input.Carried = carried
		}
	}
	if found && input.BaselineFallback == "" && !explicitFull {
		if latest.TargetSHA != run.TargetSHA {
			verifier, ok := e.evidence.(evidenceHistoryVerifier)
			if !ok {
				input.AncestryUnknown = true
			} else {
				isAncestor, err := verifier.IsAncestor(ctx, workspacePath, *run.EvidencePlan, latest.TargetSHA)
				if err != nil {
					if ctx.Err() != nil {
						return err
					}
					input.MissingObjects = errors.Is(err, errReviewEvidenceObjectUnavailable)
					input.AncestryUnknown = !input.MissingObjects
				}
				input.BaselineIsAncestor = isAncestor
			}
		}
		if input.BaselineIsAncestor && !input.MissingObjects && !input.AncestryUnknown && latest.Harness == run.Harness &&
			nativeBaselineChainHasRoom(latest) && sameCanonicalReviewPlanPR(run.EvidencePlan, latest.EvidencePlan) &&
			sameNativeEvidenceSource(run.EvidencePlan, latest.EvidencePlan) {
			planner, ok := e.evidence.(reviewImpactPlanner)
			if !ok {
				input.ImpactFallbackReason = "impact_analyzer_unavailable"
			} else {
				candidate, fallback, err := planner.BuildImpactPlan(ctx, workspacePath, *run, latest, nativeImpactLedger(input.Carried))
				switch {
				case err != nil && ctx.Err() != nil:
					return err
				case err != nil:
					input.ImpactFallbackReason = "impact_plan_unavailable"
				case fallback != "":
					input.ImpactFallbackReason = fallback
				default:
					input.ImpactPlan = &candidate
				}
			}
		}
	}
	plan := SelectNativeReviewPlan(input)
	run.ReviewPlan = &plan
	return nil
}

func nativeBaselineChainHasRoom(baseline domain.ReviewRun) bool {
	return baseline.ReviewPlan != nil && baseline.ReviewPlan.Native != nil &&
		baseline.ReviewPlan.Native.ChainDepth+1 <= domain.MaxNativeIncrementalChain
}

func sameNativeEvidenceSource(current, baseline *domain.ReviewEvidencePlan) bool {
	return current != nil && baseline != nil && current.BaseSHA == baseline.BaseSHA &&
		current.MergeBaseSHA == baseline.MergeBaseSHA && current.GitlinksSHA256 == baseline.GitlinksSHA256 &&
		strings.EqualFold(current.HeadRepository, baseline.HeadRepository) &&
		strings.EqualFold(current.WorkspaceRepositoryPath, baseline.WorkspaceRepositoryPath)
}
