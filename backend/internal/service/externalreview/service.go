// Package externalreview implements owner-authorized external pull request
// review intake independent of native AO Worker sessions and runtimes.
//
// External PRs are strictly opt-in (never globally discovered), validated
// against live provider facts (never trusting PR body labels as authority),
// routed through AO's existing quota-aware reviewer selection, executed via
// reviewcore.Launcher in an isolated review checkout, and published through
// githubreview.Submitter with independent verdict/publication/handoff state.
package externalreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

var (
	// ErrInvalid reports invalid caller input or policy violations.
	ErrInvalid = errors.New("external review: invalid input")
	// ErrNotFound reports a missing admission, run, project, or provider PR.
	ErrNotFound = errors.New("external review: not found")
	// ErrConflict reports an admission conflict, duplicate running pass, or state race.
	ErrConflict = errors.New("external review: conflict")
	// ErrUnauthorizedProject reports a project that is missing, scratch, or does not own the admitted repository.
	ErrUnauthorizedProject = fmt.Errorf("%w: unauthorized project or repository", ErrInvalid)
	// ErrUnauthorizedActor reports a live PR author that does not match the explicitly admitted external actor or collides with the reviewer identity.
	ErrUnauthorizedActor = fmt.Errorf("%w: unauthorized external actor", ErrInvalid)
	// ErrPRNotOpen reports a closed or merged PR.
	ErrPRNotOpen = fmt.Errorf("%w: pull request is closed or merged", ErrConflict)
	// ErrPRDraft reports a draft PR that may be admitted/observed but cannot trigger review until ready.
	ErrPRDraft = fmt.Errorf("%w: pull request is a draft and not ready for review", ErrConflict)
	// ErrStaleHead reports that the live PR head SHA no longer matches the admitted/reviewed head SHA.
	ErrStaleHead = fmt.Errorf("%w: pull request head SHA changed", ErrConflict)
	// ErrStaleBase reports that the live PR base SHA no longer matches the admitted base SHA.
	ErrStaleBase = fmt.Errorf("%w: pull request base SHA changed", ErrConflict)
	// ErrIssueMismatch reports an invalid, cross-repo, or missing linked issue.
	ErrIssueMismatch = fmt.Errorf("%w: linked issue is invalid or does not match repository", ErrInvalid)
	// ErrReviewAlreadyRunning reports an in-flight review run on the same head.
	ErrReviewAlreadyRunning = fmt.Errorf("%w: review already running for this PR head", ErrConflict)
	// ErrRereviewLimitExceeded reports that the bounded manual re-review cap was reached for this head.
	ErrRereviewLimitExceeded = fmt.Errorf("%w: manual re-review limit reached for this PR head", ErrConflict)
	// ErrQuotaUnavailable reports that all configured reviewer routes are currently exhausted or unavailable.
	ErrQuotaUnavailable = fmt.Errorf("%w: reviewer quota unavailable", ErrConflict)
)

// Store is the durable persistence contract required by Service.
type Store interface {
	GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error)
	InsertExternalPRAdmission(ctx context.Context, a domain.ExternalPRAdmission) error
	GetExternalPRAdmission(ctx context.Context, id string) (domain.ExternalPRAdmission, bool, error)
	GetExternalPRAdmissionByPRAndHead(ctx context.Context, prURL, expectedHeadSHA string) (domain.ExternalPRAdmission, bool, error)
	ListExternalPRAdmissions(ctx context.Context, projectID domain.ProjectID) ([]domain.ExternalPRAdmission, error)
	UpdateExternalPRAdmissionObservation(ctx context.Context, a domain.ExternalPRAdmission) error
	UpdateExternalPRAdmissionCheckoutPath(ctx context.Context, id, checkoutPath string, updatedAt time.Time) error

	InsertExternalPRReviewRun(ctx context.Context, r domain.ExternalPRReviewRun) error
	GetExternalPRReviewRun(ctx context.Context, id string) (domain.ExternalPRReviewRun, bool, error)
	GetExternalPRReviewRunByPRHeadIntent(ctx context.Context, prURL, targetHeadSHA, reviewIntent string) (domain.ExternalPRReviewRun, bool, error)
	ListExternalPRReviewRunsByAdmission(ctx context.Context, admissionID string) ([]domain.ExternalPRReviewRun, error)
	ListExternalPRReviewRunsByPRAndHead(ctx context.Context, prURL, targetHeadSHA string) ([]domain.ExternalPRReviewRun, error)
	ListRunningExternalPRReviewRuns(ctx context.Context) ([]domain.ExternalPRReviewRun, error)
	UpdateExternalPRReviewRunHandle(ctx context.Context, id, handleID string, updatedAt time.Time) (bool, error)
	FailExternalPRReviewRun(ctx context.Context, id, body, ghState, ghError, handoffStatus string, now time.Time) (bool, error)
	FailRunningExternalPRReviewRun(ctx context.Context, id, body string, now time.Time) (bool, error)
	UpdateExternalPRReviewRunDeferred(ctx context.Context, id string, harness domain.ReviewerHarness, model, effort, reason string, retryAt *time.Time, now time.Time) (bool, error)
	PromoteDeferredExternalPRReviewRun(ctx context.Context, id string, harness domain.ReviewerHarness, model, effort string, mode domain.ReviewerInterfaceMode, now time.Time) (bool, error)
	CommitExternalPRReviewVerdict(ctx context.Context, r domain.ExternalPRReviewRun) (bool, error)
	UpdateExternalPRReviewPublication(ctx context.Context, r domain.ExternalPRReviewRun) (bool, error)
	UpdateExternalPRReviewHandoff(ctx context.Context, id, handoffStatus string, updatedAt time.Time) (bool, error)
	ListPendingExternalPRReviewPublications(ctx context.Context) ([]domain.ExternalPRReviewRun, error)
}

// LivePRFetcher reads authoritative live pull request facts from GitHub.
type LivePRFetcher interface {
	FetchLivePR(ctx context.Context, prURL string) (githubreview.LivePR, error)
}

// NativeReviewer validates exact-head/actor/base identity and publishes
// structured GitHub reviews under the separate reviewer App identity.
type NativeReviewer interface {
	Validate(ctx context.Context, in githubreview.Request) (githubreview.Target, error)
	Submit(ctx context.Context, in githubreview.Request) (githubreview.Result, error)
}

// IssueVerifier optionally verifies that a linked issue exists in the admitted
// repository (never trusting PR body text as authority).
type IssueVerifier interface {
	VerifyLinkedIssue(ctx context.Context, repo string, issueNumber int) error
}

