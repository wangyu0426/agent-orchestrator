package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/githubreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const handoffFixtureHead = "325af8d585ae8c00a1eebc57905c15d845367c2f"
const handoffFixturePR = "https://github.com/acme/example/pull/277"

type nativeReviewFixture struct {
	validate func(context.Context, githubreview.Request) (githubreview.Target, error)
	publish  func(context.Context, githubreview.Request) (githubreview.Result, error)
}

func (f nativeReviewFixture) Validate(ctx context.Context, r githubreview.Request) (githubreview.Target, error) {
	if f.validate != nil {
		return f.validate(ctx, r)
	}
	return githubreview.Target{Author: "yu-ao-worker[bot]", Reviewer: "ao-reviewer[bot]"}, nil
}

func (f nativeReviewFixture) Submit(ctx context.Context, r githubreview.Request) (githubreview.Result, error) {
	if err := r.BeforePost(ctx); err != nil {
		return githubreview.Result{}, err
	}
	if f.publish != nil {
		return f.publish(ctx, r)
	}
	state := domain.GithubReviewStateChangesRequested
	if r.Event == githubreview.EventApprove {
		state = domain.GithubReviewStateApproved
	}
	return githubreview.Result{ID: "27701", Author: "ao-reviewer[bot]", CommitSHA: r.ExpectedHeadSHA, State: state}, nil
}

type nativeReviewDB struct {
	*sqlite.Store
	dir           string
	worker, other domain.SessionRecord
	run           domain.ReviewRun
	pr            domain.PullRequest
}

func seedNativeReview(t *testing.T, autoInject bool) *nativeReviewDB {
	return seedNativeReviewWithSource(t, autoInject, domain.ReviewTriggerManual, 0)
}

func seedNativeReviewWithSource(t *testing.T, autoInject bool, source domain.ReviewTriggerSource, roundLimit int) *nativeReviewDB {
	t.Helper()
	ctx := context.Background()
	db := &nativeReviewDB{dir: t.TempDir()}
	store, err := sqlitetest.Open(db.dir)
	require.NoError(t, err)
	db.Store = store
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	now := time.Now().UTC()
	require.NoError(t, db.UpsertProject(ctx, domain.ProjectRecord{ID: "test", Path: db.dir, RegisteredAt: now}))
	session := domain.SessionRecord{ProjectID: "test", Kind: domain.KindWorker, Harness: domain.HarnessCodex,
		Activity: domain.Activity{State: domain.ActivityIdle}, AutoInjectReview: autoInject, CreatedAt: now, UpdatedAt: now}
	db.worker, err = db.CreateSession(ctx, session)
	require.NoError(t, err)
	db.other, err = db.CreateSession(ctx, session)
	require.NoError(t, err)

	db.pr = domain.PullRequest{URL: handoffFixturePR, Number: 277, SessionID: db.worker.ID,
		Provider: "github", Host: "github.com", Repo: "acme/example", HeadSHA: handoffFixtureHead, Author: "yu-ao-worker", UpdatedAt: now}
	// This exercises the same store transaction as explicit claim, without any
	// reliance on the observer's automatic discovery.
	db.claim(t, db.pr)
	reviewer := domain.Review{ID: "reviewer", SessionID: db.worker.ID, ProjectID: db.worker.ProjectID,
		PRURL: handoffFixturePR, Harness: domain.ReviewerCodex, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.UpsertReview(ctx, reviewer))
	db.run = domain.ReviewRun{ID: "d48f364b-39fc-4d9e-853c-e88c3aa739c2", ReviewID: reviewer.ID, SessionID: db.worker.ID,
		Harness: reviewer.Harness, TriggerSource: source, PRURL: handoffFixturePR, TargetSHA: handoffFixtureHead, Status: domain.ReviewRunRunning, CreatedAt: now}
	db.run.EvidencePlan = reviewEvidenceFixture(db.run)
	if source == domain.ReviewTriggerAuto {
		_, admitted, reason, err := db.TryInsertAutomaticReviewRun(ctx, db.run, roundLimit, "project")
		require.NoError(t, err)
		require.True(t, admitted, "automatic test run was not admitted: %s", reason)
	} else {
		require.NoError(t, db.InsertReviewRun(ctx, db.run))
	}
	return db
}

