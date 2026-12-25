package scmpoller

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
)

type refreshLog struct {
	mu   sync.Mutex
	reqs []RefreshRequest
}

func (l *refreshLog) fn(_ context.Context, r RefreshRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reqs = append(l.reqs, r)
}
func (l *refreshLog) all() []RefreshRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]RefreshRequest(nil), l.reqs...)
}

type rig struct {
	t        *testing.T
	embedded *fakeReader
	remote   *fakeReader
	ctl      *Controller
	log      *refreshLog
	poller   *poller
	client   *Client
	path     string
}

func newRig(t *testing.T, mut func(*Config)) *rig {
	t.Helper()
	rg := &rig{t: t, embedded: &fakeReader{}, remote: &fakeReader{}, log: &refreshLog{}, path: sockPath(t)}
	emb, _ := scmjobs.NewEmbedded(rg.embedded, baseGen)
	cfg := Config{Embedded: emb, EmbeddedGeneration: baseGen, Refresh: rg.log.fn, MinShadowMatches: 2, FailureThreshold: 2}
	if mut != nil {
		mut(&cfg)
	}
	ctl, err := NewController(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rg.ctl = ctl
	return rg
}

// start launches a poller of the given generation and attaches it.
func (rg *rig) start(gen string) {
	rg.t.Helper()
	rg.poller = startEmbedded(rg.t, rg.path, rg.remote, gen)
	rg.client = newClient(rg.path, gen)
	if err := rg.ctl.Attach(rg.client); err != nil {
		rg.t.Fatal(err)
	}
}

func (rg *rig) fetch(repo int) (scmjobs.Result, error) {
	r := repoA
	if repo == 1 {
		r = repoB
	}
	return rg.ctl.Execute(context.Background(), fetchJob(baseGen, r, 1))
}

func (rg *rig) promote() {
	rg.t.Helper()
	ctx := context.Background()
	if err := rg.ctl.SetMode(ctx, "github/github.com", ModeShadow); err != nil {
		rg.t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := rg.fetch(i); err != nil {
			rg.t.Fatal(err)
		}
	}
	if err := rg.ctl.SetMode(ctx, "github/github.com", ModeIsolated); err != nil {
		rg.t.Fatal(err)
	}
}

func TestDefaultIsEmbedded(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	if _, err := rg.fetch(0); err != nil {
		t.Fatal(err)
	}
	if rg.embedded.count() != 1 || rg.remote.count() != 0 {
		t.Fatalf("default must read embedded only: embedded %d poller %d", rg.embedded.count(), rg.remote.count())
	}
	if rg.ctl.Status("github/github.com").Mode != ModeEmbedded {
		t.Fatal("scope not embedded")
	}
}

func TestLadderRequiresShadowEvidence(t *testing.T) {
	rg := newRig(t, nil)
	ctx := context.Background()
	if err := rg.ctl.SetMode(ctx, "github/github.com", ModeShadow); !errors.Is(err, ErrNoSource) {
		t.Fatalf("shadow without source: %v", err)
	}
	rg.start("poller-1")
	if err := rg.ctl.SetMode(ctx, "github/github.com", ModeIsolated); !errors.Is(err, ErrNoShadowEvidence) {
		t.Fatalf("isolate without shadow: %v", err)
	}
	if err := rg.ctl.SetMode(ctx, "gitlab/gitlab.com", ModeShadow); !errors.Is(err, ErrUnsupportedScope) {
		t.Fatalf("gitlab must stay embedded: %v", err)
	}
	rg.promote()
	// Shadow answers came from the embedded reader; the poller was only compared.
	if rg.embedded.count() != 2 || rg.remote.count() != 2 {
		t.Fatalf("shadow reads: embedded %d poller %d", rg.embedded.count(), rg.remote.count())
	}
	if _, err := rg.fetch(0); err != nil || rg.embedded.count() != 2 || rg.remote.count() != 3 {
		t.Fatalf("isolated read went to embedded: %v embedded %d poller %d", err, rg.embedded.count(), rg.remote.count())
	}
	// GitLab keeps its embedded path even with the GitHub scope isolated.
	if _, err := rg.ctl.Execute(ctx, fetchJob(baseGen, repoGL, 1)); err != nil || rg.embedded.count() != 3 {
		t.Fatalf("gitlab read: %v embedded %d", err, rg.embedded.count())
	}
}

func TestShadowMismatchBlocksIsolation(t *testing.T) {
	rg := newRig(t, nil)
	rg.remote.head = "different" // the poller disagrees with the embedded read
	rg.start("poller-1")
	ctx := context.Background()
	_ = rg.ctl.SetMode(ctx, "github/github.com", ModeShadow)
	for i := 0; i < 3; i++ {
		res, err := rg.fetch(0)
		if err != nil || res.Observations[0].PR.HeadSHA != "sha" {
			t.Fatalf("shadow changed the answer: %v %+v", err, res.Observations)
		}
	}
	if st := rg.ctl.Status("github/github.com"); st.Mismatches != 3 {
		t.Fatalf("mismatches %+v", st)
	}
	if err := rg.ctl.SetMode(ctx, "github/github.com", ModeIsolated); !errors.Is(err, ErrNoShadowEvidence) {
		t.Fatalf("isolated despite mismatches: %v", err)
	}
}

func TestSimultaneousSourcesRefused(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	if err := rg.ctl.Attach(newClient(rg.path, "poller-2")); !errors.Is(err, ErrSimultaneousSources) {
		t.Fatalf("second source: %v", err)
	}
	if err := rg.ctl.Attach(newClient(rg.path, baseGen)); err == nil {
		t.Fatal("source reusing the embedded generation accepted")
	}
}

func TestCallerMustUseEmbeddedGeneration(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	if _, err := rg.ctl.Execute(context.Background(), fetchJob("poller-1", repoA, 1)); !errors.Is(err, scmjobs.ErrUnknownSource) {
		t.Fatalf("caller stamped with the poller generation: %v", err)
	}
}

func TestKillPollerMidRunFallsBackAndRefreshes(t *testing.T) {
	rg := newRig(t, func(c *Config) { c.AutoFallback = true })
	rg.start("poller-1")
	rg.promote()

	// Workers keep reading while the poller is killed.
	var failed, ok atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := rg.fetch(w % 2); err != nil {
					failed.Add(1)
				} else {
					ok.Add(1)
				}
			}
		}(w)
	}
	time.Sleep(50 * time.Millisecond)
	rg.poller.kill()
	deadline := time.Now().Add(3 * time.Second)
	for rg.ctl.Status("github/github.com").Mode != ModeEmbedded && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if rg.ctl.Status("github/github.com").Mode != ModeEmbedded {
		t.Fatal("did not fall back after the poller died")
	}
	before := ok.Load()
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
	if ok.Load() <= before {
		t.Fatal("workers did not progress on the embedded path")
	}
	if failed.Load() == 0 || failed.Load() > 40 {
		t.Fatalf("expected a handful of failed reads around the kill, got %d", failed.Load())
	}
	if !rg.client.revoked.Load() {
		t.Fatal("generation was not revoked on fallback")
	}
	reqs := rg.log.all()
	if len(reqs) != 1 || len(reqs[0].Repos) != 2 || reqs[0].Scope != "github/github.com" {
		t.Fatalf("affected subjects not refreshed: %+v", reqs)
	}
	if h := rg.ctl.Health(); h.Attached {
		t.Fatalf("source still attached: %+v", h)
	}
}

