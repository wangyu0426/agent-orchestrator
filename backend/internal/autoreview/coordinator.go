// Package autoreview decides when the daemon may automatically review a
// worker's current pull-request heads.
package autoreview

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacity"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

const (
	// DefaultIdleThreshold is how long a worker must remain idle before an
	// automatic review may start.
	DefaultIdleThreshold = time.Minute
	// DefaultSweepInterval is the cadence for reevaluating live sessions.
	DefaultSweepInterval = time.Minute
)

// Store provides the durable session, project, PR, and review facts used by
// the coordinator.
type Store interface {
	GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	ListAllSessions(context.Context) ([]domain.SessionRecord, error)
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error)
	ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error)
}

// RoundBudgetReader is an optional durable per-PR admission read. The review
// engine repeats this check atomically when it inserts an automatic run.
type RoundBudgetReader interface {
	GetAutoReviewRoundBudget(context.Context, string, string, int, string) (domain.AutoReviewRoundBudget, error)
}

// Trigger starts a source-tagged automatic review through the normal review
// engine.
type Trigger interface {
	TriggerAuto(context.Context, domain.SessionID, domain.ReviewerHarness) (reviewcore.TriggerResult, error)
}

// DeferralStore is an optional Store extension that persists reset-aware
// reviewer quota deferrals keyed by (session, PR, HEAD) across daemon restarts.
type DeferralStore interface {
	UpsertReviewerQuotaDeferral(ctx context.Context, sessionID domain.SessionID, prURL, targetSHA string, retryAt time.Time, reason string, updatedAt time.Time) error
	GetReviewerQuotaDeferral(ctx context.Context, sessionID domain.SessionID, prURL, targetSHA string) (retryAt time.Time, reason string, found bool, err error)
	DeleteReviewerQuotaDeferral(ctx context.Context, sessionID domain.SessionID, prURL, targetSHA string) error
}

// OptionsTrigger is an optional Trigger extension that accepts full
// TriggerOptions (model, effort, interface mode) for quota-selected routes.
type OptionsTrigger interface {
	TriggerAutoWithOptions(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error)
}

// EvidenceCaptureStateReader reads persisted evidence-capture blockers and
// retry backoff deadlines so auto-review avoids hot-looping.
type EvidenceCaptureStateReader interface {
	ListReviewEvidenceCaptureStatesBySession(context.Context, domain.SessionID) ([]domain.ReviewEvidenceCaptureState, error)
}

// ReuseClassifier reports whether a trigger can reuse its selected
// reviewer process without spawning a replacement.
type ReuseClassifier interface {
	ReusesAutoReviewProcess(context.Context, domain.SessionID, reviewcore.TriggerOptions) (bool, error)
}

// Result describes whether an evaluation started a review and why it skipped
// or triggered.
type Result struct {
	Triggered    bool
	Reason       string
	RetryAt      time.Time
	AttemptCount int
	Detail       string
}

// Coordinator evaluates auto-review policy and owns the periodic sweep.
type Coordinator struct {
	store           Store
	reviews         Trigger
	clock           func() time.Time
	idleThreshold   time.Duration
	sweepInterval   time.Duration
	logger          *slog.Logger
	quota           *workerquota.Policy
	quotaFailures   func(context.Context, time.Time) ([]workerquota.Failure, error)
	routeReady      func(context.Context, workerquota.Target) bool
	projectDefaults domain.ProjectDefaults
	capacity        *capacity.Gate

	deferMu         sync.Mutex
	deferredUntil   map[domain.SessionID]time.Time
	lastDeferralSig map[domain.SessionID]string
	lastEvidenceSig map[domain.SessionID]string
}

// Config customizes coordinator timing, logging, and optional reviewer quota failover.
type Config struct {
	Clock           func() time.Time
	IdleThreshold   time.Duration
	SweepInterval   time.Duration
	Logger          *slog.Logger
	Quota           *workerquota.Policy
	QuotaFailures   func(context.Context, time.Time) ([]workerquota.Failure, error)
	RouteReady      func(context.Context, workerquota.Target) bool
	ProjectDefaults domain.ProjectDefaults
	// Capacity optionally bounds resident reviewer processes. A launch that
	// increases resident usage while the cap is reached is deferred to the next
	// sweep; idle other-harness replacements stay slot-neutral but still pass
	// memory admission, and re-notifying the selected resident reviewer is not
	// refused.
	Capacity *capacity.Gate
}

// New constructs an auto-review coordinator.
func New(store Store, reviews Trigger, cfg Config) *Coordinator {
	c := &Coordinator{
		store:           store,
		reviews:         reviews,
		clock:           cfg.Clock,
		idleThreshold:   cfg.IdleThreshold,
		sweepInterval:   cfg.SweepInterval,
		logger:          cfg.Logger,
		quota:           cfg.Quota,
		quotaFailures:   cfg.QuotaFailures,
		routeReady:      cfg.RouteReady,
		projectDefaults: cfg.ProjectDefaults,
		capacity:        cfg.Capacity,
		deferredUntil:   make(map[domain.SessionID]time.Time),
		lastDeferralSig: make(map[domain.SessionID]string),
		lastEvidenceSig: make(map[domain.SessionID]string),
	}
	if c.clock == nil {
		c.clock = time.Now
	}
	if c.idleThreshold <= 0 {
		c.idleThreshold = DefaultIdleThreshold
	}
	if c.sweepInterval <= 0 {
		c.sweepInterval = DefaultSweepInterval
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}
	return c
}