// Config wires dependencies for external PR review intake.
type Config struct {
	Store           Store
	LivePR          LivePRFetcher
	NativeReviewer  NativeReviewer
	IssueVerifier   IssueVerifier
	Launcher        reviewcore.Launcher
	Checkout        CheckoutPreparer
	Quota           *workerquota.Policy
	QuotaFailures   func(context.Context, time.Time) ([]workerquota.Failure, error)
	RouteReady      func(context.Context, workerquota.Target) bool
	ProjectDefaults domain.ProjectDefaults
	Logger          *slog.Logger
	Clock           func() time.Time
	NewID           func() string
}

// Service coordinates owner-authorized external PR review admissions,
// quota-aware reviewer execution, exact-head verdict recording, and durable
// provider publication/replay without fabricating a Worker session.
type Service struct {
	store           Store
	livePR          LivePRFetcher
	nativeReviewer  NativeReviewer
	issueVerifier   IssueVerifier
	launcher        reviewcore.Launcher
	checkout        CheckoutPreparer
	quota           *workerquota.Policy
	quotaFailures   func(context.Context, time.Time) ([]workerquota.Failure, error)
	routeReady      func(context.Context, workerquota.Target) bool
	projectDefaults domain.ProjectDefaults
	logger          *slog.Logger
	clock           func() time.Time
	newID           func() string

	locksMu   sync.Mutex
	locks     map[string]*sync.Mutex
	launching sync.Map
}

// New creates an external PR review service.
func New(cfg Config) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	newID := cfg.NewID
	if newID == nil {
		newID = uuid.NewString
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:           cfg.Store,
		livePR:          cfg.LivePR,
		nativeReviewer:  cfg.NativeReviewer,
		issueVerifier:   cfg.IssueVerifier,
		launcher:        cfg.Launcher,
		checkout:        cfg.Checkout,
		quota:           cfg.Quota,
		quotaFailures:   cfg.QuotaFailures,
		routeReady:      cfg.RouteReady,
		projectDefaults: cfg.ProjectDefaults,
		logger:          logger,
		clock:           clock,
		newID:           newID,
		locks:           make(map[string]*sync.Mutex),
	}
}

