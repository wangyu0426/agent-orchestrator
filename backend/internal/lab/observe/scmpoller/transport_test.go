package scmpoller

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestRoundTripMatchesEmbedded(t *testing.T) {
	r := &fakeReader{prs: []ports.SCMPRObservation{{Number: 1}, {Number: 2}, {Number: 3}}}
	direct, _ := scmjobs.NewEmbedded(r, "g1")
	p := startEmbedded(t, sockPath(t), r, "g1")
	c := newClient(p.path, "g1")

	jobs := []scmjobs.Job{
		{ID: "1", Operation: scmjobs.OpRepoPRListGuard, SourceGeneration: "g1", Repo: repoA, ETag: "x"},
		{ID: "2", Operation: scmjobs.OpCommitChecksGuard, SourceGeneration: "g1", Repo: repoA, HeadSHA: "abc"},
		{ID: "3", Operation: scmjobs.OpListPRsByRepo, SourceGeneration: "g1", Repo: repoA, PageSize: 2},
		fetchJob("g1", repoA, 7),
		{ID: "5", Operation: scmjobs.OpFetchReviewThreads, SourceGeneration: "g1", Repo: repoA, PRs: []ports.SCMPRRef{ref(repoA, 7)}},
		{ID: "6", Operation: scmjobs.OpFetchFailedCheckLogTail, SourceGeneration: "g1", Repo: repoA, Check: ports.SCMCheckObservation{Name: "ci"}},
	}
	for _, j := range jobs {
		want, err := direct.Execute(context.Background(), j)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.Execute(context.Background(), j)
		if err != nil {
			t.Fatalf("%s: %v", j.Operation, err)
		}
		if g, w := digest(got), digest(want); g != w {
			t.Fatalf("%s: wire result differs from embedded\n got %+v\nwant %+v", j.Operation, got, want)
		}
	}
}

func digest(r scmjobs.Result) string {
	// Reuse the shadow normalisation through a two-sided Shadow comparison.
	var cmp scmjobs.Comparison
	sh := &scmjobs.Shadow{
		Primary:   funcExec(func(context.Context, scmjobs.Job) (scmjobs.Result, error) { return r, nil }),
		Candidate: funcExec(func(context.Context, scmjobs.Job) (scmjobs.Result, error) { return r, nil }),
		Record:    func(c scmjobs.Comparison) { cmp = c },
	}
	_, _ = sh.Execute(context.Background(), scmjobs.Job{ID: "x"})
	return cmp.PrimaryDigest
}

func TestProviderErrorsSurviveTheWire(t *testing.T) {
	r := &fakeReader{err: &rlErr{after: 90 * time.Second}}
	p := startEmbedded(t, sockPath(t), r, "g1")
	c := newClient(p.path, "g1")
	res, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1))
	if err != nil {
		t.Fatal(err)
	}
	var rl rateLimitHints
	if !errors.As(res.Err, &rl) || rl.GetRetryAfter() != 90*time.Second {
		t.Fatalf("rate limit hints lost: %#v", res.Err)
	}

	r2 := &fakeReader{obsFn: func(refs []ports.SCMPRRef) []ports.SCMObservation {
		o := ports.SCMObservation{Provider: "github", Host: "github.com", Repo: "o/a", PR: ports.SCMPRObservation{Number: 1}, Error: ports.ErrSCMNotFound}
		return []ports.SCMObservation{o}
	}}
	p2 := startEmbedded(t, sockPath(t), r2, "g1")
	res, err = newClient(p2.path, "g1").Execute(context.Background(), fetchJob("g1", repoA, 1))
	if err != nil || !errors.Is(res.Observations[0].Error, ports.ErrSCMNotFound) {
		t.Fatalf("not-found sentinel lost: %v %v", err, res.Observations)
	}
}

func TestPollerRejectionsKeepTheirClass(t *testing.T) {
	r := &fakeReader{}
	p := startEmbedded(t, sockPath(t), r, "g1")
	c := newClient(p.path, "g1")
	j := scmjobs.Job{ID: "3", Operation: scmjobs.OpListPRsByRepo, SourceGeneration: "g1", Repo: repoA, PageToken: "garbage"}
	if _, err := c.Execute(context.Background(), j); !errors.Is(err, scmjobs.ErrInvalidPageToken) {
		t.Fatalf("want invalid page token, got %v", err)
	}
	// A client for a generation the poller does not hold is rejected remotely.
	if _, err := newClient(p.path, "g2").Execute(context.Background(), fetchJob("g2", repoA, 1)); !errors.Is(err, scmjobs.ErrUnknownSource) {
		t.Fatalf("want unknown source, got %v", err)
	}
	// Local validation never reaches the wire.
	cross := fetchJob("g1", repoA, 1)
	cross.PRs[0].Repo = repoB
	before := r.count()
	if _, err := c.Execute(context.Background(), cross); !errors.Is(err, scmjobs.ErrCrossRepo) || r.count() != before {
		t.Fatalf("cross repo: %v", err)
	}
}