// EvaluateSession evaluates one worker against the current project, activity,
// PR, and review-run facts.
func (c *Coordinator) EvaluateSession(ctx context.Context, id domain.SessionID) (Result, error) {
	session, ok, err := c.store.GetSession(ctx, id)
	if err != nil || !ok {
		if err == nil {
			return Result{Reason: "session_not_found"}, nil
		}
		return Result{}, err
	}
	if reason := sessionGate(session, c.clock(), c.idleThreshold); reason != "" {
		return Result{Reason: reason}, nil
	}
	project, ok, err := c.store.GetProject(ctx, string(session.ProjectID))
	if err != nil || !ok {
		if err == nil {
			return Result{Reason: "missing_reviewer_harness"}, nil
		}
		return Result{}, err
	}
	now := c.clock()
	prs, err := c.store.ListPRsBySession(ctx, id)
	if err != nil {
		return Result{}, err
	}
	if len(prs) == 0 {
		return Result{Reason: "no_pr"}, nil
	}
	runs, err := c.store.ListReviewRunsBySession(ctx, id)
	if err != nil {
		return Result{}, err
	}
	var evidenceStates []domain.ReviewEvidenceCaptureState
	if er, ok := c.store.(EvidenceCaptureStateReader); ok {
		evidenceStates, err = er.ListReviewEvidenceCaptureStatesBySession(ctx, id)
		if err != nil {
			return Result{}, err
		}
	}
	if allBlocked, evResult := allNeedsReviewBlockedByEvidence(prs, runs, evidenceStates, now); allBlocked {
		c.logEvidenceBlockDecision(id, evResult)
		return evResult, nil
	}
	harness := effectiveReviewerHarnessWithDefaults(session, project.Config, c.projectDefaults)
	var selectedRoute *workerquota.Target
	if c.quota != nil && session.ReviewerHarness == "" {
		// Always evaluate current routes and fresh quota evidence so positive
		// quota recovery or newly configured fallbacks can wake a deferred HEAD.
		deferredRetryAt, hasActiveDeferral := c.activeDeferral(ctx, id, prs, now)
		decision := c.selectReviewerRoute(ctx, id, project, harness, prs, runs, evidenceStates, now, hasActiveDeferral)
		if decision.reason != "" {
			if decision.reason == "reviewer_quota_deferred" {
				c.persistDeferrals(ctx, id, prs, decision.retryAt, decision.reason, now)
				c.logDeferralDecision(id, decision, hasActiveDeferral)
				return Result{Reason: decision.reason, RetryAt: decision.retryAt}, nil
			}
			if hasActiveDeferral {
				c.logger.Debug("auto-review: retaining active reviewer quota deferral",
					"role", workerquota.RoleReviewer, "session_id", id,
					"retry_at", deferredRetryAt, "route_reason", decision.reason,
					"total_routes", decision.totalRoutes,
					"exhausted_routes", decision.exhaustedRoutes,
					"unready_routes", decision.unreadyRoutes,
					"retry_capped_routes", decision.retryCappedRoutes,
					"unknown_during_deferral_routes", decision.unknownDuringDeferralRoutes)
				return Result{Reason: "reviewer_quota_deferred", RetryAt: deferredRetryAt}, nil
			}
			if decision.reason == "auto_review_retry_backoff" || decision.reason == "permanent_review_failure" {
				c.logger.Info("auto-review: all ready reviewer routes deferred or blocked",
					"session_id", id,
					"reason", decision.reason,
					"retry_at", decision.retryAt,
					"attempt_count", decision.attemptCount,
					"detail", decision.detail)
			}
			return Result{
				Reason:       decision.reason,
				RetryAt:      decision.retryAt,
				AttemptCount: decision.attemptCount,
				Detail:       decision.detail,
			}, nil
		}
		if hasActiveDeferral && !decision.freshPositive {
			// Retain persisted deferral when no fresh positive quota evidence
			// is available (e.g. Quotum temporarily unavailable after restart).
			c.logger.Debug("auto-review: retaining active reviewer quota deferral; no fresh positive evidence",
				"role", workerquota.RoleReviewer, "session_id", id, "retry_at", deferredRetryAt)
			return Result{Reason: "reviewer_quota_deferred", RetryAt: deferredRetryAt}, nil
		}
		if hasActiveDeferral && decision.freshPositive {
			c.clearDeferrals(ctx, id, prs)
		}
		if decision.route.Harness != "" {
			selectedRoute = &decision.route
			harness = domain.ReviewerHarness(decision.route.Harness)
		}
	}
	if harness == "" {
		return Result{Reason: "missing_reviewer_harness"}, nil
	}
	harnessRuns := make([]domain.ReviewRun, 0, len(runs))
	for _, run := range runs {
		if run.Harness == harness || run.Harness == "" {
			harnessRuns = append(harnessRuns, run)
		}
	}
	states := reviewcore.Plan(prs, harnessRuns)
	if len(states) == 0 {
		return Result{Reason: "no_pr"}, nil
	}
	if budgetStore, ok := c.store.(RoundBudgetReader); ok {
		baseLimit, source := project.Config.EffectiveAutoReviewRoundLimit(c.projectDefaults, nil)
		for i := range states {
			if states[i].TargetSHA == "" || states[i].Status == reviewcore.ReviewStateIneligible {
				continue
			}
			budget, budgetErr := budgetStore.GetAutoReviewRoundBudget(ctx, states[i].PRURL, states[i].TargetSHA, baseLimit, source)
			if budgetErr != nil {
				return Result{}, budgetErr
			}
			states[i].RoundBudget = &budget
		}
	}
	eligible := false
	hasRunning := false
	reason := "planner_ineligible"
	var blockedDecision domain.AutoReviewHeadDecision
	budgetDetail := ""
	quotaManaged := selectedRoute != nil
	for _, state := range states {
		switch state.Status {
		case reviewcore.ReviewStateRunning:
			hasRunning = true
			reason = "review_running"
		case reviewcore.ReviewStateUpToDate:
			reason = "already_approved"
		case reviewcore.ReviewStateChangesRequested:
			if state.RoundBudget != nil && state.RoundBudget.NeedsHuman {
				reason = "automatic_review_round_limit_reached"
				budgetDetail = state.RoundBudget.Reason
			} else {
				reason = "changes_requested_same_sha"
			}
		case reviewcore.ReviewStateIneligible:
			reason = ineligibleReason(prs, state.PRURL)
		case reviewcore.ReviewStateNeedsReview:
			if state.RoundBudget != nil && state.RoundBudget.NeedsHuman {
				reason = "automatic_review_round_limit_reached"
				budgetDetail = state.RoundBudget.Reason
				c.logger.Info("auto-review: automatic round budget exhausted",
					"session_id", id, "pr_url", state.PRURL,
					"rounds_used", state.RoundBudget.RoundsUsed,
					"effective_limit", state.RoundBudget.EffectiveLimit,
					"reason", state.RoundBudget.Reason)
				continue
			}
			if dec := existingHeadDecision(harnessRuns, state.PRURL, state.TargetSHA, now, quotaManaged); dec.Blocked {
				reason = dec.Reason
				blockedDecision = dec
				continue
			}
			if pr, ok := findPullRequestByURL(prs, state.PRURL); ok {
				if blocked, evDec := evidenceCaptureDecisionForPR(evidenceStates, pr, now); blocked {
					reason = evDec.Reason
					blockedDecision = evDec
					continue
				}
			}
			// When quota failover selects a different reviewer harness, never
			// duplicate a review that is already running or decided on this HEAD.
			if quotaManaged {
				if crossBlocked := crossHarnessHeadReason(runs, state.PRURL, state.TargetSHA); crossBlocked != "" {
					reason = crossBlocked
					continue
				}
			}
			eligible = true
		}
	}
	if !eligible && !hasRunning {
		if blockedDecision.Reason == "auto_review_retry_backoff" || blockedDecision.Reason == "permanent_review_failure" {
			c.logger.Info("auto-review: head deferred or blocked",
				"session_id", id,
				"harness", harness,
				"reason", blockedDecision.Reason,
				"retry_at", blockedDecision.RetryAt,
				"attempt_count", blockedDecision.AttemptCount,
				"detail", blockedDecision.Detail)
		}
		detail := blockedDecision.Detail
		if budgetDetail != "" {
			detail = budgetDetail
		}
		return Result{
			Reason:       reason,
			RetryAt:      blockedDecision.RetryAt,
			AttemptCount: blockedDecision.AttemptCount,
			Detail:       detail,
		}, nil
	}
	triggerOptions := reviewcore.TriggerOptions{Harness: harness, Source: domain.ReviewTriggerAuto}
	if selectedRoute != nil {
		triggerOptions.Config = domain.AgentConfig{Model: selectedRoute.Model, Effort: selectedRoute.Effort}
		triggerOptions.InterfaceMode = domain.ReviewerInterfaceMode(selectedRoute.Mode)
		triggerOptions.DeduplicateAcrossHarnesses = true
	}
	if c.capacity != nil {
		request := capacity.Request{Role: capacity.RoleReviewer, ProjectID: string(session.ProjectID), Key: string(id), Automatic: true}
		var reservation *capacity.Reservation
		var capErr error
		switch c.reviewerAdmissionFor(ctx, id, harness, runs) {
		case reviewerAdmissionSelectedResident:
			// Skip admission only when the engine confirms it will reuse the
			// current live surface. A replacement of this row stays slot-neutral
			// but still has to pass memory admission.
			reuses := false
			if classifier, ok := c.reviews.(ReuseClassifier); ok {
				reuses, capErr = classifier.ReusesAutoReviewProcess(ctx, id, triggerOptions)
			}
			if capErr == nil && !reuses {
				capErr = c.capacity.CheckMemory(request)
			}
		case reviewerAdmissionReplaceIdle:
			// The engine releases an idle other-harness reviewer before launching
			// this one. The resident count stays flat, but a new process still
			// needs to pass the host-memory guard.
			capErr = c.capacity.CheckMemory(request)
		default:
			reservation, capErr = c.capacity.Reserve(ctx, request)
		}
		var full *capacity.FullError
		if errors.As(capErr, &full) {
			c.logger.Info("auto-review: deferred for reviewer capacity",
				"session_id", id, "scope", full.Scope, "limit", full.Limit, "used", full.Used, "reason", full.Reason)
			return Result{Reason: "reviewer_capacity_deferred", Detail: full.Reason}, nil
		}
		if capErr != nil {
			return Result{}, fmt.Errorf("reviewer capacity for %s: %w", id, capErr)
		}
		if reservation != nil {
			defer reservation.Release()
		}
	}
	var result reviewcore.TriggerResult
	if selectedRoute != nil {
		if optTrigger, ok := c.reviews.(OptionsTrigger); ok {
			result, err = optTrigger.TriggerAutoWithOptions(ctx, id, triggerOptions)
		} else {
			result, err = c.reviews.TriggerAuto(ctx, id, harness)
		}
	} else {
		result, err = c.reviews.TriggerAuto(ctx, id, harness)
	}
	if err != nil {
		return Result{}, fmt.Errorf("trigger auto review for %s: %w", id, err)
	}
	if result.SkipReason != "" {
		return Result{Reason: result.SkipReason}, nil
	}
	if !result.Created {
		return Result{Reason: triggerResultReason(prs, result, harness, now, quotaManaged)}, nil
	}
	c.clearDeferrals(ctx, id, prs)
	return Result{Triggered: true, Reason: "triggered"}, nil
}

