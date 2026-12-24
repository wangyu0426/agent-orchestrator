package session

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/artifactversions"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// A repeated session list must not walk or write each session's artifact tree
// again: with artifact-heavy sessions that was the dominant cost of the list
// (seconds for 50 sessions of several hundred files).
func TestListDoesNotRescanArtifactsOnEveryRead(t *testing.T) {
	var statements atomic.Int64
	store, dataDir := openCountingStore(t, &statements)
	svc := NewWithDeps(Deps{
		Store: store, DataDir: dataDir, ArtifactTracker: artifactversions.New(store, dataDir, nil),
		Clock: func() time.Time { return listFixtureTime.Add(time.Hour) },
	})
	files := make([]string, 300)
	for i := range files {
		files[i] = fmt.Sprintf("d%d/f%d.md", i%20, i)
	}
	const sessions = 20
	for i := 0; i < sessions; i++ {
		addListSession(t, store, dataDir, listShape{name: "a", files: files, persisted: domain.SessionOutputArtifact}, i+1)
	}
	active := true
	list := func() (time.Duration, int) {
		statements.Store(0)
		start := time.Now()
		page, err := svc.ListPage(context.Background(), ListFilter{Active: &active, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Sessions) != sessions || len(page.Sessions[0].ArtifactFiles) != len(files) {
			t.Fatalf("listed %d sessions with %d files", len(page.Sessions), len(page.Sessions[0].ArtifactFiles))
		}
		return time.Since(start), int(statements.Load())
	}
	cold, _ := list()
	warm, stmts := list()
	t.Logf("cold %v, warm %v (%d statements)", cold, warm, stmts)
	if stmts > 10 {
		t.Fatalf("warm list ran %d statements, want a constant number (no per-session artifact work)", stmts)
	}
	// A single-session read stays fresh: it is not served from the list cache.
	if _, err := svc.Get(context.Background(), page0ID(t, svc)); err != nil {
		t.Fatal(err)
	}
}

func page0ID(t *testing.T, svc *Service) domain.SessionID {
	t.Helper()
	active := true
	page, err := svc.ListPage(context.Background(), ListFilter{Active: &active, Limit: 1})
	if err != nil || len(page.Sessions) == 0 {
		t.Fatalf("list: %v", err)
	}
	return page.Sessions[0].ID
}
