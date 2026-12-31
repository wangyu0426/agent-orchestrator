// Package automerge merges a project's tracked pull requests once every gate is
// green, for projects whose owner has opted in.
package automerge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
)

const (
	// DefaultSweepInterval is how often stored PR facts are checked for change.
	DefaultSweepInterval = 30 * time.Second
	// A result the provider was still computing, or a failed read, is retried
	// with this backoff.
	firstRetryDelay   = 30 * time.Second
	longestRetryDelay = 10 * time.Minute
	// Some changes, like a hold label on the linked issue, alter nothing AO
	// stores, so an unchanged PR is still re-read on this cadence.
	providerRecheck = 5 * time.Minute
	// unsettled marks a stored fingerprint whose result is not final.
	unsettled = "unsettled:"
	// refused marks a merge the provider turned down: time alone never repeats it.
	refused = "refused:"
)

// Store is the durable state the engine reads and records.
type Store interface {
	ListProjects(context.Context) ([]domain.ProjectRecord, error)
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	GetAutoMergeOverride(context.Context, domain.ProjectID) (domain.AutoMergeOverride, error)
	ListAllSessions(context.Context) ([]domain.SessionRecord, error)
	GetPR(context.Context, string) (domain.PullRequest, bool, error)
	ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error)
	ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error)
	ListChecks(context.Context, string) ([]domain.PullRequestCheck, error)
	ListPRReviewThreads(context.Context, string) ([]domain.PullRequestReviewThread, error)
	GetPRDetails(context.Context, string) (domain.PullRequestDetails, bool, error)
	GetAutoMergeEvaluation(context.Context, string) (domain.AutoMergeEvaluation, bool, error)
	UpsertAutoMergeEvaluation(context.Context, domain.AutoMergeEvaluation) error
	InsertAutoMergeRecord(context.Context, domain.AutoMergeRecord) error
	SettleAutoMergeRecord(ctx context.Context, id string, outcome domain.AutoMergeOutcome, mergeCommitSHA, message string) error
	ListUnsettledAutoMergeRecords(context.Context, domain.ProjectID) ([]domain.AutoMergeRecord, error)
}

// Merger is the guarded merge the operator gateway route also uses.
type Merger interface {
	Merge(context.Context, prsvc.MergeRequest) (prsvc.MergeResult, error)
}

// Engine evaluates and merges. One goroutine sweeps, so merges are serialised:
// no two can race a base.
type Engine struct {
	store  Store
	reader ports.SCMAutoMergeReader
	merger Merger
	clock  func() time.Time
	logger *slog.Logger

	mu      sync.Mutex
	retries map[string]retry
}

type retry struct {
	at    time.Time
	delay time.Duration
}

// Deps are the engine's boundaries.
type Deps struct {
	Store  Store
	Reader ports.SCMAutoMergeReader
	Merger Merger
	Clock  func() time.Time
	Logger *slog.Logger
}

// NewEngine builds the auto-merge engine.
func NewEngine(deps Deps) *Engine {
	e := &Engine{store: deps.Store, reader: deps.Reader, merger: deps.Merger, clock: deps.Clock, logger: deps.Logger, retries: map[string]retry{}}
	if e.clock == nil {
		e.clock = time.Now
	}
	if e.logger == nil {
		e.logger = slog.Default()
	}
	return e
}

