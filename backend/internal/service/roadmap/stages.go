package roadmap

import (
	"context"
	"sort"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type stageBuilder struct{ head string }

func (b stageBuilder) make(stage domain.RoadmapStageName, status domain.RoadmapStageStatus, state domain.RoadmapEvidenceState, reason string, observed time.Time, facts map[string]int) domain.RoadmapStageEvidence {
	ev := domain.RoadmapStageEvidence{Stage: stage, Status: status, EvidenceState: state, Reason: reason, HeadSha: b.head, Facts: facts}
	ev.ObservedAt = timePtr(observed)
	return ev
}

func (e *evidence) pullRequest(ctx context.Context, rec domain.SessionRecord, pr domain.PullRequest, runs []domain.ReviewRun, runErr error) domain.RoadmapPullRequest {
	checks, checkErr := e.store.ListChecks(ctx, pr.URL)
	reviews, reviewErr := e.store.ListPRReviews(ctx, pr.URL)
	threads, threadErr := e.store.ListPRReviewThreads(ctx, pr.URL)
	feedback, feedbackErr := e.store.ListActivePRConversationFeedback(ctx, pr.URL)

	var prRuns []domain.ReviewRun
	for _, r := range runs {
		if r.PRURL == pr.URL {
			prRuns = append(prRuns, r)
		}
	}
	sort.SliceStable(prRuns, func(i, j int) bool { return prRuns[i].CreatedAt.After(prRuns[j].CreatedAt) })
	out := domain.RoadmapPullRequest{
		Number: pr.Number, Repository: pr.Repo, State: prState(pr), HeadSha: pr.HeadSHA,
		BaseBranch: pr.TargetBranch, MergeCommitSha: pr.MergeCommitSHA, ObservedAt: timePtr(pr.ObservedAt),
		ReviewRuns: []domain.RoadmapReviewRun{},
	}
	// The stage is judged from every run; only the serialized list is capped.
	listed := prRuns
	if len(listed) > domain.RoadmapMaxReviewRunsPerPR {
		listed = listed[:domain.RoadmapMaxReviewRunsPerPR]
		out.ReviewRunsTruncated = true
	}
	for _, r := range listed {
		out.ReviewRuns = append(out.ReviewRuns, domain.RoadmapReviewRun{
			ID: r.ID, ReviewerHarness: string(r.Harness), TargetSha: r.TargetSHA, HeadCurrent: sameSHA(r.TargetSHA, pr.HeadSHA),
			Status: string(r.Status), Verdict: string(r.Verdict), TriggerSource: string(r.TriggerSource),
			GithubState: r.GithubReviewState, CreatedAt: r.CreatedAt.UTC(), CompletedAt: r.CompletedAt,
		})
	}

	b := stageBuilder{head: pr.HeadSHA}
	out.Stages = []domain.RoadmapStageEvidence{
		b.buildTest(pr, checks, checkErr),
		b.review(rec, pr, prRuns, runErr),
		b.comments(pr, reviews, threads, feedback, reviewErr, threadErr, feedbackErr),
		b.ci(pr, checks, checkErr),
		b.humanGate(pr, reviews, reviewErr),
		b.merge(pr),
	}
	return out
}

func errStage(b stageBuilder, name domain.RoadmapStageName) domain.RoadmapStageEvidence {
	return b.make(name, domain.RoadmapStatusError, domain.RoadmapEvidenceError, "evidence_read_failed", time.Time{}, nil)
}

func (b stageBuilder) buildTest(pr domain.PullRequest, checks []domain.PullRequestCheck, err error) domain.RoadmapStageEvidence {
	if err != nil {
		return errStage(b, domain.RoadmapStageBuildTest)
	}
	obs := pr.CIObservedAt
	if pr.HeadSHA == "" {
		// Nothing to compare against: checks are not evidence of an older head,
		// and an empty set is not evidence of "no checks" for a head.
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "pr_head_unknown", obs, map[string]int{"checks_total": len(checks)})
	}
	if len(checks) == 0 {
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "no_checks_observed", time.Time{}, nil)
	}
	var onHead, other, unattributed, passed, failed, pending, cancelled, skipped, unknown int
	for _, c := range checks {
		switch {
		case c.CommitHash == "":
			// No recorded commit: cannot be evidence for this exact head.
			unattributed++
			continue
		case !sameSHA(c.CommitHash, pr.HeadSHA):
			other++
			continue
		}
		onHead++
		switch c.Status {
		case domain.PRCheckPassed:
			passed++
		case domain.PRCheckFailed:
			failed++
		case domain.PRCheckQueued, domain.PRCheckInProgress:
			pending++
		case domain.PRCheckCancelled:
			cancelled++
		case domain.PRCheckSkipped:
			skipped++
		default:
			// Unknown or unrecognized: never assume it is non-blocking.
			unknown++
		}
	}
	facts := map[string]int{"checks_on_head": onHead, "checks_other_head": other, "checks_unattributed": unattributed, "passed": passed, "failed": failed, "pending": pending, "cancelled": cancelled, "skipped": skipped, "unknown": unknown}
	if obs.IsZero() {
		for _, c := range checks {
			obs = latest(obs, c.CreatedAt)
		}
	}
	switch {
	case onHead == 0 && (other == 0 || unattributed > 0):
		// A targetless check could be for this head, so older-head checks beside
		// it do not prove all evidence is old.
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "checks_not_attributed_to_head", obs, facts)
	case onHead == 0:
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceStale, "checks_for_older_head", obs, facts)
	case failed > 0:
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusFailed, domain.RoadmapEvidenceCurrent, "checks_failed", obs, facts)
	case pending > 0:
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusActive, domain.RoadmapEvidenceCurrent, "checks_running", obs, facts)
	case cancelled > 0:
		// A cancellation beside passing checks is inconclusive: AO cannot tell
		// whether a later run superseded it.
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceCurrent, "checks_cancelled", obs, facts)
	case unknown > 0:
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceCurrent, "checks_unknown_status", obs, facts)
	case unattributed > 0:
		// A check with no recorded commit may belong to this head and may not
		// have passed; failures and running checks above still stand.
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidencePartial, "checks_partly_unattributed", obs, facts)
	case passed > 0:
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "checks_passed", obs, facts)
	}
	if skipped > 0 {
		// Skipped checks are non-blocking; nothing failed, ran, or is unknown.
		return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "checks_skipped", obs, facts)
	}
	return b.make(domain.RoadmapStageBuildTest, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceCurrent, "no_conclusive_checks", obs, facts)
}