func (s *Service) lockKey(key string) func() {
	s.locksMu.Lock()
	mu, ok := s.locks[key]
	if !ok {
		mu = &sync.Mutex{}
		s.locks[key] = mu
	}
	s.locksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// AdmitRequest is the owner-authorized admission input for an external PR.
type AdmitRequest struct {
	ProjectID       domain.ProjectID
	Repo            string
	PRNumber        int
	ExpectedBaseSHA string
	ExpectedHeadSHA string
	LinkedIssue     string
	AllowedActor    string
	AdmittedBy      string
	DryRun          bool
	Trigger         bool
	Harness         domain.ReviewerHarness
	Model           string
	Effort          string
}

// PlannedRoute describes the resolved reviewer route and quota readiness.
type PlannedRoute struct {
	Harness         domain.ReviewerHarness `json:"harness,omitempty"`
	Model           string                 `json:"model,omitempty"`
	Effort          string                 `json:"effort,omitempty"`
	InterfaceMode   string                 `json:"interfaceMode,omitempty"`
	QuotaAvailable  bool                   `json:"quotaAvailable"`
	DeferralReason  string                 `json:"deferralReason,omitempty"`
	DeferralRetryAt *time.Time             `json:"deferralRetryAt,omitempty"`
}

// AdmitResult is returned by Admit (including read-only DryRun).
type AdmitResult struct {
	DryRun    bool                      `json:"dryRun"`
	Created   bool                      `json:"created"`
	Admission domain.ExternalPRAdmission `json:"admission"`
	Status    AdmissionStatus           `json:"status"`
	Route     PlannedRoute              `json:"route"`
	Run       *domain.ExternalPRReviewRun `json:"run,omitempty"`
}

// AdmissionStatus exposes immutable provenance, live observed state, derived
// staleness/readiness, and all recorded review runs/findings for an admission.
type AdmissionStatus struct {
	Admission      domain.ExternalPRAdmission   `json:"admission"`
	HeadStale      bool                         `json:"headStale"`
	BaseStale      bool                         `json:"baseStale"`
	ApprovalStale  bool                         `json:"approvalStale"`
	ReadyForReview bool                         `json:"readyForReview"`
	EffectiveState string                       `json:"effectiveState"`
	LatestRun      *domain.ExternalPRReviewRun  `json:"latestRun,omitempty"`
	Runs           []domain.ExternalPRReviewRun `json:"runs"`
}

// TriggerRequest starts a review pass (or explicit bounded manual re-review) on
// an already-admitted external PR.
type TriggerRequest struct {
	AdmissionID  string
	Rereview     bool
	Reason       string
	ReviewIntent string
	RequestedBy  string
	Harness      domain.ReviewerHarness
	Model        string
	Effort       string
}

// TriggerResult reports the outcome of a review trigger attempt.
type TriggerResult struct {
	Created   bool                       `json:"created"`
	Deduped   bool                       `json:"deduped"`
	Deferred  bool                       `json:"deferred"`
	Admission domain.ExternalPRAdmission `json:"admission"`
	Run       domain.ExternalPRReviewRun `json:"run"`
	Route     PlannedRoute               `json:"route"`
}

// SubmitRequest records a reviewer's structured verdict and inline findings for
// an external PR review run and attempts verified GitHub review publication.
type SubmitRequest struct {
	AdmissionID string
	RunID       string
	Verdict     domain.ReviewVerdict
	Event       string
	Body        string
	Findings    []domain.ExternalPRReviewFinding
}

var (
	linkedIssuePlainRe = regexp.MustCompile(`^#?([1-9][0-9]*)$`)
	linkedIssueRepoRe  = regexp.MustCompile(`^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)$`)
)

// Admit validates an owner-authorized external PR against registered project
// ownership and live GitHub provider facts, persists immutable provenance
// (unless DryRun is set), and optionally triggers review when ready.
func (s *Service) Admit(ctx context.Context, req AdmitRequest) (AdmitResult, error) {
	if s.store == nil || s.livePR == nil {
		return AdmitResult{}, fmt.Errorf("%w: external PR review service is not configured", ErrInvalid)
	}
	projectID := domain.ProjectID(strings.TrimSpace(string(req.ProjectID)))
	if projectID == "" {
		return AdmitResult{}, fmt.Errorf("%w: project id is required", ErrUnauthorizedProject)
	}
	project, ok, err := s.store.GetProject(ctx, string(projectID))
	if err != nil {
		return AdmitResult{}, fmt.Errorf("load project %s: %w", projectID, err)
	}
	if !ok {
		return AdmitResult{}, fmt.Errorf("%w: project %q is not registered", ErrUnauthorizedProject, projectID)
	}
	if project.Kind.WithDefault() == domain.ProjectKindScratch {
		return AdmitResult{}, fmt.Errorf("%w: scratch project %q cannot admit external PRs", ErrUnauthorizedProject, projectID)
	}
	repoFull, err := normalizeOwnerRepo(req.Repo)
	if err != nil {
		return AdmitResult{}, fmt.Errorf("%w: %v", ErrUnauthorizedProject, err)
	}
	host, err := authorizeProjectRepository(project, repoFull)
	if err != nil {
		return AdmitResult{}, err
	}
	if req.PRNumber <= 0 {
		return AdmitResult{}, fmt.Errorf("%w: positive PR number is required", ErrInvalid)
	}
	expectedBase := strings.ToLower(strings.TrimSpace(req.ExpectedBaseSHA))
	expectedHead := strings.ToLower(strings.TrimSpace(req.ExpectedHeadSHA))
	if !validSHA(expectedBase) {
		return AdmitResult{}, fmt.Errorf("%w: full expected base SHA is required", ErrInvalid)
	}
	if !validSHA(expectedHead) {
		return AdmitResult{}, fmt.Errorf("%w: full expected head SHA is required", ErrInvalid)
	}
	canonicalIssue, issueNumber, err := validateLinkedIssue(req.LinkedIssue, repoFull)
	if err != nil {
		return AdmitResult{}, err
	}
	allowedActor := normalizeActor(req.AllowedActor)
	if allowedActor == "" {
		return AdmitResult{}, fmt.Errorf("%w: allowed external actor is required", ErrUnauthorizedActor)
	}
	admittedBy := strings.TrimSpace(req.AdmittedBy)
	if admittedBy == "" {
		admittedBy = "owner"
	}

	prURL := canonicalPRURL(host, repoFull, req.PRNumber)
	unlock := s.lockKey("admit:" + strings.ToLower(prURL) + ":" + expectedHead)
	defer unlock()

	if s.issueVerifier == nil {
		return AdmitResult{}, fmt.Errorf("%w: linked-issue verification is unavailable", ErrIssueMismatch)
	}
	live, err := s.livePR.FetchLivePR(ctx, prURL)
	if err != nil {
		return AdmitResult{}, mapProviderError("fetch live PR", err)
	}
	if err := validateLivePRForAdmission(live, repoFull, req.PRNumber, expectedBase, expectedHead, allowedActor); err != nil {
		return AdmitResult{}, err
	}
	if err := s.issueVerifier.VerifyLinkedIssue(ctx, repoFull, issueNumber); err != nil {
		return AdmitResult{}, fmt.Errorf("%w: %v", ErrIssueMismatch, err)
	}

	now := s.clock().UTC()
	route := s.planReviewerRoute(ctx, project, req.Harness, req.Model, req.Effort, now)

	existing, found, err := s.store.GetExternalPRAdmissionByPRAndHead(ctx, prURL, expectedHead)
	if err != nil {
		return AdmitResult{}, err
	}
	if found {
		if err := verifyImmutableAdmissionMatch(existing, domain.ProjectID(project.ID), repoFull, expectedBase, expectedHead, canonicalIssue, allowedActor); err != nil {
			return AdmitResult{}, err
		}
		updated := applyLiveObservation(existing, live, now)
		if !req.DryRun {
			if err := s.store.UpdateExternalPRAdmissionObservation(ctx, updated); err != nil {
				return AdmitResult{}, err
			}
		}
		runs, err := s.store.ListExternalPRReviewRunsByAdmission(ctx, existing.ID)
		if err != nil {
			return AdmitResult{}, err
		}
		res := AdmitResult{
			DryRun:    req.DryRun,
			Created:   false,
			Admission: updated,
			Status:    deriveAdmissionStatus(updated, runs),
			Route:     route,
		}
		if req.Trigger && !req.DryRun {
			trig, err := s.Trigger(ctx, TriggerRequest{
				AdmissionID: updated.ID,
				RequestedBy: admittedBy,
				Harness:     req.Harness,
				Model:       req.Model,
				Effort:      req.Effort,
			})
			if err != nil {
				return res, err
			}
			res.Run = &trig.Run
			runs, _ = s.store.ListExternalPRReviewRunsByAdmission(ctx, updated.ID)
			res.Status = deriveAdmissionStatus(trig.Admission, runs)
		}
		return res, nil
	}

	admission := domain.ExternalPRAdmission{
		ID:              "extrev-" + s.newID(),
		ProjectID:       domain.ProjectID(project.ID),
		Provider:        "github",
		Host:            host,
		Repo:            repoFull,
		PRNumber:        req.PRNumber,
		PRURL:           prURL,
		ExpectedBaseSHA: expectedBase,
		ExpectedHeadSHA: expectedHead,
		LinkedIssue:     canonicalIssue,
		AllowedActor:    allowedActor,
		AdmittedBy:      admittedBy,
		AdmittedAt:      now,
		UpdatedAt:       now,
	}
	admission = applyLiveObservation(admission, live, now)

	if req.DryRun {
		return AdmitResult{
			DryRun:    true,
			Created:   false,
			Admission: admission,
			Status:    deriveAdmissionStatus(admission, nil),
			Route:     route,
		}, nil
	}

	if err := s.store.InsertExternalPRAdmission(ctx, admission); err != nil {
		return AdmitResult{}, err
	}
	res := AdmitResult{
		DryRun:    false,
		Created:   true,
		Admission: admission,
		Status:    deriveAdmissionStatus(admission, nil),
		Route:     route,
	}
	if req.Trigger {
		trig, err := s.Trigger(ctx, TriggerRequest{
			AdmissionID: admission.ID,
			RequestedBy: admittedBy,
			Harness:     req.Harness,
			Model:       req.Model,
			Effort:      req.Effort,
		})
		if err != nil {
			return res, err
		}
		res.Run = &trig.Run
		runs, _ := s.store.ListExternalPRReviewRunsByAdmission(ctx, admission.ID)
		res.Status = deriveAdmissionStatus(trig.Admission, runs)
	}
	return res, nil
}

// Trigger revalidates live PR facts, checks dedupe/re-review bounds and
// reviewer quota availability, prepares an isolated review checkout, and
// launches the configured reviewer without fabricating a Worker session.
func (s *Service) Trigger(ctx context.Context, req TriggerRequest) (TriggerResult, error) {
	if s.store == nil || s.livePR == nil {
		return TriggerResult{}, fmt.Errorf("%w: external PR review service is not configured", ErrInvalid)
	}
	admissionID := strings.TrimSpace(req.AdmissionID)
	if admissionID == "" {
		return TriggerResult{}, fmt.Errorf("%w: admission id is required", ErrInvalid)
	}
	admission, ok, err := s.store.GetExternalPRAdmission(ctx, admissionID)
	if err != nil {
		return TriggerResult{}, err
	}
	if !ok {
		return TriggerResult{}, fmt.Errorf("%w: external PR admission %q", ErrNotFound, admissionID)
	}
	unlock := s.lockKey("pr-head:" + strings.ToLower(admission.PRURL) + ":" + strings.ToLower(admission.ExpectedHeadSHA))
	defer unlock()
	admission, ok, err = s.store.GetExternalPRAdmission(ctx, admissionID)
	if err != nil {
		return TriggerResult{}, err
	}
	if !ok {
		return TriggerResult{}, fmt.Errorf("%w: external PR admission %q", ErrNotFound, admissionID)
	}
	project, ok, err := s.store.GetProject(ctx, string(admission.ProjectID))
	if err != nil {
		return TriggerResult{}, err
	}
	if !ok {
		return TriggerResult{}, fmt.Errorf("%w: project %q is no longer registered", ErrUnauthorizedProject, admission.ProjectID)
	}

	// Revalidate live provider facts before any trigger decision.
	live, err := s.livePR.FetchLivePR(ctx, admission.PRURL)
	if err != nil {
		return TriggerResult{}, mapProviderError("refresh live PR", err)
	}
	now := s.clock().UTC()
	admission = applyLiveObservation(admission, live, now)
	if err := s.store.UpdateExternalPRAdmissionObservation(ctx, admission); err != nil {
		return TriggerResult{}, err
	}
	if err := validateLivePRForAdmission(live, admission.Repo, admission.PRNumber, admission.ExpectedBaseSHA, admission.ExpectedHeadSHA, admission.AllowedActor); err != nil {
		return TriggerResult{}, err
	}
	if live.Draft {
		return TriggerResult{}, fmt.Errorf("%w: %s is still a draft; review will not trigger until marked ready", ErrPRDraft, admission.PRURL)
	}

	runs, err := s.store.ListExternalPRReviewRunsByPRAndHead(ctx, admission.PRURL, admission.ExpectedHeadSHA)
	if err != nil {
		return TriggerResult{}, err
	}
	if reaped, err := s.reconcileRunningSlice(ctx, runs); err != nil {
		return TriggerResult{}, err
	} else if reaped {
		runs, err = s.store.ListExternalPRReviewRunsByPRAndHead(ctx, admission.PRURL, admission.ExpectedHeadSHA)
		if err != nil {
			return TriggerResult{}, err
		}
	}

	triggerSource := domain.ExternalReviewTriggerManual
	intent := strings.TrimSpace(req.ReviewIntent)
	rereviewReason := strings.TrimSpace(req.Reason)
	if req.Rereview {
		if rereviewReason == "" {
			return TriggerResult{}, fmt.Errorf("%w: explicit --reason is required for manual re-review", ErrInvalid)
		}
		triggerSource = domain.ExternalReviewTriggerManualRereview
		if intent != "" {
			if _, err := parseManualRereviewIntent(intent); err != nil {
				return TriggerResult{}, err
			}
			if existing, found, err := s.store.GetExternalPRReviewRunByPRHeadIntent(ctx, admission.PRURL, admission.ExpectedHeadSHA, intent); err != nil {
				return TriggerResult{}, err
			} else if found && existing.Status != domain.ExternalReviewRunDeferred {
				return TriggerResult{
					Created:   false,
					Deduped:   true,
					Admission: admission,
					Run:       existing,
				}, nil
			} else if !found && countManualRereviews(runs) >= domain.MaxExternalManualRereviewsPerHead {
				return TriggerResult{}, fmt.Errorf("%w: max %d manual re-reviews per head", ErrRereviewLimitExceeded, domain.MaxExternalManualRereviewsPerHead)
			}
		} else {
			for _, r := range runs {
				if r.TriggerSource == domain.ExternalReviewTriggerManualRereview && r.Status == domain.ExternalReviewRunDeferred {
					intent = r.ReviewIntent
					break
				}
			}
			if intent == "" {
				if countManualRereviews(runs) >= domain.MaxExternalManualRereviewsPerHead {
					return TriggerResult{}, fmt.Errorf("%w: max %d manual re-reviews per head", ErrRereviewLimitExceeded, domain.MaxExternalManualRereviewsPerHead)
				}
				nextIntent, ok := nextUnusedManualRereviewIntent(runs)
				if !ok {
					return TriggerResult{}, fmt.Errorf("%w: max %d manual re-reviews per head", ErrRereviewLimitExceeded, domain.MaxExternalManualRereviewsPerHead)
				}
				intent = nextIntent
			}
		}
		for _, r := range runs {
			if r.Status == domain.ExternalReviewRunRunning {
				return TriggerResult{}, fmt.Errorf("%w: run %s is already running", ErrReviewAlreadyRunning, r.ID)
			}
		}
	} else {
		if intent != "" && intent != domain.ExternalPRReviewIntentInitial {
			return TriggerResult{}, fmt.Errorf("%w: ordinary review trigger only allows canonical %q intent; use --rereview with --reason for manual re-review", ErrInvalid, domain.ExternalPRReviewIntentInitial)
		}
		intent = domain.ExternalPRReviewIntentInitial
		if existing, found, err := s.store.GetExternalPRReviewRunByPRHeadIntent(ctx, admission.PRURL, admission.ExpectedHeadSHA, intent); err != nil {
			return TriggerResult{}, err
		} else if found && existing.Status != domain.ExternalReviewRunDeferred {
			return TriggerResult{
				Created:   false,
				Deduped:   true,
				Admission: admission,
				Run:       existing,
			}, nil
		}
		for _, r := range runs {
			if r.Status == domain.ExternalReviewRunRunning {
				return TriggerResult{}, fmt.Errorf("%w: run %s is already running", ErrReviewAlreadyRunning, r.ID)
			}
		}
	}

	route := s.planReviewerRoute(ctx, project, req.Harness, req.Model, req.Effort, now)
	if !route.QuotaAvailable || route.Harness == "" {
		deferralReason := route.DeferralReason
		if deferralReason == "" {
			deferralReason = "reviewer_quota_deferred"
		}
		run, err := s.recordDeferredRun(ctx, admission, triggerSource, intent, rereviewReason, req.RequestedBy, route.Harness, route.Model, route.Effort, deferralReason, route.DeferralRetryAt, now)
		if err != nil {
			return TriggerResult{}, err
		}
		return TriggerResult{
			Created:   false,
			Deferred:  true,
			Admission: admission,
			Run:       run,
			Route:     route,
		}, fmt.Errorf("%w: %s", ErrQuotaUnavailable, deferralReason)
	}

	if s.launcher == nil {
		return TriggerResult{}, fmt.Errorf("%w: reviewer launcher is unavailable", ErrInvalid)
	}
	if s.checkout == nil {
		return TriggerResult{}, fmt.Errorf("%w: isolated review checkout preparer is unavailable", ErrInvalid)
	}
	checkoutPath, err := s.checkout.PrepareReviewCheckout(ctx, project, admission)
	if err != nil {
		return TriggerResult{}, fmt.Errorf("prepare isolated review checkout: %w", err)
	}
	if checkoutPath != admission.ReviewCheckoutPath {
		admission.ReviewCheckoutPath = checkoutPath
		admission.UpdatedAt = now
		if err := s.store.UpdateExternalPRAdmissionCheckoutPath(ctx, admission.ID, checkoutPath, now); err != nil {
			return TriggerResult{}, err
		}
	}

	// Promote an existing deferred run for the same intent if present, or insert a new running run.
	var run domain.ExternalPRReviewRun
	if existing, found, err := s.store.GetExternalPRReviewRunByPRHeadIntent(ctx, admission.PRURL, admission.ExpectedHeadSHA, intent); err != nil {
		return TriggerResult{}, err
	} else if found && existing.Status == domain.ExternalReviewRunDeferred {
		s.launching.Store(existing.ID, struct{}{})
		defer s.launching.Delete(existing.ID)
		ok, err := s.store.PromoteDeferredExternalPRReviewRun(ctx, existing.ID, route.Harness, route.Model, route.Effort, domain.ReviewerInterfaceTUI, now)
		if err != nil {
			return TriggerResult{}, err
		}
		if !ok {
			return TriggerResult{}, fmt.Errorf("%w: could not promote deferred run %s", ErrConflict, existing.ID)
		}
		existing.Status = domain.ExternalReviewRunRunning
		existing.Harness = route.Harness
		existing.Model = route.Model
		existing.Effort = route.Effort
		existing.InterfaceMode = domain.ReviewerInterfaceTUI
		existing.DeferralReason = ""
		existing.DeferralRetryAt = nil
		existing.UpdatedAt = now
		run = existing
	} else {
		requestedBy := strings.TrimSpace(req.RequestedBy)
		if requestedBy == "" {
			requestedBy = admission.AdmittedBy
		}
		run = domain.ExternalPRReviewRun{
			ID:            "extrun-" + s.newID(),
			AdmissionID:   admission.ID,
			ProjectID:     admission.ProjectID,
			PRURL:         admission.PRURL,
			TargetHeadSHA: admission.ExpectedHeadSHA,
			TargetBaseSHA: admission.ExpectedBaseSHA,
			Harness:       route.Harness,
			Model:         route.Model,
			Effort:        route.Effort,
			InterfaceMode: domain.ReviewerInterfaceTUI,
			TriggerSource: triggerSource,
			ReviewIntent:  intent,
			RereviewReason: rereviewReason,
			RequestedBy:   requestedBy,
			Status:        domain.ExternalReviewRunRunning,
			Findings:      []domain.ExternalPRReviewFinding{},
			FindingsJSON:  "[]",
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		s.launching.Store(run.ID, struct{}{})
		defer s.launching.Delete(run.ID)
		if err := s.store.InsertExternalPRReviewRun(ctx, run); err != nil {
			if errors.Is(err, domain.ErrDuplicateReviewRun) {
				if dup, found, getErr := s.store.GetExternalPRReviewRunByPRHeadIntent(ctx, admission.PRURL, admission.ExpectedHeadSHA, intent); getErr == nil && found {
					return TriggerResult{Created: false, Deduped: true, Admission: admission, Run: dup, Route: route}, nil
				}
				return TriggerResult{}, fmt.Errorf("%w: another review run is already active for this PR head", ErrReviewAlreadyRunning)
			}
			return TriggerResult{}, err
		}
	}

	if err := s.launcher.Preflight(ctx, route.Harness, checkoutPath, domain.ReviewerInterfaceTUI); err != nil {
		_, _ = s.store.FailExternalPRReviewRun(ctx, run.ID, "reviewer preflight failed: "+err.Error(), "", "", "", s.clock().UTC())
		return TriggerResult{}, fmt.Errorf("reviewer preflight: %w", err)
	}

	prompt, systemPrompt := buildExternalReviewPrompts(admission, run, s.nativeReviewer != nil)
	launchSpec := reviewcore.LaunchSpec{
		RunID:                  run.ID,
		BatchID:                run.ID,
		ReviewSessionID:        admission.ID,
		WorkerID:               domain.SessionID(admission.ID),
		ProjectID:              admission.ProjectID,
		Harness:                route.Harness,
		AgentConfig:            domain.AgentConfig{Model: route.Model, Effort: route.Effort},
		WorkspacePath:          checkoutPath,
		PRURL:                  admission.PRURL,
		TargetSHA:              admission.ExpectedHeadSHA,
		ReviewQueue:            []ports.ReviewTask{{RunID: run.ID, PRURL: admission.PRURL, TargetSHA: admission.ExpectedHeadSHA}},
		InterfaceMode:          domain.ReviewerInterfaceTUI,
		NativeReviewSubmission: s.nativeReviewer != nil,
		PromptOverride:         prompt,
		SystemPromptOverride:   systemPrompt,
	}
	launched, err := s.launcher.Spawn(ctx, launchSpec)
	if err != nil {
		_, _ = s.store.FailExternalPRReviewRun(ctx, run.ID, "reviewer launch failed: "+err.Error(), "", "", "", s.clock().UTC())
		return TriggerResult{}, fmt.Errorf("launch external reviewer: %w", err)
	}
	run.ReviewerHandleID = launched.HandleID
	run.UpdatedAt = s.clock().UTC()
	_, _ = s.store.UpdateExternalPRReviewRunHandle(ctx, run.ID, launched.HandleID, run.UpdatedAt)

	return TriggerResult{
		Created:   true,
		Admission: admission,
		Run:       run,
		Route:     route,
	}, nil
}

// Submit validates and commits a reviewer's structured verdict and findings
// against the exact admitted head/base/open/ready/actor state, persists
// operator handoff status (never routing to a nonexistent local worker), and
// attempts verified GitHub review publication.
func (s *Service) Submit(ctx context.Context, req SubmitRequest) (domain.ExternalPRReviewRun, error) {
	if s.store == nil {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: external PR review service is not configured", ErrInvalid)
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run id is required", ErrInvalid)
	}
	verdict := req.Verdict
	if verdict != domain.VerdictApproved && verdict != domain.VerdictChangesRequested {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: verdict must be approved or changes_requested", ErrInvalid)
	}
	event, err := resolveExternalReviewEvent(verdict, req.Event)
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	body := strings.TrimSpace(req.Body)
	if verdict == domain.VerdictChangesRequested && body == "" && len(req.Findings) == 0 {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: changes_requested requires a body or inline findings", ErrInvalid)
	}

	unlock := s.lockKey("submit:" + runID)
	defer unlock()

	run, found, err := s.store.GetExternalPRReviewRun(ctx, runID)
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	if !found {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: external review run %q", ErrNotFound, runID)
	}
	if req.AdmissionID != "" && strings.TrimSpace(req.AdmissionID) != run.AdmissionID {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run %q does not belong to admission %q", ErrInvalid, runID, req.AdmissionID)
	}
	comments := toGitHubComments(req.Findings)
	fingerprint := externalReviewFingerprint(run, verdict, event, body, comments)

	if run.Status == domain.ExternalReviewRunComplete {
		if run.GithubReviewRequestFingerprint == fingerprint && run.Verdict == verdict && run.Body == body {
			return run, nil
		}
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run %q already recorded a different review result", ErrConflict, run.ID)
	}
	if run.Status != domain.ExternalReviewRunRunning {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run %q is not running (status=%s)", ErrConflict, run.ID, run.Status)
	}

	admission, ok, err := s.store.GetExternalPRAdmission(ctx, run.AdmissionID)
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	if !ok {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: admission %q", ErrNotFound, run.AdmissionID)
	}

	now := s.clock().UTC()
	// Revalidate live PR state BEFORE committing verdict or attempting publication.
	if s.livePR != nil {
		live, fetchErr := s.livePR.FetchLivePR(ctx, admission.PRURL)
		if fetchErr != nil {
			return domain.ExternalPRReviewRun{}, mapProviderError("revalidate live PR", fetchErr)
		}
		admission = applyLiveObservation(admission, live, now)
		_ = s.store.UpdateExternalPRAdmissionObservation(ctx, admission)
		if valErr := validateLivePRForAdmission(live, admission.Repo, admission.PRNumber, admission.ExpectedBaseSHA, admission.ExpectedHeadSHA, admission.AllowedActor); valErr != nil {
			handoff := domain.ExternalHandoffInvalidTarget
			if errors.Is(valErr, ErrStaleHead) || errors.Is(valErr, ErrStaleBase) || errors.Is(valErr, ErrPRNotOpen) {
				handoff = domain.ExternalHandoffStaleHead
			}
			_, _ = s.store.FailExternalPRReviewRun(ctx, run.ID, "review submission blocked: "+valErr.Error(), domain.GithubReviewStateBlocked, valErr.Error(), handoff, now)
			return domain.ExternalPRReviewRun{}, valErr
		}
		if live.Draft {
			_, _ = s.store.FailExternalPRReviewRun(ctx, run.ID, "review submission blocked: PR returned to draft", domain.GithubReviewStateBlocked, ErrPRDraft.Error(), domain.ExternalHandoffInvalidTarget, now)
			return domain.ExternalPRReviewRun{}, ErrPRDraft
		}
	}

	ghState := domain.GithubReviewStateNotPosted
	expectedReviewer := ""
	expectedAuthor := admission.AllowedActor
	if s.nativeReviewer != nil {
		ghReq := githubreview.Request{
			RunID:                run.ID,
			PRURL:                run.PRURL,
			PRAuthor:             admission.AllowedActor,
			ExpectedHeadSHA:      run.TargetHeadSHA,
			ExpectedBaseSHA:      run.TargetBaseSHA,
			RejectDraft:          true,
			AllowedExternalActor: admission.AllowedActor,
			Event:                event,
			Body:                 body,
			Comments:             comments,
		}
		target, valErr := s.nativeReviewer.Validate(ctx, ghReq)
		if valErr != nil {
			if isPermanentProviderTargetError(valErr) {
				handoff := domain.ExternalHandoffInvalidTarget
				if errors.Is(valErr, githubreview.ErrStaleHead) || errors.Is(valErr, githubreview.ErrStaleBase) || errors.Is(valErr, githubreview.ErrClosedPR) {
					handoff = domain.ExternalHandoffStaleHead
				}
				_, _ = s.store.FailExternalPRReviewRun(ctx, run.ID, "review submission blocked: "+valErr.Error(), domain.GithubReviewStateBlocked, valErr.Error(), handoff, now)
				return domain.ExternalPRReviewRun{}, mapProviderError("validate external review target", valErr)
			}
			return domain.ExternalPRReviewRun{}, valErr
		}
		ghState = domain.GithubReviewStatePending
		expectedReviewer = target.Reviewer
		expectedAuthor = target.Author
	}

	encodedFindings, err := json.Marshal(nonNilFindings(req.Findings))
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	handoff := domain.ExternalHandoffNotRequired
	if verdict == domain.VerdictChangesRequested {
		handoff = domain.ExternalHandoffOperatorPending
	}

	run.Status = domain.ExternalReviewRunComplete
	run.Verdict = verdict
	run.Body = body
	run.Findings = nonNilFindings(req.Findings)
	run.FindingsJSON = string(encodedFindings)
	run.GithubReviewState = ghState
	run.GithubReviewRequestFingerprint = fingerprint
	if s.nativeReviewer != nil {
		run.GithubReviewEvent = event
	}
	run.GithubReviewExpectedActor = expectedReviewer
	run.GithubReviewPRAuthor = expectedAuthor
	run.HandoffStatus = handoff
	run.CompletedAt = &now
	run.UpdatedAt = now

	committed, err := s.store.CommitExternalPRReviewVerdict(ctx, run)
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	if !committed {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run %q could not be committed", ErrConflict, run.ID)
	}

	if s.nativeReviewer != nil {
		if pubErr := s.publishRun(ctx, admission, &run); pubErr != nil {
			s.logger.Warn("external PR review publication deferred", "run", run.ID, "err", pubErr)
		}
	}
	return run, nil
}

// ReplayPublication retries a PENDING or DEGRADED GitHub publication from
// durable stored verdict and findings without rerunning the reviewer LLM.
func (s *Service) ReplayPublication(ctx context.Context, runID string) (domain.ExternalPRReviewRun, error) {
	if s.store == nil || s.nativeReviewer == nil {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: native GitHub reviewer is not configured", ErrInvalid)
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run id is required", ErrInvalid)
	}
	unlock := s.lockKey("submit:" + runID)
	defer unlock()

	run, found, err := s.store.GetExternalPRReviewRun(ctx, runID)
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	if !found {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: external review run %q", ErrNotFound, runID)
	}
	if run.Status != domain.ExternalReviewRunComplete {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run %q has no completed verdict to publish", ErrConflict, runID)
	}
	if run.GithubReviewState != domain.GithubReviewStatePending && run.GithubReviewState != domain.GithubReviewStateDegraded {
		return run, nil
	}
	admission, ok, err := s.store.GetExternalPRAdmission(ctx, run.AdmissionID)
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	if !ok {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: admission %q", ErrNotFound, run.AdmissionID)
	}
	if err := s.publishRun(ctx, admission, &run); err != nil {
		return run, err
	}
	return run, nil
}

// ReconcilePublications replays all PENDING or DEGRADED external review
// publications in the background without rerunning any reviewer LLM.
func (s *Service) ReconcilePublications(ctx context.Context) error {
	if s.store == nil || s.nativeReviewer == nil {
		return nil
	}
	runs, err := s.store.ListPendingExternalPRReviewPublications(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := s.ReplayPublication(ctx, run.ID); err != nil && ctx.Err() == nil {
			s.logger.Warn("external review publication replay deferred", "run", run.ID, "err", err)
		}
	}
	return nil
}

// ReconcileRunningRuns inspects all durable running external review runs and
// marks orphaned runs (missing handle after an interrupted launch or dead
// reviewer process) as failed without fabricating a Worker session or silently
// launching a replacement reviewer. Live reviewers and completed runs are
// strictly preserved.
func (s *Service) ReconcileRunningRuns(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	runs, err := s.store.ListRunningExternalPRReviewRuns(ctx)
	if err != nil {
		return err
	}
	_, err = s.reconcileRunningSlice(ctx, runs)
	return err
}

func (s *Service) reconcileRunningSlice(ctx context.Context, runs []domain.ExternalPRReviewRun) (bool, error) {
	reapedAny := false
	for _, r := range runs {
		if ctx.Err() != nil {
			return reapedAny, ctx.Err()
		}
		if r.Status != domain.ExternalReviewRunRunning {
			continue
		}
		reaped, err := s.reconcileRunIfOrphaned(ctx, r)
		if err != nil {
			s.logger.Warn("external review running-run check deferred", "run", r.ID, "err", err)
			continue
		}
		if reaped {
			reapedAny = true
		}
	}
	return reapedAny, nil
}

func (s *Service) reconcileRunIfOrphaned(ctx context.Context, run domain.ExternalPRReviewRun) (bool, error) {
	if _, active := s.launching.Load(run.ID); active {
		return false, nil
	}
	unlock := s.lockKey("submit:" + run.ID)
	defer unlock()

	current, found, err := s.store.GetExternalPRReviewRun(ctx, run.ID)
	if err != nil || !found || current.Status != domain.ExternalReviewRunRunning {
		return false, err
	}
	if _, active := s.launching.Load(current.ID); active {
		return false, nil
	}
	handleID := strings.TrimSpace(current.ReviewerHandleID)
	if handleID == "" {
		ok, err := s.store.FailRunningExternalPRReviewRun(
			ctx,
			current.ID,
			"external reviewer launch was interrupted before recording a runtime handle; retry review explicitly",
			s.clock().UTC(),
		)
		return ok, err
	}
	if s.launcher == nil {
		return false, nil
	}
	alive, err := s.launcher.Alive(ctx, handleID, "")
	if err != nil {
		return false, err
	}
	if alive {
		return false, nil
	}
	ok, err := s.store.FailRunningExternalPRReviewRun(
		ctx,
		current.ID,
		"external reviewer process exited without submitting a verdict; retry review explicitly",
		s.clock().UTC(),
	)
	return ok, err
}

// List returns all admitted external PRs (optionally filtered by project) with
// derived staleness/readiness state and review history.
func (s *Service) List(ctx context.Context, projectID domain.ProjectID) ([]AdmissionStatus, error) {
	if s.store == nil {
		return nil, fmt.Errorf("%w: external PR review service is not configured", ErrInvalid)
	}
	admissions, err := s.store.ListExternalPRAdmissions(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]AdmissionStatus, 0, len(admissions))
	for _, a := range admissions {
		runs, err := s.store.ListExternalPRReviewRunsByAdmission(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, deriveAdmissionStatus(a, runs))
	}
	return out, nil
}

// Get returns one admitted external PR with its review runs, findings,
// publication status, operator handoff status, and derived staleness.
func (s *Service) Get(ctx context.Context, admissionID string, refresh bool) (AdmissionStatus, error) {
	if s.store == nil {
		return AdmissionStatus{}, fmt.Errorf("%w: external PR review service is not configured", ErrInvalid)
	}
	admission, ok, err := s.store.GetExternalPRAdmission(ctx, strings.TrimSpace(admissionID))
	if err != nil {
		return AdmissionStatus{}, err
	}
	if !ok {
		return AdmissionStatus{}, fmt.Errorf("%w: external PR admission %q", ErrNotFound, admissionID)
	}
	if refresh && s.livePR != nil {
		live, err := s.livePR.FetchLivePR(ctx, admission.PRURL)
		if err != nil {
			return AdmissionStatus{}, mapProviderError("refresh live PR", err)
		}
		admission = applyLiveObservation(admission, live, s.clock().UTC())
		if err := s.store.UpdateExternalPRAdmissionObservation(ctx, admission); err != nil {
			return AdmissionStatus{}, err
		}
	}
	runs, err := s.store.ListExternalPRReviewRunsByAdmission(ctx, admission.ID)
	if err != nil {
		return AdmissionStatus{}, err
	}
	return deriveAdmissionStatus(admission, runs), nil
}

// AcknowledgeHandoff marks operator-pending findings as acknowledged.
func (s *Service) AcknowledgeHandoff(ctx context.Context, runID string) (domain.ExternalPRReviewRun, error) {
	if s.store == nil {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: external PR review service is not configured", ErrInvalid)
	}
	run, found, err := s.store.GetExternalPRReviewRun(ctx, strings.TrimSpace(runID))
	if err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	if !found {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: external review run %q", ErrNotFound, runID)
	}
	if run.Status != domain.ExternalReviewRunComplete {
		return domain.ExternalPRReviewRun{}, fmt.Errorf("%w: run %q is not complete", ErrConflict, run.ID)
	}
	now := s.clock().UTC()
	if _, err := s.store.UpdateExternalPRReviewHandoff(ctx, run.ID, domain.ExternalHandoffAcknowledged, now); err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	run.HandoffStatus = domain.ExternalHandoffAcknowledged
	run.UpdatedAt = now
	return run, nil
}

func (s *Service) publishRun(ctx context.Context, admission domain.ExternalPRAdmission, run *domain.ExternalPRReviewRun) error {
	comments := toGitHubComments(run.Findings)
	if externalReviewFingerprint(*run, run.Verdict, run.GithubReviewEvent, run.Body, comments) != run.GithubReviewRequestFingerprint {
		next := *run
		next.GithubReviewState = domain.GithubReviewStateBlocked
		next.GithubReviewError = "Persisted review payload fingerprint mismatch."
		next.UpdatedAt = s.clock().UTC()
		_, _ = s.store.UpdateExternalPRReviewPublication(ctx, next)
		*run = next
		return fmt.Errorf("%w: persisted payload fingerprint mismatch", ErrConflict)
	}
	req := githubreview.Request{
		RunID:                run.ID,
		PRURL:                run.PRURL,
		PRAuthor:             admission.AllowedActor,
		ExpectedReviewer:     run.GithubReviewExpectedActor,
		ExpectedAuthor:       run.GithubReviewPRAuthor,
		ExpectedHeadSHA:      run.TargetHeadSHA,
		ExpectedBaseSHA:      run.TargetBaseSHA,
		RejectDraft:          true,
		AllowedExternalActor: admission.AllowedActor,
		Event:                run.GithubReviewEvent,
		Body:                 run.Body,
		Comments:             comments,
		BeforePost: func(ctx context.Context) error {
			if s.livePR == nil {
				return nil
			}
			live, err := s.livePR.FetchLivePR(ctx, admission.PRURL)
			if err != nil {
				return err
			}
			updated := applyLiveObservation(admission, live, s.clock().UTC())
			_ = s.store.UpdateExternalPRAdmissionObservation(ctx, updated)
			if err := validateLivePRForAdmission(live, admission.Repo, admission.PRNumber, admission.ExpectedBaseSHA, admission.ExpectedHeadSHA, admission.AllowedActor); err != nil {
				return err
			}
			if live.Draft {
				return ErrPRDraft
			}
			return nil
		},
	}
	result, err := s.nativeReviewer.Submit(ctx, req)
	next := *run
	next.UpdatedAt = s.clock().UTC()
	if err == nil {
		next.GithubReviewID = result.ID
		next.GithubReviewState = result.State
		next.GithubReviewAuthor = result.Author
		next.GithubReviewCommitSHA = result.CommitSHA
		next.GithubReviewError = ""
	} else {
		next.GithubReviewState = domain.GithubReviewStateDegraded
		next.GithubReviewError = "GitHub review publication failed. AO retained the verdict and can replay publication."
		switch {
		case isPermanentProviderTargetError(err), errors.Is(err, ErrStaleHead), errors.Is(err, ErrStaleBase), errors.Is(err, ErrPRNotOpen), errors.Is(err, ErrPRDraft), errors.Is(err, ErrUnauthorizedActor):
			next.GithubReviewState = domain.GithubReviewStateBlocked
			next.GithubReviewError = "GitHub review publication blocked by PR identity, draft/open state, or head/base verification."
		case errors.Is(err, githubreview.ErrConflictingRetry):
			next.GithubReviewState = domain.GithubReviewStateBlocked
			next.GithubReviewError = "GitHub already has a conflicting review for this run."
		case errors.Is(err, githubreview.ErrProviderRejected):
			next.GithubReviewState = domain.GithubReviewStateBlocked
			next.GithubReviewError = "GitHub rejected the requested review or its inline anchors."
		}
	}
	if _, saveErr := s.store.UpdateExternalPRReviewPublication(ctx, next); saveErr != nil {
		return saveErr
	}
	*run = next
	return err
}

func (s *Service) recordDeferredRun(
	ctx context.Context,
	admission domain.ExternalPRAdmission,
	triggerSource, intent, rereviewReason, requestedBy string,
	harness domain.ReviewerHarness,
	model, effort string,
	reason string,
	retryAt *time.Time,
	now time.Time,
) (domain.ExternalPRReviewRun, error) {
	if existing, found, err := s.store.GetExternalPRReviewRunByPRHeadIntent(ctx, admission.PRURL, admission.ExpectedHeadSHA, intent); err != nil {
		return domain.ExternalPRReviewRun{}, err
	} else if found && existing.Status == domain.ExternalReviewRunDeferred {
		_, err := s.store.UpdateExternalPRReviewRunDeferred(ctx, existing.ID, harness, model, effort, reason, retryAt, now)
		if err != nil {
			return domain.ExternalPRReviewRun{}, err
		}
		existing.Harness = harness
		existing.Model = model
		existing.Effort = effort
		existing.DeferralReason = reason
		existing.DeferralRetryAt = retryAt
		existing.UpdatedAt = now
		return existing, nil
	}
	if strings.TrimSpace(requestedBy) == "" {
		requestedBy = admission.AdmittedBy
	}
	run := domain.ExternalPRReviewRun{
		ID:              "extrun-" + s.newID(),
		AdmissionID:     admission.ID,
		ProjectID:       admission.ProjectID,
		PRURL:           admission.PRURL,
		TargetHeadSHA:   admission.ExpectedHeadSHA,
		TargetBaseSHA:   admission.ExpectedBaseSHA,
		Harness:         harness,
		Model:           model,
		Effort:          effort,
		InterfaceMode:   domain.ReviewerInterfaceTUI,
		TriggerSource:   triggerSource,
		ReviewIntent:    intent,
		RereviewReason:  rereviewReason,
		RequestedBy:     requestedBy,
		Status:          domain.ExternalReviewRunDeferred,
		Findings:        []domain.ExternalPRReviewFinding{},
		FindingsJSON:    "[]",
		DeferralReason:  reason,
		DeferralRetryAt: retryAt,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.store.InsertExternalPRReviewRun(ctx, run); err != nil {
		return domain.ExternalPRReviewRun{}, err
	}
	return run, nil
}
