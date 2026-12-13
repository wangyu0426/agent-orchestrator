package autoreview

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacity"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type residencyStore struct {
	fakeStore
	reviews []domain.Review
}

func (s *residencyStore) ListReviewsBySession(context.Context, domain.SessionID) ([]domain.Review, error) {
	return s.reviews, nil
}

func capacityFixture(now time.Time) *residencyStore {
	return &residencyStore{fakeStore: fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.AgentHarness("codex"), AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", Number: 1, HeadSHA: "sha1"}},
	}}
}

func TestAutoReviewDefersAtReviewerCapAndRefills(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := capacityFixture(now)
	resident := 1 // another worker's reviewer already holds the only slot
	gate := capacity.New(capacity.Limits{Reviewers: 1}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Reviewers: resident}, nil
	}, nil)
	trigger := &fakeTrigger{}
	c := New(store, trigger, Config{Clock: func() time.Time { return now }, Capacity: gate})

	res, err := c.EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Triggered || trigger.calls != 0 || res.Reason != "reviewer_capacity_deferred" || res.Detail == "" {
		t.Fatalf("at cap must defer without launching: %+v calls=%d", res, trigger.calls)
	}
	// The deferral is stateless: the next sweep re-evaluates, so releasing a
	// slot starts the review with no stale record to expire.
	resident = 0
	res, err = c.EvaluateSession(context.Background(), "s1")
	if err != nil || !res.Triggered || trigger.calls != 1 {
		t.Fatalf("after release: %+v err=%v calls=%d", res, err, trigger.calls)
	}
	// The reservation is released when evaluation returns.
	if s := gate.Snapshot(context.Background()); s.Pending != 0 {
		t.Fatalf("pending reservations leaked: %d", s.Pending)
	}
}

func TestAutoReviewResidentReviewerNeedsNoNewSlot(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := capacityFixture(now)
	store.reviews = []domain.Review{{Harness: domain.ReviewerCodex, ReviewerHandleID: "h", AgentSessionID: "agent-session"}}
	gate := capacity.New(capacity.Limits{Reviewers: 1, MemoryPauseBytes: 1 << 30}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Reviewers: 1}, nil // this very reviewer is the one resident
	}, func() (uint64, bool) { return 0, true })
	trigger := &fakeTrigger{reuse: true}
	res, err := New(store, trigger, Config{Clock: func() time.Time { return now }, Capacity: gate}).EvaluateSession(context.Background(), "s1")
	if err != nil || !res.Triggered {
		t.Fatalf("re-notifying a resident reviewer must not be refused: %+v %v", res, err)
	}
}

func TestAutoReviewSelectedReviewerReplacementChecksMemoryGuard(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := capacityFixture(now)
	store.reviews = []domain.Review{{Harness: domain.ReviewerCodex, ReviewerHandleID: "h"}}
	gate := capacity.New(capacity.Limits{Reviewers: 1, MemoryPauseBytes: 1 << 30}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Reviewers: 1}, nil
	}, func() (uint64, bool) { return 512 << 20, true })
	trigger := &fakeTrigger{}
	res, err := New(store, trigger, Config{Clock: func() time.Time { return now }, Capacity: gate}).EvaluateSession(context.Background(), "s1")
	if err != nil || res.Triggered || res.Reason != "reviewer_capacity_deferred" || res.Detail == "" || trigger.calls != 0 {
		t.Fatalf("selected reviewer replacement below memory threshold must defer: %+v err=%v calls=%d", res, err, trigger.calls)
	}
	if s := gate.Snapshot(context.Background()); s.Pending != 0 || !s.MemoryPaused || len(s.Queue) != 1 || s.Queue[0].Scope != capacity.ScopeMemory {
		t.Fatalf("replacement memory refusal should not reserve another slot: %+v", s)
	}
}