func (db *nativeReviewDB) claim(t *testing.T, pr domain.PullRequest) {
	t.Helper()
	_, err := db.ClaimPR(context.Background(), pr, nil, nil, nil, nil, ports.ReviewWritePreserve, true)
	require.NoError(t, err)
}

func (db *nativeReviewDB) restart(t *testing.T) {
	t.Helper()
	require.NoError(t, db.Close())
	store, err := sqlite.OpenPreMigrated(db.dir)
	require.NoError(t, err)
	db.Store = store
}

func (db *nativeReviewDB) state(t *testing.T) domain.ReviewRun {
	t.Helper()
	run, ok, err := db.GetReviewRun(context.Background(), db.run.ID)
	require.NoError(t, err)
	require.True(t, ok)
	return run
}

func (db *nativeReviewDB) changes() SubmittedReview {
	return SubmittedReview{RunID: db.run.ID, Verdict: domain.VerdictChangesRequested, Event: githubreview.EventRequestChanges,
		Body:     "Pause impact animation and suppress the WebGL-loss fallback.",
		Comments: []githubreview.Comment{{Path: "impact.ts", Line: 277, Side: "RIGHT", Body: "Pause this animation."}}}
}

func TestNativeReviewHandoffSurvivesFailedPublicationAndRestart(t *testing.T) {
	ctx := context.Background()
	db := seedNativeReview(t, true)
	req := db.changes()
	publishCalls, deliveries := 0, 0
	provider := nativeReviewFixture{publish: func(_ context.Context, r githubreview.Request) (githubreview.Result, error) {
		publishCalls++
		require.Equal(t, githubreview.EventRequestChanges, r.Event)
		require.Equal(t, req.Comments, r.Comments)
		require.Equal(t, "yu-ao-worker", r.PRAuthor)
		require.Equal(t, "yu-ao-worker[bot]", r.ExpectedAuthor)
		require.Equal(t, handoffFixtureHead, r.ExpectedHeadSHA)
		require.Equal(t, domain.VerdictChangesRequested, db.state(t).Verdict)
		if publishCalls == 1 {
			require.Equal(t, 1, deliveries, "Handoff has its own delivery path")
			return githubreview.Result{}, fmt.Errorf("temporary GitHub outage: %w", githubreview.ErrPrePostFailure)
		}
		return githubreview.Result{ID: "27701", State: domain.GithubReviewStateChangesRequested,
			Author: "ao-reviewer[bot]", CommitSHA: r.ExpectedHeadSHA}, nil
	}}
	handoff := func(ctx context.Context, run domain.ReviewRun, message string, admit func(context.Context, bool) error) (string, error) {
		require.Equal(t, db.worker.ID, run.SessionID)
		require.Contains(t, message, req.Body)
		require.Contains(t, message, "impact.ts:277 (RIGHT)")
		require.Equal(t, domain.GithubReviewStatePending, db.state(t).GithubReviewState)
		require.NoError(t, admit(ctx, false))
		deliveries++
		return handoffDelivered, nil
	}
	svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(provider), WithNativeReviewHandoff(handoff))
	runs, err := svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{req})
	require.NoError(t, err)
	require.Equal(t, domain.GithubReviewStateDegraded, runs[0].GithubReviewState)
	require.Equal(t, handoffDelivered, runs[0].WorkerHandoff)
	require.NotNil(t, db.state(t).DeliveredAt)

	db.restart(t)
	svc = newTestService(nil, db.Store, WithNativeReviewSubmitter(provider), WithNativeReviewHandoff(handoff))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, false))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, true))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, true))
	_, err = svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{req})
	require.NoError(t, err)
	req.Comments[0].Body = "Different retry payload."
	_, err = svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{req})
	require.ErrorIs(t, err, ErrInvalid)
	require.Equal(t, 2, publishCalls)
	require.Equal(t, 1, deliveries)
	require.Equal(t, "27701", db.state(t).GithubReviewID)
}

