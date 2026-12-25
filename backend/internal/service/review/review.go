// Package review is the daemon's HTTP-facing code-review service boundary. The
// core orchestration lives in internal/review; this layer is the thin contract
// the API controller depends on and delegates to the engine, so the same engine
// can also back a future in-process CLI trigger.
package review

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reqid"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewreceipt"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/telemetrymeta"
)

// errRunSuperseded marks a run that became terminal before its result arrived.
// SubmitMany treats it as stale input so it cannot strand valid sibling results
// in the same reviewer submission.
var errRunSuperseded = errors.New("review: run is no longer running")

// ErrInvalid and ErrNotFound re-export the engine sentinels so the HTTP
// controller maps service failures to 422/404 without importing the core.
var (
	ErrInvalid                = reviewcore.ErrInvalid
	ErrNotFound               = reviewcore.ErrNotFound
	ErrConflict               = reviewcore.ErrConflict
	ErrDiagnosticsUnavailable = errors.New("review: convergence diagnostics unavailable")
	ErrReviewAlreadyRunning   = reviewcore.ErrReviewAlreadyRunning
	ErrHeadAlreadyReviewed    = reviewcore.ErrHeadAlreadyReviewed
	ErrPROwnedElsewhere       = reviewcore.ErrPROwnedElsewhere
	ErrEvidenceBlocked        = reviewcore.ErrEvidenceBlocked
	ErrAgentBinaryNotFound    = ports.ErrAgentBinaryNotFound
)

// reviewErrorKind reduces a trigger failure to a safe category. Raw error text
// can carry repository paths and agent binary locations, so only the kind and a
// stable code ever leave the process.
func reviewErrorKind(err error) string {
	// The engine returns its own sentinels (reviewcore.ErrInvalid / ErrNotFound)
	// and ports.ErrAgentBinaryNotFound, wrapped with %w. Those are mapped to API
	// error kinds only at the HTTP controller boundary, after Trigger has already
	// returned here, so telemetrymeta.ErrorKindAndCode (which only classifies
	// *apierr.Error) would collapse every trigger failure to "internal" and the
	// field could never say why a trigger failed. Classify the sentinels first.
	switch {
	case errors.Is(err, reviewcore.ErrEvidenceBlocked):
		return "evidence_blocked"
	case errors.Is(err, reviewcore.ErrInvalid):
		return "invalid"
	case errors.Is(err, reviewcore.ErrNotFound):
		return "not_found"
	case errors.Is(err, reviewcore.ErrConflict):
		return "conflict"
	case errors.Is(err, ports.ErrAgentBinaryNotFound):
		return "agent_unavailable"
	}
	kind, _ := telemetrymeta.ErrorKindAndCode(err)
	return kind
}

// Manager is the reviews surface the HTTP controller depends on.
type Manager interface {
	RecoverChatReviewers(ctx context.Context) error
	TriggerRequested(ctx context.Context, workerID domain.SessionID, req TriggerRequest) (TriggerOutcome, error)
	RequestRereview(ctx context.Context, workerID domain.SessionID, prURL, reviewer string) error
	ResolveReviewComment(ctx context.Context, workerID domain.SessionID, prURL, commentURL string) error
	TriggerAuto(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error)
	Cancel(ctx context.Context, workerID domain.SessionID) (reviewcore.CancelResult, error)
	TerminateReviewer(ctx context.Context, workerID domain.SessionID, body string) error
	ArchiveReviewer(ctx context.Context, workerID domain.SessionID) error
	TeardownReviewerTerminal(ctx context.Context, workerID domain.SessionID) error
	RestoreReviewer(ctx context.Context, workerID domain.SessionID) error
	SwitchReviewer(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness, config domain.AgentConfig) (reviewcore.SessionReviews, error)
	ApplyReviewActivitySignal(ctx context.Context, reviewSessionID string, signal ActivitySignal) error
	Submit(ctx context.Context, workerID domain.SessionID, runID string, verdict domain.ReviewVerdict, body, githubReviewID string) (domain.ReviewRun, error)
	SubmitMany(ctx context.Context, workerID domain.SessionID, reviews []SubmittedReview) ([]domain.ReviewRun, error)
	List(ctx context.Context, workerID domain.SessionID) (reviewcore.SessionReviews, error)
}

// Service is the API-facing review service. It delegates to the core engine.
type Service struct {
	engine             *reviewcore.Engine
	store              Store
	projectDefaults    domain.ProjectDefaults
	requester          ports.SCMReviewRequester
	resolver           ports.SCMReviewResolver
	clock              func() time.Time
	telemetry          ports.EventSink
	codexOperationGate ports.CodexOperationGate
	notifications      reviewNotificationSink
	prRefresher        PRRefresher
	reviewRefresher    ThreadRefresher
	nativeReviewer     NativeReviewSubmitter
	evidence           reviewcore.EvidenceStore
	policyAuthority    PolicyRunProvider
	receiptProvider    reviewcore.TrustedReceiptProvider
	strictReceiptMgr   StrictReceiptManager
	strictPilot        *reviewauthority.Pilot
	handoff            NativeReviewHandoff
	admission          drainbarrier.Guard
	submitLockMu       sync.Mutex
	submitLocks        map[string]*sync.Mutex
	// engineTrigger indirects the engine's source-tagged trigger so the
	// instrumented path can be exercised without standing up a full engine and
	// its eighteen-method store. Defaulted in New; only tests replace it.
	engineTrigger func(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error)
}

type reviewNotificationSink interface {
	Notify(context.Context, ports.NotificationIntent) error
}

var _ Manager = (*Service)(nil)

// RecoverChatReviewers restores durable reviewer-owned Chat controllers after
// daemon startup. It is intentionally part of the required manager contract so
// startup wiring cannot silently omit it.
func (s *Service) RecoverChatReviewers(ctx context.Context) error {
	return s.engine.RecoverChatReviewers(ctx)
}

// Store is the review_run persistence surface owned by the service submit path.
type Store interface {
	GetReviewByID(ctx context.Context, id string) (domain.Review, bool, error)
	UpdateReviewActivity(ctx context.Context, id string, state domain.ActivityState, agentSessionID, launchID string) (bool, error)
	GetReviewRun(ctx context.Context, id string) (domain.ReviewRun, bool, error)
	GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error)
	SetSessionAutoInjectReview(ctx context.Context, id domain.SessionID, autoInject bool, updatedAt time.Time) (bool, error)
	UpdateReviewRunResult(ctx context.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, githubReviewID string, autoInjectReview bool) (bool, error)
	UpdateReviewRunOutcome(ctx context.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, githubReviewID, githubReviewState, githubReviewAuthor, githubReviewCommitSHA, githubReviewError, githubReviewRequestFingerprint string, autoInjectReview bool) (bool, error)
	ListPRsBySession(ctx context.Context, id domain.SessionID) ([]domain.PullRequest, error)
	ListPRReviews(ctx context.Context, prURL string) ([]domain.PullRequestReview, error)
	ListPRComments(ctx context.Context, prURL string) ([]domain.PullRequestComment, error)
	// MarkPRReviewThreadResolved records a thread resolved along with all its
	// comments; the PR summary reads a thread's state from the thread row.
	MarkPRReviewThreadResolved(ctx context.Context, prURL, threadID string) error
}

type reviewRunDiagnosticsStore interface {
	ListReviewRunDiagnosticsBySessionPR(context.Context, domain.SessionID, []string, string, int) ([]domain.ReviewRunDiagnostics, bool, error)
}

// ConvergenceDiagnosticsPage is a bounded page of durable per-run evidence
// for one canonical PR.
type ConvergenceDiagnosticsPage struct {
	PullRequestURL  string
	Items           []domain.ReviewRunDiagnostics
	HasMore         bool
	NextBeforeRunID string
}

// MaxReviewConvergenceDiagnosticRuns bounds one diagnostics page.
const MaxReviewConvergenceDiagnosticRuns = 50

// PRRefresher fetches one pull request fresh from its provider and records it
// on the worker session. It attaches a PR the session does not track yet, but
// never takes one over from another active session.
type PRRefresher interface {
	RefreshPR(ctx context.Context, workerID domain.SessionID, prURL string) error
}

// BranchPRFinder finds open PRs from the worker's own branch that AO does not
// track yet, so a review requested right after opening a PR can attach it
// instead of failing until the SCM observer's next poll.
type BranchPRFinder interface {
	FindBranchPRs(ctx context.Context, workerID domain.SessionID) (BranchPRs, error)
}

// BranchPRs are the open PR URLs a branch lookup found, split by who opened
// them.
type BranchPRs struct {
	// Own are the PRs opened by the account AO is signed in with.
	Own []string
	// OtherAuthor are the PRs another account opened on the same branch; they
	// are attached only when named with --pr.
	OtherAuthor []string
}

