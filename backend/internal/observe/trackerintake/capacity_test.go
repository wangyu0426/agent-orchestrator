package trackerintake

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacity"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// gatedSpawner is a fake worker launcher that admits through a real capacity
// gate, the way Manager.Spawn does, and records durable sessions in the store.
type gatedSpawner struct {
	store    *fakeStore
	gate     *capacity.Gate
	attempts []domain.IssueID
	failNext bool
}

func (s *gatedSpawner) Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	s.attempts = append(s.attempts, cfg.IssueID)
	res, err := s.gate.Reserve(ctx, capacity.Request{Role: capacity.RoleWorker, ProjectID: string(cfg.ProjectID), Key: string(cfg.IssueID), Automatic: true})
	var full *capacity.FullError
	if errors.As(err, &full) {
		e := apierr.Unavailable("WORKER_CAPACITY_FULL", full.Error())
		e.Details = map[string]any{"scope": full.Scope, "limit": full.Limit, "used": full.Used, "reason": full.Reason}
		return domain.Session{}, 0, 0, e
	}
	if err != nil {
		return domain.Session{}, 0, 0, err
	}
	defer res.Release()
	if s.failNext {
		s.failNext = false
		return domain.Session{}, 0, 0, errors.New("runtime launch failed")
	}
	rec := domain.SessionRecord{ID: domain.SessionID(fmt.Sprintf("s-%d", len(s.store.sessions)+1)), ProjectID: cfg.ProjectID, IssueID: cfg.IssueID, Kind: cfg.Kind}
	s.store.sessions = append(s.store.sessions, rec)
	return domain.Session{SessionRecord: rec}, 0, 0, nil
}

func (s *gatedSpawner) live() int {
	n := 0
	for _, r := range s.store.sessions {
		if !r.IsTerminated {
			n++
		}
	}
	return n
}

func TestIntakeSaturatesQueuesFIFOAndRefillsOnRelease(t *testing.T) {
	now := time.Now()
	store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(1), quotaIssue(2), quotaIssue(3), quotaIssue(4), quotaIssue(5)}}
	spawner := &gatedSpawner{store: store}
	spawner.gate = capacity.New(capacity.Limits{Workers: 2}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Workers: spawner.live()}, nil
	}, nil)
	observer := New(singleResolver(tracker), store, spawner, quotaIntakeConfig(&now))

	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if spawner.live() != 2 || store.sessions[0].IssueID != CanonicalIssueID(tracker.issues[0].ID) || store.sessions[1].IssueID != CanonicalIssueID(tracker.issues[1].ID) {
		t.Fatalf("saturation must admit the two oldest issues in order, got %+v", store.sessions)
	}
	// Exactly one refused attempt (the third issue); the rest stay queued
	// behind it instead of being tried out of order.
	if len(spawner.attempts) != 3 {
		t.Fatalf("attempts = %v, want 3", spawner.attempts)
	}
	before := len(spawner.attempts)
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if spawner.live() != 2 || len(spawner.attempts) != before+1 {
		t.Fatalf("a full poll must not claim or spawn anything new: live=%d attempts=%d", spawner.live(), len(spawner.attempts))
	}
	if len(store.deferrals) != 0 {
		t.Fatalf("capacity queueing must not persist a stale deferral: %+v", store.deferrals)
	}

	// One session ends: the next poll refills exactly one slot, oldest first.
	store.sessions[0].IsTerminated = true
	tracker.issues = tracker.issues[1:] // its issue closed when the work finished
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if spawner.live() != 2 || store.sessions[2].IssueID != CanonicalIssueID(tracker.issues[1].ID) {
		t.Fatalf("refill must start issue 3 next, got %+v", store.sessions)
	}
	seen := map[domain.IssueID]int{}
	for _, r := range store.sessions {
		seen[r.IssueID]++
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("duplicate spawn for %s", id)
		}
	}
}

func TestIntakeFailedSpawnFreesSlotAndRetries(t *testing.T) {
	now := time.Now()
	store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(1)}}
	spawner := &gatedSpawner{store: store, failNext: true}
	spawner.gate = capacity.New(capacity.Limits{Workers: 1}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Workers: spawner.live()}, nil
	}, nil)
	cfg := quotaIntakeConfig(&now)
	observer := New(singleResolver(tracker), store, spawner, cfg)
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if spawner.live() != 0 {
		t.Fatal("failed spawn must not hold a session")
	}
	// A failed spawn released its reservation, so the retry after backoff fits.
	now = now.Add(cfg.FailureBackoff + DefaultFailureBackoff)
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if spawner.live() != 1 {
		t.Fatalf("retry after failed spawn should admit, live=%d", spawner.live())
	}
}

func TestIntakeRotatesProjectOrderForFairness(t *testing.T) {
	now := time.Now()
	a, b := quotaIntakeProject(), quotaIntakeProject()
	a.ID, b.ID = "a", "b"
	var order []string
	store := &fakeStore{projects: []domain.ProjectRecord{a, b}}
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(1)}}
	observer := New(singleResolver(tracker), store, &orderSpawner{order: &order}, quotaIntakeConfig(&now))
	for range 2 {
		if err := observer.Poll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(order) != 4 || order[0] != order[3] || order[1] != order[2] || order[0] == order[1] {
		t.Fatalf("first project must alternate between polls, got %v", order)
	}
}

// orderSpawner always reports a full gate (no failure, no backoff) and records
// which project was offered capacity first.
type orderSpawner struct{ order *[]string }

func (s *orderSpawner) Spawn(_ context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	*s.order = append(*s.order, string(cfg.ProjectID))
	e := apierr.Unavailable("WORKER_CAPACITY_FULL", "full")
	e.Details = map[string]any{}
	return domain.Session{}, 0, 0, e
}

func TestIntakeOrderIsOldestFirstRegardlessOfProviderOrder(t *testing.T) {
	now := time.Now()
	store := &fakeStore{projects: []domain.ProjectRecord{quotaIntakeProject()}}
	// A newest-first provider that also reshuffles between polls.
	tracker := &fakeTracker{issues: []domain.Issue{quotaIssue(10), quotaIssue(2), quotaIssue(9), quotaIssue(3)}}
	spawner := &gatedSpawner{store: store}
	spawner.gate = capacity.New(capacity.Limits{Workers: 1}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Workers: spawner.live()}, nil
	}, nil)
	observer := New(singleResolver(tracker), store, spawner, quotaIntakeConfig(&now))
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(store.sessions) != 1 || store.sessions[0].IssueID != CanonicalIssueID(quotaIssue(2).ID) {
		t.Fatalf("oldest issue (#2) must win the slot, got %+v", store.sessions)
	}
	store.sessions[0].IsTerminated = true
	tracker.issues = []domain.Issue{quotaIssue(3), quotaIssue(10), quotaIssue(9)} // #2 closed; order changed
	if err := observer.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(store.sessions) != 2 || store.sessions[1].IssueID != CanonicalIssueID(quotaIssue(3).ID) {
		t.Fatalf("next refill must be #3, got %+v", store.sessions)
	}
}
