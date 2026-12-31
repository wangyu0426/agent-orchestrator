package automerge

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/scm"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Owner hold markers: a label on the PR or an issue it closes, or a command on
// the first line of a PR comment from someone with write access to the repo.
const (
	holdLabel      = "hold"
	holdLabelAO    = "ao:hold"
	holdCommand    = "/ao hold"
	releaseCommand = "/ao unhold"
)

var closingKeywordPattern = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:es|ed)?|resolve[sd]?)\b\s*:?\s+` +
	`(?:https://github\.com/([\w.-]+/[\w.-]+)/issues/|([\w.-]+/[\w.-]+)?#)([0-9]+)\b`)

func pass(gate domain.AutoMergeGate) domain.AutoMergeGateState {
	return domain.AutoMergeGateState{Gate: gate, Passed: true}
}

func fail(gate domain.AutoMergeGate, format string, args ...any) domain.AutoMergeGateState {
	return domain.AutoMergeGateState{Gate: gate, Detail: fmt.Sprintf(format, args...)}
}

// reviewGate requires AO's reviewer to have approved exactly head, with no
// reviewer still working on it or asking for changes to it.
func reviewGate(pr domain.PullRequest, runs []domain.ReviewRun) domain.AutoMergeGateState {
	if pr.HeadSHA == "" {
		return fail(domain.AutoMergeGateReview, "pull request head is unknown")
	}
	if pr.Review == domain.ReviewChangesRequest {
		return fail(domain.AutoMergeGateReview, "changes are requested on the pull request")
	}
	seen := map[domain.ReviewerHarness]bool{}
	approved := false
	// runs are newest first, so the first verdict per reviewer is its latest.
	for _, run := range runs {
		if run.PRURL != pr.URL || !strings.EqualFold(run.TargetSHA, pr.HeadSHA) {
			continue
		}
		switch run.Status {
		case domain.ReviewRunRunning:
			return fail(domain.AutoMergeGateReview, "a review of this head is still running")
		case domain.ReviewRunComplete, domain.ReviewRunDelivered:
		default:
			continue
		}
		if seen[run.Harness] {
			continue
		}
		seen[run.Harness] = true
		switch run.Verdict {
		case domain.VerdictApproved:
			approved = true
		case domain.VerdictChangesRequested:
			return fail(domain.AutoMergeGateReview, "the AO reviewer requested changes on this head")
		}
	}
	if !approved {
		return fail(domain.AutoMergeGateReview, "no AO reviewer approval of head %s", shortSHA(pr.HeadSHA))
	}
	return pass(domain.AutoMergeGateReview)
}

type gateInput struct {
	policy    domain.AutoMergeConfig
	session   domain.SessionRecord
	workspace bool
	pr        domain.PullRequest
	runs      []domain.ReviewRun
	facts     ports.SCMAutoMergeFacts
}

// evaluateGates checks every gate against fresh provider facts. pending reports
// that a result can change without AO observing it, so it must be read again.
func evaluateGates(in gateInput) (gates []domain.AutoMergeGateState, pending bool) {
	mergeable, pending := mergeableGate(in.facts)
	review := reviewGate(in.pr, in.runs)
	// The observer may not have synced a new review, or its dismissal, yet.
	if review.Passed && in.facts.ChangesRequested {
		review = fail(domain.AutoMergeGateReview, "changes are requested on the pull request")
		pending = true
	}
	return []domain.AutoMergeGateState{
		eligibleGate(in),
		headGate(in),
		ciGate(in.policy, in.facts),
		review,
		threadsGate(in.facts),
		closesGate(in),
		mergeable,
		holdGate(in.facts),
	}, pending
}

func eligibleGate(in gateInput) domain.AutoMergeGateState {
	f := in.facts
	switch {
	case !f.Open:
		return fail(domain.AutoMergeGateEligible, "pull request is not open")
	case f.Draft:
		return fail(domain.AutoMergeGateEligible, "pull request is a draft")
	case f.CrossRepository:
		return fail(domain.AutoMergeGateEligible, "pull request comes from a fork")
	case !scm.SessionOwnsBranch(in.session, f.SourceBranch, in.workspace):
		return fail(domain.AutoMergeGateEligible, "%q is not an AO branch of session %s", f.SourceBranch, in.session.ID)
	case f.DefaultBranch == "" || f.BaseBranch != f.DefaultBranch:
		return fail(domain.AutoMergeGateEligible, "base %q is not the default branch", f.BaseBranch)
	}
	return pass(domain.AutoMergeGateEligible)
}

func headGate(in gateInput) domain.AutoMergeGateState {
	if !strings.EqualFold(in.facts.HeadSHA, in.pr.HeadSHA) {
		return fail(domain.AutoMergeGateHead, "head moved from %s to %s", shortSHA(in.pr.HeadSHA), shortSHA(in.facts.HeadSHA))
	}
	return pass(domain.AutoMergeGateHead)
}

// ciGate applies the Ready-to-merge rule to the checks GitHub reports on the
// head: all green, and at least one passed. A required check that never reports,
// such as one from a path-filtered workflow, does not block. One that does
// report must pass: being skipped is enough only for the other checks.
func ciGate(policy domain.AutoMergeConfig, facts ports.SCMAutoMergeFacts) domain.AutoMergeGateState {
	var problems []string
	passed := false
	for _, check := range facts.Checks {
		switch status := domain.PRCheckStatus(check.Status); {
		case status == domain.PRCheckPassed:
			passed = true
		case status == domain.PRCheckSkipped && !slices.Contains(policy.RequiredChecks, check.Name):
		default:
			// Anything else, an unknown state included, is not known to be green.
			problems = append(problems, check.Name+" is "+check.Status)
		}
	}
	if len(policy.RequiredChecks) == 0 {
		problems = append(problems, "no required checks are configured")
	}
	if len(problems) == 0 && !passed {
		problems = append(problems, "no check has passed on this head")
	}
	if len(problems) > 0 {
		return fail(domain.AutoMergeGateCI, "%s", strings.Join(problems, "; "))
	}
	return pass(domain.AutoMergeGateCI)
}

func threadsGate(facts ports.SCMAutoMergeFacts) domain.AutoMergeGateState {
	if facts.UnresolvedThreads > 0 {
		return fail(domain.AutoMergeGateThreads, "%d unresolved review thread(s)", facts.UnresolvedThreads)
	}
	return pass(domain.AutoMergeGateThreads)
}

// closesGate requires both a closing keyword in the body and the provider's own
// confirmation that merging will close the session's issue.
func closesGate(in gateInput) domain.AutoMergeGateState {
	repo, number, ok := sessionIssue(in.session.IssueID, in.pr.Repo)
	if !ok {
		return fail(domain.AutoMergeGateCloses, "the session has no GitHub issue to close")
	}
	ref := repo + "#" + strconv.Itoa(number)
	inBody := false
	for _, match := range closingKeywordPattern.FindAllStringSubmatch(in.facts.Body, -1) {
		bodyRepo := strings.ToLower(match[1] + match[2])
		if bodyRepo == "" {
			bodyRepo = strings.ToLower(in.pr.Repo)
		}
		if bodyRepo == repo && match[3] == strconv.Itoa(number) {
			inBody = true
		}
	}
	if !inBody {
		return fail(domain.AutoMergeGateCloses, "the body does not close %s (a plain reference is not enough)", ref)
	}
	if !slices.Contains(in.facts.ClosingIssues, ref) {
		return fail(domain.AutoMergeGateCloses, "GitHub does not list %s as closed by this pull request", ref)
	}
	return pass(domain.AutoMergeGateCloses)
}

// sessionIssue reads "github:owner/repo#n", "owner/repo#n", "#n" or "n".
func sessionIssue(id domain.IssueID, prRepo string) (string, int, bool) {
	text := strings.TrimPrefix(strings.TrimSpace(string(id)), "github:")
	repo, numberText, found := strings.Cut(text, "#")
	if !found {
		repo, numberText = "", text
	}
	if repo == "" {
		repo = prRepo
	}
	number, err := strconv.Atoi(numberText)
	if err != nil || number <= 0 || !strings.Contains(repo, "/") {
		return "", 0, false
	}
	return strings.ToLower(repo), number, true
}

func mergeableGate(facts ports.SCMAutoMergeFacts) (domain.AutoMergeGateState, bool) {
	mergeable, state := strings.ToUpper(facts.Mergeable), strings.ToUpper(facts.MergeState)
	switch {
	case mergeable == "CONFLICTING" || state == "DIRTY":
		return fail(domain.AutoMergeGateMergeable, "merge conflicts with the base branch"), false
	case mergeable == "MERGEABLE" && state == "CLEAN":
		return pass(domain.AutoMergeGateMergeable), false
	}
	pending := mergeable == "" || mergeable == "UNKNOWN" || state == "" || state == "UNKNOWN"
	return fail(domain.AutoMergeGateMergeable, "GitHub reports mergeable=%s, state=%s", mergeable, state), pending
}

func holdGate(facts ports.SCMAutoMergeFacts) domain.AutoMergeGateState {
	for _, label := range facts.Labels {
		if strings.EqualFold(label, holdLabel) || strings.EqualFold(label, holdLabelAO) {
			return fail(domain.AutoMergeGateHold, "held by the %q label", label)
		}
	}
	comments := slices.Clone(facts.Comments)
	slices.SortStableFunc(comments, func(a, b ports.SCMAutoMergeComment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	held := false
	for _, comment := range comments {
		if !comment.Trusted {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimSpace(comment.Body), "\n")
		switch strings.ToLower(strings.TrimSpace(first)) {
		case holdCommand:
			held = true
		case releaseCommand:
			held = false
		}
	}
	if held {
		return fail(domain.AutoMergeGateHold, "held by a %q comment; comment %q to release", holdCommand, releaseCommand)
	}
	return pass(domain.AutoMergeGateHold)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
