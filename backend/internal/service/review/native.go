package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
)

type nativeReviewStore interface {
	GetPR(context.Context, string) (domain.PullRequest, bool, error)
	CommitNativeReviewVerdict(context.Context, domain.ReviewRun) (bool, error)
	UpdateNativeReviewPublication(context.Context, domain.ReviewRun) error
	UpdateNativeReviewHandoff(ctx context.Context, id, previous, next string, requireCurrentHead bool) (bool, error)
	ListPendingNativeReviewPublications(context.Context) ([]domain.ReviewRun, error)
	ListPendingNativeReviewHandoffs(context.Context) ([]domain.ReviewRun, error)
}

// NativeReviewHandoff admits feedback through the worker's current controller.
// The callback fences the target at the write boundary. Terminals also reserve
// their one non-idempotent write there.
type NativeReviewHandoff func(ctx context.Context, run domain.ReviewRun, message string, admit func(context.Context, bool) error) (string, error)

// WithNativeReviewHandoff wires admitted delivery to the owning worker.
func WithNativeReviewHandoff(deliver NativeReviewHandoff) Option {
	return func(s *Service) { s.handoff = deliver }
}

const (
	handoffPending          = "pending"
	handoffDisabled         = "disabled"
	handoffNotRequired      = "not_required"
	handoffDelivered        = "delivered"
	handoffUnconfirmed      = "terminal_delivery_unconfirmed"
	handoffTargetChanged    = "target_changed"
	handoffInvalidTarget    = "invalid_target"
	handoffAuthorityChanged = "authority_changed"
	handoffRoundExhausted   = "round_limit_exhausted"
)

var (
	errReviewTargetChanged    = errors.New("PR ownership, head, or open state changed")
	errReviewTargetUnobserved = errors.New("PR is awaiting a verified claim")
)

func (s *Service) nativeTarget(ctx context.Context, run domain.ReviewRun) (domain.PullRequest, error) {
	store, ok := s.store.(nativeReviewStore)
	if !ok {
		return domain.PullRequest{}, errors.New("native review persistence unavailable")
	}
	pr, found, err := store.GetPR(ctx, run.PRURL)
	if err != nil {
		return domain.PullRequest{}, err
	}
	if !found {
		return domain.PullRequest{}, errReviewTargetUnobserved
	}
	u, err := url.Parse(pr.URL)
	owner, repo := githubOwnerRepoFromPRURL(pr.URL)
	if err != nil || pr.URL != run.PRURL || pr.SessionID != run.SessionID || pr.Merged || pr.Closed ||
		!strings.EqualFold(pr.HeadSHA, run.TargetSHA) || (pr.Provider != "" && pr.Provider != "github") ||
		(pr.Host != "" && !strings.EqualFold(pr.Host, u.Hostname())) ||
		(pr.Repo != "" && !strings.EqualFold(pr.Repo, owner+"/"+repo)) {
		return domain.PullRequest{}, errReviewTargetChanged
	}
	return pr, nil
}