// Start sweeps until ctx ends; the returned channel closes when it has stopped.
func (e *Engine) Start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(DefaultSweepInterval)
		defer ticker.Stop()
		for {
			if err := e.Sweep(ctx); err != nil && ctx.Err() == nil {
				e.logger.Warn("auto-merge sweep failed", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}

// Sweep evaluates every opted-in project once, merging at most one PR in each:
// the next is judged against the new base on a later sweep. Lost merge results
// are settled for every project, whatever its policy says now.
func (e *Engine) Sweep(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	projects, err := e.store.ListProjects(ctx)
	if err != nil {
		return err
	}
	var sessions []domain.SessionRecord
	var errs []error
	for _, project := range projects {
		if err := e.reconcile(ctx, domain.ProjectID(project.ID)); err != nil {
			errs = append(errs, fmt.Errorf("project %s: reconcile: %w", project.ID, err))
			continue
		}
		if !project.ArchivedAt.IsZero() {
			continue
		}
		policy, err := e.policy(ctx, project)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !policy.Active() {
			continue
		}
		if sessions == nil {
			if sessions, err = e.store.ListAllSessions(ctx); err != nil {
				return err
			}
		}
		if err := e.sweepProject(ctx, project, policy, sessions); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", project.ID, err))
		}
	}
	return errors.Join(errs...)
}

type candidate struct {
	session domain.SessionRecord
	pr      domain.PullRequest
}

// policy is the one in force now: config under the switch API's override.
func (e *Engine) policy(ctx context.Context, project domain.ProjectRecord) (domain.AutoMergeConfig, error) {
	override, err := e.store.GetAutoMergeOverride(ctx, domain.ProjectID(project.ID))
	if err != nil {
		return domain.AutoMergeConfig{}, err
	}
	return domain.EffectiveAutoMerge(project, override).AutoMergeConfig, nil
}

func (e *Engine) sweepProject(ctx context.Context, project domain.ProjectRecord, policy domain.AutoMergeConfig, sessions []domain.SessionRecord) error {
	projectID := domain.ProjectID(project.ID)
	var open []candidate
	// base changes with every merge in the project, however it happened.
	var base []string
	for _, session := range sessions {
		if session.ProjectID != projectID || session.Kind != domain.KindWorker {
			continue
		}
		prs, err := e.store.ListPRsBySession(ctx, session.ID)
		if err != nil {
			return err
		}
		for _, pr := range prs {
			switch {
			case pr.Merged:
				base = append(base, pr.URL)
			case !pr.Closed && !session.IsTerminated:
				open = append(open, candidate{session: session, pr: pr})
			}
		}
	}
	slices.Sort(base)
	slices.SortFunc(open, func(a, b candidate) int {
		if a.pr.Number != b.pr.Number {
			return a.pr.Number - b.pr.Number
		}
		return strings.Compare(a.pr.URL, b.pr.URL)
	})
	var errs []error
	for _, c := range open {
		attempted, err := e.evaluate(ctx, project, policy, c, base)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.pr.URL, err))
		}
		if attempted {
			break
		}
	}
	return errors.Join(errs...)
}

