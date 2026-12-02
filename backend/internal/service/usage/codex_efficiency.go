package usage

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type codexEfficiencyReadStore interface {
	ListCodexEfficiencySamples(context.Context, time.Time, time.Time) ([]domain.CodexEfficiencySample, error)
	ListCodexEfficiencyOwners(context.Context) ([]domain.CodexEfficiencyOwner, error)
	ListCodexEfficiencyReviewTurnLinks(context.Context) ([]domain.CodexEfficiencyReviewTurnLink, error)
	ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error)
	ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error)
	ListCodexQuotaSnapshots(context.Context, time.Time, time.Time) ([]domain.CodexQuotaSnapshot, error)
}

// CodexEfficiencyReader joins native telemetry with current AO ownership and
// separately observed delivery outcomes.
type CodexEfficiencyReader struct{ store codexEfficiencyReadStore }

// NewCodexEfficiencyReader constructs the local comparison reader.
func NewCodexEfficiencyReader(store codexEfficiencyReadStore) *CodexEfficiencyReader {
	return &CodexEfficiencyReader{store: store}
}

// Snapshots lists account-level readings without joining them to session facts.
func (r *CodexEfficiencyReader) Snapshots(ctx context.Context, since, until time.Time) ([]domain.CodexQuotaSnapshot, error) {
	return r.store.ListCodexQuotaSnapshots(ctx, since, until)
}

type codexAttemptKey struct{ native, turn string }

// Efficiency joins turn samples to verified owners and their recorded delivery outcomes.
func (r *CodexEfficiencyReader) Efficiency(ctx context.Context, since, until time.Time, project domain.ProjectID) (domain.CodexEfficiencyReport, error) {
	report := domain.CodexEfficiencyReport{
		Since: since, Until: until, Harness: string(domain.HarnessCodex),
		Attempts: []domain.CodexEfficiencyAttempt{}, Groups: []domain.CodexEfficiencyGroup{}, Outcomes: []domain.CodexEfficiencyOutcome{},
	}
	samples, err := r.store.ListCodexEfficiencySamples(ctx, since, until)
	if err != nil || len(samples) == 0 {
		return report, err
	}
	owners, err := r.store.ListCodexEfficiencyOwners(ctx)
	if err != nil {
		return report, err
	}
	byNative := make(map[string]domain.CodexEfficiencyOwner, len(owners))
	for _, owner := range owners {
		if previous, seen := byNative[owner.NativeID]; seen && previous != owner {
			byNative[owner.NativeID] = domain.CodexEfficiencyOwner{}
			continue
		}
		byNative[owner.NativeID] = owner
	}
	links, err := r.store.ListCodexEfficiencyReviewTurnLinks(ctx)
	if err != nil {
		return report, err
	}
	reviewRuns := map[codexAttemptKey][]string{}
	for _, link := range links {
		key := codexAttemptKey{link.NativeID, link.TurnID}
		reviewRuns[key] = append(reviewRuns[key], link.ReviewRunID)
	}

	index := map[codexAttemptKey]int{}
	configuration := map[int]domain.CodexEfficiencySample{}
	for _, sample := range samples {
		owner, found := byNative[sample.NativeID]
		if project != "" && project != owner.ProjectID {
			continue
		}
		key := codexAttemptKey{sample.NativeID, sample.TurnID}
		i, seen := index[key]
		if !seen {
			i = len(report.Attempts)
			index[key] = i
			attempt := newCodexEfficiencyAttempt(sample, owner, found)
			if attempt.Role == "reviewer" {
				attempt.ReviewRuns = reviewRuns[key]
				slices.Sort(attempt.ReviewRuns)
			}
			report.Attempts = append(report.Attempts, attempt)
		}
		addCodexEfficiencySample(&report.Attempts[i], sample)
		if sample.Configured > 0 && !sample.LastAt.Before(configuration[i].LastAt) {
			configuration[i] = sample
		}
	}

	delivered := map[domain.SessionID]bool{}
	for i := range report.Attempts {
		attempt := &report.Attempts[i]
		if len(attempt.Usage) == 0 {
			sample := configuration[i]
			attempt.Usage = []domain.CodexEfficiencyUsage{codexEfficiencyUsage(sample)}
		}
		if _, seen := delivered[attempt.SessionID]; seen || attempt.SessionID == "" {
			continue
		}
		outcome, merged, err := r.outcome(ctx, attempt.SessionID)
		if err != nil {
			return report, err
		}
		delivered[attempt.SessionID] = merged
		if len(outcome.PRs) > 0 {
			report.Outcomes = append(report.Outcomes, outcome)
		}
	}
	report.Groups = codexEfficiencyGroups(report.Attempts, delivered)
	return report, nil
}