func TestNativeReviewRecoveryChecksTargetAndWorkerPolicy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*nativeReviewDB, *domain.PullRequest)
		first, want string
		valid       bool
	}{
		{name: "worker quota cleared", first: "worker_quota", want: handoffDelivered, valid: true},
		{name: "worker paused", first: "worker_paused", want: handoffDelivered, valid: true},
		{name: "head advanced", change: func(_ *nativeReviewDB, pr *domain.PullRequest) { pr.HeadSHA = strings.Repeat("b", 40) }, want: handoffTargetChanged},
		{name: "closed", change: func(_ *nativeReviewDB, pr *domain.PullRequest) { pr.Closed = true }, want: handoffTargetChanged},
		{name: "merged", change: func(_ *nativeReviewDB, pr *domain.PullRequest) { pr.Merged = true }, want: handoffTargetChanged},
		{name: "manual takeover", change: func(db *nativeReviewDB, pr *domain.PullRequest) { pr.SessionID = db.other.ID }, want: handoffTargetChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := seedNativeReview(t, true)
			provider := nativeReviewFixture{publish: func(context.Context, githubreview.Request) (githubreview.Result, error) {
				return githubreview.Result{}, githubreview.ErrReviewLookupUncertain
			}}
			svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(provider), WithNativeReviewHandoff(
				func(context.Context, domain.ReviewRun, string, func(context.Context, bool) error) (string, error) {
					if tc.first == "" {
						return handoffPending, nil
					}
					return tc.first, nil
				}))
			_, err := svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{db.changes()})
			require.NoError(t, err)
			if tc.change != nil {
				pr := db.pr
				tc.change(db, &pr)
				db.claim(t, pr)
			} else {
				require.Equal(t, tc.first, db.state(t).WorkerHandoff)
			}

			db.restart(t)
			deliveries := 0
			svc = newTestService(nil, db.Store, WithNativeReviewSubmitter(nativeReviewFixture{}), WithNativeReviewHandoff(
				func(ctx context.Context, run domain.ReviewRun, _ string, admit func(context.Context, bool) error) (string, error) {
					require.Equal(t, db.worker.ID, run.SessionID)
					require.NoError(t, admit(ctx, false))
					deliveries++
					return handoffDelivered, nil
				}))
			require.NoError(t, svc.ReconcileNativeReviews(ctx, false))
			require.NoError(t, svc.ReconcileNativeReviews(ctx, true))
			run := db.state(t)
			require.Equal(t, tc.want, run.WorkerHandoff)
			if tc.valid {
				require.Equal(t, 1, deliveries)
				require.Equal(t, domain.GithubReviewStateChangesRequested, run.GithubReviewState)
			} else {
				require.Zero(t, deliveries)
				require.Equal(t, domain.GithubReviewStateBlocked, run.GithubReviewState)
			}
		})
	}
}

func TestNativeReviewInvalidResultAndApprovalNeverResumeWorker(t *testing.T) {
	for _, tc := range []struct {
		name        string
		validation  error
		change      func(*SubmittedReview)
		submitError error
		handoff     string
	}{
		{name: "unknown actor", validation: githubreview.ErrUnverifiedActor, submitError: ErrInvalid},
		{name: "wrong repo grant", validation: githubreview.ErrRepositoryForbidden, submitError: ErrInvalid},
		{name: "self review", validation: githubreview.ErrSameActor, submitError: ErrInvalid},
		{name: "advanced provider head", validation: githubreview.ErrStaleHead, submitError: ErrInvalid},
		{name: "invalid verdict", change: func(r *SubmittedReview) { r.Verdict = "something_else" }, submitError: ErrInvalid},
		{name: "invalid event", change: func(r *SubmittedReview) { r.Event = githubreview.EventApprove }, submitError: ErrInvalid},
		{name: "approval", change: func(r *SubmittedReview) { r.Verdict, r.Event = domain.VerdictApproved, githubreview.EventApprove }, handoff: handoffNotRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := seedNativeReview(t, true)
			provider := nativeReviewFixture{}
			if tc.validation != nil {
				provider.validate = func(context.Context, githubreview.Request) (githubreview.Target, error) {
					return githubreview.Target{}, tc.validation
				}
			}
			svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(provider), WithNativeReviewHandoff(
				func(context.Context, domain.ReviewRun, string, func(context.Context, bool) error) (string, error) {
					t.Fatal("invalid result or approval reached worker")
					return "", nil
				}))
			req := db.changes()
			if tc.change != nil {
				tc.change(&req)
			}
			_, err := svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{req})
			require.True(t, errors.Is(err, tc.submitError), "submitted: %v", err)
			require.NoError(t, svc.ReconcileNativeReviews(ctx, false))
			run := db.state(t)
			require.Equal(t, tc.handoff, run.WorkerHandoff)
			if tc.submitError != nil {
				require.Empty(t, run.Verdict)
				require.Empty(t, run.GithubReviewState)
			} else {
				require.Equal(t, domain.VerdictApproved, run.Verdict)
				require.Equal(t, domain.GithubReviewStateApproved, run.GithubReviewState)
				pr, _, err := db.GetPR(ctx, handoffFixturePR)
				require.NoError(t, err)
				require.False(t, pr.Merged)
			}
		})
	}
}