func (c *Coordinator) activeDeferral(ctx context.Context, id domain.SessionID, prs []domain.PullRequest, now time.Time) (time.Time, bool) {
	if ds, ok := c.store.(DeferralStore); ok {
		var earliest time.Time
		allDeferred := len(prs) > 0
		for _, pr := range prs {
			if pr.URL == "" || pr.HeadSHA == "" || pr.Draft || pr.Merged || pr.Closed {
				continue
			}
			retryAt, _, found, err := ds.GetReviewerQuotaDeferral(ctx, id, pr.URL, pr.HeadSHA)
			if err != nil || !found || !now.Before(retryAt) {
				if found && !now.Before(retryAt) {
					_ = ds.DeleteReviewerQuotaDeferral(ctx, id, pr.URL, pr.HeadSHA)
				}
				allDeferred = false
				continue
			}
			if earliest.IsZero() || retryAt.Before(earliest) {
				earliest = retryAt
			}
		}
		if allDeferred && !earliest.IsZero() {
			return earliest, true
		}
		return time.Time{}, false
	}
	c.deferMu.Lock()
	defer c.deferMu.Unlock()
	until, ok := c.deferredUntil[id]
	if !ok {
		return time.Time{}, false
	}
	if !now.Before(until) {
		delete(c.deferredUntil, id)
		return time.Time{}, false
	}
	return until, true
}