func newCodexEfficiencyAttempt(sample domain.CodexEfficiencySample, owner domain.CodexEfficiencyOwner, found bool) domain.CodexEfficiencyAttempt {
	a := domain.CodexEfficiencyAttempt{
		NativeID: sample.NativeID, TurnID: sample.TurnID, FirstAt: sample.FirstAt, LastAt: sample.LastAt,
		Attribution: "unattributed", Role: "unknown",
	}
	if found {
		a.Attribution = "ambiguous"
	}
	if owner.SessionID != "" {
		a.Attribution, a.Role = "verified", owner.Role
		a.SessionID, a.ProjectID, a.IssueID, a.ReviewID = owner.SessionID, owner.ProjectID, owner.IssueID, owner.ReviewID
	}
	return a
}

func addCodexEfficiencySample(a *domain.CodexEfficiencyAttempt, s domain.CodexEfficiencySample) {
	if s.FirstAt.Before(a.FirstAt) {
		a.FirstAt = s.FirstAt
	}
	if s.LastAt.After(a.LastAt) {
		a.LastAt = s.LastAt
	}
	a.Started = a.Started || s.Started > 0
	a.Completed = a.Completed || s.Completed > 0
	a.Interrupted = a.Interrupted || s.Interrupted > 0
	a.Gaps += s.Gaps
	a.Duration = addKnownUsage(a.Duration, s.Duration)
	if s.Usage == 0 {
		return
	}
	a.Usage = append(a.Usage, codexEfficiencyUsage(s))
}

func codexEfficiencyUsage(s domain.CodexEfficiencySample) domain.CodexEfficiencyUsage {
	u := domain.CodexEfficiencyUsage{
		Model: s.Model, Effort: s.Effort, Events: s.Usage,
		Input: s.Input, Cached: s.Cached, Output: s.Output, Reasoning: s.Reasoning,
		Total: addKnownUsage(s.Input, s.Output), MissingCached: s.MissingCached, MissingReasoning: s.MissingReasoning,
	}
	if u.Model == "" {
		u.Model = "unknown"
	}
	if u.Effort == "" {
		u.Effort = "unknown"
	}
	return u
}

type codexGroupKey struct {
	project             domain.ProjectID
	role, model, effort string
}

type codexTaskKey struct {
	project domain.ProjectID
	issue   string
}

type codexTaskAttribution struct {
	group     codexGroupKey
	ambiguous bool
	merged    bool
}

func codexEfficiencyGroups(attempts []domain.CodexEfficiencyAttempt, delivered map[domain.SessionID]bool) []domain.CodexEfficiencyGroup {
	groups := map[codexGroupKey]*domain.CodexEfficiencyGroup{}
	tasks := map[codexTaskKey]codexTaskAttribution{}
	for _, attempt := range attempts {
		for _, usage := range attempt.Usage {
			key := codexGroupKey{attempt.ProjectID, attempt.Role, usage.Model, usage.Effort}
			group := groups[key]
			if group == nil {
				group = &domain.CodexEfficiencyGroup{ProjectID: key.project, Role: key.role}
				group.Model, group.Effort = key.model, key.effort
				groups[key] = group
			}
			addCodexEfficiencyGroupSample(group, attempt, usage)
			if attempt.Role != "worker" || attempt.IssueID == "" {
				continue
			}
			task := codexTaskKey{attempt.ProjectID, attempt.IssueID}
			fact, seen := tasks[task]
			fact.ambiguous = fact.ambiguous || len(attempt.Usage) != 1 || (seen && fact.group != key) ||
				usage.Model == "unknown" || usage.Effort == "unknown" || usage.Events == 0
			fact.group = key
			fact.merged = fact.merged || delivered[attempt.SessionID]
			tasks[task] = fact
		}
	}
	for _, task := range tasks {
		if task.merged && !task.ambiguous {
			groups[task.group].CompletedTasks++
		}
	}
	out := make([]domain.CodexEfficiencyGroup, 0, len(groups))
	for _, group := range groups {
		out = append(out, *group)
	}
	slices.SortFunc(out, func(a, b domain.CodexEfficiencyGroup) int {
		return cmp.Or(cmp.Compare(a.ProjectID, b.ProjectID), cmp.Compare(a.Role, b.Role), cmp.Compare(a.Model, b.Model), cmp.Compare(a.Effort, b.Effort))
	})
	return out
}