func TestNativeTerminalReviewReservationSurvivesAmbiguousWrite(t *testing.T) {
	ctx := context.Background()
	db := seedNativeReview(t, true)
	writes := 0
	handoff := func(ctx context.Context, _ domain.ReviewRun, _ string, admit func(context.Context, bool) error) (string, error) {
		require.NoError(t, admit(ctx, true))
		writes++
		return "", errors.New("terminal write acknowledgement lost")
	}
	svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(nativeReviewFixture{}), WithNativeReviewHandoff(handoff))
	_, err := svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{db.changes()})
	require.NoError(t, err)
	require.Equal(t, handoffUnconfirmed, db.state(t).WorkerHandoff)
	db.restart(t)
	svc = newTestService(nil, db.Store, WithNativeReviewSubmitter(nativeReviewFixture{}), WithNativeReviewHandoff(handoff))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, false))
	require.Equal(t, 1, writes)
}

func TestNativeReviewRecoversLegacyDegradedVerdictWithoutInventingPayload(t *testing.T) {
	ctx := context.Background()
	db := seedNativeReview(t, true)
	updated, err := db.UpdateReviewRunOutcome(ctx, db.run.ID, domain.ReviewRunComplete, domain.VerdictChangesRequested,
		db.changes().Body, "", domain.GithubReviewStateDegraded, "", "", `github review: provider response did not match the requested review: stored PR author "yu-ao-worker" no longer matches provider author "yu-ao-worker[bot]"`, "legacy-fingerprint", true)
	require.NoError(t, err)
	require.True(t, updated)
	svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(nativeReviewFixture{publish: func(context.Context, githubreview.Request) (githubreview.Result, error) {
		t.Fatal("legacy inline payload was never saved")
		return githubreview.Result{}, nil
	}}), WithNativeReviewHandoff(func(ctx context.Context, _ domain.ReviewRun, message string, admit func(context.Context, bool) error) (string, error) {
		require.Contains(t, message, db.changes().Body)
		require.NoError(t, admit(ctx, false))
		return handoffDelivered, nil
	}))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, false))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, true))
	require.Equal(t, handoffDelivered, db.state(t).WorkerHandoff)
	require.Equal(t, domain.GithubReviewStateDegraded, db.state(t).GithubReviewState)
}

func TestNativeReviewCancellationWinsBeforeVerdictCommit(t *testing.T) {
	ctx := context.Background()
	db := seedNativeReview(t, true)
	provider := nativeReviewFixture{
		validate: func(ctx context.Context, _ githubreview.Request) (githubreview.Target, error) {
			cancelled, err := db.UpdateReviewRunResult(ctx, db.run.ID, domain.ReviewRunCancelled, "", "cancelled", "", false)
			require.NoError(t, err)
			require.True(t, cancelled)
			return githubreview.Target{Author: "yu-ao-worker[bot]", Reviewer: "ao-reviewer[bot]"}, nil
		},
		publish: func(context.Context, githubreview.Request) (githubreview.Result, error) {
			t.Fatal("cancelled verdict caused a provider mutation")
			return githubreview.Result{}, nil
		},
	}
	svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(provider))
	_, err := svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{db.changes()})
	require.ErrorIs(t, err, ErrInvalid)
	require.Equal(t, domain.ReviewRunCancelled, db.state(t).Status)
	require.Empty(t, db.state(t).Verdict)
}