func TestNoAutoFallbackByDefault(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	rg.promote()
	if _, err := rg.fetch(0); err != nil {
		t.Fatal(err)
	}
	rg.poller.kill()
	for i := 0; i < 5; i++ {
		if _, err := rg.fetch(0); !errors.Is(err, ErrTransport) {
			t.Fatalf("want transport failure, got %v", err)
		}
	}
	if h := rg.ctl.Health(); h.Healthy || h.ConsecutiveFailures < 2 {
		t.Fatalf("health: %+v", h)
	}
	if rg.ctl.Status("github/github.com").Mode != ModeIsolated || len(rg.log.all()) != 0 {
		t.Fatal("fell back without an explicit request")
	}
	rg.ctl.Fallback(context.Background(), "operator")
	if _, err := rg.fetch(0); err != nil {
		t.Fatalf("embedded read after explicit fallback: %v", err)
	}
	if len(rg.log.all()) != 1 {
		t.Fatalf("refresh: %+v", rg.log.all())
	}
}

func TestUpgradeWhileWorkersProgress(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	rg.promote()

	var failed, ok atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := rg.fetch(w % 2); err != nil && !errors.Is(err, ErrRevoked) {
					failed.Add(1)
				} else if err == nil {
					ok.Add(1)
				}
			}
		}(w)
	}
	time.Sleep(30 * time.Millisecond)

	old := rg.poller
	next := &fakeReader{}
	nextPath := sockPath(t)
	startEmbedded(t, nextPath, next, "poller-2")
	nc := newClient(nextPath, "poller-2")
	if err := rg.ctl.Upgrade(context.Background(), nc); err != nil {
		t.Fatal(err)
	}
	old.kill()
	time.Sleep(30 * time.Millisecond)
	close(stop)
	wg.Wait()

	if failed.Load() != 0 {
		t.Fatalf("%d reads failed during the upgrade", failed.Load())
	}
	if ok.Load() == 0 || rg.client.revoked.Load() == false {
		t.Fatal("old generation not revoked")
	}
	// The new generation reads embedded until it re-earns shadow evidence.
	if st := rg.ctl.Status("github/github.com"); st.Mode != ModeEmbedded {
		t.Fatalf("scope %v after upgrade", st)
	}
	if next.count() != 0 {
		t.Fatal("new poller answered before shadow")
	}
	if len(rg.log.all()) == 0 {
		t.Fatal("affected subjects not refreshed on upgrade")
	}
	if _, err := rg.client.Execute(context.Background(), fetchJob("poller-1", repoA, 1)); !errors.Is(err, ErrRevoked) {
		t.Fatalf("old generation still answers: %v", err)
	}
}