func TestInvalidPeerIsRejectedBothWays(t *testing.T) {
	r := &fakeReader{}
	// The poller only answers a different uid: it must not answer us.
	e, _ := scmjobs.NewEmbedded(r, "g1")
	p := startPoller(t, sockPath(t), e, myUID+1)
	if _, err := newClient(p.path, "g1").Execute(context.Background(), fetchJob("g1", repoA, 1)); err == nil {
		t.Fatal("poller answered an unverified peer")
	}
	if r.count() != 0 {
		t.Fatal("job ran for an unverified peer")
	}
	// The client expects a different uid: it must not send a job.
	r2 := &fakeReader{}
	p2 := startEmbedded(t, sockPath(t), r2, "g1")
	c := newClient(p2.path, "g1")
	c.PeerUID = myUID + 1
	if _, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); !errors.Is(err, ErrInvalidPeer) {
		t.Fatalf("want invalid peer, got %v", err)
	}
	if r2.count() != 0 {
		t.Fatal("job was sent to an unverified poller")
	}
}

// rogue starts a raw server that answers every connection with reply.
func rogue(t *testing.T, reply func(net.Conn)) string {
	t.Helper()
	path := sockPath(t)
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); var req request; _ = readFrame(c, &req); reply(c) }()
		}
	}()
	return path
}

func rawFrame(c net.Conn, body string) {
	hdr := binary.BigEndian.AppendUint32(nil, uint32(len(body))) //nolint:gosec // test input
	_, _ = c.Write(append(hdr, body...))
}

func TestMalformedAndStaleResultsRejected(t *testing.T) {
	cases := map[string]func(net.Conn){
		"garbage":        func(c net.Conn) { rawFrame(c, "not json") },
		"unknown field":  func(c net.Conn) { rawFrame(c, `{"result":{"JobID":"j"},"extra":1}`) },
		"trailing":       func(c net.Conn) { rawFrame(c, `{"reject":"x"} {}`) },
		"trailing brace": func(c net.Conn) { rawFrame(c, `{"reject":"x"}}`) },
		"empty":          func(c net.Conn) { rawFrame(c, `{}`) },
		"oversize":       func(c net.Conn) { _, _ = c.Write([]byte{0xff, 0xff, 0xff, 0xff}) },
		"truncated":      func(c net.Conn) { _, _ = c.Write([]byte{0, 0, 1, 0, '{'}) },
		"wrong job": func(c net.Conn) {
			rawFrame(c, `{"result":{"JobID":"other","Operation":"fetch_pull_requests","SourceGeneration":"g1"}}`)
		},
		"wrong generation": func(c net.Conn) {
			rawFrame(c, `{"result":{"JobID":"j","Operation":"fetch_pull_requests","SourceGeneration":"old"}}`)
		},
		"wrong operation": func(c net.Conn) {
			rawFrame(c, `{"result":{"JobID":"j","Operation":"list_prs_by_repo","SourceGeneration":"g1"}}`)
		},
		"misaligned observations": func(c net.Conn) {
			rawFrame(c, `{"result":{"JobID":"j","Operation":"fetch_pull_requests","SourceGeneration":"g1"}}`)
		},
		"cross repo observation": func(c net.Conn) {
			rawFrame(c, `{"result":{"JobID":"j","Operation":"fetch_pull_requests","SourceGeneration":"g1","Observations":[{"Fetched":true,"Provider":"github","Host":"github.com","Repo":"o/b","PR":{"Number":99}}]}}`)
		},
		"listing on fetch": func(c net.Conn) {
			rawFrame(c, `{"result":{"JobID":"j","Operation":"fetch_pull_requests","SourceGeneration":"g1","NextPageToken":"x","Observations":[{"Fetched":false}]}}`)
		},
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			c := newClient(rogue(t, reply), "g1")
			c.Timeout = time.Second
			res, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1))
			if err == nil {
				t.Fatalf("accepted: %+v", res)
			}
		})
	}
}