func (c *Coordinator) persistDeferrals(ctx context.Context, id domain.SessionID, prs []domain.PullRequest, retryAt time.Time, reason string, now time.Time) {
	if ds, ok := c.store.(DeferralStore); ok {
		for _, pr := range prs {
			if pr.URL == "" || pr.HeadSHA == "" || pr.Draft || pr.Merged || pr.Closed {
				continue
			}
			if err := ds.UpsertReviewerQuotaDeferral(ctx, id, pr.URL, pr.HeadSHA, retryAt, reason, now); err != nil {
				c.logger.Warn("auto-review: persist reviewer quota deferral failed", "session_id", id, "pr_url", pr.URL, "err", err)
			}
		}
		return
	}
	c.deferMu.Lock()
	defer c.deferMu.Unlock()
	c.deferredUntil[id] = retryAt
}

func (c *Coordinator) clearDeferrals(ctx context.Context, id domain.SessionID, prs []domain.PullRequest) {
	c.deferMu.Lock()
	delete(c.lastDeferralSig, id)
	delete(c.lastEvidenceSig, id)
	c.deferMu.Unlock()
	if ds, ok := c.store.(DeferralStore); ok {
		for _, pr := range prs {
			if pr.URL != "" && pr.HeadSHA != "" {
				_ = ds.DeleteReviewerQuotaDeferral(ctx, id, pr.URL, pr.HeadSHA)
			}
		}
		return
	}
	c.deferMu.Lock()
	defer c.deferMu.Unlock()
	delete(c.deferredUntil, id)
}

type routeDecision struct {
	route                       workerquota.Target
	retryAt                     time.Time
	retryAtSource               string
	reason                      string
	attemptCount                int
	detail                      string
	freshPositive               bool
	totalRoutes                 int
	exhaustedRoutes             int
	unreadyRoutes               int
	retryCappedRoutes           int
	unknownDuringDeferralRoutes int
}

type routeWindowSummary struct {
	matchedWindows int
	evidence       string
	observedAt     time.Time
	validUntil     time.Time
	resetAt        time.Time
}

func summarizeRouteWindows(windows []workerquota.Window, now time.Time) routeWindowSummary {
	summary := routeWindowSummary{
		matchedWindows: len(windows),
		evidence:       "unknown",
	}
	exhausted := false
	freshPositive := false
	for _, w := range windows {
		if !w.ObservedAt.IsZero() && (summary.observedAt.IsZero() || w.ObservedAt.After(summary.observedAt)) {
			summary.observedAt = w.ObservedAt
		}
		active := !w.ObservedAt.IsZero() && !w.ObservedAt.After(now) && now.Before(w.ValidUntil)
		if active {
			if summary.validUntil.IsZero() || w.ValidUntil.Before(summary.validUntil) {
				summary.validUntil = w.ValidUntil
			}
			if !w.ResetAt.IsZero() && now.Before(w.ResetAt) {
				if summary.resetAt.IsZero() || w.ResetAt.Before(summary.resetAt) {
					summary.resetAt = w.ResetAt
				}
			}
			if w.Exhausted && (w.ResetAt.IsZero() || now.Before(w.ResetAt)) {
				exhausted = true
			} else if !w.Exhausted {
				freshPositive = true
			}
		} else if !w.ValidUntil.IsZero() && summary.validUntil.IsZero() {
			summary.validUntil = w.ValidUntil
		}
	}
	switch {
	case exhausted:
		summary.evidence = "exhausted"
	case freshPositive:
		summary.evidence = "available"
	}
	return summary
}

