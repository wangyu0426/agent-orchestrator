package scm

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lab/observe/scmjobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Recorded comparison for OBSERVE (#195): the unchanged observer, reading
// through scmjobs jobs, must persist and notify exactly what it does reading
// the provider directly. The scenario covers GitHub attribution (own PR
// attaches, another author's and a fork's do not), a refresh of a known PR and
// the partial-write path where a per-observation failure writes nothing.

type parityRun struct {
	writes  []fakeWrite
	observe []ports.SCMObservation
}

func runParity(t *testing.T, routed bool) parityRun {
	t.Helper()
	now := time.Unix(1_800_000_000, 0).UTC()
	store := testStoreWithSession()
	store.prs["p-1"] = []domain.PullRequest{knownPR(1)}
	merged := testObs(1)
	merged.PR.Merged, merged.PR.State = true, "merged"
	own, other, fork := testObs(2), testObs(3), testObs(4)
	own.PR.Author, own.PR.HeadRepo = "alice", "o/r"
	other.PR.Author, other.PR.HeadRepo = "bob", "o/r"
	fork.PR.Author, fork.PR.HeadRepo = "alice", "fork/r"
	fp := &fakeProvider{
		openPRs:      map[string][]ports.SCMPRObservation{prKey(testRepo, 0): {own.PR, other.PR, fork.PR}},
		observations: map[string]ports.SCMObservation{prKey(testRepo, 1): merged, prKey(testRepo, 2): own, prKey(testRepo, 3): other, prKey(testRepo, 4): fork},
		identity:     ports.SCMIdentity{Login: "alice", Human: true},
	}
	var provider Provider = fp
	if routed {
		exec, err := scmjobs.NewEmbedded(fp, "gen-1")
		if err != nil {
			t.Fatal(err)
		}
		provider = scmjobs.NewAdapter(exec, fp, "gen-1", "parity")
	}
	lc := &fakeLifecycle{}
	// Identity resolution stays with the daemon-side resolver in both runs.
	obs := New(provider, store, lc, Config{Logger: quietSlog(), Clock: func() time.Time { return now }, ScopedIdentityResolver: fp})
	ctx := context.Background()
	if err := obs.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	// Partial failure: the refresh of PR #1 fails for this poll. Nothing may
	// be written for it, and the failure is not treated as a closed PR.
	fp.fetchObsErrors = map[string]error{prKey(testRepo, 1): errors.New("transient provider failure")}
	now = now.Add(10 * time.Minute)
	if err := obs.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	return parityRun{writes: store.writes, observe: lc.observed}
}

func TestSCMJobsRoutedReadsMatchDirectReads(t *testing.T) {
	direct := runParity(t, false)
	routed := runParity(t, true)
	if len(direct.writes) == 0 {
		t.Fatal("scenario wrote nothing; comparison is vacuous")
	}
	attached := map[int]bool{}
	for _, w := range direct.writes {
		attached[w.pr.Number] = true
	}
	if !attached[1] || !attached[2] || attached[3] || attached[4] {
		t.Fatalf("direct run attribution unexpected: %v", attached)
	}
	if !reflect.DeepEqual(direct.writes, routed.writes) {
		t.Fatalf("writes differ\ndirect: %+v\nrouted: %+v", direct.writes, routed.writes)
	}
	// Observations delivered to lifecycle are fetched, so compare them by value
	// through JSON (reflect.DeepEqual on error-bearing structs is unsound).
	dj, _ := json.Marshal(direct.observe)
	rj, _ := json.Marshal(routed.observe)
	if string(dj) != string(rj) {
		t.Fatalf("lifecycle observations differ\ndirect: %+v\nrouted: %+v", direct.observe, routed.observe)
	}
}