func TestStaleHeadWithheld(t *testing.T) {
	r := &fakeReader{head: "new"}
	p := startEmbedded(t, sockPath(t), r, "g1")
	j := fetchJob("g1", repoA, 1)
	j.ExpectedHeads = []string{"old"}
	res, err := newClient(p.path, "g1").Execute(context.Background(), j)
	if err != nil || res.Observations[0].Fetched || !errors.Is(res.Observations[0].Error, scmjobs.ErrStaleHead) {
		t.Fatalf("stale head not withheld: %v %+v", err, res.Observations)
	}
	// A poller that ignores the pin is caught by the client.
	rogueExec := funcExec(func(_ context.Context, j scmjobs.Job) (scmjobs.Result, error) {
		return scmjobs.Result{JobID: j.ID, Operation: j.Operation, SourceGeneration: j.SourceGeneration,
			Observations: []ports.SCMObservation{obsFor(j.PRs[0], "new")}}, nil
	})
	p2 := startPoller(t, sockPath(t), rogueExec, myUID)
	res, err = newClient(p2.path, "g1").Execute(context.Background(), j)
	if err != nil || res.Observations[0].Fetched {
		t.Fatalf("client trusted stale head: %v %+v", err, res.Observations)
	}
}

func TestStalledPaginationRejected(t *testing.T) {
	prs := make([]ports.SCMPRObservation, 5)
	for i := range prs {
		prs[i].Number = i + 1
	}
	var token string
	stall := func(mode string) scmjobs.Executor {
		return funcExec(func(_ context.Context, j scmjobs.Job) (scmjobs.Result, error) {
			res := scmjobs.Result{JobID: j.ID, Operation: j.Operation, SourceGeneration: j.SourceGeneration}
			switch mode {
			case "empty":
				res.NextPageToken = token
			case "repeat":
				res.PRs, res.NextPageToken = prs[:1], j.PageToken
			case "forged":
				res.PRs, res.NextPageToken = prs[:1], "Zm9yZ2Vk"
			case "oversize":
				res.PRs = prs
			}
			return res, nil
		})
	}
	// A real continuation token, to make "empty page with a valid token" the
	// only defect in the first case.
	realJob := scmjobs.Job{ID: "j", Operation: scmjobs.OpListPRsByRepo, SourceGeneration: "g1", Repo: repoA, PageSize: 2}
	e, _ := scmjobs.NewEmbedded(&fakeReader{prs: prs}, "g1")
	first, _ := e.Execute(context.Background(), realJob)
	token = first.NextPageToken
	for _, mode := range []string{"empty", "forged", "oversize"} {
		p := startPoller(t, sockPath(t), stall(mode), myUID)
		if _, err := newClient(p.path, "g1").Execute(context.Background(), realJob); !errors.Is(err, scmjobs.ErrResultMismatch) {
			t.Fatalf("%s: want mismatch, got %v", mode, err)
		}
	}
	// A walk through the adapter that loops on one token ends in an error.
	loop := funcExec(func(_ context.Context, j scmjobs.Job) (scmjobs.Result, error) {
		res := scmjobs.Result{JobID: j.ID, Operation: j.Operation, SourceGeneration: j.SourceGeneration, PRs: prs[:1]}
		res.NextPageToken = token
		return res, nil
	})
	a := scmjobs.NewAdapter(loop, &fakeReader{}, "g1", "x")
	if _, err := a.ListPRsByRepo(context.Background(), repoA, time.Time{}); !errors.Is(err, scmjobs.ErrResultMismatch) {
		t.Fatalf("looping listing: %v", err)
	}
}

func TestSocketAdmitsOneSource(t *testing.T) {
	path := sockPath(t)
	startEmbedded(t, path, &fakeReader{}, "g1")
	if _, err := Listen(path); !errors.Is(err, ErrSourceInUse) {
		t.Fatalf("second source on one socket: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode: %v %v", st, err)
	}
	if d, _ := os.Stat(strings.TrimSuffix(path, "/poll.sock")); d.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", d.Mode())
	}
}

func TestStaleSocketIsReplaced(t *testing.T) {
	path := sockPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false) // leave the socket file behind, unanswered
	_ = ln.Close()
	if fi, err := os.Lstat(path); err != nil || fi.Mode().Type() != os.ModeSocket {
		t.Fatalf("setup: %v", err)
	}
	startEmbedded(t, path, &fakeReader{}, "g2")
}

func TestQueueIsBounded(t *testing.T) {
	r := &fakeReader{gate: make(chan struct{})}
	p := startEmbedded(t, sockPath(t), r, "g1")
	c := newClient(p.path, "g1")
	c.MaxInFlight, c.MaxQueued = 1, 1
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = c.Execute(context.Background(), fetchJob("g1", repoA, 1)) }()
	}
	deadline := time.Now().Add(3 * time.Second)
	for c.queued.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("want queue full, got %v", err)
	}
	close(r.gate)
	wg.Wait()
	if _, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); err != nil {
		t.Fatalf("queue did not drain: %v", err)
	}
}