func (b stageBuilder) ci(pr domain.PullRequest, checks []domain.PullRequestCheck, err error) domain.RoadmapStageEvidence {
	if err != nil {
		return errStage(b, domain.RoadmapStageCI)
	}
	obs := pr.CIObservedAt
	state := domain.RoadmapEvidenceCurrent
	other := 0
	for _, c := range checks {
		if c.CommitHash != "" && pr.HeadSHA != "" && !sameSHA(c.CommitHash, pr.HeadSHA) {
			other++
		}
	}
	if len(checks) > 0 && other == len(checks) {
		state = domain.RoadmapEvidenceStale
	}
	switch pr.CI {
	case domain.CIPassing:
		return b.make(domain.RoadmapStageCI, domain.RoadmapStatusPassed, state, "ci_passing", obs, nil)
	case domain.CIFailing:
		return b.make(domain.RoadmapStageCI, domain.RoadmapStatusFailed, state, "ci_failing", obs, nil)
	case domain.CIPending:
		return b.make(domain.RoadmapStageCI, domain.RoadmapStatusActive, state, "ci_pending", obs, nil)
	}
	return b.make(domain.RoadmapStageCI, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "ci_not_observed", obs, nil)
}

func (b stageBuilder) review(rec domain.SessionRecord, pr domain.PullRequest, runs []domain.ReviewRun, err error) domain.RoadmapStageEvidence {
	if err != nil {
		return errStage(b, domain.RoadmapStageReview)
	}
	// Newest-first runs: keep the newest on-head run per reviewer harness.
	// Each result is timestamped from the runs that decided it, so a run for
	// another head cannot make a current-head verdict look fresher or older.
	latestByHarness := map[domain.ReviewerHarness]domain.ReviewRun{}
	var all, older, unattrObs, unattrChangesObs time.Time
	onHead, unattributed, unattributedChanges := 0, 0, 0
	for _, r := range runs {
		t := runTime(r)
		all = latest(all, t)
		if r.TargetSHA == "" {
			// No recorded target: not proof of an older head.
			unattributed++
			unattrObs = latest(unattrObs, t)
			// A targetless change request, failure, or running pass may belong
			// to this head, so it keeps an on-head approval from passing.
			if r.Verdict == domain.VerdictChangesRequested || r.Status == domain.ReviewRunFailed || r.Status == domain.ReviewRunRunning {
				unattributedChanges++
				unattrChangesObs = latest(unattrChangesObs, t)
			}
			continue
		}
		if !sameSHA(r.TargetSHA, pr.HeadSHA) {
			older = latest(older, t)
			continue
		}
		onHead++
		if _, ok := latestByHarness[r.Harness]; !ok {
			latestByHarness[r.Harness] = r
		}
	}
	facts := map[string]int{"review_runs": len(runs), "review_runs_on_head": onHead, "review_runs_unattributed": unattributed}
	if len(runs) == 0 && !rec.AutoReviewEnabled {
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusNotApplicable, domain.RoadmapEvidenceCurrent, "auto_review_disabled", time.Time{}, facts)
	}
	if pr.HeadSHA == "" {
		// There is no head to have reviewed, or to be missing a review.
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "pr_head_unknown", all, facts)
	}
	if len(runs) == 0 {
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent, "no_review_run", time.Time{}, facts)
	}
	if onHead == 0 && unattributed > 0 {
		// A targetless run could be for the current head, so older-head runs
		// beside it do not prove the head is unreviewed.
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head", unattrObs, facts)
	}
	if onHead == 0 {
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusPending, domain.RoadmapEvidenceStale, "reviewed_older_head", older, facts)
	}
	var changes, failed, running, approved, other int
	var changesT, failedT, runningT, approvedT, otherT time.Time
	for _, r := range latestByHarness {
		t := runTime(r)
		switch {
		case r.Status == domain.ReviewRunRunning:
			running++
			runningT = latest(runningT, t)
		case r.Status == domain.ReviewRunFailed:
			failed++
			failedT = latest(failedT, t)
		case r.Status == domain.ReviewRunCancelled:
			other++
			otherT = latest(otherT, t)
		case r.Verdict == domain.VerdictChangesRequested:
			changes++
			changesT = latest(changesT, t)
		case r.Verdict == domain.VerdictApproved:
			approved++
			approvedT = latest(approvedT, t)
		default:
			other++
			otherT = latest(otherT, t)
		}
	}
	facts["reviewers_on_head"] = len(latestByHarness)
	switch {
	case changes > 0:
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "changes_requested_on_head", changesT, facts)
	case failed > 0:
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusFailed, domain.RoadmapEvidenceCurrent, "review_failed", failedT, facts)
	case running > 0:
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusActive, domain.RoadmapEvidenceCurrent, "review_running", runningT, facts)
	case unattributedChanges > 0:
		// A change request, failure, or running pass with no recorded head may
		// apply to this one.
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head", unattrChangesObs, facts)
	case approved > 0 && other == 0:
		return b.make(domain.RoadmapStageReview, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "approved_on_head", approvedT, facts)
	}
	return b.make(domain.RoadmapStageReview, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceCurrent, "no_conclusive_verdict", latest(approvedT, otherT), facts)
}