func computeRetryDeadline(targets []workerquota.Target, windows map[workerquota.Target][]workerquota.Window, now time.Time, sweepInterval time.Duration) (time.Time, string) {
	var earliest time.Time
	source := "sweep_interval"
	for _, target := range targets {
		for _, w := range windows[target] {
			if !w.Exhausted || w.ObservedAt.IsZero() || w.ObservedAt.After(now) ||
				!now.Before(w.ValidUntil) || (!w.ResetAt.IsZero() && !now.Before(w.ResetAt)) {
				continue
			}
			candidate := w.ResetAt
			candidateSource := "quota_reset"
			if candidate.IsZero() || w.ValidUntil.Before(candidate) {
				candidate = w.ValidUntil
				candidateSource = "snapshot_expiry"
			}
			if candidate.After(now) && (earliest.IsZero() || candidate.Before(earliest)) {
				earliest = candidate
				source = candidateSource
			}
		}
	}
	if earliest.IsZero() {
		return now.Add(sweepInterval), "sweep_interval"
	}
	return earliest, source
}

func (c *Coordinator) logDeferralDecision(id domain.SessionID, d routeDecision, hasActiveDeferral bool) {
	allExhausted := d.totalRoutes > 0 && d.exhaustedRoutes == d.totalRoutes
	msg := "auto-review: no eligible reviewer quota route available; deferring"
	if allExhausted {
		msg = "auto-review: all reviewer quota routes exhausted; deferring"
	}
	sig := fmt.Sprintf("%s|%s|%t|%d|%d|%d|%d|%d",
		d.retryAt.UTC().Format(time.RFC3339), d.retryAtSource, allExhausted,
		d.totalRoutes, d.exhaustedRoutes, d.unreadyRoutes, d.retryCappedRoutes, d.unknownDuringDeferralRoutes)
	c.deferMu.Lock()
	changed := c.lastDeferralSig[id] != sig
	c.lastDeferralSig[id] = sig
	c.deferMu.Unlock()

	args := []any{
		"role", workerquota.RoleReviewer,
		"session_id", id,
		"retry_at", d.retryAt,
		"retry_at_source", d.retryAtSource,
		"active_deferral", hasActiveDeferral,
		"all_routes_exhausted", allExhausted,
		"total_routes", d.totalRoutes,
		"exhausted_routes", d.exhaustedRoutes,
		"unready_routes", d.unreadyRoutes,
		"retry_capped_routes", d.retryCappedRoutes,
		"unknown_during_deferral_routes", d.unknownDuringDeferralRoutes,
	}
	if changed {
		c.logger.Info(msg, args...)
	} else {
		c.logger.Debug(msg, args...)
	}
}