// reconcile settles attempts whose result was lost, once AO sees the PR merged.
func (e *Engine) reconcile(ctx context.Context, project domain.ProjectID) error {
	records, err := e.store.ListUnsettledAutoMergeRecords(ctx, project)
	if err != nil {
		return err
	}
	for _, record := range records {
		pr, ok, err := e.store.GetPR(ctx, record.PRURL)
		if err != nil {
			return err
		}
		if ok && pr.Merged && strings.EqualFold(pr.HeadSHA, record.HeadSHA) {
			if err := e.store.SettleAutoMergeRecord(ctx, record.ID, domain.AutoMergeMerged, pr.MergeCommitSHA, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// settleStillOpen closes attempts whose result was lost once a fresh read shows
// the PR still open: they did not merge it, and it is judged again.
func (e *Engine) settleStillOpen(ctx context.Context, evaluation domain.AutoMergeEvaluation) error {
	records, err := e.store.ListUnsettledAutoMergeRecords(ctx, evaluation.ProjectID)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.PRURL != evaluation.PRURL {
			continue
		}
		message := "not merged: the pull request was still open when read again"
		if record.Error != "" {
			message += "; " + record.Error
		}
		if err := e.store.SettleAutoMergeRecord(ctx, record.ID, domain.AutoMergeFailed, "", message); err != nil {
			return err
		}
	}
	return nil
}

// evaluate judges one open PR if anything that can change a gate has changed,
// and merges it when all pass. attempted reports that a merge was tried.
func (e *Engine) evaluate(ctx context.Context, project domain.ProjectRecord, policy domain.AutoMergeConfig, c candidate, base []string) (attempted bool, err error) {
	runs, err := e.store.ListReviewRunsBySession(ctx, c.session.ID)
	if err != nil {
		return false, err
	}
	fingerprint, err := e.fingerprint(ctx, policy, c, runs, base)
	if err != nil {
		return false, err
	}
	previous, seen, err := e.store.GetAutoMergeEvaluation(ctx, c.pr.URL)
	if err != nil {
		return false, err
	}
	now := e.clock().UTC()
	if seen {
		if previous.Fingerprint == refused+fingerprint {
			return false, nil
		}
		if previous.Fingerprint == fingerprint && now.Sub(previous.EvaluatedAt) < providerRecheck {
			return false, nil
		}
		// An unsettled result is retried when due, or at once after a restart.
		if previous.Fingerprint == unsettled+fingerprint && now.Before(e.retries[c.pr.URL].at) {
			return false, nil
		}
	}

	evaluation := domain.AutoMergeEvaluation{
		PRURL: c.pr.URL, ProjectID: domain.ProjectID(project.ID), SessionID: c.session.ID,
		PRNumber: c.pr.Number, HeadSHA: c.pr.HeadSHA, Fingerprint: fingerprint, EvaluatedAt: now,
	}
	// Without an approval there is nothing to ask the provider about.
	if review := reviewGate(c.pr, runs); !review.Passed {
		delete(e.retries, c.pr.URL)
		return false, e.record(ctx, evaluation, []domain.AutoMergeGateState{review})
	}
	facts, err := e.facts(ctx, c.pr)
	if err != nil {
		e.backoff(c.pr.URL, now)
		evaluation.Fingerprint = unsettled + fingerprint
		gates := []domain.AutoMergeGateState{fail(domain.AutoMergeGateEligible, "could not read the pull request: %v", err)}
		return false, errors.Join(err, e.record(ctx, evaluation, gates))
	}
	if facts.Open {
		if err := e.settleStillOpen(ctx, evaluation); err != nil {
			return false, err
		}
	}
	gates, pending := evaluateGates(gateInput{
		policy: policy, session: c.session,
		workspace: project.Kind.WithDefault() == domain.ProjectKindWorkspace,
		pr:        c.pr, runs: runs, facts: facts,
	})
	green := !slices.ContainsFunc(gates, func(g domain.AutoMergeGateState) bool { return !g.Passed })
	// A green PR keeps its delay until the merge's outcome is known.
	switch {
	case pending:
		e.backoff(c.pr.URL, now)
	case !green:
		delete(e.retries, c.pr.URL)
	}
	stored := evaluation
	// A green result is not final until the merge is: a crash or a failed audit
	// write in between must not leave the PR skipped.
	if pending || green {
		stored.Fingerprint = unsettled + fingerprint
	}
	if err := e.record(ctx, stored, gates); err != nil {
		return false, err
	}
	if !green {
		return false, nil
	}
	return e.merge(ctx, evaluation, gates)
}

func (e *Engine) facts(ctx context.Context, pr domain.PullRequest) (ports.SCMAutoMergeFacts, error) {
	parts := strings.Split(pr.Repo, "/")
	provider := strings.ToLower(pr.Provider)
	if provider == "" {
		provider = "github"
	}
	if len(parts) < 2 {
		return ports.SCMAutoMergeFacts{}, errors.New("pull request repository is unknown")
	}
	host := strings.ToLower(pr.Host)
	if host == "" && provider == "github" {
		host = "github.com"
	}
	return e.reader.AutoMergeFacts(ctx, ports.SCMPRRef{
		Repo:   ports.SCMRepo{Provider: provider, Host: host, Owner: strings.Join(parts[:len(parts)-1], "/"), Name: parts[len(parts)-1], Repo: pr.Repo},
		Number: pr.Number, URL: pr.URL,
	})
}

func (e *Engine) record(ctx context.Context, evaluation domain.AutoMergeEvaluation, gates []domain.AutoMergeGateState) error {
	evaluation.Gates = gates
	for _, gate := range gates {
		if !gate.Passed {
			evaluation.FailingGate, evaluation.Detail = gate.Gate, gate.Detail
			break
		}
	}
	return e.store.UpsertAutoMergeEvaluation(ctx, evaluation)
}

func (e *Engine) backoff(url string, now time.Time) {
	delay := min(max(e.retries[url].delay*2, firstRetryDelay), longestRetryDelay)
	e.retries[url] = retry{at: now.Add(delay), delay: delay}
}

func (e *Engine) merge(ctx context.Context, evaluation domain.AutoMergeEvaluation, gates []domain.AutoMergeGateState) (bool, error) {
	// The kill switch and opt-in are read again, last, so they act at once.
	project, ok, err := e.store.GetProject(ctx, string(evaluation.ProjectID))
	if err != nil || !ok {
		return false, err
	}
	policy, err := e.policy(ctx, project)
	if err != nil || !policy.Active() {
		return false, err
	}
	record := domain.AutoMergeRecord{
		ID: uuid.NewString(), ProjectID: evaluation.ProjectID, SessionID: evaluation.SessionID,
		PRURL: evaluation.PRURL, PRNumber: evaluation.PRNumber, HeadSHA: evaluation.HeadSHA,
		Gates:   append([]domain.AutoMergeGateState{pass(domain.AutoMergeGatePolicy)}, gates...),
		Outcome: domain.AutoMergeAttempting, CreatedAt: e.clock().UTC(),
	}
	// No merge without its audit record.
	if err := e.store.InsertAutoMergeRecord(ctx, record); err != nil {
		return false, fmt.Errorf("write audit record: %w", err)
	}
	result, mergeErr := e.merger.Merge(ctx, prsvc.MergeRequest{
		PRID: strconv.Itoa(evaluation.PRNumber), PRURL: evaluation.PRURL,
		ExpectedHeadSHA: evaluation.HeadSHA, Method: string(ports.SCMMergeSquash),
	})
	// The provider may already have merged: record it even during shutdown.
	ctx = context.WithoutCancel(ctx)
	if mergeErr == nil {
		delete(e.retries, evaluation.PRURL)
		e.logger.Info("auto-merged pull request", "pr", evaluation.PRURL, "head", evaluation.HeadSHA)
		return true, e.store.SettleAutoMergeRecord(ctx, record.ID, domain.AutoMergeMerged, result.MergeCommitSHA, "")
	}
	outcome := domain.AutoMergeUnknown
	for _, refusal := range []error{prsvc.ErrInvalidPR, prsvc.ErrPRNotFound, prsvc.ErrPRNotMergeable, prsvc.ErrPRPreconditions, prsvc.ErrPRHeadChanged, prsvc.ErrPRStacked, prsvc.ErrUnsupported} {
		if errors.Is(mergeErr, refusal) {
			outcome = domain.AutoMergeFailed
		}
	}
	if outcome == domain.AutoMergeUnknown {
		// The request may never have arrived: read the PR again later.
		evaluation.Fingerprint = unsettled + evaluation.Fingerprint
		e.backoff(evaluation.PRURL, e.clock().UTC())
	} else {
		evaluation.Fingerprint = refused + evaluation.Fingerprint
		delete(e.retries, evaluation.PRURL)
	}
	gates = append(gates, fail(domain.AutoMergeGateMergeable, "merge was not completed: %v", mergeErr))
	return true, errors.Join(
		mergeErr,
		e.store.SettleAutoMergeRecord(ctx, record.ID, outcome, "", mergeErr.Error()),
		e.record(ctx, evaluation, gates),
	)
}

// fingerprint digests the stored facts that can change a gate: a new head, CI
// results, review verdicts, threads, comments and labels, the policy, and the
// base moving under another merge.
func (e *Engine) fingerprint(ctx context.Context, policy domain.AutoMergeConfig, c candidate, runs []domain.ReviewRun, base []string) (string, error) {
	checks, err := e.store.ListChecks(ctx, c.pr.URL)
	if err != nil {
		return "", err
	}
	threads, err := e.store.ListPRReviewThreads(ctx, c.pr.URL)
	if err != nil {
		return "", err
	}
	details, _, err := e.store.GetPRDetails(ctx, c.pr.URL)
	if err != nil {
		return "", err
	}
	var facts []string
	for _, check := range checks {
		if check.CommitHash == c.pr.HeadSHA {
			facts = append(facts, "check", check.Name, string(check.Status))
		}
	}
	for _, thread := range threads {
		facts = append(facts, "thread", thread.ThreadID, strconv.FormatBool(thread.Resolved))
	}
	for _, run := range runs {
		if run.PRURL == c.pr.URL {
			facts = append(facts, "run", run.ID, run.TargetSHA, string(run.Status), string(run.Verdict))
		}
	}
	slices.Sort(facts)
	pr := c.pr
	payload, err := json.Marshal([]any{
		policy, c.session.IssueID, c.session.Metadata.Branch,
		pr.HeadSHA, pr.Draft, pr.CI, pr.Review, pr.Mergeability, pr.ProviderMergeable,
		pr.ProviderMergeStateStatus, pr.TargetBranch, pr.BaseSHA, pr.UpdatedAtProvider,
		details.Description, details.Labels, details.Conversation, facts, base,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}