// prRefreshTimeout bounds the provider fetch a trigger waits for before
// falling back to the PR facts AO already has.
const prRefreshTimeout = 10 * time.Second

// Option customizes the review service.
type Option func(*Service)

// WithAdmission holds a manual review trigger behind the drain barrier. Auto
// review is held by its coordinator before it reaches this service.
func WithAdmission(g drainbarrier.Guard) Option {
	return func(s *Service) { s.admission = g }
}

// WithPRRefresher refreshes a worker's PRs from the provider before a
// requested review, so the pass covers the commit actually on the PR.
func WithPRRefresher(r PRRefresher) Option {
	return func(s *Service) { s.prRefresher = r }
}

// WithProjectDefaults supplies the daemon-wide inherited review policy for
// explicit per-PR owner authorizations.
func WithProjectDefaults(defaults domain.ProjectDefaults) Option {
	return func(s *Service) { s.projectDefaults = defaults }
}

// ThreadRefresher asks SCM observation to read one PR's review threads now
// rather than on its next scheduled poll. It must not block.
type ThreadRefresher interface {
	RequestReviewRefresh(prURL string)
}

// NativeReviewSubmitter keeps GitHub App credentials in the daemon and accepts
// only a run-bound structured review payload.
type NativeReviewSubmitter interface {
	Validate(context.Context, githubreview.Request) (githubreview.Target, error)
	Submit(context.Context, githubreview.Request) (githubreview.Result, error)
}

// WithNativeReviewSubmitter enables daemon-owned, verified GitHub review
// submissions. Legacy mode keeps its existing reviewer CLI behavior.
func WithNativeReviewSubmitter(submitter NativeReviewSubmitter) Option {
	return func(s *Service) { s.nativeReviewer = submitter }
}

// WithReviewEvidenceStore verifies the retained content-addressed source before
// accepting either legacy or native reviewer results.
func WithReviewEvidenceStore(evidence reviewcore.EvidenceStore) Option {
	return func(s *Service) { s.evidence = evidence }
}

// PolicyRunProvider exposes the owner policy authority used by strict
// review qualification.
type PolicyRunProvider interface {
	RevalidateRun(context.Context, string) (reviewauthority.RunPin, error)
}

// WithReviewPolicyRunProvider supplies the daemon owner-policy authority used
// to revalidate a pinned policy before qualifying a strict assessment.
func WithReviewPolicyRunProvider(provider PolicyRunProvider) Option {
	return func(s *Service) { s.policyAuthority = provider }
}

// WithTrustedReviewReceiptProvider supplies the daemon-owned source for
// authenticated producer receipts. Without it, receipt-backed evidence and
// coverage remain unqualified and the reducer holds.
func WithTrustedReviewReceiptProvider(provider reviewcore.TrustedReceiptProvider) Option {
	return func(s *Service) { s.receiptProvider = provider }
}

// StrictReceiptManager verifies, stores, and lists authenticated strict review
// receipts on behalf of daemon-owned producers and owner HTTP/CLI calls.
type StrictReceiptManager interface {
	RecordSignedReceipt(context.Context, string, reviewreceipt.SignedReceipt) (domain.StrictReceiptRef, bool, error)
	ListRunReceiptRefs(context.Context, string) ([]domain.StrictReceiptRef, error)
}

// WithStrictReceiptManager attaches the daemon's strict receipt manager for
// authenticated external receipt ingestion and per-run receipt inspection.
func WithStrictReceiptManager(manager StrictReceiptManager) Option {
	return func(s *Service) { s.strictReceiptMgr = manager }
}

// WithStrictPilot attaches the daemon-owned strict full-review pilot coordinator
// for inspection and owner-controlled stop/resume.
func WithStrictPilot(pilot *reviewauthority.Pilot) Option {
	return func(s *Service) { s.strictPilot = pilot }
}

// StrictPilotSummary reports the daemon's strict full-review pilot status,
// durable pause state, and cohort authority readiness.
func (s *Service) StrictPilotSummary(ctx context.Context) (domain.StrictPilotSummary, error) {
	if s.strictPilot == nil {
		return domain.StrictPilotSummary{Cohort: []domain.StrictPilotCohortStatus{}}, nil
	}
	return s.strictPilot.Summary(ctx)
}

// StopStrictPilot disables new strict pilot enrollment immediately and across
// restarts while preserving active owner policies and in-flight strict runs.
func (s *Service) StopStrictPilot(ctx context.Context, reason string) (reviewauthority.StrictPilotControl, error) {
	if s.strictPilot == nil {
		return reviewauthority.StrictPilotControl{}, reviewauthority.ErrMissing
	}
	return s.strictPilot.Stop(ctx, reason)
}

// ResumeStrictPilot re-enables strict pilot enrollment for configured cohort
// entries.
func (s *Service) ResumeStrictPilot(ctx context.Context, reason string) (reviewauthority.StrictPilotControl, error) {
	if s.strictPilot == nil {
		return reviewauthority.StrictPilotControl{}, reviewauthority.ErrMissing
	}
	return s.strictPilot.Resume(ctx, reason)
}

// WithThreadRefresher refreshes a PR's review threads as soon as an AO review
// posted to the provider is submitted, so its comments reach the worker
// without waiting for the poller to notice them.
func WithThreadRefresher(r ThreadRefresher) Option {
	return func(s *Service) { s.reviewRefresher = r }
}

// WithClock overrides the service clock for tests.
func WithClock(clock func() time.Time) Option {
	return func(s *Service) { s.clock = clock }
}

// WithReviewRequester wires provider-backed re-review requests.
func WithReviewRequester(requester ports.SCMReviewRequester) Option {
	return func(s *Service) { s.requester = requester }
}

// WithReviewResolver wires provider-backed review-thread resolution.
func WithReviewResolver(resolver ports.SCMReviewResolver) Option {
	return func(s *Service) { s.resolver = resolver }
}

// WithTelemetry records review outcomes.
//
// Code review is a headline feature with no telemetry at all, so there is no way
// to answer whether reviewers are used, whether they approve or request changes,
// or how long a pass takes. Optional so the service still works unwired, which
// is how every existing test constructs it.
func WithTelemetry(sink ports.EventSink) Option {
	return func(s *Service) { s.telemetry = sink }
}

// WithNotificationSink publishes durable review results after their run has
// reached complete. The run id is the dedupe key, so submit retries are safe.
func WithNotificationSink(sink reviewNotificationSink) Option {
	return func(s *Service) { s.notifications = sink }
}

// WithCodexAccountOperationGate prevents new Codex reviewer controllers from
// entering while the device-global Codex credential is changing.
func WithCodexAccountOperationGate(gate ports.CodexOperationGate) Option {
	return func(s *Service) { s.codexOperationGate = gate }
}

// emit reports an event when a sink is wired.
//
// Only enum-like fields are ever passed in. Never the review body, the PR URL,
// or the target SHA: the body is reviewer prose about someone's code, and the URL
// and SHA identify the repository. The daemon's remote allowlist would drop
// unknown keys anyway, but the intent belongs at the call site.
func (s *Service) emit(ctx context.Context, name string, sessionID domain.SessionID, payload map[string]any) {
	if s.telemetry == nil {
		return
	}
	session := sessionID
	s.telemetry.Emit(context.Background(), ports.TelemetryEvent{
		Name:       name,
		Source:     "review_service",
		OccurredAt: s.clock(),
		Level:      ports.TelemetryLevelInfo,
		SessionID:  &session,
		RequestID:  reqid.FromContext(ctx),
		Payload:    payload,
	})
}

