package scmpoller

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
)

// The baseline is the embedded executor on the same fake reader; the
// difference is the cost of the private transport alone. The provider's own
// latency, which dominates real polls, is not modelled.
func BenchmarkEmbedded(b *testing.B) {
	e, _ := scmjobs.NewEmbedded(&fakeReader{}, "g1")
	j := fetchJob("g1", repoA, 1)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Execute(context.Background(), j); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIsolated(b *testing.B) {
	path, err := benchPath()
	if err != nil {
		b.Fatal(err)
	}
	e, _ := scmjobs.NewEmbedded(&fakeReader{}, "g1")
	ln, err := Listen(path)
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	go (&Server{Exec: e, AllowUID: myUID, MaxConns: 64}).Serve(ln)
	c := newClient(path, "g1")
	j := fetchJob("g1", repoA, 1)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Execute(context.Background(), j); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIsolatedParallel(b *testing.B) {
	path, err := benchPath()
	if err != nil {
		b.Fatal(err)
	}
	e, _ := scmjobs.NewEmbedded(&fakeReader{}, "g1")
	ln, err := Listen(path)
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	go (&Server{Exec: e, AllowUID: myUID, MaxConns: 64}).Serve(ln)
	c := newClient(path, "g1")
	c.MaxInFlight, c.MaxQueued = 8, 1024
	j := fetchJob("g1", repoA, 1)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := c.Execute(context.Background(), j); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func benchPath() (string, error) {
	dir, err := os.MkdirTemp("/tmp", "scmb")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "d", "poll.sock"), nil
}