func TestResultFromRevokedGenerationIsDiscarded(t *testing.T) {
	rg := newRig(t, nil)
	rg.remote.gate = make(chan struct{})
	rg.start("poller-1")
	ctx := context.Background()
	// Earn evidence with the gate open, then close it again.
	close(rg.remote.gate)
	rg.promote()
	gate := make(chan struct{})
	rg.remote.gate = gate

	done := make(chan error, 1)
	go func() { _, err := rg.fetch(0); done <- err }()
	deadline := time.Now().Add(2 * time.Second)
	for rg.client.queued.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	rg.ctl.Fallback(ctx, "operator") // revoke while the job is in flight
	close(gate)
	if err := <-done; !errors.Is(err, ErrRevoked) {
		t.Fatalf("answer from a revoked generation was used: %v", err)
	}
}

func TestRevertScopeRefreshesAfterReadingEmbedded(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	rg.promote()
	_, _ = rg.fetch(0)
	_, _ = rg.fetch(1)
	if err := rg.ctl.SetMode(context.Background(), "github/github.com", ModeEmbedded); err != nil {
		t.Fatal(err)
	}
	if reqs := rg.log.all(); len(reqs) != 1 || len(reqs[0].Repos) != 2 {
		t.Fatalf("refresh: %+v", reqs)
	}
	if rg.client.revoked.Load() {
		t.Fatal("reverting one scope must not kill the source for others")
	}
	// Isolation again needs fresh evidence.
	if err := rg.ctl.SetMode(context.Background(), "github/github.com", ModeIsolated); !errors.Is(err, ErrNoShadowEvidence) {
		t.Fatalf("re-isolate without evidence: %v", err)
	}
}

func TestTrackedSubjectsAreBounded(t *testing.T) {
	rg := newRig(t, func(c *Config) { c.MaxTracked = 1 })
	rg.start("poller-1")
	rg.promote()
	_, _ = rg.fetch(0)
	_, _ = rg.fetch(1)
	rg.ctl.Fallback(context.Background(), "x")
	if reqs := rg.log.all(); len(reqs) != 1 || !reqs[0].All || len(reqs[0].Repos) != 0 {
		t.Fatalf("overflow must refresh the whole scope: %+v", reqs)
	}
}

func TestPollerProviderErrorsAreNotPeerFaults(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	rg.promote()
	rg.remote.mu.Lock()
	rg.remote.err = &rlErr{after: time.Minute}
	rg.remote.mu.Unlock()
	for i := 0; i < 5; i++ {
		res, err := rg.fetch(0)
		if err != nil || res.Err == nil {
			t.Fatalf("want provider error in envelope: %v %v", err, res.Err)
		}
	}
	if h := rg.ctl.Health(); !h.Healthy {
		t.Fatalf("a rate limit made the poller unhealthy: %+v", h)
	}
}

func TestStaleShadowComparisonIsIgnored(t *testing.T) {
	rg := newRig(t, nil)
	rg.start("poller-1")
	ctx := context.Background()
	_ = rg.ctl.SetMode(ctx, "github/github.com", ModeShadow)
	rg.ctl.mu.Lock()
	old := rg.ctl.scope("github/github.com").shadow
	rg.ctl.mu.Unlock()
	_ = rg.ctl.SetMode(ctx, "github/github.com", ModeEmbedded)
	_ = rg.ctl.SetMode(ctx, "github/github.com", ModeShadow)
	for i := 0; i < 5; i++ { // late comparisons from the first shadow run
		old.Record(scmjobs.Comparison{Match: true})
	}
	if st := rg.ctl.Status("github/github.com"); st.Matches != 0 {
		t.Fatalf("stale comparisons counted: %+v", st)
	}
	if err := rg.ctl.SetMode(ctx, "github/github.com", ModeIsolated); !errors.Is(err, ErrNoShadowEvidence) {
		t.Fatalf("isolated on stale evidence: %v", err)
	}
}
