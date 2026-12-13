package capacity

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHost is a fake resident-process table the gate reads as durable usage.
type fakeHost struct {
	mu        sync.Mutex
	workers   map[string]int // project -> live workers
	reviewers int
	err       error
}

func (h *fakeHost) usage(context.Context) (Usage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return Usage{}, h.err
	}
	u := Usage{Reviewers: h.reviewers, ProjectWorkers: map[string]int{}}
	for p, n := range h.workers {
		u.Workers += n
		u.ProjectWorkers[p] = n
	}
	return u, nil
}

func (h *fakeHost) add(project string, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.workers == nil {
		h.workers = map[string]int{}
	}
	h.workers[project] += n
}

func worker(p, key string) Request {
	return Request{Role: RoleWorker, ProjectID: p, Key: key, Automatic: true}
}

func TestZeroLimitsAdmitEverythingWithoutReadingUsage(t *testing.T) {
	g := New(Limits{}, func(context.Context) (Usage, error) { t.Fatal("usage read"); return Usage{}, nil }, nil)
	for i := 0; i < 50; i++ {
		r, err := g.Reserve(context.Background(), worker("p", "k"))
		if err != nil || r != nil {
			t.Fatalf("unconfigured gate must be a no-op, got %v %v", r, err)
		}
	}
	var nilGate *Gate
	if _, err := nilGate.Reserve(context.Background(), worker("p", "k")); err != nil {
		t.Fatal(err)
	}
}