func TestAutoReviewWithoutGateIsUnchanged(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	trigger := &fakeTrigger{}
	res, err := New(capacityFixture(now), trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
	if err != nil || !res.Triggered {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestAutoReviewExitedReviewerHandleIsNotResident(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := capacityFixture(now)
	store.reviews = []domain.Review{{Harness: domain.ReviewerCodex, ReviewerHandleID: "h", ReviewerActivityState: domain.ActivityExited}}
	gate := capacity.New(capacity.Limits{Reviewers: 1}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Reviewers: 1}, nil // some other reviewer holds the slot
	}, nil)
	trigger := &fakeTrigger{}
	res, err := New(store, trigger, Config{Clock: func() time.Time { return now }, Capacity: gate}).EvaluateSession(context.Background(), "s1")
	if err != nil || res.Triggered || res.Reason != "reviewer_capacity_deferred" {
		t.Fatalf("a dead handle needs a new process, so the cap applies: %+v %v", res, err)
	}
}

func TestAutoReviewReclaimsIdleOtherHarnessReviewerAtCap(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := capacityFixture(now)
	// An idle claude reviewer holds the only slot; policy selects codex.
	store.reviews = []domain.Review{{ID: "rv-a", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "h"}}
	gate := capacity.New(capacity.Limits{Reviewers: 1}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Reviewers: 1}, nil
	}, nil)
	trigger := &fakeTrigger{}
	res, err := New(store, trigger, Config{Clock: func() time.Time { return now }, Capacity: gate}).EvaluateSession(context.Background(), "s1")
	if err != nil || !res.Triggered {
		t.Fatalf("engine replaces the idle reviewer, so the review must proceed: %+v %v", res, err)
	}
}

func TestAutoReviewIdleReviewerReplacementChecksMemoryGuard(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := capacityFixture(now)
	store.reviews = []domain.Review{{ID: "rv-a", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "h"}}
	available := uint64(512 << 20)
	gate := capacity.New(capacity.Limits{Reviewers: 1, MemoryPauseBytes: 1 << 30, MemoryResumeBytes: 2 << 30}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Reviewers: 1}, nil
	}, func() (uint64, bool) { return available, true })
	trigger := &fakeTrigger{}
	c := New(store, trigger, Config{Clock: func() time.Time { return now }, Capacity: gate})

	res, err := c.EvaluateSession(context.Background(), "s1")
	if err != nil || res.Triggered || res.Reason != "reviewer_capacity_deferred" || res.Detail == "" || trigger.calls != 0 {
		t.Fatalf("replacement launch below memory threshold must defer: %+v err=%v calls=%d", res, err, trigger.calls)
	}
	if s := gate.Snapshot(context.Background()); s.Pending != 0 || !s.MemoryPaused || len(s.Queue) != 1 || s.Queue[0].Scope != capacity.ScopeMemory {
		t.Fatalf("replacement memory refusal should not reserve a reviewer slot: %+v", s)
	}

	available = 2 << 30
	res, err = c.EvaluateSession(context.Background(), "s1")
	if err != nil || !res.Triggered || trigger.calls != 1 {
		t.Fatalf("replacement should proceed once memory recovers: %+v err=%v calls=%d", res, err, trigger.calls)
	}
	if s := gate.Snapshot(context.Background()); s.Pending != 0 || s.MemoryPaused || len(s.Queue) != 0 {
		t.Fatalf("successful replacement should clear its memory deferral: %+v", s)
	}
}

func TestAutoReviewDefersWhenOtherHarnessReviewerIsStillRunning(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := capacityFixture(now)
	store.reviews = []domain.Review{{ID: "rv-a", Harness: domain.ReviewerClaudeCode, ReviewerHandleID: "h"}}
	store.runs = []domain.ReviewRun{{ReviewID: "rv-a", Harness: domain.ReviewerClaudeCode, PRURL: "other", TargetSHA: "x", Status: domain.ReviewRunRunning, CreatedAt: now}}
	gate := capacity.New(capacity.Limits{Reviewers: 1}, func(context.Context) (capacity.Usage, error) {
		return capacity.Usage{Reviewers: 1}, nil
	}, nil)
	trigger := &fakeTrigger{}
	res, err := New(store, trigger, Config{Clock: func() time.Time { return now }, Capacity: gate}).EvaluateSession(context.Background(), "s1")
	if err != nil || res.Triggered || res.Reason != "reviewer_capacity_deferred" {
		t.Fatalf("a working reviewer is never reclaimed: %+v %v", res, err)
	}
}