func addCodexEfficiencyGroupSample(g *domain.CodexEfficiencyGroup, attempt domain.CodexEfficiencyAttempt, usage domain.CodexEfficiencyUsage) {
	g.Events += usage.Events
	g.Input = addKnownUsage(g.Input, usage.Input)
	g.Cached = addKnownUsage(g.Cached, usage.Cached)
	g.Output = addKnownUsage(g.Output, usage.Output)
	g.Reasoning = addKnownUsage(g.Reasoning, usage.Reasoning)
	g.Total = addKnownUsage(g.Total, usage.Total)
	g.MissingCached += usage.MissingCached
	g.MissingReasoning += usage.MissingReasoning
	if attempt.Attribution == "verified" {
		g.VerifiedSamples++
	}
	if attempt.Gaps > 0 {
		g.PartialAttempts++
	}
	if usage.Events == 0 {
		g.MissingUsageAttempts++
	}
	if attempt.TurnID == "" {
		g.UnscopedThreads++
		return
	}
	g.Attempts++
	if len(attempt.Usage) > 1 {
		g.MixedAttempts++
		return
	}
	if attempt.Completed {
		g.CompletedTurns++
	}
	if attempt.Duration != nil {
		g.TimedAttempts++
		g.Duration = addKnownUsage(g.Duration, attempt.Duration)
	}
}

func (r *CodexEfficiencyReader) outcome(ctx context.Context, sessionID domain.SessionID) (domain.CodexEfficiencyOutcome, bool, error) {
	out := domain.CodexEfficiencyOutcome{SessionID: sessionID}
	prs, err := r.store.ListPRsBySession(ctx, sessionID)
	if err != nil || len(prs) == 0 {
		return out, false, err
	}
	runs, err := r.store.ListReviewRunsBySession(ctx, sessionID)
	if err != nil {
		return out, false, err
	}
	slices.SortFunc(runs, func(a, b domain.ReviewRun) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	merged := false
	for _, pr := range prs {
		p := domain.CodexEfficiencyPR{URL: pr.URL, HeadSHA: pr.HeadSHA, Merged: pr.Merged, Reviews: []domain.CodexEfficiencyReview{}}
		if pr.HeadSHA != "" && pr.CI != domain.CIUnknown {
			p.CI = string(pr.CI)
		}
		merged = merged || pr.Merged
		var first domain.ReviewRun
		for _, run := range runs {
			if run.PRURL != pr.URL {
				continue
			}
			if first.ID == "" {
				first = run
			}
			p.Reviews = append(p.Reviews, domain.CodexEfficiencyReview{
				ID: run.ID, Harness: string(run.Harness), TargetSHA: run.TargetSHA,
				Status: string(run.Status), Verdict: string(run.Verdict), Provider: run.GithubReviewState,
				FirstPass: run.ID == first.ID || first.BatchID != "" && run.BatchID == first.BatchID ||
					run.CreatedAt.Equal(first.CreatedAt),
				StartedAt: run.CreatedAt, CompletedAt: run.CompletedAt,
			})
		}
		out.PRs = append(out.PRs, p)
	}
	return out, merged, nil
}

func addKnownUsage(left, right *int64) *int64 {
	if left == nil {
		return right
	}
	if right == nil {
		return left
	}
	total := *left + *right
	return &total
}