// New wraps a core review engine as the API-facing service.
func New(engine *reviewcore.Engine, store Store, opts ...Option) *Service {
	s := &Service{
		engine:      engine,
		store:       store,
		clock:       func() time.Time { return time.Now().UTC() },
		submitLocks: make(map[string]*sync.Mutex),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.engineTrigger == nil {
		s.engineTrigger = func(ctx context.Context, workerID domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
			return s.engine.TriggerWithOptions(ctx, workerID, opts)
		}
	}
	return s
}

// RequestRereview asks the SCM provider to request another review from reviewer
// on one of the worker session's tracked PRs.
func (s *Service) RequestRereview(ctx context.Context, workerID domain.SessionID, prURL, reviewer string) error {
	reviewer = strings.TrimSpace(strings.TrimPrefix(reviewer, "@"))
	if workerID == "" {
		return fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if reviewer == "" {
		return fmt.Errorf("%w: reviewer is required", ErrInvalid)
	}
	if s.requester == nil {
		return fmt.Errorf("%w: review request provider is unavailable", ErrInvalid)
	}
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return err
	}
	if len(prs) == 0 {
		return fmt.Errorf("%w: worker %q has no PR", ErrInvalid, workerID)
	}
	pr, ok := selectRereviewPR(prs, prURL)
	if !ok {
		return fmt.Errorf("%w: pull request is not tracked for worker %q", ErrNotFound, workerID)
	}
	if pr.Closed || pr.Merged {
		return fmt.Errorf("%w: pull request is not open", ErrInvalid)
	}
	if !reviewerReviewedPR(ctx, s.store, pr.URL, reviewer) {
		return fmt.Errorf("%w: reviewer %q has not reviewed this PR", ErrInvalid, reviewer)
	}
	ref, err := reviewRequestRef(pr)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := s.requester.RequestReview(ctx, ports.SCMReviewRequest{PR: ref, Reviewer: reviewer}); err != nil {
		if errors.Is(err, ports.ErrSCMNotFound) {
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		if errors.Is(err, ports.ErrSCMUnsupported) {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return err
	}
	s.emit(ctx, "ao.review.rereview_requested", workerID, map[string]any{
		"provider": pr.Provider,
	})
	return nil
}

type autoReviewRoundAuthorizer interface {
	SetPRReviewRoundLimit(context.Context, string, *int, int, string, string, time.Time) (domain.AutoReviewRoundBudget, error)
}

type projectDefaultsReader interface {
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
}

// AuthorizePRReviewRounds records an owner-authored per-PR cap change. A
// higher cap is the explicit, audited authorization that resumes automation.
func (s *Service) AuthorizePRReviewRounds(ctx context.Context, workerID domain.SessionID, prURL string, limit *int, reason string) (domain.AutoReviewRoundBudget, error) {
	if workerID == "" || strings.TrimSpace(prURL) == "" || strings.TrimSpace(reason) == "" {
		return domain.AutoReviewRoundBudget{}, fmt.Errorf("%w: worker session, pull request URL, and authorization reason are required", ErrInvalid)
	}
	if limit != nil && *limit < 1 {
		return domain.AutoReviewRoundBudget{}, fmt.Errorf("%w: automatic review round limit must be a positive integer", ErrInvalid)
	}
	authorizer, ok := s.store.(autoReviewRoundAuthorizer)
	if !ok {
		return domain.AutoReviewRoundBudget{}, fmt.Errorf("%w: automatic review round budget storage is unavailable", ErrInvalid)
	}
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return domain.AutoReviewRoundBudget{}, err
	}
	pr, found := selectRereviewPR(prs, strings.TrimSpace(prURL))
	if !found {
		return domain.AutoReviewRoundBudget{}, fmt.Errorf("%w: pull request is not tracked for worker %q", ErrNotFound, workerID)
	}
	session, found, err := s.store.GetSession(ctx, workerID)
	if err != nil {
		return domain.AutoReviewRoundBudget{}, err
	}
	if !found {
		return domain.AutoReviewRoundBudget{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	projectConfig := domain.ProjectConfig{}
	if projects, ok := s.store.(projectDefaultsReader); ok && session.ProjectID != "" {
		project, projectFound, projectErr := projects.GetProject(ctx, string(session.ProjectID))
		if projectErr != nil {
			return domain.AutoReviewRoundBudget{}, projectErr
		}
		if projectFound {
			projectConfig = project.Config
		}
	}
	baseLimit, source := projectConfig.EffectiveAutoReviewRoundLimit(s.projectDefaults, nil)
	budget, err := authorizer.SetPRReviewRoundLimit(ctx, pr.URL, limit, baseLimit, source, strings.TrimSpace(reason), s.clock())
	if err != nil {
		return domain.AutoReviewRoundBudget{}, err
	}
	s.emit(ctx, "ao.review.round_budget.authorized", workerID, map[string]any{
		"limit_source":    budget.LimitSource,
		"effective_limit": budget.EffectiveLimit,
		"rounds_used":     budget.RoundsUsed,
	})
	return budget, nil
}

func selectRereviewPR(prs []domain.PullRequest, prURL string) (domain.PullRequest, bool) {
	want := strings.TrimSpace(prURL)
	if want == "" && len(prs) == 1 {
		return prs[0], true
	}
	for _, pr := range prs {
		if pr.URL == want || pr.HTMLURL == want {
			return pr, true
		}
	}
	return domain.PullRequest{}, false
}

func reviewerReviewedPR(ctx context.Context, store Store, prURL, reviewer string) bool {
	reviews, err := store.ListPRReviews(ctx, prURL)
	if err != nil {
		return false
	}
	for _, review := range reviews {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(review.Author), "@"), reviewer) {
			return true
		}
	}
	comments, err := store.ListPRComments(ctx, prURL)
	if err != nil {
		return false
	}
	for _, comment := range comments {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(comment.Author), "@"), reviewer) {
			return true
		}
	}
	return false
}

func reviewRequestRef(pr domain.PullRequest) (ports.SCMPRRef, error) {
	repo := ports.SCMRepo{Provider: pr.Provider, Host: pr.Host, Repo: pr.Repo}
	if repo.Provider == "" {
		repo.Provider = providerFromPRURL(pr.URL)
	}
	if repo.Host == "" {
		repo.Host = hostFromPRURL(pr.URL)
	}
	if repo.Repo != "" {
		parts := strings.SplitN(repo.Repo, "/", 2)
		if len(parts) == 2 {
			repo.Owner = parts[0]
			repo.Name = parts[1]
		}
	}
	if repo.Provider == "github" && (repo.Owner == "" || repo.Name == "") {
		owner, name := githubOwnerRepoFromPRURL(pr.URL)
		repo.Owner, repo.Name = owner, name
		if repo.Repo == "" && owner != "" && name != "" {
			repo.Repo = owner + "/" + name
		}
	}
	if pr.Number <= 0 || repo.Provider == "" || repo.Owner == "" || repo.Name == "" {
		return ports.SCMPRRef{}, fmt.Errorf("invalid pull request reference")
	}
	return ports.SCMPRRef{Repo: repo, Number: pr.Number, URL: pr.URL}, nil
}

func providerFromPRURL(raw string) string {
	if strings.Contains(raw, "/-/merge_requests/") {
		return "gitlab"
	}
	if strings.Contains(raw, "/pull/") {
		return "github"
	}
	return ""
}

func hostFromPRURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func githubOwnerRepoFromPRURL(raw string) (string, string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 4 && parts[2] == "pull" {
		return parts[0], parts[1]
	}
	return "", ""
}