func (c *Coordinator) selectReviewerRoute(ctx context.Context, sessionID domain.SessionID, project domain.ProjectRecord, projectHarness domain.ReviewerHarness, prs []domain.PullRequest, runs []domain.ReviewRun, evidenceStates []domain.ReviewEvidenceCaptureState, now time.Time, requireFreshPositive bool) routeDecision {
	var primaryModel, primaryEffort string
	if len(project.Config.Reviewers) > 0 && project.Config.Reviewers[0].Harness == projectHarness {
		primaryModel = project.Config.Reviewers[0].AgentConfig.Model
		primaryEffort = project.Config.Reviewers[0].AgentConfig.Effort
	} else if h, cfg := project.Config.DefaultWorkerReviewer(); h == projectHarness {
		primaryModel = cfg.Model
		primaryEffort = cfg.Effort
	}
	primary := workerquota.Target{
		Harness: domain.AgentHarness(projectHarness),
		Model:   primaryModel,
		Effort:  primaryEffort,
	}
	targets := c.quota.Targets(primary)
	if len(targets) == 0 {
		return routeDecision{}
	}
	defaults := c.quota.DefaultModels(ctx, project, targets)
	var failures []workerquota.Failure
	if c.quotaFailures != nil {
		var err error
		failures, err = c.quotaFailures(ctx, now)
		if err != nil {
			c.logger.Warn("auto-review: quota failure records unavailable", "error", err)
		}
	}
	windows, err := c.quota.Windows(ctx, targets, failures, now, defaults)
	if err != nil {
		c.logger.Debug("auto-review: quota source unavailable", "error", err)
	}
	decision := routeDecision{totalRoutes: len(targets)}
	logRoute := func(route workerquota.Target, summary routeWindowSummary, freshPositive bool, outcome string) {
		c.logger.Debug("auto-review: reviewer quota route evaluated",
			"role", workerquota.RoleReviewer,
			"session_id", sessionID,
			"harness", route.Harness,
			"model", route.Model,
			"effort", route.Effort,
			"mode", route.Mode,
			"account", route.Account,
			"matched_windows", summary.matchedWindows,
			"evidence", summary.evidence,
			"fresh_positive", freshPositive,
			"observed_at", summary.observedAt,
			"valid_until", summary.validUntil,
			"reset_at", summary.resetAt,
			"active_deferral", requireFreshPositive,
			"decision", outcome)
	}
	blocked := false
	var bestBackoff domain.AutoReviewHeadDecision
	var bestPermanent domain.AutoReviewHeadDecision
	for _, route := range targets {
		routeWindows := windows[route]
		summary := summarizeRouteWindows(routeWindows, now)
		freshPositive := hasFreshPositiveWindow(routeWindows, now)
		if _, ok := workerquota.Select([]workerquota.Target{route}, windows, now); !ok {
			blocked = true
			decision.exhaustedRoutes++
			logRoute(route, summary, freshPositive, "quota_exhausted")
			continue
		}
		if c.routeReady != nil && !c.routeReady(ctx, route) {
			decision.unreadyRoutes++
			logRoute(route, summary, freshPositive, "route_not_ready")
			continue
		}
		// If this route's harness is permanently blocked or currently in retry
		// backoff on every pending PR, yield to the next eligible fallback route
		// instead of stranding the pending HEAD.
		if routeBlocked, headDec := allPendingPRsBlockedForRoute(prs, runs, evidenceStates, domain.ReviewerHarness(route.Harness), now); routeBlocked {
			decision.retryCappedRoutes++
			if headDec.Reason == "auto_review_retry_backoff" {
				if bestBackoff.Reason == "" || (!headDec.RetryAt.IsZero() && (bestBackoff.RetryAt.IsZero() || headDec.RetryAt.Before(bestBackoff.RetryAt))) {
					bestBackoff = headDec
				}
			} else if headDec.Reason == "permanent_review_failure" && bestPermanent.Reason == "" {
				bestPermanent = headDec
			}
			logRoute(route, summary, freshPositive, "route_retry_deferred")
			continue
		}
		// During an active durable deferral, do not stop on an earlier route
		// whose quota is merely unknown; keep scanning for a later route with
		// fresh positive capacity.
		if requireFreshPositive && !freshPositive {
			decision.unknownDuringDeferralRoutes++
			logRoute(route, summary, freshPositive, "deferral_requires_fresh_positive")
			continue
		}
		logRoute(route, summary, freshPositive, "selected")
		if route != primary || route.Mode != "" || route.Account != "" {
			c.logger.Info("auto-review: reviewer quota selected configured route",
				"role", workerquota.RoleReviewer, "session_id", sessionID, "project", project.ID,
				"harness", route.Harness, "model", route.Model, "effort", route.Effort,
				"mode", route.Mode, "account", route.Account,
				"evidence", summary.evidence, "fresh_positive", freshPositive)
		}
		decision.route = route
		decision.freshPositive = freshPositive
		return decision
	}
	if blocked {
		decision.retryAt, decision.retryAtSource = computeRetryDeadline(targets, windows, now, c.sweepInterval)
		decision.reason = "reviewer_quota_deferred"
		return decision
	}
	if decision.unreadyRoutes == 0 && decision.unknownDuringDeferralRoutes == 0 && decision.retryCappedRoutes > 0 {
		if bestBackoff.Reason == "auto_review_retry_backoff" {
			decision.reason = bestBackoff.Reason
			decision.retryAt = bestBackoff.RetryAt
			decision.attemptCount = bestBackoff.AttemptCount
			decision.detail = bestBackoff.Detail
			return decision
		}
		if bestPermanent.Reason == "permanent_review_failure" {
			decision.reason = bestPermanent.Reason
			decision.attemptCount = bestPermanent.AttemptCount
			decision.detail = bestPermanent.Detail
			return decision
		}
	}
	decision.reason = "reviewer_quota_no_ready_route"
	return decision
}

func allPendingPRsBlockedForRoute(prs []domain.PullRequest, runs []domain.ReviewRun, evidenceStates []domain.ReviewEvidenceCaptureState, harness domain.ReviewerHarness, now time.Time) (bool, domain.AutoReviewHeadDecision) {
	pending := 0
	blocked := 0
	var earliestBackoff domain.AutoReviewHeadDecision
	var firstPermanent domain.AutoReviewHeadDecision
	for _, pr := range prs {
		if pr.URL == "" || pr.HeadSHA == "" || pr.Draft || pr.Merged || pr.Closed {
			continue
		}
		if crossHarnessHeadReason(runs, pr.URL, pr.HeadSHA) != "" {
			continue
		}
		if evBlocked, _ := evidenceCaptureDecisionForPR(evidenceStates, pr, now); evBlocked {
			continue
		}
		pending++
		harnessRuns := make([]domain.ReviewRun, 0, len(runs))
		for _, r := range runs {
			if r.Harness == harness || r.Harness == "" {
				harnessRuns = append(harnessRuns, r)
			}
		}
		dec := existingHeadDecision(harnessRuns, pr.URL, pr.HeadSHA, now, true)
		switch dec.Reason {
		case "auto_review_retry_backoff":
			blocked++
			if earliestBackoff.Reason == "" || (!dec.RetryAt.IsZero() && (earliestBackoff.RetryAt.IsZero() || dec.RetryAt.Before(earliestBackoff.RetryAt))) {
				earliestBackoff = dec
			}
		case "permanent_review_failure":
			blocked++
			if firstPermanent.Reason == "" {
				firstPermanent = dec
			}
		}
	}
	if pending == 0 || blocked != pending {
		return false, domain.AutoReviewHeadDecision{}
	}
	if earliestBackoff.Reason != "" {
		return true, earliestBackoff
	}
	return true, firstPermanent
}

