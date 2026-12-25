package scmpoller

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var (
	repoA   = ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "a", Repo: "o/a"}
	repoB   = ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "b", Repo: "o/b"}
	repoGL  = ports.SCMRepo{Provider: "gitlab", Host: "gitlab.com", Owner: "o", Name: "g", Repo: "o/g"}
	myUID   = uint32(os.Getuid())
	baseGen = "embedded-1"
)

type rlErr struct{ after time.Duration }

func (e *rlErr) Error() string                { return "rate limited" }
func (e *rlErr) GetRetryAfter() time.Duration { return e.after }
func (e *rlErr) GetResetAt() time.Time        { return time.Time{} }

type fakeReader struct {
	mu    sync.Mutex
	calls int
	prs   []ports.SCMPRObservation
	err   error
	head  string
	gate  chan struct{} // when set, FetchPullRequests blocks until closed
	obsFn func(refs []ports.SCMPRRef) []ports.SCMObservation
}

func (f *fakeReader) hit() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.err
}
func (f *fakeReader) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func (f *fakeReader) ParseRepository(string) (ports.SCMRepo, bool) { return repoA, true }
func (f *fakeReader) RepoPRListGuard(context.Context, ports.SCMRepo, string) (ports.SCMGuardResult, error) {
	return ports.SCMGuardResult{ETag: "e1"}, f.hit()
}
func (f *fakeReader) ListPRsByRepo(context.Context, ports.SCMRepo, time.Time) ([]ports.SCMPRObservation, error) {
	return f.prs, f.hit()
}
func (f *fakeReader) CommitChecksGuard(context.Context, ports.SCMRepo, string, string) (ports.SCMGuardResult, error) {
	return ports.SCMGuardResult{NotModified: true}, f.hit()
}
func (f *fakeReader) FetchPullRequests(_ context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	if f.gate != nil {
		<-f.gate
	}
	if err := f.hit(); err != nil {
		return nil, err
	}
	if f.obsFn != nil {
		return f.obsFn(refs), nil
	}
	head := f.head
	if head == "" {
		head = "sha"
	}
	out := make([]ports.SCMObservation, len(refs))
	for i, r := range refs {
		out[i] = obsFor(r, head)
	}
	return out, nil
}
func (f *fakeReader) FetchFailedCheckLogTail(context.Context, ports.SCMRepo, ports.SCMCheckObservation) (string, error) {
	return "tail", f.hit()
}
func (f *fakeReader) FetchReviewThreads(context.Context, ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	return ports.SCMReviewObservation{Decision: "approved"}, f.hit()
}

func obsFor(r ports.SCMPRRef, head string) ports.SCMObservation {
	return ports.SCMObservation{Fetched: true, Provider: r.Repo.Provider, Host: r.Repo.Host, Repo: r.Repo.Repo,
		PR: ports.SCMPRObservation{Number: r.Number, HeadSHA: head}}
}

func ref(repo ports.SCMRepo, n int) ports.SCMPRRef { return ports.SCMPRRef{Repo: repo, Number: n} }

func fetchJob(gen string, repo ports.SCMRepo, n int) scmjobs.Job {
	return scmjobs.Job{ID: "j", Operation: scmjobs.OpFetchPullRequests, SourceGeneration: gen, Repo: repo, PRs: []ports.SCMPRRef{ref(repo, n)}}
}

func sockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "scmp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d", "poll.sock")
}

// poller is a running Server over a fake reader.
type poller struct {
	path string
	ln   net.Listener
	done chan struct{}
}

func (p *poller) kill() { _ = p.ln.Close(); <-p.done }

func startPoller(t *testing.T, path string, exec scmjobs.Executor, uid uint32) *poller {
	t.Helper()
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	p := &poller{path: path, ln: ln, done: make(chan struct{})}
	srv := &Server{Exec: exec, AllowUID: uid, JobTimeout: 5 * time.Second}
	go func() { defer close(p.done); _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })
	return p
}

func startEmbedded(t *testing.T, path string, r scmjobs.Reader, gen string) *poller {
	t.Helper()
	e, err := scmjobs.NewEmbedded(r, gen)
	if err != nil {
		t.Fatal(err)
	}
	return startPoller(t, path, e, myUID)
}

func newClient(path, gen string) *Client {
	return &Client{Path: path, Generation: gen, PeerUID: myUID, Timeout: 5 * time.Second}
}

// funcExec adapts a function to scmjobs.Executor.
type funcExec func(context.Context, scmjobs.Job) (scmjobs.Result, error)

func (f funcExec) Execute(ctx context.Context, j scmjobs.Job) (scmjobs.Result, error) {
	return f(ctx, j)
}