// ResolveReviewComment resolves the provider review thread that owns the given
// unresolved review comment.
func (s *Service) ResolveReviewComment(ctx context.Context, workerID domain.SessionID, prURL, commentURL string) error {
	commentURL = strings.TrimSpace(commentURL)
	if workerID == "" {
		return fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if commentURL == "" {
		return fmt.Errorf("%w: comment URL is required", ErrInvalid)
	}
	if s.resolver == nil {
		return fmt.Errorf("%w: review resolver provider is unavailable", ErrInvalid)
	}
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return err
	}
	pr, ok := selectRereviewPR(prs, prURL)
	if !ok {
		return fmt.Errorf("%w: pull request is not tracked for worker %q", ErrNotFound, workerID)
	}
	comments, err := s.store.ListPRComments(ctx, pr.URL)
	if err != nil {
		return err
	}
	var target domain.PullRequestComment
	for _, comment := range comments {
		if comment.URL == commentURL {
			target = comment
			break
		}
	}
	if target.ThreadID == "" {
		return fmt.Errorf("%w: review comment is not tracked for this PR", ErrNotFound)
	}
	if target.Resolved {
		// Already resolved on the provider; make sure the thread row agrees.
		return s.store.MarkPRReviewThreadResolved(ctx, pr.URL, target.ThreadID)
	}
	ref, err := reviewRequestRef(pr)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := s.resolver.ResolveReviewThread(ctx, ports.SCMReviewResolveRequest{PR: ref, ThreadID: target.ThreadID}); err != nil {
		if errors.Is(err, ports.ErrSCMNotFound) {
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		if errors.Is(err, ports.ErrSCMUnsupported) {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return err
	}
	// Mark the whole thread, not just this comment: the summary takes a thread's
	// state from its row, so a comment-only mark left the card open until the next poll.
	if err := s.store.MarkPRReviewThreadResolved(ctx, pr.URL, target.ThreadID); err != nil {
		return err
	}
	s.emit(ctx, "ao.review.comment_resolved", workerID, map[string]any{"provider": pr.Provider})
	return nil
}

// TriggerRequest is a client-requested review pass with its same-commit and
// feedback policy.
type TriggerRequest struct {
	Harness domain.ReviewerHarness
	Config  domain.AgentConfig
	// Source is derived by the HTTP boundary from the daemon caller context.
	// Agent-originated requests are rejected; automatic passes come only from
	// the daemon through TriggerAuto.
	Source        domain.ReviewTriggerSource
	InterfaceMode domain.ReviewerInterfaceMode
	// PRURL restricts the pass to one PR, attaching it to the worker first when
	// AO does not track it yet.
	PRURL              string
	RejectReviewedHead bool
	Rerun              bool
	// EnableAutoInject turns on the worker session's review auto-inject once a
	// pass has started, so the reviewer's PR review comments reach the worker.
	EnableAutoInject bool
}

// TriggerOutcome is the trigger result plus whether this request turned the
// session's review auto-inject on.
type TriggerOutcome struct {
	reviewcore.TriggerResult
	AutoInjectEnabled bool
}

// TriggerRequested starts a client-requested review pass.
func (s *Service) TriggerRequested(ctx context.Context, workerID domain.SessionID, req TriggerRequest) (TriggerOutcome, error) {
	source := req.Source
	if source == "" {
		source = domain.ReviewTriggerManual
	}
	if source == domain.ReviewTriggerAgent {
		return TriggerOutcome{}, fmt.Errorf("%w: agent sessions cannot dispatch reviews; unattended reviews are scheduled by the daemon's automatic-review policy, and a human must request a manual review from a local operator shell", ErrConflict)
	}
	if source != domain.ReviewTriggerManual {
		return TriggerOutcome{}, fmt.Errorf("%w: review trigger source must be %q", ErrInvalid, domain.ReviewTriggerManual)
	}
	if mode := req.InterfaceMode; mode != "" && mode != domain.ReviewerInterfaceChat && mode != domain.ReviewerInterfaceTUI {
		return TriggerOutcome{}, fmt.Errorf("%w: unknown reviewer interface mode %q", ErrInvalid, mode)
	}
	if req.Rerun && req.RejectReviewedHead {
		return TriggerOutcome{}, fmt.Errorf("%w: rerun cannot be combined with rejecting an already-reviewed head", ErrInvalid)
	}
	// Held before anything is attached or started; the section stays open
	// until the pass is launched so the barrier inventories it.
	release, err := s.admitManualReview(ctx, workerID)
	if err != nil {
		return TriggerOutcome{}, err
	}
	defer release()
	branchLookupFoundNone, err := s.refreshPRs(ctx, workerID, strings.TrimSpace(req.PRURL))
	if err != nil {
		return TriggerOutcome{}, err
	}
	result, err := s.triggerWithOptions(ctx, workerID, reviewcore.TriggerOptions{
		Harness:                 req.Harness,
		Config:                  req.Config,
		Source:                  source,
		InterfaceMode:           req.InterfaceMode,
		PRURL:                   strings.TrimSpace(req.PRURL),
		RejectReviewedHead:      req.RejectReviewedHead,
		Rerun:                   req.Rerun,
		BranchPRLookupFoundNone: branchLookupFoundNone,
	})
	if err != nil {
		return TriggerOutcome{}, err
	}
	outcome := TriggerOutcome{TriggerResult: result}
	if !req.EnableAutoInject {
		return outcome, nil
	}
	// Only after a pass exists: a rejected or failed trigger must not change
	// the session's feedback policy. Delivery reads the session's live setting
	// when the result arrives, so turning it on now covers this pass.
	session, ok, err := s.store.GetSession(ctx, workerID)
	if err != nil {
		return TriggerOutcome{}, err
	}
	if !ok {
		return TriggerOutcome{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	if session.AutoInjectReview {
		return outcome, nil
	}
	updated, err := s.store.SetSessionAutoInjectReview(ctx, workerID, true, s.clock())
	if err != nil {
		return TriggerOutcome{}, fmt.Errorf("enable review auto-inject: %w", err)
	}
	outcome.AutoInjectEnabled = updated
	return outcome, nil
}

// admitManualReview opens a review admission section scoped to the worker's
// project. A worker that cannot be read has an unknown scope, which every
// barrier holds. A held trigger is a conflict the operator can retry.
func (s *Service) admitManualReview(ctx context.Context, workerID domain.SessionID) (func(), error) {
	if s.admission == nil {
		return func() {}, nil
	}
	scope := ""
	if rec, ok, err := s.store.GetSession(ctx, workerID); err == nil && ok {
		scope = drainbarrier.ScopeForProject(string(rec.ProjectID))
	}
	release, err := drainbarrier.Admit(ctx, s.admission, scope, drainbarrier.SourceReview)
	if err != nil {
		if errors.Is(err, drainbarrier.ErrHeld) {
			return nil, fmt.Errorf("%w: a drain barrier holds new review admissions; retry after it clears: %w", ErrConflict, err)
		}
		return nil, err
	}
	return release, nil
}

// refreshPRs fetches the worker's PRs fresh from the provider before a
// requested review, so the pass reviews the commit really on the PR rather than
// whatever the SCM observer last saw. A named PR is attached first when AO does
// not track it yet; failing to fetch it is an error, because there is nothing
// else to review. Refreshing already-tracked PRs is best effort: on failure the
// trigger proceeds with the facts AO has, and its same-commit checks still
// report a push AO has not observed. It reports whether a lookup of the
// worker's branch ran and found no open PR.
func (s *Service) refreshPRs(ctx context.Context, workerID domain.SessionID, prURL string) (bool, error) {
	if s.prRefresher == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, prRefreshTimeout)
	defer cancel()
	tracked, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return false, err
	}
	if prURL == "" && !hasOpenPR(tracked) {
		return s.attachBranchPR(ctx, workerID)
	}
	if prURL != "" {
		known := false
		for _, pr := range tracked {
			if pr.URL == prURL || pr.HTMLURL == prURL {
				known = true
				break
			}
		}
		if err := s.prRefresher.RefreshPR(ctx, workerID, prURL); err != nil && !known {
			return false, err
		} else if err != nil {
			slog.Default().WarnContext(ctx, "review trigger: refresh named PR failed; using stored facts", "session", workerID, "err", err)
		}
		return false, nil
	}
	for _, pr := range tracked {
		if pr.Merged || pr.Closed {
			continue
		}
		if err := s.prRefresher.RefreshPR(ctx, workerID, firstNonEmpty(pr.HTMLURL, pr.URL)); err != nil {
			slog.Default().WarnContext(ctx, "review trigger: refresh PR failed; using stored facts", "session", workerID, "err", err)
		}
	}
	return false, nil
}

// hasOpenPR reports whether any tracked PR is still open. A session whose
// only tracked PRs are closed or merged may have opened a new one on the same
// branch.
func hasOpenPR(prs []domain.PullRequest) bool {
	for _, pr := range prs {
		if !pr.Merged && !pr.Closed {
			return true
		}
	}
	return false
}

// attachBranchPR attaches the one open PR from the worker's branch when AO
// tracks no open PR yet, typically because the PR was opened moments ago. Finding
// nothing leaves the engine to report that no PR is tracked, and is reported
// as true so the engine can say the branch has none; a failed lookup, several
// candidates, and a PR another account opened are reported with the exact
// retry command. Another account's PR is never attached without --pr, the
// same rule the SCM observer follows.
func (s *Service) attachBranchPR(ctx context.Context, workerID domain.SessionID) (bool, error) {
	finder, ok := s.prRefresher.(BranchPRFinder)
	if !ok {
		return false, nil
	}
	found, err := finder.FindBranchPRs(ctx, workerID)
	if err != nil {
		// Nothing is tracked, so the review cannot go ahead; say the lookup
		// failed rather than that the branch has no PR.
		slog.Default().WarnContext(ctx, "review trigger: find PR on worker branch failed", "session", workerID, "err", err)
		return false, fmt.Errorf("%w: Orchestrator is not tracking an open PR for worker %q yet and could not look up open PRs from its branch (%w); if you just opened one, run `ao review trigger %s --pr <url>` with that PR's URL", ErrInvalid, workerID, err, workerID)
	}
	switch len(found.Own) {
	case 0:
		if len(found.OtherAuthor) > 0 {
			return false, fmt.Errorf("%w: Orchestrator is not tracking an open PR for worker %q yet; found a PR from another author on its branch, which Orchestrator does not attach automatically; to review it anyway, run %s", ErrInvalid, workerID, retryCommands(workerID, found.OtherAuthor))
		}
		return true, nil
	case 1:
		// The PR may have closed since the lookup, seconds ago; say it was
		// found, so a not-found or not-open error does not read as a miss.
		prURL := found.Own[0]
		if err := s.prRefresher.RefreshPR(ctx, workerID, prURL); err != nil {
			return false, fmt.Errorf("found PR %s on worker %q's branch but could not attach it: %w; run `ao review trigger %s --pr %s` to try again", prURL, workerID, err, workerID, prURL)
		}
		return false, nil
	}
	return false, fmt.Errorf("%w: worker %q has %d open PRs from its branch that Orchestrator does not track yet; name one: %s", ErrInvalid, workerID, len(found.Own), retryCommands(workerID, found.Own))
}

// retryCommands lists the `ao review trigger --pr` command for each URL.
func retryCommands(workerID domain.SessionID, urls []string) string {
	cmds := make([]string, len(urls))
	for i, prURL := range urls {
		cmds[i] = fmt.Sprintf("`ao review trigger %s --pr %s`", workerID, prURL)
	}
	return strings.Join(cmds, ", ")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// TriggerAuto starts a daemon-initiated review pass.
func (s *Service) TriggerAuto(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	return s.TriggerAutoWithOptions(ctx, workerID, reviewcore.TriggerOptions{Harness: harness, Source: domain.ReviewTriggerAuto})
}

// TriggerAutoWithOptions starts a daemon-initiated review pass with optional
// quota-selected model, effort, and interface mode overrides.
func (s *Service) TriggerAutoWithOptions(ctx context.Context, workerID domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
	opts.Source = domain.ReviewTriggerAuto
	return s.triggerWithOptions(ctx, workerID, opts)
}

// triggerWithOptions is the single instrumented trigger path. Every entry
// point routes through it so an automatic pass is never invisible: before
// this, only the manual Trigger emitted, which made auto-review
// indistinguishable from manual review in every downstream funnel even though
// the two answer completely different product questions.
func (s *Service) triggerWithOptions(
	ctx context.Context,
	workerID domain.SessionID,
	opts reviewcore.TriggerOptions,
) (reviewcore.TriggerResult, error) {
	harness, config, source := opts.Harness, opts.Config, opts.Source
	triggeredPayload := map[string]any{"trigger": string(source), "rerun": opts.Rerun}
	if err := config.Validate(); err != nil {
		err = fmt.Errorf("%w: reviewer config: %w", ErrInvalid, err)
		s.emit(ctx, "ao.reviews.trigger_failed", workerID, map[string]any{
			"error_kind": reviewErrorKind(err),
			"trigger":    string(source),
		})
		return reviewcore.TriggerResult{}, err
	}
	usesCodex := s.codexReviewUsesCodex(ctx, workerID, harness)
	var release func()
	if usesCodex && s.codexOperationGate != nil {
		var err error
		release, err = s.codexOperationGate.AcquireSharedWait(ctx)
		if err != nil {
			return reviewcore.TriggerResult{}, err
		}
		defer release()
	}
	result, err := s.engineTrigger(ctx, workerID, opts)
	if err != nil {
		s.emit(ctx, "ao.reviews.trigger_failed", workerID, map[string]any{
			"error_kind": reviewErrorKind(err),
			"trigger":    string(source),
		})
		return result, err
	}
	if result.Run.Harness != "" {
		triggeredPayload["harness"] = string(result.Run.Harness)
	}
	// A created run or a restarted pass is an actual review. Reused and skipped
	// automatic attempts can recur on every sweep and are not new reviews.
	createdOrRestarted := result.Created || len(result.CreatedRuns) > 0
	if !createdOrRestarted {
		return result, nil
	}
	if len(result.EvidenceErrors) > 0 {
		for prURL, captureErr := range result.EvidenceErrors {
			s.emit(ctx, "ao.reviews.trigger_failed", workerID, map[string]any{
				"error_kind": reviewErrorKind(captureErr),
				"trigger":    string(source),
				"pr_url":     prURL,
			})
		}
	}
	triggeredPayload["created_runs"] = len(result.CreatedRuns)
	s.emit(ctx, "ao.reviews.triggered", workerID, triggeredPayload)
	return result, nil
}

// Cancel stops the live reviewer pane and marks running review passes as failed.
func (s *Service) Cancel(ctx context.Context, workerID domain.SessionID) (reviewcore.CancelResult, error) {
	result, err := s.engine.Cancel(ctx, workerID)
	if err != nil {
		return result, err
	}
	s.emit(ctx, "ao.reviews.cancelled", workerID, map[string]any{
		"cancelled_runs": len(result.CancelledRuns),
	})
	return result, nil
}

// TerminateReviewer hard-destroys the reviewer pane for worker lifecycle
// teardown and marks any running review runs as cancelled.
func (s *Service) TerminateReviewer(ctx context.Context, workerID domain.SessionID, body string) error {
	_, err := s.engine.TerminateReviewer(ctx, workerID, body)
	return err
}

// TeardownReviewerTerminal removes reviewer panes during recovery-oriented
// worker shutdown while preserving review rows and native reviewer session ids.
func (s *Service) TeardownReviewerTerminal(ctx context.Context, workerID domain.SessionID) error {
	return s.engine.TeardownReviewerTerminal(ctx, workerID)
}

// RestoreReviewer relaunches an idle reviewer pane after its worker has been restored.
func (s *Service) RestoreReviewer(ctx context.Context, workerID domain.SessionID) error {
	release, err := s.acquireReviewerCodexAdmission(ctx, workerID, "")
	if err != nil {
		return err
	}
	defer release()
	_, err = s.engine.RestoreReviewer(ctx, workerID)
	return err
}

// SwitchReviewer atomically persists a worker's reviewer preference and returns
// the authoritative post-switch review state.
func (s *Service) SwitchReviewer(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness, config domain.AgentConfig) (reviewcore.SessionReviews, error) {
	release, err := s.acquireReviewerCodexAdmission(ctx, workerID, harness)
	if err != nil {
		return reviewcore.SessionReviews{}, err
	}
	defer release()
	return s.engine.SwitchReviewer(ctx, workerID, harness, config)
}

func (s *Service) codexReviewUsesCodex(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) bool {
	if harness == domain.ReviewerCodex {
		return true
	}
	if harness != "" {
		return false
	}
	rec, ok, err := s.store.GetSession(ctx, workerID)
	return err == nil && ok && (rec.Harness == domain.HarnessCodex || rec.ReviewerHarness == domain.ReviewerCodex)
}

func (s *Service) acquireReviewerCodexAdmission(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) (func(), error) {
	if s.codexOperationGate == nil || !s.codexReviewUsesCodex(ctx, workerID, harness) {
		return func() {}, nil
	}
	return s.codexOperationGate.AcquireSharedWait(ctx)
}

// ActivitySignal is reviewer-owned hook metadata.
type ActivitySignal struct {
	Event          string
	State          domain.ActivityState
	AgentSessionID string
	LaunchID       string
}

// ApplyReviewActivitySignal records reviewer-owned hook facts without touching
// the worker session lifecycle row.
func (s *Service) ApplyReviewActivitySignal(ctx context.Context, reviewSessionID string, signal ActivitySignal) error {
	if reviewSessionID == "" {
		return fmt.Errorf("%w: review session id is required", ErrInvalid)
	}
	review, ok, err := s.store.GetReviewByID(ctx, reviewSessionID)
	if err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: review session %q", ErrNotFound, reviewSessionID)
	}
	if signal.AgentSessionID == "" && signal.State == "" {
		return nil
	}
	updated, err := s.store.UpdateReviewActivity(ctx, reviewSessionID, signal.State, signal.AgentSessionID, signal.LaunchID)
	if err != nil {
		return err
	}
	if !updated {
		// A live reviewer row is reused across launches. Once it carries a launch
		// generation, a delayed hook from an older reviewer must not clobber the
		// replacement's activity state. Treat that as a successful no-op.
		if review.ReviewerLaunchID != "" && signal.LaunchID != review.ReviewerLaunchID {
			return nil
		}
		return fmt.Errorf("%w: review session %q", ErrNotFound, reviewSessionID)
	}
	return nil
}

// SubmittedReview is one review result supplied by the reviewer CLI.
type SubmittedReview struct {
	RunID          string
	Verdict        domain.ReviewVerdict
	Event          string
	Body           string
	GithubReviewID string
	Comments       []githubreview.Comment
	Assessment     *reviewcontract.Assessment
}

// ValidatedAssessmentIngress is a run-bound packet ready for a later evidence
// qualifier. Its assessment contains reviewer claims and references only; this
// type does not establish evidence truth or authorize any verdict/effect.
type ValidatedAssessmentIngress struct {
	Run        domain.ReviewRun
	Authority  reviewcontract.RunAuthority
	Assessment reviewcontract.Assessment
}

type assessmentIngressStore interface {
	RecordReviewRunAssessment(context.Context, string, []byte) (bool, error)
	GetReviewRunAssessment(context.Context, string) ([]byte, bool, error)
}

type fullReviewQualificationStore interface {
	GetReviewFindingLedger(context.Context, string) (reviewledger.Ledger, bool, error)
}

type fullReviewAssessmentCommitStore interface {
	CommitReviewFindingAssessment(context.Context, reviewledger.CommitInput) (string, bool, error)
}

// ValidateAssessmentIngress validates one submitted assessment against the
// authority and immutable evidence stored for its run before it is persisted.
// Qualification reloads the stored packet and repeats these checks later.
func (s *Service) ValidateAssessmentIngress(ctx context.Context, workerID domain.SessionID, runID string, assessment *reviewcontract.Assessment) (ValidatedAssessmentIngress, error) {
	if workerID == "" || runID == "" || assessment == nil {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: worker session, run id, and assessment are required", ErrInvalid)
	}
	if s.store == nil {
		return ValidatedAssessmentIngress{}, errors.New("review service store is not configured")
	}
	run, ok, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return ValidatedAssessmentIngress{}, err
	}
	if !ok {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: review run %q", ErrNotFound, runID)
	}
	if run.SessionID != workerID {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: review run %q does not belong to worker %q", ErrInvalid, runID, workerID)
	}
	if run.StrictPlanDigest == "" {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: only a server-selected strict run accepts a full assessment", ErrInvalid)
	}
	if run.Status != domain.ReviewRunRunning || run.Verdict != domain.VerdictNone {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: strict review run %q is no longer pending", ErrConflict, runID)
	}
	if run.AssessmentAuthority == nil {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: strict review run %q has no persisted server authority", ErrInvalid, runID)
	}
	authority := *run.AssessmentAuthority
	if authority.Mode != reviewcontract.RunModeStrict || authority.RunID != run.ID || authority.TargetSHA != run.TargetSHA || authority.PlanDigest != run.StrictPlanDigest {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: strict review run %q authority does not match its stored identity", ErrInvalid, runID)
	}
	encoded, err := json.Marshal(assessment)
	if err != nil {
		return ValidatedAssessmentIngress{}, fmt.Errorf("encode review assessment: %w", err)
	}
	if len(encoded) > reviewcore.MaxQualificationPacketBytes {
		return ValidatedAssessmentIngress{}, reviewcore.ErrQualificationBounds
	}
	if err := s.verifyReviewEvidence(ctx, run); err != nil {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := reviewcontract.ValidateFullAssessment(authority, assessment); err != nil {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	var assessmentCopy reviewcontract.Assessment
	if err := json.Unmarshal(encoded, &assessmentCopy); err != nil {
		return ValidatedAssessmentIngress{}, fmt.Errorf("copy validated review assessment: %w", err)
	}
	return ValidatedAssessmentIngress{Run: run, Authority: authority, Assessment: assessmentCopy}, nil
}

// LoadValidatedAssessmentIngress reloads a previously accepted packet and
// revalidates it against the run's stored server authority before downstream
// qualification. The durable reviewer JSON is never trusted merely because it
// was validated when first submitted.
func (s *Service) LoadValidatedAssessmentIngress(ctx context.Context, workerID domain.SessionID, runID string) (ValidatedAssessmentIngress, error) {
	store, ok := s.store.(assessmentIngressStore)
	if !ok {
		return ValidatedAssessmentIngress{}, errors.New("review assessment ingress storage is not configured")
	}
	raw, found, err := store.GetReviewRunAssessment(ctx, runID)
	if err != nil {
		return ValidatedAssessmentIngress{}, err
	}
	if !found {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: review assessment for run %q", ErrNotFound, runID)
	}
	if len(raw) > reviewcore.MaxQualificationPacketBytes {
		return ValidatedAssessmentIngress{}, reviewcore.ErrQualificationBounds
	}
	var assessment reviewcontract.Assessment
	if err := json.Unmarshal(raw, &assessment); err != nil {
		return ValidatedAssessmentIngress{}, fmt.Errorf("%w: stored review assessment is malformed: %w", ErrInvalid, err)
	}
	return s.ValidateAssessmentIngress(ctx, workerID, runID, &assessment)
}

// QualifyFullAssessment loads the accepted run-bound packet, revalidates its
// current owner policy pin, joins current provider PR facts and authoritative
// prior ledger obligations, then constructs the bounded reducer record. It
// performs no verdict, provider, notification, or worker effect.
func (s *Service) QualifyFullAssessment(ctx context.Context, workerID domain.SessionID, runID string) (reviewcore.FullQualification, error) {
	ingress, err := s.LoadValidatedAssessmentIngress(ctx, workerID, runID)
	if err != nil {
		return reviewcore.FullQualification{}, err
	}
	if s.policyAuthority == nil {
		return reviewcore.FullQualification{}, errors.New("review policy authority is not configured")
	}
	policyPin, err := s.policyAuthority.RevalidateRun(ctx, runID)
	if err != nil {
		return reviewcore.FullQualification{}, fmt.Errorf("revalidate owner review policy: %w", err)
	}
	if s.prRefresher == nil {
		return reviewcore.FullQualification{}, fmt.Errorf("%w: fresh provider PR state is unavailable", ErrInvalid)
	}
	refreshCtx, cancel := context.WithTimeout(ctx, prRefreshTimeout)
	defer cancel()
	if err := s.prRefresher.RefreshPR(refreshCtx, workerID, ingress.Run.PRURL); err != nil {
		return reviewcore.FullQualification{}, fmt.Errorf("%w: refresh provider PR before qualification: %w", ErrInvalid, err)
	}
	if err := refreshCtx.Err(); err != nil {
		return reviewcore.FullQualification{}, fmt.Errorf("%w: refresh provider PR before qualification: %w", ErrInvalid, err)
	}
	var currentPR domain.PullRequest
	matches := 0
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return reviewcore.FullQualification{}, err
	}
	for _, pr := range prs {
		if sameReviewPR(pr.URL, ingress.Run.PRURL) {
			currentPR = pr
			matches++
		}
	}
	if matches != 1 {
		return reviewcore.FullQualification{}, fmt.Errorf("%w: current provider PR identity is unavailable or ambiguous", ErrInvalid)
	}
	if currentPR.Closed || currentPR.Merged {
		return reviewcore.FullQualification{}, fmt.Errorf("%w: current provider PR is closed or merged", ErrInvalid)
	}
	ledgerStore, ok := s.store.(fullReviewQualificationStore)
	if !ok {
		return reviewcore.FullQualification{}, errors.New("review finding ledger provider is not configured")
	}
	ledger, _, err := ledgerStore.GetReviewFindingLedger(ctx, ingress.Run.PRURL)
	if err != nil {
		return reviewcore.FullQualification{}, err
	}
	if ledger.Findings == nil {
		ledger.Findings = map[string]reviewledger.Finding{}
	}
	qualified, err := reviewcore.QualifyFullAssessment(ctx, reviewcore.FullQualificationInput{
		Run: ingress.Run, Authority: ingress.Authority, Assessment: ingress.Assessment,
		PolicyPin: policyPin, Ledger: ledger, CurrentPR: currentPR, Evidence: s.evidence, Receipts: s.receiptProvider,
	})
	if err != nil {
		return reviewcore.FullQualification{}, fmt.Errorf("qualify strict review assessment: %w", err)
	}
	return qualified, nil
}

func sameReviewPR(left, right string) bool {
	leftRef, leftErr := domain.ParseChangeRequestURL(left)
	rightRef, rightErr := domain.ParseChangeRequestURL(right)
	return leftErr == nil && rightErr == nil && leftRef.Key() == rightRef.Key()
}

func nativeReviewRequestFingerprint(run domain.ReviewRun, verdict domain.ReviewVerdict, event, body string, comments []githubreview.Comment) string {
	payload := struct {
		Version  int                    `json:"version"`
		RunID    string                 `json:"runId"`
		PRURL    string                 `json:"prUrl"`
		HeadSHA  string                 `json:"headSha"`
		Verdict  domain.ReviewVerdict   `json:"verdict"`
		Event    string                 `json:"event"`
		Body     string                 `json:"body"`
		Comments []githubreview.Comment `json:"comments,omitempty"`
	}{Version: 1, RunID: run.ID, PRURL: run.PRURL, HeadSHA: run.TargetSHA, Verdict: verdict, Event: event, Body: body, Comments: comments}
	encoded, _ := json.Marshal(payload)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

// Submit records a reviewer's result for a specific worker review pass.
func (s *Service) Submit(ctx context.Context, workerID domain.SessionID, runID string, verdict domain.ReviewVerdict, body, githubReviewID string) (domain.ReviewRun, error) {
	runs, err := s.SubmitMany(ctx, workerID, []SubmittedReview{{
		RunID:          runID,
		Verdict:        verdict,
		Body:           body,
		GithubReviewID: githubReviewID,
	}})
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if len(runs) == 0 {
		return domain.ReviewRun{}, fmt.Errorf("%w: no review result submitted", ErrInvalid)
	}
	return runs[0], nil
}

// SubmitMany records one reviewer CLI submission containing results for one or
// more PR-scoped runs. Delivery is scoped to the runs in this submission, so a
// missing/stuck result for another PR in the same trigger cannot block feedback.
func (s *Service) SubmitMany(ctx context.Context, workerID domain.SessionID, reviews []SubmittedReview) ([]domain.ReviewRun, error) {
	if workerID == "" {
		return nil, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if len(reviews) == 0 {
		return nil, fmt.Errorf("%w: at least one review result is required", ErrInvalid)
	}
	if s.store == nil {
		return nil, fmt.Errorf("review service store is not configured")
	}
	runs := make([]domain.ReviewRun, 0, len(reviews))
	var supersededRunIDs []string
	for _, review := range reviews {
		run, err := s.submitOne(ctx, workerID, review)
		if err != nil {
			// A newer trigger or lifecycle cancellation may have made one queued
			// run terminal while the reviewer was working. That run is no longer
			// submittable, but it must not prevent valid siblings from delivery.
			if errors.Is(err, errRunSuperseded) {
				supersededRunIDs = append(supersededRunIDs, review.RunID)
				continue
			}
			return nil, err
		}
		runs = append(runs, run)
	}
	if len(runs) == 0 {
		if len(supersededRunIDs) > 0 {
			return nil, fmt.Errorf("%w: no submittable review runs in submission (superseded: %s)", ErrInvalid, strings.Join(supersededRunIDs, ", "))
		}
		return nil, fmt.Errorf("%w: no submittable review runs in submission", ErrInvalid)
	}
	return runs, nil
}

func (s *Service) submitOne(ctx context.Context, workerID domain.SessionID, review SubmittedReview) (domain.ReviewRun, error) {
	runID := review.RunID
	unlock := s.lockSubmission(runID)
	defer unlock()
	verdict := review.Verdict
	body := review.Body
	githubReviewID := review.GithubReviewID
	if runID == "" {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run id is required", ErrInvalid)
	}
	run, ok, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !ok {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q", ErrNotFound, runID)
	}
	if run.SessionID != workerID {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q does not belong to worker %q", ErrInvalid, runID, workerID)
	}
	if run.StrictPlanDigest != "" || run.AssessmentAuthority != nil {
		if !verdict.Valid() {
			return domain.ReviewRun{}, fmt.Errorf("%w: verdict must be %q or %q", ErrInvalid, domain.VerdictApproved, domain.VerdictChangesRequested)
		}
		return s.submitStrictAssessment(ctx, workerID, run, review)
	}
	if !verdict.Valid() {
		return domain.ReviewRun{}, fmt.Errorf("%w: verdict must be %q or %q", ErrInvalid, domain.VerdictApproved, domain.VerdictChangesRequested)
	}
	providerEvent := strings.ToUpper(strings.TrimSpace(review.Event))
	if providerEvent != "" && s.nativeReviewer == nil && review.Assessment == nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: provider event is supported only when daemon native GitHub reviews are configured", ErrInvalid)
	}
	if s.nativeReviewer != nil {
		review.Comments = append([]githubreview.Comment(nil), review.Comments...)
		for i := range review.Comments {
			review.Comments[i].Side = strings.ToUpper(strings.TrimSpace(review.Comments[i].Side))
		}
		if providerEvent == "" {
			if verdict == domain.VerdictApproved {
				providerEvent = githubreview.EventApprove
			} else {
				providerEvent = githubreview.EventRequestChanges
			}
		}
		if providerEvent != githubreview.EventApprove && providerEvent != githubreview.EventRequestChanges && providerEvent != githubreview.EventComment {
			return domain.ReviewRun{}, fmt.Errorf("%w: event must be APPROVE, REQUEST_CHANGES, or COMMENT", ErrInvalid)
		}
		if providerEvent == githubreview.EventApprove && verdict != domain.VerdictApproved {
			return domain.ReviewRun{}, fmt.Errorf("%w: GitHub APPROVE event requires AO approved verdict; use COMMENT to keep provider state unchanged", ErrInvalid)
		}
		if providerEvent == githubreview.EventRequestChanges && verdict != domain.VerdictChangesRequested {
			return domain.ReviewRun{}, fmt.Errorf("%w: GitHub REQUEST_CHANGES event requires AO changes_requested verdict; use COMMENT to keep provider state unchanged", ErrInvalid)
		}
		if githubReviewID != "" {
			return domain.ReviewRun{}, fmt.Errorf("%w: do not pass githubReviewId when daemon native reviews are enabled; AO submits and verifies the provider review", ErrInvalid)
		}
		for _, comment := range review.Comments {
			if strings.TrimSpace(comment.Path) == "" || comment.Line < 1 || (strings.ToUpper(strings.TrimSpace(comment.Side)) != "LEFT" && strings.ToUpper(strings.TrimSpace(comment.Side)) != "RIGHT") || strings.TrimSpace(comment.Body) == "" {
				return domain.ReviewRun{}, fmt.Errorf("%w: each inline comment requires path, positive line, LEFT/RIGHT side, and body", ErrInvalid)
			}
		}
	}
	if run.ReviewPlan != nil && run.ReviewPlan.Native != nil && s.nativeReviewer == nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q carries a native review plan that needs daemon native GitHub reviews", ErrInvalid, runID)
	}
	if verdict == domain.VerdictChangesRequested && strings.TrimSpace(body) == "" {
		return domain.ReviewRun{}, fmt.Errorf("%w: a changes_requested review requires a body", ErrInvalid)
	}
	if review.Assessment != nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: assessment is accepted only when the server selected strict mode for this run", ErrInvalid)
	}
	if err := s.verifyReviewEvidence(ctx, run); err != nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if s.nativeReviewer != nil {
		return s.submitNative(ctx, run, verdict, providerEvent, body, review.Comments)
	}

	switch run.Status {
	case domain.ReviewRunRunning:
		session, found, err := s.store.GetSession(ctx, workerID)
		if err != nil {
			return domain.ReviewRun{}, err
		}
		if !found {
			return domain.ReviewRun{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
		}
		state := domain.GithubReviewStateNotPosted
		if githubReviewID != "" {
			state = domain.GithubReviewStateLegacyUnverified
		}
		updated, err := s.store.UpdateReviewRunOutcome(ctx, run.ID, domain.ReviewRunComplete, verdict, body, githubReviewID,
			state, "", "", "", "", session.AutoInjectReview)
		if err != nil {
			return domain.ReviewRun{}, err
		}
		if !updated {
			return domain.ReviewRun{}, fmt.Errorf("%w: review run %q is not running", errRunSuperseded, runID)
		}
		run.Status, run.Verdict, run.Body = domain.ReviewRunComplete, verdict, body
		run.GithubReviewID, run.GithubReviewState = githubReviewID, state
		run.AutoInjectReview = session.AutoInjectReview
		s.reviewCommitted(ctx, run)
		if githubReviewID != "" && s.reviewRefresher != nil {
			s.reviewRefresher.RequestReviewRefresh(run.PRURL)
		}
	case domain.ReviewRunComplete, domain.ReviewRunDelivered:
		if run.Verdict != verdict || (body != "" && body != run.Body) ||
			(githubReviewID != "" && githubReviewID != run.GithubReviewID) {
			return domain.ReviewRun{}, fmt.Errorf("%w: review run %q already recorded a different result", ErrInvalid, runID)
		}
	default:
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q is not running", errRunSuperseded, runID)
	}
	if run.Status != domain.ReviewRunDelivered {
		s.emitReviewNotification(ctx, run)
	}
	return run, nil
}

func (s *Service) submitStrictAssessment(ctx context.Context, workerID domain.SessionID, run domain.ReviewRun, submitted SubmittedReview) (domain.ReviewRun, error) {
	if submitted.Assessment == nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: strict review requires a version 1 assessment; legacy verdict-only submission is not allowed", ErrInvalid)
	}
	if run.StrictPlanDigest == "" || run.AssessmentAuthority == nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: strict review authority is unavailable", ErrInvalid)
	}
	if run.Status != domain.ReviewRunRunning || run.Verdict != domain.VerdictNone {
		return s.replayStrictAssessment(ctx, run, submitted.Assessment)
	}
	ingress, err := s.ValidateAssessmentIngress(ctx, workerID, run.ID, submitted.Assessment)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	store, ok := s.store.(assessmentIngressStore)
	if !ok {
		return domain.ReviewRun{}, errors.New("review assessment ingress storage is not configured")
	}
	encoded, err := json.Marshal(ingress.Assessment)
	if err != nil {
		return domain.ReviewRun{}, fmt.Errorf("encode validated review assessment: %w", err)
	}
	recorded, err := store.RecordReviewRunAssessment(ctx, run.ID, encoded)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !recorded {
		return domain.ReviewRun{}, fmt.Errorf("%w: strict review run %q already has a different assessment or is no longer pending", ErrConflict, run.ID)
	}
	if s.nativeReviewer == nil {
		// A recovered strict run may outlive native GitHub credentials. Preserve
		// the immutable candidate, but do not qualify or commit it without the
		// configured authoritative publication path.
		run.Assessment = &ingress.Assessment
		return run, nil
	}
	qualified, err := s.QualifyFullAssessment(ctx, workerID, run.ID)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if err := s.completeStrictReviewIdentity(ctx, &qualified); err != nil {
		return domain.ReviewRun{}, err
	}
	commitStore, ok := s.store.(fullReviewAssessmentCommitStore)
	if !ok {
		return domain.ReviewRun{}, errors.New("review finding assessment commit is not configured")
	}
	session, found, err := s.store.GetSession(ctx, workerID)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !found || session.IsTerminated {
		return domain.ReviewRun{}, fmt.Errorf("%w: worker session %q is unavailable", ErrNotFound, workerID)
	}
	commit := reviewledger.CommitInput{
		Run: qualified.Run, Authority: qualified.Authority, Assessment: &qualified.Assessment,
		Full: &qualified.Record, ExpectedRevision: qualified.Ledger.Revision,
		CoverageRevision: qualified.Ledger.CoverageRevision + 1, LatestHeadSHA: qualified.CurrentPR.HeadSHA,
		CurrentPolicyRevision: qualified.PolicyPin.Snapshot.Policy.Revision,
		CurrentPolicyDigest:   qualified.PolicyPin.PolicyDigest, AutoInjectReview: session.AutoInjectReview,
	}
	_, replay, err := commitStore.CommitReviewFindingAssessment(ctx, commit)
	if err != nil {
		return domain.ReviewRun{}, fmt.Errorf("commit qualified strict review assessment: %w", err)
	}
	committed, found, err := s.store.GetReviewRun(ctx, run.ID)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !found {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q", ErrNotFound, run.ID)
	}
	committed.Assessment = &qualified.Assessment
	if !replay && committed.Verdict.Valid() {
		s.reviewCommitted(ctx, committed)
		s.emitReviewNotification(ctx, committed)
	}
	s.resumeStrictNativeEffects(ctx, &committed)
	return committed, nil
}