// runTime is when a review pass became evidence: completion for a finished
// pass, start while it is still running.
func runTime(r domain.ReviewRun) time.Time {
	if r.CompletedAt != nil && !r.CompletedAt.IsZero() {
		return *r.CompletedAt
	}
	return r.CreatedAt
}

func (b stageBuilder) comments(pr domain.PullRequest, reviews []domain.PullRequestReview, threads []domain.PullRequestReviewThread, feedback []domain.PullRequestConversationFeedback, reviewErr, threadErr, feedbackErr error) domain.RoadmapStageEvidence {
	if reviewErr != nil || threadErr != nil || feedbackErr != nil {
		return errStage(b, domain.RoadmapStageCommentsRework)
	}
	unresolved := 0
	for _, t := range threads {
		if domain.IsActionableReviewComment(t.Resolved, t.IsBot, t.Path, t.Line) {
			unresolved++
		}
	}
	// Only each author's latest decisive review counts: a later approval clears
	// that author's earlier request (a comment-only review does not).
	latestDecision := map[string]domain.PullRequestReview{}
	for _, r := range reviews {
		if r.State != domain.ReviewChangesRequest && r.State != domain.ReviewApproved {
			continue
		}
		if cur, ok := latestDecision[r.Author]; !ok || r.SubmittedAt.After(cur.SubmittedAt) {
			latestDecision[r.Author] = r
		}
	}
	var olderChanges, headChanges, unattributedChanges int
	for _, r := range latestDecision {
		if r.State != domain.ReviewChangesRequest {
			continue
		}
		switch {
		case r.TargetSHA == "" || pr.HeadSHA == "":
			// Either side has no head, so the request cannot be placed.
			unattributedChanges++
		case sameSHA(r.TargetSHA, pr.HeadSHA):
			headChanges++
		default:
			olderChanges++
		}
	}
	facts := map[string]int{
		"threads_total": len(threads), "threads_unresolved": unresolved, "feedback_active": len(feedback),
		"changes_requested_on_head": headChanges, "changes_requested_older_heads": olderChanges, "changes_requested_unattributed": unattributedChanges,
	}
	obs := pr.ReviewObservedAt
	state := domain.RoadmapEvidenceCurrent
	if pr.ReviewPartial {
		state = domain.RoadmapEvidencePartial
	}
	switch {
	case unresolved > 0 || len(feedback) > 0:
		return b.make(domain.RoadmapStageCommentsRework, domain.RoadmapStatusAttention, state, "unresolved_comments", obs, facts)
	case headChanges > 0:
		return b.make(domain.RoadmapStageCommentsRework, domain.RoadmapStatusAttention, state, "changes_requested_on_head", obs, facts)
	case unattributedChanges > 0:
		// A change request with no recorded head may still apply to this one.
		return b.make(domain.RoadmapStageCommentsRework, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head", obs, facts)
	case pr.ReviewObservedAt.IsZero():
		return b.make(domain.RoadmapStageCommentsRework, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_observed", time.Time{}, facts)
	case pr.ReviewPartial:
		return b.make(domain.RoadmapStageCommentsRework, domain.RoadmapStatusUnknown, state, "review_threads_partial", obs, facts)
	}
	return b.make(domain.RoadmapStageCommentsRework, domain.RoadmapStatusPassed, state, "no_unresolved_comments", obs, facts)
}

func (b stageBuilder) humanGate(pr domain.PullRequest, reviews []domain.PullRequestReview, err error) domain.RoadmapStageEvidence {
	if err != nil {
		return errStage(b, domain.RoadmapStageHumanGate)
	}
	obs := pr.ReviewObservedAt
	switch {
	case pr.Merged:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "merged", obs, nil)
	case pr.Closed:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusNotApplicable, domain.RoadmapEvidenceCurrent, "closed_unmerged", obs, nil)
	case pr.Draft:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent, "draft", obs, nil)
	}
	type verdict struct {
		at    time.Time
		state domain.ReviewDecision
		attr  int // 0 current head, 1 older head, 2 no recorded head
	}
	latestByAuthor := map[string]verdict{}
	for _, r := range reviews {
		// Comment-only reviews are not decisions: they must not replace an
		// author's earlier approval or change request.
		if r.IsBot || (r.State != domain.ReviewApproved && r.State != domain.ReviewChangesRequest) {
			continue
		}
		attr := 1
		switch {
		case r.TargetSHA == "" || pr.HeadSHA == "":
			attr = 2
		case sameSHA(r.TargetSHA, pr.HeadSHA):
			attr = 0
		}
		cur, ok := latestByAuthor[r.Author]
		if !ok || r.SubmittedAt.After(cur.at) {
			latestByAuthor[r.Author] = verdict{r.SubmittedAt, r.State, attr}
		}
	}
	var changes, approved, olderApproved, unattributed, unattributedChanges int
	for _, v := range latestByAuthor {
		switch {
		case v.attr == 0 && v.state == domain.ReviewChangesRequest:
			changes++
		case v.attr == 0 && v.state == domain.ReviewApproved:
			approved++
		case v.attr == 1 && v.state == domain.ReviewApproved:
			olderApproved++
		case v.attr == 2 && (v.state == domain.ReviewApproved || v.state == domain.ReviewChangesRequest):
			unattributed++
			if v.state == domain.ReviewChangesRequest {
				unattributedChanges++
			}
		}
	}
	facts := map[string]int{"human_reviewers": len(latestByAuthor), "approved_on_head": approved, "changes_requested_on_head": changes, "approved_older_head": olderApproved, "verdicts_unattributed": unattributed, "changes_requested_unattributed": unattributedChanges}
	switch {
	case changes > 0:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "human_changes_requested", obs, facts)
	case unattributedChanges > 0:
		// A change request with no recorded head may still apply to this head,
		// so an approval elsewhere cannot clear the gate.
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head", obs, facts)
	case pr.Review == domain.ReviewChangesRequest:
		// The provider's aggregate decision still blocks (for example a request
		// on an older head remains active), with or without a current approval.
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "provider_changes_requested", obs, facts)
	case approved > 0 && pr.Review == domain.ReviewRequired:
		// The provider still counts the gate as outstanding (for example one
		// of two required approvals).
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "approval_insufficient", obs, facts)
	case approved > 0:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusPassed, domain.RoadmapEvidenceCurrent, "human_approved", obs, facts)
	case olderApproved > 0:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusPending, domain.RoadmapEvidenceStale, "approval_on_older_head", obs, facts)
	case pr.Review == domain.ReviewRequired:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusAttention, domain.RoadmapEvidenceCurrent, "awaiting_human_review", obs, facts)
	case unattributed > 0:
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_attributed_to_head", obs, facts)
	case pr.ReviewObservedAt.IsZero():
		return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "reviews_not_observed", time.Time{}, facts)
	}
	return b.make(domain.RoadmapStageHumanGate, domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent, "no_human_review", obs, facts)
}