func hasFreshPositiveWindow(windows []workerquota.Window, now time.Time) bool {
	for _, w := range windows {
		if !w.Exhausted && !w.ObservedAt.IsZero() && !w.ObservedAt.After(now) && now.Before(w.ValidUntil) {
			return true
		}
	}
	return false
}

func crossHarnessHeadReason(runs []domain.ReviewRun, prURL, targetSHA string) string {
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA != targetSHA {
			continue
		}
		if run.Status == domain.ReviewRunRunning {
			return "review_running"
		}
		if run.Verdict == domain.VerdictApproved {
			return "already_approved"
		}
		if run.Verdict == domain.VerdictChangesRequested {
			return "changes_requested_same_sha"
		}
	}
	return ""
}

func triggerResultReason(prs []domain.PullRequest, result reviewcore.TriggerResult, harness domain.ReviewerHarness, now time.Time, quotaManaged bool) string {
	for _, state := range result.Reviews {
		if state.Status == reviewcore.ReviewStateRunning {
			return "review_running"
		}
	}
	runs := make([]domain.ReviewRun, 0, len(result.Runs))
	for _, run := range result.Runs {
		if run.Harness == harness || run.Harness == "" {
			runs = append(runs, run)
		}
	}
	for _, pr := range prs {
		if dec := existingHeadDecision(runs, pr.URL, pr.HeadSHA, now, quotaManaged); dec.Blocked {
			return dec.Reason
		}
	}
	return "planner_up_to_date"
}

func findPullRequestByURL(prs []domain.PullRequest, prURL string) (domain.PullRequest, bool) {
	for _, pr := range prs {
		if pr.URL == prURL {
			return pr, true
		}
	}
	return domain.PullRequest{}, false
}

func evidenceCaptureDecisionForPR(states []domain.ReviewEvidenceCaptureState, pr domain.PullRequest, now time.Time) (bool, domain.AutoReviewHeadDecision) {
	for _, state := range states {
		if state.PRURL != pr.URL || pr.HeadSHA == "" || state.TargetSHA != pr.HeadSHA || state.BaseSHA != pr.BaseSHA {
			continue
		}
		blocked, reason, retryAt := domain.IsAutoReviewEvidenceCaptureBlocked(state, pr, now)
		if !blocked {
			return false, domain.AutoReviewHeadDecision{}
		}
		return true, domain.AutoReviewHeadDecision{
			Blocked:      true,
			Permanent:    reason == "evidence_capture_blocked",
			Reason:       reason,
			RetryAt:      retryAt,
			AttemptCount: state.AttemptCount,
			Detail:       state.Reason,
		}
	}
	return false, domain.AutoReviewHeadDecision{}
}

func allNeedsReviewBlockedByEvidence(prs []domain.PullRequest, runs []domain.ReviewRun, evidenceStates []domain.ReviewEvidenceCaptureState, now time.Time) (bool, Result) {
	if len(evidenceStates) == 0 {
		return false, Result{}
	}
	pendingCount := 0
	blockedCount := 0
	var earliestBackoff domain.AutoReviewHeadDecision
	var firstDeterministic domain.AutoReviewHeadDecision
	for _, pr := range prs {
		if pr.URL == "" || pr.HeadSHA == "" || pr.Draft || pr.Merged || pr.Closed {
			continue
		}
		if crossHarnessHeadReason(runs, pr.URL, pr.HeadSHA) != "" {
			return false, Result{}
		}
		pendingCount++
		blocked, dec := evidenceCaptureDecisionForPR(evidenceStates, pr, now)
		if !blocked {
			return false, Result{}
		}
		blockedCount++
		if dec.Reason == "evidence_capture_retry_backoff" {
			if earliestBackoff.Reason == "" || (!dec.RetryAt.IsZero() && (earliestBackoff.RetryAt.IsZero() || dec.RetryAt.Before(earliestBackoff.RetryAt))) {
				earliestBackoff = dec
			}
		} else if firstDeterministic.Reason == "" {
			firstDeterministic = dec
		}
	}
	if pendingCount == 0 || blockedCount != pendingCount {
		return false, Result{}
	}
	if earliestBackoff.Reason != "" {
		return true, Result{
			Reason:       earliestBackoff.Reason,
			RetryAt:      earliestBackoff.RetryAt,
			AttemptCount: earliestBackoff.AttemptCount,
			Detail:       earliestBackoff.Detail,
		}
	}
	return true, Result{
		Reason:       firstDeterministic.Reason,
		AttemptCount: firstDeterministic.AttemptCount,
		Detail:       firstDeterministic.Detail,
	}
}