func TestNativeReviewReplaysPendingSideEffectsAfterCrash(t *testing.T) {
	ctx := context.Background()
	db := seedNativeReview(t, true)
	run := db.run
	req := db.changes()
	run.Verdict, run.Body = req.Verdict, req.Body
	run.GithubReviewExpectedActor, run.GithubReviewPRAuthor = "ao-reviewer[bot]", "yu-ao-worker[bot]"
	run.GithubReviewEvent = req.Event
	run.GithubReviewComments = `[{"path":"impact.ts","line":277,"side":"RIGHT","body":"Pause this animation."}]`
	run.GithubReviewRequestFingerprint = nativeReviewRequestFingerprint(run, req.Verdict, req.Event, req.Body, req.Comments)
	run.AutoInjectReview, run.WorkerHandoff = true, handoffPending

	committed, err := db.CommitNativeReviewVerdict(ctx, run)
	require.NoError(t, err)
	require.True(t, committed)
	db.restart(t)

	svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(nativeReviewFixture{}), WithNativeReviewHandoff(
		func(ctx context.Context, run domain.ReviewRun, message string, admit func(context.Context, bool) error) (string, error) {
			require.Equal(t, db.worker.ID, run.SessionID)
			require.Contains(t, message, "Pause this animation.")
			require.NoError(t, admit(ctx, false))
			return handoffDelivered, nil
		}))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, true))
	require.NoError(t, svc.ReconcileNativeReviews(ctx, false))
	require.Equal(t, handoffDelivered, db.state(t).WorkerHandoff)
	require.Equal(t, domain.GithubReviewStateChangesRequested, db.state(t).GithubReviewState)
}

func TestAuthorizePRReviewRoundsRequiresTrackedPRAndRecordsOwnerReason(t *testing.T) {
	ctx := context.Background()
	db := seedNativeReview(t, true)
	service := newTestService(nil, db.Store, WithProjectDefaults(domain.ProjectDefaults{AutoReviewRoundLimit: 3}))
	limit := 5
	reason := "Owner approved two additional review rounds for unresolved findings"
	budget, err := service.AuthorizePRReviewRounds(ctx, db.worker.ID, handoffFixturePR, &limit, reason)
	require.NoError(t, err)
	require.Equal(t, 0, budget.RoundsUsed)
	require.Equal(t, 5, budget.EffectiveLimit)
	require.Equal(t, "pull_request", budget.LimitSource)
	require.Equal(t, reason, budget.LatestAuthorizationReason)

	_, err = service.AuthorizePRReviewRounds(ctx, db.other.ID, handoffFixturePR, &limit, reason)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = service.AuthorizePRReviewRounds(ctx, db.worker.ID, handoffFixturePR, nil, " ")
	require.ErrorIs(t, err, ErrInvalid)
}

func TestExhaustedAutomaticVerdictKeepsNativeReviewButSkipsWorkerHandoff(t *testing.T) {
	ctx := context.Background()
	db := seedNativeReviewWithSource(t, true, domain.ReviewTriggerAuto, 1)
	deliveries := 0
	svc := newTestService(nil, db.Store, WithNativeReviewSubmitter(nativeReviewFixture{}), WithNativeReviewHandoff(
		func(context.Context, domain.ReviewRun, string, func(context.Context, bool) error) (string, error) {
			deliveries++
			return handoffDelivered, nil
		}))
	runs, err := svc.SubmitMany(ctx, db.worker.ID, []SubmittedReview{db.changes()})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, domain.GithubReviewStateChangesRequested, runs[0].GithubReviewState)
	require.Equal(t, handoffRoundExhausted, runs[0].WorkerHandoff)
	require.Zero(t, deliveries)

	budget, err := db.GetStoredAutoReviewRoundBudget(ctx, handoffFixturePR, handoffFixtureHead)
	require.NoError(t, err)
	require.Equal(t, 1, budget.RoundsUsed)
	require.True(t, budget.NeedsHuman)
}