func (b stageBuilder) merge(pr domain.PullRequest) domain.RoadmapStageEvidence {
	obs := pr.ObservedAt
	cur := domain.RoadmapEvidenceCurrent
	switch {
	case pr.Merged:
		return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusPassed, cur, "merged", obs, nil)
	case pr.Closed:
		return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusNotApplicable, cur, "closed_unmerged", obs, nil)
	case pr.Draft:
		return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusPending, cur, "draft", obs, nil)
	}
	switch pr.Mergeability {
	case domain.MergeMergeable:
		return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusPending, cur, "mergeable", obs, nil)
	case domain.MergeConflicting:
		return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusAttention, cur, "merge_conflicts", obs, nil)
	case domain.MergeBlocked:
		return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusAttention, cur, "merge_blocked", obs, nil)
	case domain.MergeUnstable:
		return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusAttention, cur, "merge_unstable", obs, nil)
	}
	return b.make(domain.RoadmapStageMerge, domain.RoadmapStatusUnknown, domain.RoadmapEvidenceUnknown, "mergeability_unknown", obs, nil)
}

// rollup picks the issue's current pull request and reports its stages next to
// the issue-level intake and implementation stages. Every attempt and PR is
// still available in the issue detail.
func rollup(view domain.TrackerDependencyGraphView, issue domain.TrackerDependencyGraphIssue, attempts []domain.RoadmapAttempt, unreadable string) []domain.RoadmapStageEvidence {
	out := []domain.RoadmapStageEvidence{intake(view, issue, len(issue.SessionIDs) > 0)}
	var cur *domain.RoadmapPullRequest
	var owner *domain.RoadmapAttempt
	for i := range attempts {
		for j := range attempts[i].PullRequests {
			pr := &attempts[i].PullRequests[j]
			if cur == nil || betterCurrent(pr, cur) {
				cur, owner = pr, &attempts[i]
			}
		}
	}
	none := func(reason string, status domain.RoadmapStageStatus, state domain.RoadmapEvidenceState) []domain.RoadmapStageEvidence {
		names := []domain.RoadmapStageName{domain.RoadmapStageBuildTest, domain.RoadmapStageReview, domain.RoadmapStageCommentsRework, domain.RoadmapStageCI, domain.RoadmapStageHumanGate, domain.RoadmapStageMerge}
		res := make([]domain.RoadmapStageEvidence, 0, len(names))
		for _, n := range names {
			res = append(res, domain.RoadmapStageEvidence{Stage: n, Status: status, EvidenceState: state, Reason: reason})
		}
		return res
	}
	// An unreadable or resolver-truncated linked attempt may own a newer PR (or
	// the only one), so what is visible is only a partial answer.
	incomplete := unreadable != "" || issue.SessionIDsTruncated
	for _, a := range attempts {
		incomplete = incomplete || a.Implementation.EvidenceState == domain.RoadmapEvidenceError
	}
	switch {
	case owner != nil:
		// Copy before degrading: the detail keeps the per-attempt evidence
		// untouched.
		stages := append([]domain.RoadmapStageEvidence{owner.Implementation}, cur.Stages...)
		if incomplete {
			for i := range stages {
				if stages[i].EvidenceState != domain.RoadmapEvidenceError {
					stages[i].EvidenceState = domain.RoadmapEvidencePartial
				}
			}
		}
		out = append(out, stages...)
	case len(attempts) == 0 && unreadable != "" && len(issue.SessionIDs) > 0:
		// Sessions are linked but could not be read: not evidence of "no PR".
		impl := domain.RoadmapStageEvidence{Stage: domain.RoadmapStageImplementation, Status: domain.RoadmapStatusError, EvidenceState: domain.RoadmapEvidenceError, Reason: unreadable}
		out = append(out, impl)
		out = append(out, none(unreadable, domain.RoadmapStatusError, domain.RoadmapEvidenceError)...)
	case len(attempts) > 0:
		impl := attempts[len(attempts)-1].Implementation
		if incomplete && impl.EvidenceState != domain.RoadmapEvidenceError {
			impl.EvidenceState = domain.RoadmapEvidencePartial
		}
		out = append(out, impl)
		// An unreadable PR list is not evidence that no PR exists.
		readFailed := false
		for _, a := range attempts {
			readFailed = readFailed || a.Implementation.EvidenceState == domain.RoadmapEvidenceError
		}
		if readFailed {
			out = append(out, none("evidence_read_failed", domain.RoadmapStatusError, domain.RoadmapEvidenceError)...)
		} else if incomplete {
			out = append(out, none("no_pull_request_among_readable_attempts", domain.RoadmapStatusPending, domain.RoadmapEvidencePartial)...)
		} else {
			out = append(out, none("no_pull_request", domain.RoadmapStatusPending, domain.RoadmapEvidenceCurrent)...)
		}
	default:
		impl := domain.RoadmapStageEvidence{Stage: domain.RoadmapStageImplementation, EvidenceState: domain.RoadmapEvidenceCurrent}
		reason, status := "not_started", domain.RoadmapStatusPending
		switch {
		case issue.Scope == domain.TrackerDependencyGraphRootScope:
			reason, status = "discovery_root", domain.RoadmapStatusNotApplicable
		case issue.ResolverState == domain.TrackerDependencyGraphDone:
			reason, status = "completed_without_pull_request", domain.RoadmapStatusNotApplicable
		}
		impl.Status, impl.Reason = status, reason
		out = append(out, impl)
		out = append(out, none(reason, status, domain.RoadmapEvidenceCurrent)...)
	}
	return out
}