func (c *Coordinator) logEvidenceBlockDecision(id domain.SessionID, res Result) {
	sig := fmt.Sprintf("%s|%s|%d|%s", res.Reason, res.RetryAt.UTC().Format(time.RFC3339), res.AttemptCount, res.Detail)
	c.deferMu.Lock()
	changed := c.lastEvidenceSig[id] != sig
	c.lastEvidenceSig[id] = sig
	c.deferMu.Unlock()
	args := []any{
		"session_id", id,
		"reason", res.Reason,
		"retry_at", res.RetryAt,
		"attempt_count", res.AttemptCount,
		"detail", res.Detail,
	}
	if changed {
		c.logger.Info("auto-review: evidence capture blocked or deferred", args...)
	} else {
		c.logger.Debug("auto-review: evidence capture blocked or deferred", args...)
	}
}

func existingHeadDecision(runs []domain.ReviewRun, prURL, targetSHA string, now time.Time, quotaManaged ...bool) domain.AutoReviewHeadDecision {
	ignoreQuotaFailures := len(quotaManaged) > 0 && quotaManaged[0]
	return domain.EvaluateAutoReviewHead(runs, prURL, targetSHA, "", now, ignoreQuotaFailures)
}

func effectiveReviewerHarnessWithDefaults(session domain.SessionRecord, config domain.ProjectConfig, defaults domain.ProjectDefaults) domain.ReviewerHarness {
	if session.ReviewerHarness != "" {
		return session.ReviewerHarness
	}
	if len(config.Reviewers) == 0 && len(defaults.Reviewers) > 0 {
		return defaults.Reviewers[0].Harness
	}
	return config.ResolveReviewerHarness(session.Harness)
}

func ineligibleReason(prs []domain.PullRequest, url string) string {
	for _, pr := range prs {
		if pr.URL != url {
			continue
		}
		switch {
		case pr.Draft:
			return "draft_pr"
		case pr.Merged:
			return "merged_pr"
		case pr.Closed:
			return "closed_pr"
		case pr.HeadSHA == "":
			return "missing_head_sha"
		default:
			return "planner_ineligible"
		}
	}
	return "planner_ineligible"
}

func sessionGate(session domain.SessionRecord, now time.Time, threshold time.Duration) string {
	if !session.AutoReviewEnabled {
		return "disabled"
	}
	if session.Kind != domain.KindWorker {
		return "not_worker"
	}
	if session.IsTerminated {
		return "terminated"
	}
	if session.Activity.State != domain.ActivityIdle {
		return "not_idle"
	}
	if session.Activity.LastActivityAt.IsZero() || now.Sub(session.Activity.LastActivityAt) < threshold {
		return "idle_threshold_not_met"
	}
	return ""
}

// Sweep evaluates every known session, isolating per-session failures.
func (c *Coordinator) Sweep(ctx context.Context) error {
	sessions, err := c.store.ListAllSessions(ctx)
	if err != nil {
		return err
	}
	for _, session := range sessions {
		if reason := sessionGate(session, c.clock(), c.idleThreshold); reason != "" {
			continue
		}
		if _, err := c.EvaluateSession(ctx, session.ID); err != nil {
			c.logger.Error("auto-review: evaluate session failed", "session_id", session.ID, "err", err)
		}
	}
	return nil
}

// Start evaluates persisted session and PR facts on the configured cadence
// until ctx is cancelled.
func (c *Coordinator) Start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(c.sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := c.Sweep(ctx); err != nil {
					c.logger.Error("auto-review: sweep failed", "err", err)
				}
			}
		}
	}()
	return done
}

type reviewerAdmission uint8

const (
	reviewerAdmissionNeedsSlot reviewerAdmission = iota
	reviewerAdmissionSelectedResident
	reviewerAdmissionReplaceIdle
)

// reviewerAdmissionFor distinguishes a selected resident reviewer, an idle
// other-harness reviewer the engine will replace, and a new resident reviewer.
// Unknown residency is treated as needing a slot, so the cap errs strict.
func (c *Coordinator) reviewerAdmissionFor(ctx context.Context, id domain.SessionID, harness domain.ReviewerHarness, runs []domain.ReviewRun) reviewerAdmission {
	lister, ok := c.store.(interface {
		ListReviewsBySession(context.Context, domain.SessionID) ([]domain.Review, error)
	})
	if !ok {
		return reviewerAdmissionNeedsSlot
	}
	reviews, err := lister.ListReviewsBySession(ctx, id)
	if err != nil {
		return reviewerAdmissionNeedsSlot
	}
	replaceIdle := false
	for _, r := range reviews {
		if r.IsArchived || !reviewerHoldsResources(r) {
			continue
		}
		if r.Harness == harness {
			return reviewerAdmissionSelectedResident
		}
		if !reviewHasRunningRun(runs, r) {
			replaceIdle = true
		}
	}
	if replaceIdle {
		return reviewerAdmissionReplaceIdle
	}
	return reviewerAdmissionNeedsSlot
}

func reviewerHoldsResources(r domain.Review) bool {
	return (r.ReviewerHandleID != "" && r.ReviewerActivityState != domain.ActivityExited) ||
		(r.InterfaceMode == domain.ReviewerInterfaceChat && r.ControllerGeneration != "")
}

// reviewHasRunningRun mirrors the engine's idle test for replacement.
func reviewHasRunningRun(runs []domain.ReviewRun, r domain.Review) bool {
	for _, run := range runs {
		if run.Status == domain.ReviewRunRunning && (run.ReviewID == r.ID || run.Harness == r.Harness) {
			return true
		}
	}
	return false
}
