package scm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/autoreview"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Model real conditional requests: an acknowledged ETag returns 304, and an
// incremental cursor excludes PRs last updated before it.
type discoveryRecoveryProvider struct {
	*fakeProvider
	listedAfter []time.Time
	guardETags  []string
}

func (p *discoveryRecoveryProvider) RepoPRListGuard(_ context.Context, _ ports.SCMRepo, etag string) (ports.SCMGuardResult, error) {
	p.guardETags = append(p.guardETags, etag)
	return ports.SCMGuardResult{ETag: "v2", NotModified: etag == "v2"}, nil
}

func (p *discoveryRecoveryProvider) ListPRsByRepo(ctx context.Context, repo ports.SCMRepo, after time.Time) ([]ports.SCMPRObservation, error) {
	p.listedAfter = append(p.listedAfter, after)
	prs, err := p.fakeProvider.ListPRsByRepo(ctx, repo, after)
	var out []ports.SCMPRObservation
	for _, pr := range prs {
		if after.IsZero() || !pr.UpdatedAtProvider.Before(after) {
			out = append(out, pr)
		}
	}
	return out, err
}

func TestPoll_IdentityRecoveryRetriesMissedDiscoveries(t *testing.T) {
	for _, initialETag := range []string{"", "v1", "v2"} {
		t.Run("initial ETag="+initialETag, func(t *testing.T) {
			store := testStoreWithSession()
			store.prs["p-1"] = []domain.PullRequest{knownPR(1)}
			now := time.Unix(1_800_000_000, 0).UTC()
			existing := testObs(1)
			existing.PR.Merged, existing.PR.State = true, "merged"
			missed := testObs(2)
			missed.PR.Author, missed.PR.HeadRepo = "alice", "o/r"
			missed.PR.UpdatedAtProvider = now.Add(-2 * time.Hour)
			provider := &discoveryRecoveryProvider{fakeProvider: &fakeProvider{
				identityErr:  errors.New("identity temporarily unavailable"),
				openPRs:      map[string][]ports.SCMPRObservation{prKey(testRepo, 0): {missed.PR}},
				observations: map[string]ports.SCMObservation{prKey(testRepo, 1): existing, prKey(testRepo, 2): missed},
			}}
			obs := New(provider, store, &fakeLifecycle{}, Config{Logger: quietSlog(), Clock: func() time.Time { return now }, ScopedIdentityResolver: provider})
			key := prKey(testRepo, 0)
			if initialETag != "" {
				obs.cacheSetString(obs.Cache.RepoPRListETag, &obs.Cache.repoOrder, key, initialETag)
				obs.Cache.LastSyncCursor[key] = now.Add(-time.Hour)
			}
			if err := obs.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(store.writes) == 0 || !store.writes[0].pr.Merged {
				t.Fatal("existing PR did not refresh during identity outage")
			}
			if obs.Cache.RepoPRListETag[key] != "" || !obs.Cache.LastSyncCursor[key].IsZero() {
				t.Fatal("successful existing PR refresh acknowledged incomplete discovery")
			}
			now = now.Add(time.Hour) // beyond the five-minute overlap
			provider.identityErr = nil
			provider.identity = ports.SCMIdentity{Login: "alice", Human: true}
			if err := obs.Poll(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(provider.listedAfter) != 1 || !provider.listedAfter[0].IsZero() || provider.guardETags[1] != "" {
				t.Fatalf("recovery did not retry full listing: cursors=%v etags=%v", provider.listedAfter, provider.guardETags)
			}
			found := false
			for _, write := range store.writes {
				if write.pr.Number == 2 {
					found = true
				}
			}
			if !found {
				t.Fatal("missed PR was not discovered after identity recovered")
			}
			if obs.Cache.RepoPRListETag[key] != "v2" || !obs.Cache.LastSyncCursor[key].Equal(now) {
				t.Fatal("successful recovery did not advance discovery cache")
			}
		})
	}
}

func TestPoll_ExistingAndExplicitAttachmentsStayStable(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.MustOpen(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "p", Path: t.TempDir(), RepoOriginURL: "https://github.com/o/r.git", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	owner, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "p", Kind: domain.KindWorker, Harness: domain.HarnessFake,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now},
		Metadata:  domain.SessionMetadata{Branch: "feat/root", WorkspacePath: t.TempDir()},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	// An older association no longer matches the owner's namespace. A second
	// session now exactly matches both branches; discovery must not take over.
	other := owner
	other.ID = ""
	other.Metadata.Branch = "renamed"
	other, err = store.CreateSession(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	pr := domain.PullRequest{URL: "https://github.com/o/r/pull/1", SessionID: owner.ID, Number: 1, Provider: "github", Host: "github.com", Repo: "o/r", SourceBranch: "feat/child", Author: "former-account", UpdatedAt: now}
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	pr.URL, pr.Number = "https://github.com/o/r/pull/2", 2
	pr.Author = "someone-else"
	if _, err := store.ClaimPR(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve, false); err != nil {
		t.Fatal(err)
	}
	for i, identity := range []ports.SCMIdentity{{Login: "original", Human: true}, {Login: "new-account", Human: true}, {}, {Login: "bot", Human: false}} {
		now = now.Add(time.Hour)
		provider := &fakeProvider{identity: identity, observations: map[string]ports.SCMObservation{}, openPRs: map[string][]ports.SCMPRObservation{}}
		for _, num := range []int{1, 2} {
			observed := testObs(num)
			observed.PR.SourceBranch, observed.PR.HeadRepo = "renamed", "o/r"
			observed.PR.Author = "new-account"
			observed.PR.Title = now.String()
			observed.Review.Decision = "approved"
			if i == 3 {
				observed.PR.Merged, observed.PR.State = true, "merged"
			}
			provider.observations[prKey(testRepo, num)] = observed
			if !observed.PR.Merged {
				provider.openPRs[prKey(testRepo, 0)] = append(provider.openPRs[prKey(testRepo, 0)], observed.PR)
			}
		}
		// Recreate the observer to prove ownership is durable, not cache state.
		obs := New(provider, store, nil, Config{Logger: quietSlog(), Clock: func() time.Time { return now }, ScopedIdentityResolver: provider})
		if err := obs.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := store.ListPRsBySession(ctx, owner.ID)
		if err != nil || len(got) != 2 {
			t.Fatalf("attachments changed: %+v, %v", got, err)
		}
		for _, attached := range got {
			if attached.SourceBranch != "renamed" || attached.CI != domain.CIPassing || attached.Merged != (i == 3) || attached.Title != now.String() || attached.Review != domain.ReviewApproved {
				t.Fatalf("existing attachment failed to refresh: %+v", attached)
			}
		}
		if got, err := store.ListPRsBySession(ctx, other.ID); err != nil || len(got) != 0 {
			t.Fatalf("attachment reassigned to matching session: %+v, %v", got, err)
		}
	}
}

type discoveryReviewTrigger func(context.Context, domain.SessionID, domain.ReviewerHarness) (reviewcore.TriggerResult, error)

func (f discoveryReviewTrigger) TriggerAuto(ctx context.Context, id domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	return f(ctx, id, harness)
}

func TestPoll_WorkerAppDiscoveryReconcilesAfterUpgrade(t *testing.T) {
	const actor = "yu-ao-worker[bot]"
	ctx := context.Background()
	store := sqlitetest.MustOpen(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: "p", Path: t.TempDir(), RepoOriginURL: "https://github.com/o/r.git", RegisteredAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	repoKey := prKey(testRepo, 0)
	provider := &discoveryRecoveryProvider{fakeProvider: &fakeProvider{
		identity:     ports.SCMIdentity{Login: "alice", Human: true},
		openPRs:      map[string][]ports.SCMPRObservation{},
		observations: map[string]ports.SCMObservation{},
	}}
	cases := []struct {
		number                        int
		namespace, author, base, head string
		want                          bool
	}{
		{275, "120", "alice", "o/r", "o/r", true},
		{274, "121", actor, "o/r", "o/r", true},
		{277, "122", actor, "o/r", "o/r", true},
		{276, "123", actor, "o/r", "o/r", true},
		{278, "other-bot", "unrelated[bot]", "o/r", "o/r", false},
		{279, "wrong-base", actor, "other/r", "other/r", false},
		{280, "fork", actor, "o/r", "other/r", false},
		{281, "ambiguous", actor, "o/r", "o/r", false},
		{0, "ambiguous", "", "", "", false},
	}
	sessions := make([]domain.SessionID, 0, len(cases))
	for _, tc := range cases {
		root := "ao/" + tc.namespace
		rec, err := store.CreateSession(ctx, domain.SessionRecord{
			ProjectID: "p", Kind: domain.KindWorker, Harness: domain.HarnessCodex,
			Activity:          domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Hour)},
			Metadata:          domain.SessionMetadata{Branch: root + "/root"},
			AutoReviewEnabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, rec.ID)
		if tc.number == 0 {
			continue
		}
		obs := testObs(tc.number)
		obs.PR.ProviderID = fmt.Sprintf("PR_%d", tc.number)
		obs.PR.SourceBranch = root + "/fix"
		obs.PR.Author, obs.PR.BaseRepo, obs.PR.HeadRepo = tc.author, tc.base, tc.head
		obs.PR.UpdatedAtProvider = now.Add(-time.Hour)
		provider.observations[prKey(testRepo, tc.number)] = obs
		provider.openPRs[repoKey] = append(provider.openPRs[repoKey], obs.PR)
	}

	cfg := Config{Logger: quietSlog(), Clock: func() time.Time { return now }, ScopedIdentityResolver: provider}
	lc := &fakeLifecycle{}
	poll := func(obs *Observer) {
		t.Helper()
		if err := obs.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	assertPRs := func(withWorkerApp bool) {
		t.Helper()
		for i, tc := range cases {
			prs, err := store.ListPRsBySession(ctx, sessions[i])
			if err != nil {
				t.Fatal(err)
			}
			if tc.want && (withWorkerApp || tc.author == "alice") {
				if len(prs) != 1 || prs[0].Number != tc.number || prs[0].Author != tc.author || prs[0].CI != domain.CIPassing {
					t.Errorf("session %s: expected one refreshed PR %d by %s, got %+v", tc.namespace, tc.number, tc.author, prs)
				}
			} else if len(prs) != 0 {
				t.Errorf("session %s: unexpectedly attached %+v", tc.namespace, prs)
			}
		}
	}

	legacy := New(provider, store, lc, cfg)
	poll(legacy)
	assertPRs(false)
	if legacy.Cache.RepoPRListETag[repoKey] != "v2" || legacy.Cache.LastSyncCursor[repoKey].IsZero() {
		t.Fatal("legacy observer did not acknowledge the listing")
	}

	cfg.WorkerAppActor = func(context.Context, ports.SCMRepo) (string, error) { return actor, nil }
	upgraded := New(provider, store, lc, cfg)
	poll(upgraded)
	if len(provider.listedAfter) != 2 || !provider.listedAfter[1].IsZero() || provider.guardETags[1] != "" {
		t.Fatalf("upgrade did not request a full listing: cursors=%v etags=%v", provider.listedAfter, provider.guardETags)
	}
	assertPRs(true)
	if len(lc.observed) != 4 {
		t.Fatalf("lifecycle observations = %d, want one per discovered PR", len(lc.observed))
	}

	launches := 0
	trigger := discoveryReviewTrigger(func(ctx context.Context, id domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
		launches++
		prs, err := store.ListPRsBySession(ctx, id)
		if err != nil {
			return reviewcore.TriggerResult{}, err
		}
		pr := prs[0]
		reviewID := fmt.Sprintf("review-%d", launches)
		if err := store.UpsertReview(ctx, domain.Review{
			ID: reviewID, SessionID: id, ProjectID: "p", Harness: harness, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return reviewcore.TriggerResult{}, err
		}
		err = store.InsertReviewRun(ctx, domain.ReviewRun{
			ID: reviewID + "-run", ReviewID: reviewID, SessionID: id, PRURL: pr.URL, TargetSHA: pr.HeadSHA,
			Harness: harness, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved,
			TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now,
		})
		return reviewcore.TriggerResult{Created: true}, err
	})
	sweep := func(want int) {
		t.Helper()
		coordinator := autoreview.New(store, trigger, autoreview.Config{Clock: cfg.Clock, Logger: cfg.Logger})
		for _, id := range sessions {
			if _, err := coordinator.EvaluateSession(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		if launches != want {
			t.Fatalf("review launches = %d, want %d", launches, want)
		}
	}
	sweep(4)
	poll(upgraded)                      // 304 with unchanged provider state
	poll(New(provider, store, lc, cfg)) // cold reconciliation of already tracked PRs
	assertPRs(true)
	sweep(4)
}

func TestPoll_WorkerAppIdentityRecoveryPreservesHumanDiscovery(t *testing.T) {
	store := testStoreWithSession()
	now := time.Unix(1_800_000_000, 0).UTC()
	human, worker := testObs(1), testObs(2)
	human.PR.Author, human.PR.HeadRepo = "alice", "o/r"
	worker.PR.Author, worker.PR.BaseRepo, worker.PR.HeadRepo = "worker[bot]", "o/r", "o/r"
	worker.PR.UpdatedAtProvider = now.Add(-time.Hour)
	key := prKey(testRepo, 0)
	provider := &discoveryRecoveryProvider{fakeProvider: &fakeProvider{
		identity:     ports.SCMIdentity{Login: "alice", Human: true},
		openPRs:      map[string][]ports.SCMPRObservation{key: {human.PR, worker.PR}},
		observations: map[string]ports.SCMObservation{prKey(testRepo, 1): human, prKey(testRepo, 2): worker},
	}}
	actorErr := errors.New("temporary Worker App lookup failure")
	obs := New(provider, store, &fakeLifecycle{}, Config{
		Logger: quietSlog(), Clock: func() time.Time { return now }, ScopedIdentityResolver: provider,
		WorkerAppActor: func(context.Context, ports.SCMRepo) (string, error) { return "worker[bot]", actorErr },
	})
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.writes) == 0 || store.writes[0].pr.Number != 1 {
		t.Fatal("human PR was not discovered during Worker App lookup failure")
	}
	if obs.Cache.RepoPRListETag[key] != "" || !obs.Cache.LastSyncCursor[key].IsZero() {
		t.Fatal("incomplete discovery was acknowledged")
	}
	actorErr = nil
	provider.identity = ports.SCMIdentity{}
	if err := obs.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, write := range store.writes {
		if write.pr.Number == 2 {
			return
		}
	}
	t.Fatal("missed Worker App PR was not discovered after recovery without a human identity")
}