func (s *Service) submitNative(ctx context.Context, run domain.ReviewRun, verdict domain.ReviewVerdict, event, body string, comments []githubreview.Comment) (domain.ReviewRun, error) {
	fingerprint := nativeReviewRequestFingerprint(run, verdict, event, body, comments)
	if run.Status == domain.ReviewRunComplete || run.Status == domain.ReviewRunDelivered {
		if run.GithubReviewRequestFingerprint == "" {
			return domain.ReviewRun{}, fmt.Errorf("%w: review run %q has no stored request fingerprint", ErrInvalid, run.ID)
		}
		if run.GithubReviewRequestFingerprint != fingerprint || run.Verdict != verdict || run.Body != body {
			return domain.ReviewRun{}, fmt.Errorf("%w: review run %q already recorded a different native review request", ErrInvalid, run.ID)
		}
		return run, nil
	}
	if run.Status != domain.ReviewRunRunning {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q is not running", errRunSuperseded, run.ID)
	}
	if run.GithubReviewRequestFingerprint != "" && run.GithubReviewRequestFingerprint != fingerprint {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q already claimed a different native review request", ErrConflict, run.ID)
	}
	store, ok := s.store.(nativeReviewStore)
	if !ok {
		return domain.ReviewRun{}, errors.New("native review persistence unavailable")
	}
	session, found, err := s.store.GetSession(ctx, run.SessionID)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !found || session.IsTerminated {
		return domain.ReviewRun{}, fmt.Errorf("%w: worker session %q is unavailable", ErrNotFound, run.SessionID)
	}
	pr, err := s.nativeTarget(ctx, run)
	if err != nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	request := githubreview.Request{RunID: run.ID, PRURL: run.PRURL, ExpectedHeadSHA: run.TargetSHA,
		PRAuthor: pr.Author, Event: event, Body: body, Comments: comments}
	target, err := s.nativeReviewer.Validate(ctx, request)
	if err != nil {
		if nativeTargetInvalid(err) {
			return domain.ReviewRun{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return domain.ReviewRun{}, err
	}
	encoded, err := json.Marshal(comments)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	run.Status, run.Verdict, run.Body = domain.ReviewRunComplete, verdict, body
	run.AutoInjectReview = session.AutoInjectReview
	run.GithubReviewState = domain.GithubReviewStatePending
	run.GithubReviewRequestFingerprint = fingerprint
	run.GithubReviewEvent, run.GithubReviewComments = event, string(encoded)
	run.GithubReviewExpectedActor, run.GithubReviewPRAuthor = target.Reviewer, target.Author
	run.WorkerHandoff = handoffNotRequired
	if verdict == domain.VerdictChangesRequested {
		run.WorkerHandoff = handoffDisabled
		if run.AutoInjectReview {
			run.WorkerHandoff = handoffPending
		}
	}
	committed, err := store.CommitNativeReviewVerdict(ctx, run)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !committed {
		current, found, err := s.store.GetReviewRun(ctx, run.ID)
		if err != nil {
			return domain.ReviewRun{}, err
		}
		if !found || current.Status != domain.ReviewRunRunning {
			return domain.ReviewRun{}, fmt.Errorf("%w: review run %q is no longer running", errRunSuperseded, run.ID)
		}
		return domain.ReviewRun{}, fmt.Errorf("%w: PR target changed before commit", ErrConflict)
	}
	s.reviewCommitted(ctx, run)
	s.emitReviewNotification(ctx, run)
	// A sweep also resumes both steps after a crash or a caller disconnect.
	// Attempt the handoff first so a slow GitHub write cannot delay this worker.
	if err := s.reconcileHandoff(ctx, store, &run); err != nil {
		slog.Warn("native review handoff deferred", "run", run.ID, "error", err)
	}
	if err := s.reconcilePublication(ctx, store, &run); err != nil {
		slog.Warn("native review publication deferred", "run", run.ID, "error", err)
	}
	return run, nil
}

func nativeTargetInvalid(err error) bool {
	return errors.Is(err, githubreview.ErrInvalidRequest) || errors.Is(err, githubreview.ErrRepositoryForbidden) ||
		errors.Is(err, githubreview.ErrSameActor) || errors.Is(err, githubreview.ErrUnverifiedActor) ||
		errors.Is(err, githubreview.ErrStaleHead) || errors.Is(err, githubreview.ErrClosedPR)
}

func (s *Service) strictFeedback(ctx context.Context, run domain.ReviewRun) (string, error) {
	if run.AssessmentAuthority == nil || s.policyAuthority == nil {
		return "", reviewauthority.ErrMissing
	}
	pin, err := s.policyAuthority.RevalidateRun(ctx, run.ID)
	if err != nil {
		return "", err
	}
	policyPin, err := run.AssessmentAuthority.Policy.Pin()
	if err != nil {
		return "", err
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(run.AssessmentAuthority.Acceptance)
	if err != nil {
		return "", err
	}
	if run.StrictPlanDigest == "" || run.AssessmentAuthority.PlanDigest != run.StrictPlanDigest ||
		pin.RunID != run.ID || pin.PRURL != run.PRURL || pin.TargetSHA != run.TargetSHA ||
		pin.PolicyDigest != policyPin.Digest || pin.AcceptanceDigest != acceptanceDigest {
		return "", reviewauthority.ErrStale
	}
	reader, ok := s.store.(interface {
		FullReviewFeedback(context.Context, domain.ReviewRun) (string, error)
	})
	if !ok {
		return "", ErrInvalid
	}
	return reader.FullReviewFeedback(ctx, run)
}

// completeStrictReviewIdentity resolves the provider actor identities before
// the atomic reducer commit. Validate is read-only; the sealed record carries
// those verified identities into the same transaction as the verdict/debit.
func (s *Service) completeStrictReviewIdentity(ctx context.Context, qualification *reviewcore.FullQualification) error {
	if qualification == nil || s.nativeReviewer == nil {
		return fmt.Errorf("%w: native review authority is unavailable", ErrInvalid)
	}
	pr, err := s.nativeTarget(ctx, qualification.Run)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	request := githubreview.Request{RunID: qualification.Run.ID, PRURL: qualification.Run.PRURL,
		PRAuthor: pr.Author, ExpectedHeadSHA: qualification.Run.TargetSHA, Event: githubreview.EventApprove}
	target, err := s.nativeReviewer.Validate(ctx, request)
	if err != nil {
		if nativeTargetInvalid(err) {
			return fmt.Errorf("%w: validate strict review target: %w", ErrInvalid, err)
		}
		return fmt.Errorf("validate strict review target: %w", err)
	}
	if strings.TrimSpace(target.Author) == "" || strings.TrimSpace(target.Reviewer) == "" {
		return fmt.Errorf("%w: provider returned incomplete strict review actor identities", ErrInvalid)
	}
	qualification.Record.Author = target.Author
	qualification.Record.Reviewer = target.Reviewer
	qualification.Record = reviewledger.SealFullRecord(qualification.Record)
	return nil
}

func (s *Service) publicationRequest(ctx context.Context, run domain.ReviewRun, pr domain.PullRequest) (githubreview.Request, error) {
	req := githubreview.Request{RunID: run.ID, PRURL: run.PRURL, ExpectedHeadSHA: run.TargetSHA, PRAuthor: pr.Author,
		ExpectedReviewer: run.GithubReviewExpectedActor, ExpectedAuthor: run.GithubReviewPRAuthor,
		Event: run.GithubReviewEvent, Body: run.Body}
	if run.StrictPlanDigest != "" {
		_, err := s.strictFeedback(ctx, run)
		return req, err
	}
	if run.GithubReviewEvent == "" {
		// Pre-upgrade degraded runs have their summary but no exact publication
		// payload. Revalidate before delivering the saved findings.
		req.Event = githubreview.EventRequestChanges
		return req, nil
	}
	if err := json.Unmarshal([]byte(run.GithubReviewComments), &req.Comments); err != nil {
		return req, fmt.Errorf("%w: persisted review comments are invalid", githubreview.ErrInvalidRequest)
	}
	if nativeReviewRequestFingerprint(run, run.Verdict, req.Event, req.Body, req.Comments) != run.GithubReviewRequestFingerprint {
		return req, githubreview.ErrInvalidRequest
	}
	return req, nil
}

func (s *Service) reconcilePublication(ctx context.Context, store nativeReviewStore, run *domain.ReviewRun) error {
	if run.GithubReviewEvent == "" || (run.GithubReviewState != domain.GithubReviewStatePending && run.GithubReviewState != domain.GithubReviewStateDegraded) {
		return nil
	}
	pr, err := s.nativeTarget(ctx, *run)
	if errors.Is(err, errReviewTargetUnobserved) {
		return nil
	}
	if err != nil && !errors.Is(err, errReviewTargetChanged) {
		return err
	}
	var result githubreview.Result
	if err == nil {
		var req githubreview.Request
		req, err = s.publicationRequest(ctx, *run, pr)
		if err == nil {
			req.BeforePost = func(ctx context.Context) error {
				if run.StrictPlanDigest != "" {
					if _, err := s.strictFeedback(ctx, *run); err != nil {
						return err
					}
				}
				_, err := s.nativeTarget(ctx, *run)
				return err
			}
			result, err = s.nativeReviewer.Submit(ctx, req)
		}
	}
	next := *run
	if err == nil {
		next.GithubReviewID, next.GithubReviewState = result.ID, result.State
		next.GithubReviewAuthor, next.GithubReviewCommitSHA = result.Author, result.CommitSHA
		next.GithubReviewError = ""
	} else {
		next.GithubReviewState = domain.GithubReviewStateDegraded
		next.GithubReviewError = "GitHub review publication failed. AO will retry."
		switch {
		case errors.Is(err, errReviewTargetChanged), nativeTargetInvalid(err):
			next.GithubReviewState = domain.GithubReviewStateBlocked
			next.GithubReviewError = "GitHub review publication blocked by PR identity, ownership, or head verification."
		case strictAuthorityInvalid(err):
			next.GithubReviewState = domain.GithubReviewStateBlocked
			next.GithubReviewError = "GitHub review publication blocked because the owner policy authority changed."
		case errors.Is(err, githubreview.ErrConflictingRetry):
			next.GithubReviewState = domain.GithubReviewStateBlocked
			next.GithubReviewError = "GitHub already has a conflicting review for this run."
		case errors.Is(err, githubreview.ErrProviderRejected):
			next.GithubReviewState = domain.GithubReviewStateBlocked
			next.GithubReviewError = "GitHub rejected the requested review or its inline anchors."
		}
	}
	if next.GithubReviewState == run.GithubReviewState && next.GithubReviewError == run.GithubReviewError {
		return nil
	}
	if err := store.UpdateNativeReviewPublication(ctx, next); err != nil {
		return err
	}
	*run = next
	if next.GithubReviewID != "" && s.reviewRefresher != nil {
		s.reviewRefresher.RequestReviewRefresh(run.PRURL)
	}
	return nil
}

func (s *Service) reconcileHandoff(ctx context.Context, store nativeReviewStore, run *domain.ReviewRun) error {
	if s.handoff == nil || run.Verdict != domain.VerdictChangesRequested || !run.AutoInjectReview ||
		run.DeliveredAt != nil || run.Status != domain.ReviewRunComplete {
		return nil
	}
	switch run.WorkerHandoff {
	case handoffDelivered, handoffUnconfirmed, handoffTargetChanged, handoffInvalidTarget, handoffAuthorityChanged, handoffDisabled:
		return nil
	}
	setState := func(ctx context.Context, next string, requireCurrentHead bool) (bool, error) {
		updated, err := store.UpdateNativeReviewHandoff(ctx, run.ID, run.WorkerHandoff, next, requireCurrentHead)
		if err == nil && updated {
			run.WorkerHandoff = next
			if next == handoffDelivered {
				now := s.clock()
				run.DeliveredAt = &now
			}
		}
		return updated, err
	}
	if run.TriggerSource == domain.ReviewTriggerAuto {
		if budgetReader, ok := s.store.(interface {
			GetStoredAutoReviewRoundBudget(context.Context, string, string) (domain.AutoReviewRoundBudget, error)
		}); ok {
			budget, err := budgetReader.GetStoredAutoReviewRoundBudget(ctx, run.PRURL, run.TargetSHA)
			if err != nil {
				return err
			}
			if budget.NeedsHuman {
				_, err := setState(ctx, handoffRoundExhausted, false)
				return err
			}
		}
	}
	pr, err := s.nativeTarget(ctx, *run)
	if errors.Is(err, errReviewTargetChanged) {
		_, err = setState(ctx, handoffTargetChanged, false)
		return err
	}
	if errors.Is(err, errReviewTargetUnobserved) {
		_, err = setState(ctx, "target_unverified", false)
		return err
	}
	if err != nil {
		return err
	}
	req, err := s.publicationRequest(ctx, *run, pr)
	if err == nil {
		_, err = s.nativeReviewer.Validate(ctx, req)
	}
	if err != nil {
		state := "target_unverified"
		if nativeTargetInvalid(err) {
			state = handoffInvalidTarget
		} else if strictAuthorityInvalid(err) {
			state = handoffAuthorityChanged
		}
		_, err = setState(ctx, state, false)
		return err
	}
	feedback := run.Body
	if run.StrictPlanDigest != "" {
		feedback, err = s.strictFeedback(ctx, *run)
		if err != nil || feedback == "" {
			return ErrInvalid
		}
	}
	var message strings.Builder
	fmt.Fprintf(&message, "[AO review] Changes requested for %s at %s. Verify the PR is still open at this head before applying the required changes. Push the fix for re-review. The final merge decision is human-owned.\n\n%s",
		run.PRURL, run.TargetSHA, domain.SanitizeControlChars(feedback))
	for _, comment := range req.Comments {
		fmt.Fprintf(&message, "\n\n%s:%d (%s)\n%s", domain.SanitizeControlChars(comment.Path),
			comment.Line, comment.Side, domain.SanitizeControlChars(comment.Body))
	}
	state, err := s.handoff(ctx, *run, message.String(), func(ctx context.Context, terminal bool) error {
		if run.StrictPlanDigest != "" {
			if _, err := s.strictFeedback(ctx, *run); err != nil {
				return err
			}
		}
		next := run.WorkerHandoff
		if terminal {
			next = handoffUnconfirmed
		}
		admitted, err := setState(ctx, next, true)
		if err == nil && !admitted {
			return errReviewTargetChanged
		}
		return err
	})
	if errors.Is(err, errReviewTargetChanged) {
		state = handoffTargetChanged
	} else if err != nil && run.WorkerHandoff == handoffUnconfirmed {
		// A raw terminal write has no durable acknowledgement. Preserve the
		// fence after ambiguous delivery so recovery cannot submit twice.
		return err
	} else if err != nil || state == "" {
		state = "delivery_deferred"
	}
	_, saveErr := setState(ctx, state, false)
	return errors.Join(err, saveErr)
}

func strictAuthorityInvalid(err error) bool {
	return errors.Is(err, reviewauthority.ErrInvalid) || errors.Is(err, reviewauthority.ErrMissing) ||
		errors.Is(err, reviewauthority.ErrRevoked) || errors.Is(err, reviewauthority.ErrStale)
}

// ReconcileNativeReviews replays only persisted side effects. It never starts a
// reviewer. Reload each run under the same lock as submissions.
func (s *Service) ReconcileNativeReviews(ctx context.Context, publication bool) error {
	store, ok := s.store.(nativeReviewStore)
	if !ok || s.nativeReviewer == nil {
		return nil
	}
	list, reconcile := store.ListPendingNativeReviewHandoffs, s.reconcileHandoff
	if publication {
		list, reconcile = store.ListPendingNativeReviewPublications, s.reconcilePublication
	}
	runs, err := list(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		unlock := s.lockSubmission(run.ID)
		current, found, err := s.store.GetReviewRun(ctx, run.ID)
		if err == nil && found {
			attemptCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			strictPublication := publication && current.StrictPlanDigest != ""
			if strictPublication && current.WorkerHandoff == handoffPending {
				err = s.reconcileHandoff(attemptCtx, store, &current)
			}
			// Pending means no attempt or durable deferral was recorded.
			if err == nil && (!strictPublication || current.WorkerHandoff != handoffPending) {
				err = reconcile(attemptCtx, store, &current)
			}
			cancel()
		}
		unlock()
		if err != nil && ctx.Err() == nil {
			slog.Warn("native review reconciliation deferred", "run", run.ID, "publication", publication, "error", err)
		}
	}
	return nil
}