func (s *Service) replayStrictAssessment(ctx context.Context, run domain.ReviewRun, assessment *reviewcontract.Assessment) (domain.ReviewRun, error) {
	if assessment == nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: strict review requires a version 1 assessment", ErrInvalid)
	}
	store, ok := s.store.(assessmentIngressStore)
	if !ok {
		return domain.ReviewRun{}, errors.New("review assessment ingress storage is not configured")
	}
	stored, found, err := store.GetReviewRunAssessment(ctx, run.ID)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	encoded, err := json.Marshal(assessment)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !found || !bytes.Equal(stored, encoded) {
		return domain.ReviewRun{}, fmt.Errorf("%w: strict review run %q already has a different or uncommitted result", ErrConflict, run.ID)
	}
	run.Assessment = assessment
	s.resumeStrictNativeEffects(ctx, &run)
	return run, nil
}

// resumeStrictNativeEffects reuses the run's durable publication and handoff
// receipts. It is safe after a commit replay and closes the crash window between
// the atomic SQLite decision and the first external effect.
func (s *Service) resumeStrictNativeEffects(ctx context.Context, run *domain.ReviewRun) {
	store, ok := s.store.(nativeReviewStore)
	if !ok || s.nativeReviewer == nil || run == nil || run.StrictPlanDigest == "" {
		return
	}
	if err := s.reconcileHandoff(ctx, store, run); err != nil {
		slog.Warn("strict review handoff deferred", "run", run.ID, "error", err)
	}
	if err := s.reconcilePublication(ctx, store, run); err != nil {
		slog.Warn("strict review publication deferred", "run", run.ID, "error", err)
	}
}