func TestGlobalWorkerCapCountsResidentIdleSessions(t *testing.T) {
	h := &fakeHost{}
	h.add("a", 2) // two idle/CI-waiting workers still hold slots
	g := New(Limits{Workers: 3}, h.usage, nil)
	r, err := g.Reserve(context.Background(), worker("a", "1"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.Reserve(context.Background(), worker("b", "2"))
	var full *FullError
	if !errors.As(err, &full) || !errors.Is(err, ErrFull) || full.Scope != ScopeGlobal || full.Limit != 3 || full.Used != 3 {
		t.Fatalf("want global refusal at 3/3, got %v", err)
	}
	// The in-flight reservation becomes a durable session, then is released:
	// the slot must not be double counted nor leaked.
	h.add("a", 1)
	r.Release()
	r.Release() // idempotent
	if _, err := g.Reserve(context.Background(), worker("b", "2")); err == nil {
		t.Fatal("durable session should still occupy the third slot")
	}
	h.add("a", -3) // sessions end: capacity refills
	if _, err := g.Reserve(context.Background(), worker("b", "2")); err != nil {
		t.Fatalf("slot released, want admission: %v", err)
	}
}

func TestProjectCapAndOverrides(t *testing.T) {
	h := &fakeHost{}
	g := New(Limits{Workers: 10, ProjectWorkers: 1, ProjectOverrides: map[string]int{"big": 3, "free": 0}}, h.usage, nil)
	if _, err := g.Reserve(context.Background(), worker("small", "1")); err != nil {
		t.Fatal(err)
	}
	_, err := g.Reserve(context.Background(), worker("small", "2"))
	var full *FullError
	if !errors.As(err, &full) || full.Scope != ScopeProject || full.ProjectID != "small" {
		t.Fatalf("want project refusal, got %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := g.Reserve(context.Background(), worker("big", "k")); err != nil {
			t.Fatalf("big project #%d: %v", i, err)
		}
	}
	if _, err := g.Reserve(context.Background(), worker("big", "k")); err == nil {
		t.Fatal("big project capped at 3")
	}
	for i := 0; i < 5; i++ {
		if _, err := g.Reserve(context.Background(), worker("free", "k")); err != nil {
			t.Fatalf("explicit 0 override means unlimited for this project: %v", err)
		}
	}
}

func TestRolesAreIndependent(t *testing.T) {
	h := &fakeHost{reviewers: 1}
	g := New(Limits{Workers: 1, Reviewers: 1}, h.usage, nil)
	if _, err := g.Reserve(context.Background(), Request{Role: RoleReviewer, ProjectID: "p"}); err == nil {
		t.Fatal("reviewer cap 1 already used by a live reviewer")
	}
	if _, err := g.Reserve(context.Background(), worker("p", "k")); err != nil {
		t.Fatalf("worker slots are separate from reviewer slots: %v", err)
	}
}

func TestConcurrentReservationsNeverExceedCap(t *testing.T) {
	h := &fakeHost{}
	g := New(Limits{Workers: 4, ProjectWorkers: 3}, h.usage, nil)
	var admitted, refused atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			proj := []string{"a", "b"}[i%2]
			if _, err := g.Reserve(context.Background(), worker(proj, "k")); err != nil {
				refused.Add(1)
			} else {
				admitted.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if admitted.Load() != 4 || refused.Load() != 60 {
		t.Fatalf("admitted=%d refused=%d, want exactly 4 admitted", admitted.Load(), refused.Load())
	}
}

func TestFailedSpawnReleasesSlot(t *testing.T) {
	g := New(Limits{Workers: 1}, (&fakeHost{}).usage, nil)
	r, err := g.Reserve(context.Background(), worker("p", "1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Reserve(context.Background(), worker("p", "2")); err == nil {
		t.Fatal("full while spawn in flight")
	}
	r.Release() // spawn failed before creating a durable session
	if _, err := g.Reserve(context.Background(), worker("p", "2")); err != nil {
		t.Fatalf("failed spawn must free its slot: %v", err)
	}
}

func TestUsageErrorFailsClosedWithoutFullError(t *testing.T) {
	h := &fakeHost{err: errors.New("db down")}
	g := New(Limits{Workers: 2}, h.usage, nil)
	_, err := g.Reserve(context.Background(), worker("p", "1"))
	if err == nil || errors.Is(err, ErrFull) {
		t.Fatalf("want a plain read error, got %v", err)
	}
}

func TestRestartRecoveryUsesDurableUsageOnly(t *testing.T) {
	h := &fakeHost{}
	h.add("p", 2)
	// A fresh gate (new process after restart) has no pending reservations but
	// must still see the two sessions that survived in the database.
	g := New(Limits{Workers: 2}, h.usage, nil)
	if _, err := g.Reserve(context.Background(), worker("p", "x")); err == nil {
		t.Fatal("restart must not forget resident sessions")
	}
}

func TestOverrideIsExplicitAndCounted(t *testing.T) {
	h := &fakeHost{}
	h.add("p", 1)
	g := New(Limits{Workers: 1}, h.usage, nil)
	if _, err := g.Reserve(context.Background(), Request{Role: RoleWorker, ProjectID: "p", Key: "m"}); err == nil {
		t.Fatal("manual spawn without override is enforced")
	}
	r, err := g.Reserve(context.Background(), Request{Role: RoleWorker, ProjectID: "p", Key: "m", Override: true})
	if err != nil {
		t.Fatal(err)
	}
	// The override reservation still occupies a slot for everyone else.
	if _, err := g.Reserve(context.Background(), worker("p", "k")); err == nil {
		t.Fatal("override must not make later automatic launches free")
	}
	r.Release()
	if s := g.Snapshot(context.Background()); s.Overrides != 1 {
		t.Fatalf("overrides = %d", s.Overrides)
	}
}

func TestMemoryGuardHysteresisAndUnknown(t *testing.T) {
	var avail atomic.Uint64
	var known atomic.Bool
	known.Store(true)
	avail.Store(4 << 30)
	mem := func() (uint64, bool) { return avail.Load(), known.Load() }
	g := New(Limits{MemoryPauseBytes: 2 << 30, MemoryResumeBytes: 3 << 30}, nil, mem)
	try := func() error { _, err := g.Reserve(context.Background(), worker("p", "k")); return err }

	if err := try(); err != nil {
		t.Fatalf("plenty of memory: %v", err)
	}
	avail.Store(1 << 30)
	var full *FullError
	if err := try(); !errors.As(err, &full) || full.Scope != ScopeMemory {
		t.Fatalf("below pause: %v", err)
	}
	avail.Store(2500 << 20) // above pause, below resume: stay paused
	if err := try(); err == nil {
		t.Fatal("hysteresis: must stay paused until the resume level")
	}
	avail.Store(3 << 30)
	if err := try(); err != nil {
		t.Fatalf("resume level reached: %v", err)
	}
	// Unknown data neither blocks nor un-latches a pause.
	avail.Store(1 << 30)
	_ = try() // latch
	known.Store(false)
	if err := try(); err != nil {
		t.Fatalf("unknown memory must admit (documented): %v", err)
	}
	known.Store(true)
	if err := try(); err == nil {
		t.Fatal("latched pause persists across an unknown reading")
	}
}

func TestCheckMemoryChecksOnlyTheMemoryGuard(t *testing.T) {
	var available atomic.Uint64
	available.Store(1 << 30)
	usageReads := 0
	g := New(Limits{Reviewers: 1, MemoryPauseBytes: 2 << 30, MemoryResumeBytes: 3 << 30}, func(context.Context) (Usage, error) {
		usageReads++
		return Usage{Reviewers: 1}, nil
	}, func() (uint64, bool) { return available.Load(), true })
	req := Request{Role: RoleReviewer, ProjectID: "p", Key: "s", Automatic: true}

	var full *FullError
	if err := g.CheckMemory(req); !errors.As(err, &full) || full.Scope != ScopeMemory {
		t.Fatalf("below memory threshold: %v", err)
	}
	if s := g.Snapshot(context.Background()); s.Pending != 0 || !s.MemoryPaused || len(s.Queue) != 1 || s.Queue[0].Scope != ScopeMemory {
		t.Fatalf("memory refusal must defer without reserving a slot: %+v", s)
	}
	usageReads = 0 // Snapshot itself reads usage; the memory check must not.

	available.Store(3 << 30)
	if err := g.CheckMemory(req); err != nil {
		t.Fatalf("at memory resume level, ignore the full reviewer slot count: %v", err)
	}
	if usageReads != 0 {
		t.Fatalf("memory-only check read resident usage %d times", usageReads)
	}
	if s := g.Snapshot(context.Background()); s.Pending != 0 || s.MemoryPaused || len(s.Queue) != 0 {
		t.Fatalf("admitted replacement should clear memory deferral without reserving: %+v", s)
	}
}

func TestDeferredQueueIsDeterministicAndClears(t *testing.T) {
	h := &fakeHost{}
	h.add("p", 1)
	now := time.Unix(1000, 0)
	g := New(Limits{Workers: 1}, h.usage, nil)
	g.SetClock(func() time.Time { return now })
	for _, k := range []string{"issue-2", "issue-1"} {
		_, _ = g.Reserve(context.Background(), worker("p", k))
		now = now.Add(time.Second)
	}
	s := g.Snapshot(context.Background())
	if len(s.Queue) != 2 || s.Queue[0].Key != "issue-2" || s.Queue[0].Scope != ScopeGlobal || s.Queue[0].Reason == "" {
		t.Fatalf("queue = %+v", s.Queue)
	}
	h.add("p", -1)
	if _, err := g.Reserve(context.Background(), worker("p", "issue-2")); err != nil {
		t.Fatal(err)
	}
	if s := g.Snapshot(context.Background()); len(s.Queue) != 1 || s.Queue[0].Key != "issue-1" {
		t.Fatalf("admitted entry should leave queue: %+v", s.Queue)
	}
	g.Forget(RoleWorker, "p", "issue-1")
	if s := g.Snapshot(context.Background()); len(s.Queue) != 0 {
		t.Fatalf("Forget: %+v", s.Queue)
	}
}