// currentRank orders pull requests for the rollup: unfinished (open or draft)
// work outranks a merged PR, which outranks a closed one. A merged PR from an
// older attempt must not hide a newer PR that is still in flight.
func currentRank(state string) int {
	switch state {
	case "merged":
		return 1
	case "closed":
		return 0
	}
	return 2
}

// betterCurrent prefers the higher rank, then the most recently observed.
func betterCurrent(a, b *domain.RoadmapPullRequest) bool {
	if ra, rb := currentRank(a.State), currentRank(b.State); ra != rb {
		return ra > rb
	}
	switch {
	case a.ObservedAt == nil:
		return false
	case b.ObservedAt == nil:
		return true
	}
	return a.ObservedAt.After(*b.ObservedAt)
}

func intake(view domain.TrackerDependencyGraphView, issue domain.TrackerDependencyGraphIssue, dispatched bool) domain.RoadmapStageEvidence {
	ev := domain.RoadmapStageEvidence{Stage: domain.RoadmapStageIntake, EvidenceState: domain.RoadmapEvidenceCurrent, ObservedAt: view.ObservedAt}
	if view.Freshness != domain.TrackerDependencyGraphFresh {
		ev.EvidenceState = domain.RoadmapEvidenceStale
	}
	switch {
	case issue.ResolverState == domain.TrackerDependencyGraphError:
		ev.Status, ev.EvidenceState, ev.Reason = domain.RoadmapStatusError, domain.RoadmapEvidenceError, "resolver_error"
	case issue.ResolverState == domain.TrackerDependencyGraphDone:
		ev.Status, ev.Reason = domain.RoadmapStatusPassed, "completed"
	case dispatched:
		ev.Status, ev.Reason = domain.RoadmapStatusPassed, "dispatched"
	case issue.Scope == domain.TrackerDependencyGraphRootScope:
		ev.Status, ev.Reason = domain.RoadmapStatusNotApplicable, "discovery_root"
	case issue.ResolverState == domain.TrackerDependencyGraphBlocked:
		ev.Status, ev.Reason = domain.RoadmapStatusPending, "blocked_by_prerequisites"
	case issue.ResolverState == domain.TrackerDependencyGraphRunning:
		ev.Status, ev.Reason = domain.RoadmapStatusActive, "running_without_linked_session"
	case issue.ReleaseEligible:
		ev.Status, ev.Reason = domain.RoadmapStatusPending, "awaiting_dispatch"
	default:
		ev.Status, ev.Reason = domain.RoadmapStatusPending, "not_release_eligible"
	}
	return ev
}