func TestRateLimitCooldownIsRespected(t *testing.T) {
	r := &fakeReader{err: &rlErr{after: time.Minute}}
	p := startEmbedded(t, sockPath(t), r, "g1")
	now := time.Unix(1000, 0)
	c := newClient(p.path, "g1")
	c.Now = func() time.Time { return now }
	if res, _ := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); res.Err == nil {
		t.Fatal("expected provider rate limit")
	}
	calls := r.count()
	res, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1))
	var rl rateLimitHints
	if err != nil || !errors.As(res.Err, &rl) || rl.GetRetryAfter() <= 0 || r.count() != calls {
		t.Fatalf("poller was called during cooldown: calls %d->%d err %v res %v", calls, r.count(), err, res.Err)
	}
	now = now.Add(2 * time.Minute)
	r.mu.Lock()
	r.err = nil
	r.mu.Unlock()
	if res, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); err != nil || res.Err != nil {
		t.Fatalf("cooldown did not end: %v %v", err, res.Err)
	}
}

func TestRevokedClientAnswersNothing(t *testing.T) {
	r := &fakeReader{}
	p := startEmbedded(t, sockPath(t), r, "g1")
	c := newClient(p.path, "g1")
	c.Revoke()
	if _, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); !errors.Is(err, ErrRevoked) || r.count() != 0 {
		t.Fatalf("revoked client: %v", err)
	}
}

func TestDeadPollerIsATransportFailure(t *testing.T) {
	p := startEmbedded(t, sockPath(t), &fakeReader{}, "g1")
	p.kill()
	if _, err := newClient(p.path, "g1").Execute(context.Background(), fetchJob("g1", repoA, 1)); !errors.Is(err, ErrTransport) {
		t.Fatalf("want transport failure, got %v", err)
	}
}

func TestListenDoesNotRemoveNonSocket(t *testing.T) {
	path := sockPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(path); err == nil {
		t.Fatal("bound over a regular file")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "keep" {
		t.Fatalf("file was removed or changed: %q %v", b, err)
	}
}

func TestRevokeWhileQueuedNeverDials(t *testing.T) {
	r := &fakeReader{gate: make(chan struct{})}
	p := startEmbedded(t, sockPath(t), r, "g1")
	c := newClient(p.path, "g1")
	c.MaxInFlight, c.MaxQueued = 1, 4
	first := make(chan error, 1)
	go func() { _, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); first <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for c.queued.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	second := make(chan error, 1)
	go func() { _, err := c.Execute(context.Background(), fetchJob("g1", repoA, 2)); second <- err }()
	for c.queued.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	c.Revoke()
	close(r.gate)
	if err := <-second; !errors.Is(err, ErrRevoked) {
		t.Fatalf("queued job: %v", err)
	}
	<-first
	if r.count() != 1 {
		t.Fatalf("revoked client sent a queued job to the old poller: %d reads", r.count())
	}
}

func TestQueuedJobHonoursCooldownStartedMeanwhile(t *testing.T) {
	r := &fakeReader{gate: make(chan struct{}), err: &rlErr{after: time.Minute}}
	p := startEmbedded(t, sockPath(t), r, "g1")
	c := newClient(p.path, "g1")
	c.MaxInFlight, c.MaxQueued = 1, 4
	first := make(chan error, 1)
	go func() { _, err := c.Execute(context.Background(), fetchJob("g1", repoA, 1)); first <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for c.queued.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	type out struct {
		res scmjobs.Result
		err error
	}
	second := make(chan out, 1)
	go func() { res, err := c.Execute(context.Background(), fetchJob("g1", repoA, 2)); second <- out{res, err} }()
	for c.queued.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(r.gate) // the first job now returns a rate limit
	<-first
	o := <-second
	var rl rateLimitHints
	if o.err != nil || !errors.As(o.res.Err, &rl) {
		t.Fatalf("queued job: %v %v", o.err, o.res.Err)
	}
	if r.count() != 1 {
		t.Fatalf("queued job reached the provider during cooldown: %d reads", r.count())
	}
}

func TestListenRefusesSharedParentDirectory(t *testing.T) {
	path := sockPath(t)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(path); err == nil {
		t.Fatal("bound a socket under a group-writable directory")
	}
}

func TestConcurrentListenAdmitsOneSource(t *testing.T) {
	path := sockPath(t)
	var wg sync.WaitGroup
	var won, lost atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ln, err := Listen(path)
			if err != nil {
				lost.Add(1)
				return
			}
			won.Add(1)
			t.Cleanup(func() { _ = ln.Close() })
		}()
	}
	wg.Wait()
	if won.Load() != 1 || lost.Load() != 7 {
		t.Fatalf("won %d lost %d", won.Load(), lost.Load())
	}
}