func (s *Service) verifyReviewEvidence(ctx context.Context, run domain.ReviewRun) error {
	plan := run.EvidencePlan
	if plan == nil || !plan.MatchesRun(run) {
		return errors.New("review run has no complete immutable evidence plan")
	}
	if s.evidence == nil {
		return errors.New("review evidence verifier is unavailable")
	}
	if _, err := s.evidence.Resolve(ctx, *plan); err != nil {
		return fmt.Errorf("review evidence is unavailable or changed: %w", err)
	}
	return nil
}

func (s *Service) reviewCommitted(ctx context.Context, run domain.ReviewRun) {
	s.emit(ctx, "ao.reviews.submitted", run.SessionID, map[string]any{
		"harness":            string(run.Harness),
		"verdict":            string(run.Verdict),
		"duration_ms":        s.clock().Sub(run.CreatedAt).Milliseconds(),
		"posted_to_provider": run.GithubReviewID != "",
		"provider_state":     run.GithubReviewState,
		"trigger":            string(run.TriggerSource),
		"body_bytes":         len(run.Body),
		"auto_inject":        run.AutoInjectReview,
	})
}

func (s *Service) lockSubmission(runID string) func() {
	s.submitLockMu.Lock()
	mu := s.submitLocks[runID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.submitLocks[runID] = mu
	}
	s.submitLockMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (s *Service) emitReviewNotification(ctx context.Context, run domain.ReviewRun) {
	if s.notifications == nil {
		return
	}
	session, ok, err := s.store.GetSession(ctx, run.SessionID)
	if err != nil || !ok {
		slog.Default().WarnContext(ctx, "review notification session lookup failed", "session", run.SessionID, "run", run.ID, "err", err)
		return
	}
	intent := ports.NotificationIntent{
		SessionID: session.ID, ProjectID: session.ProjectID, PRURL: run.PRURL,
		SessionDisplayName: session.DisplayName, CreatedAt: s.clock(), SourceKey: "review_run:" + run.ID,
	}
	if run.Verdict == domain.VerdictChangesRequested {
		intent.Type = domain.NotificationReviewChangesRequested
	} else {
		intent.Type = domain.NotificationReviewCompleted
	}
	prs, listErr := s.store.ListPRsBySession(ctx, run.SessionID)
	if listErr == nil {
		for _, pr := range prs {
			if pr.URL == run.PRURL || pr.HTMLURL == run.PRURL {
				intent.PRNumber, intent.PRTitle = pr.Number, pr.Title
				break
			}
		}
	}
	if err := s.notifications.Notify(ctx, intent); err != nil {
		slog.Default().WarnContext(ctx, "review notification failed", "session", run.SessionID, "run", run.ID, "err", err)
	}
}

// List returns a worker's review state.
func (s *Service) List(ctx context.Context, workerID domain.SessionID) (reviewcore.SessionReviews, error) {
	return s.engine.List(ctx, workerID)
}

// ConvergenceDiagnostics reads persisted review evidence for one PR without
// reconciling reviewer state, starting a run, or applying any effects.
func (s *Service) ConvergenceDiagnostics(ctx context.Context, workerID domain.SessionID, prURL, beforeRunID string, limit int) (ConvergenceDiagnosticsPage, error) {
	if workerID == "" || strings.TrimSpace(prURL) == "" || len(beforeRunID) > 128 || limit < 1 || limit > MaxReviewConvergenceDiagnosticRuns {
		return ConvergenceDiagnosticsPage{}, fmt.Errorf("%w: worker, pull request URL, and a limit from 1 to %d are required", ErrInvalid, MaxReviewConvergenceDiagnosticRuns)
	}
	ref, err := domain.ParseChangeRequestURL(strings.TrimSpace(prURL))
	if err != nil {
		return ConvergenceDiagnosticsPage{}, fmt.Errorf("%w: pull request URL: %w", ErrInvalid, err)
	}
	store, ok := s.store.(reviewRunDiagnosticsStore)
	if !ok {
		return ConvergenceDiagnosticsPage{}, ErrDiagnosticsUnavailable
	}
	prURLs := reviewPRURLVariants(ref)
	items, hasMore, err := store.ListReviewRunDiagnosticsBySessionPR(ctx, workerID, prURLs, beforeRunID, limit)
	if err != nil {
		return ConvergenceDiagnosticsPage{}, err
	}
	out := ConvergenceDiagnosticsPage{PullRequestURL: ref.URL, Items: items, HasMore: hasMore}
	if hasMore && len(items) != 0 {
		out.NextBeforeRunID = items[len(items)-1].RunID
	}
	return out, nil
}

func reviewPRURLVariants(ref domain.ChangeRequestReference) []string {
	parsed, err := url.Parse(ref.URL)
	if err != nil {
		return []string{ref.URL}
	}
	urls := []string{ref.URL}
	alternateScheme := "https"
	if parsed.Scheme == "https" {
		alternateScheme = "http"
	}
	alternate := *parsed
	alternate.Scheme = alternateScheme
	urls = append(urls, alternate.String())
	if ref.Provider == "github" && strings.EqualFold(parsed.Host, "github.com") {
		www := *parsed
		www.Host = "www.github.com"
		urls = append(urls, www.String())
		www.Scheme = alternateScheme
		urls = append(urls, www.String())
	}
	return urls
}

// ArchiveReviewer retires the reviewer surface while preserving its history.
func (s *Service) ArchiveReviewer(ctx context.Context, workerID domain.SessionID) error {
	return s.engine.ArchiveReviewer(ctx, workerID)
}
