package museremote

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

func testConfig() Config {
	return Config{
		WorkerLogin:  "lichewangfreelancer-worker",
		Repositories: []string{"wangyu0426/agent-orchestrator"},
	}
}

func validEnvelope() Envelope {
	return Envelope{
		TaskID:         "task-1",
		IdempotencyKey: "task-1-attempt-1",
		Repository:     "wangyu0426/agent-orchestrator",
		BaseRef:        "main",
		BaseSHA:        "cf308e6e2d7f097a04f289b01eca69c60926d97c",
		Branch:         "ao/task-1-muse-remote",
		IssueNumber:    249,
		Instructions:   "Implement the task and open a draft PR.",
	}
}

func observedPR() ObservedPR {
	return ObservedPR{
		Repository:        "wangyu0426/agent-orchestrator",
		Number:            999,
		URL:               "https://github.com/wangyu0426/agent-orchestrator/pull/999",
		AuthorLogin:       "lichewangfreelancer-worker",
		HeadRepository:    "wangyu0426/agent-orchestrator",
		HeadRef:           "ao/task-1-muse-remote",
		HeadSHA:           "69af5cccacec86c79ebf6bcb314f78ca84771b10",
		BaseRef:           "main",
		BaseSHA:           "cf308e6e2d7f097a04f289b01eca69c60926d97c",
		Draft:             true,
		State:             PROpen,
		LinkedIssueNumber: 249,
	}
}

func dispatch(t *testing.T, pool *Pool, outcome Outcome) Snapshot {
	t.Helper()
	transport := &FakeTransport{Outcome: outcome}
	snap, err := pool.Dispatch(context.Background(), transport, validEnvelope())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	return snap
}

func TestEnvelopeValidation(t *testing.T) {
	cfg := testConfig()
	if err := validEnvelope().Validate(cfg); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
	cases := map[string]func(*Envelope){
		"repository not allowlisted": func(e *Envelope) { e.Repository = "someone/else" },
		"short base SHA":             func(e *Envelope) { e.BaseSHA = "cf308e6" },
		"branch equals base":         func(e *Envelope) { e.Branch = "main" },
		"branch option injection":    func(e *Envelope) { e.Branch = "-evil" },
		"local path branch":          func(e *Envelope) { e.Branch = "/home/user/worktree" },
		"local path issue URL":       func(e *Envelope) { e.IssueURL = "file:///home/user/issue" },
		"empty instructions":         func(e *Envelope) { e.Instructions = " " },
		"missing idempotency key":    func(e *Envelope) { e.IdempotencyKey = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := validEnvelope()
			mutate(&env)
			if err := env.Validate(cfg); err == nil {
				t.Fatal("envelope accepted, want rejection")
			}
		})
	}
	if err := validEnvelope().Validate(Config{}); err == nil {
		t.Fatal("empty config accepted an envelope")
	}
}

// P1-01: turn end, draft ACK, ready, approval, and closed-unmerged all
// retain occupancy. Only verified merge or audited owner resolution
// releases the pool.
func TestOccupancyRetainedUntilVerifiedMerge(t *testing.T) {
	pool := NewPool(testConfig())
	snap := dispatch(t, pool, Outcome{Kind: OutcomeTurnEnded})
	if snap.Turn != TurnEnded || !snap.Occupied() {
		t.Fatalf("after turn end: %+v, want turn_ended and occupied", snap)
	}

	obs := observedPR() // draft ACK
	snap, err := pool.Observe(validEnvelope().IdempotencyKey, obs)
	if err != nil || snap.Milestone != MilestoneACKObserved || !snap.Occupied() {
		t.Fatalf("draft ACK: %+v err=%v, want ack_observed and occupied", snap, err)
	}

	obs.Draft = false // ready / review handoff
	snap, err = pool.Observe(validEnvelope().IdempotencyKey, obs)
	if err != nil || snap.Milestone != MilestoneReviewable || !snap.Occupied() {
		t.Fatalf("ready: %+v err=%v, want reviewable and occupied", snap, err)
	}

	obs.ReviewApproved = true // approval never merges or releases
	snap, err = pool.Observe(validEnvelope().IdempotencyKey, obs)
	if err != nil || snap.Milestone != MilestoneApprovedAwaitingHuman || !snap.Occupied() {
		t.Fatalf("approved: %+v err=%v, want approved_awaiting_human and occupied", snap, err)
	}

	// A second dispatch is still refused at every stage above.
	second := validEnvelope()
	second.TaskID = "task-2"
	second.IdempotencyKey = "task-2-attempt-1"
	second.Branch = "ao/task-2-muse-remote"
	if _, err := pool.Begin(second); err == nil {
		t.Fatal("second dispatch admitted while pool occupied")
	}

	obs.State = PRMerged
	obs.MergedIntoExpectedBase = true
	snap, err = pool.Observe(validEnvelope().IdempotencyKey, obs)
	if err != nil || snap.Milestone != MilestoneCompletedVerifiedMerge || snap.Occupied() {
		t.Fatalf("verified merge: %+v err=%v, want completed and released", snap, err)
	}
	if snap.Observed == nil || snap.Observed.State != PRMerged {
		t.Fatalf("completed snapshot without merged observation: %+v", snap)
	}
	if _, err := pool.Begin(second); err != nil {
		t.Fatalf("dispatch after verified merge refused: %v", err)
	}
}

// Regression (P1-03 remaining): stale merged-PR evidence from a first
// dispatch must not complete a second dispatch, whether the second
// reuses the first branch or replays the bound PR under a new branch.
func TestStaleMergedPRCannotCompleteSecondDispatch(t *testing.T) {
	pool := NewPool(testConfig())
	dispatch(t, pool, Outcome{Kind: OutcomeTurnEnded})
	merged := observedPR()
	merged.Draft = false
	merged.State = PRMerged
	merged.MergedIntoExpectedBase = true
	snap, err := pool.Observe(validEnvelope().IdempotencyKey, merged)
	if err != nil || snap.Occupied() {
		t.Fatalf("first dispatch verified merge: %+v err=%v", snap, err)
	}

	// Same repository/branch/issue under a new dispatch identity is
	// rejected at admission, even after occupancy released.
	reused := validEnvelope()
	reused.TaskID = "task-2"
	reused.IdempotencyKey = "task-2-attempt-1"
	if _, err := pool.Begin(reused); err == nil {
		t.Fatal("second dispatch reused first dispatch's branch ownership")
	}

	// A new branch does not launder the old PR: replaying the bound
	// merged PR (head ref relabeled to the new branch) is held.
	second := reused
	second.Branch = "ao/task-2-muse-remote"
	if _, err := pool.Begin(second); err != nil {
		t.Fatalf("second dispatch with fresh branch refused: %v", err)
	}
	replay := merged
	replay.HeadRef = second.Branch
	snap, err = pool.Observe(second.IdempotencyKey, replay)
	if err == nil || snap.Milestone != MilestoneUnknownHeld || !snap.Occupied() {
		t.Fatalf("stale PR replay: %+v err=%v, want unknown_held and occupied", snap, err)
	}
}

func TestClosedUnmergedAndOwnerResolution(t *testing.T) {
	pool := NewPool(testConfig())
	dispatch(t, pool, Outcome{Kind: OutcomeTurnEnded})
	obs := observedPR()
	obs.Draft = false
	obs.State = PRClosed
	snap, err := pool.Observe(validEnvelope().IdempotencyKey, obs)
	if err != nil || snap.Milestone != MilestoneBlockedClosedUnmerged || !snap.Occupied() {
		t.Fatalf("closed unmerged: %+v err=%v, want blocked and occupied", snap, err)
	}
	if _, err := pool.ResolveByOwner(validEnvelope().IdempotencyKey, OwnerResolution{Actor: "owner"}); err == nil {
		t.Fatal("owner resolution without reason accepted")
	}
	snap, err = pool.ResolveByOwner(validEnvelope().IdempotencyKey,
		OwnerResolution{Actor: "wangyu0426", Reason: "closed unmerged; superseded"})
	if err != nil || snap.Milestone != MilestoneOwnerResolved || snap.Occupied() {
		t.Fatalf("owner resolution: %+v err=%v, want resolved and released", snap, err)
	}
	if snap.Resolution == nil || snap.Resolution.Actor != "wangyu0426" {
		t.Fatalf("resolution not published atomically: %+v", snap)
	}
}

// P1-03: transport outcomes carry no evidence. Turn end alone, and
// mismatched observations, hold the dispatch.
func TestTransportCannotSupplyEvidence(t *testing.T) {
	pool := NewPool(testConfig())
	snap := dispatch(t, pool, Outcome{Kind: OutcomeTurnEnded})
	if snap.Milestone != MilestoneNone || snap.Observed != nil {
		t.Fatalf("turn end produced delivery evidence: %+v", snap)
	}

	mismatches := map[string]func(*ObservedPR){
		"operator author":   func(o *ObservedPR) { o.AuthorLogin = "wangyu0426" },
		"fork head":         func(o *ObservedPR) { o.HeadRepository = "someone/agent-orchestrator" },
		"wrong branch":      func(o *ObservedPR) { o.HeadRef = "ao/other" },
		"wrong base":        func(o *ObservedPR) { o.BaseRef = "develop" },
		"wrong issue":       func(o *ObservedPR) { o.LinkedIssueNumber = 151 },
		"short head SHA":    func(o *ObservedPR) { o.HeadSHA = "69af5cc" },
		"merged unverified": func(o *ObservedPR) { o.State = PRMerged },
		"wrong repository":  func(o *ObservedPR) { o.Repository = "wangyu0426/other" },
	}
	for name, mutate := range mismatches {
		t.Run(name, func(t *testing.T) {
			obs := observedPR()
			mutate(&obs)
			snap, err := pool.Observe(validEnvelope().IdempotencyKey, obs)
			if err == nil {
				t.Fatalf("mismatched observation accepted: %+v", snap)
			}
			if snap.Milestone != MilestoneUnknownHeld || !snap.Occupied() {
				t.Fatalf("mismatch: %+v, want unknown_held and occupied", snap)
			}
		})
	}
}

func TestAmbiguousCandidatesHold(t *testing.T) {
	pool := NewPool(testConfig())
	dispatch(t, pool, Outcome{Kind: OutcomeTurnEnded})
	one := observedPR()
	two := observedPR()
	two.Number = 1000
	snap, err := pool.ObserveCandidates(validEnvelope().IdempotencyKey, []ObservedPR{one, two})
	if err == nil || snap.Milestone != MilestoneUnknownHeld || !snap.Occupied() {
		t.Fatalf("ambiguous candidates: %+v err=%v, want held", snap, err)
	}
	snap, err = pool.ObserveCandidates(validEnvelope().IdempotencyKey, nil)
	if err == nil || !snap.Occupied() {
		t.Fatalf("no candidates: %+v err=%v, want held with error", snap, err)
	}
}

func TestApprovalPinnedToExactHead(t *testing.T) {
	pool := NewPool(testConfig())
	dispatch(t, pool, Outcome{Kind: OutcomeTurnEnded})
	obs := observedPR()
	obs.Draft = false
	obs.ReviewApproved = true
	snap, err := pool.Observe(validEnvelope().IdempotencyKey, obs)
	if err != nil || snap.Milestone != MilestoneApprovedAwaitingHuman {
		t.Fatalf("approved: %+v err=%v", snap, err)
	}
	// New head without fresh approval: stale approval must not carry.
	obs.HeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	obs.ReviewApproved = false
	snap, err = pool.Observe(validEnvelope().IdempotencyKey, obs)
	if err != nil || snap.Milestone != MilestoneReviewable || !snap.Occupied() {
		t.Fatalf("new head: %+v err=%v, want reviewable and occupied", snap, err)
	}
}

func TestTransportErrorAndNotSubmittedRetainOccupancy(t *testing.T) {
	pool := NewPool(testConfig())
	transport := &FakeTransport{Err: errors.New("connection reset")}
	snap, err := pool.Dispatch(context.Background(), transport, validEnvelope())
	if err == nil || snap.Turn != TurnUnknown || snap.Milestone != MilestoneUnknownHeld || !snap.Occupied() {
		t.Fatalf("transport error: %+v err=%v, want unknown held and occupied", snap, err)
	}
	if transport.Calls() != 1 {
		t.Fatalf("transport calls = %d, want 1 (no retry)", transport.Calls())
	}

	pool = NewPool(testConfig())
	snap = dispatch(t, pool, Outcome{Kind: OutcomeNotSubmitted})
	if snap.Turn != TurnNotSubmitted || !snap.Occupied() {
		t.Fatalf("not submitted: %+v, want occupancy retained per delegated contract", snap)
	}
}

func TestInvalidTransitionsRejected(t *testing.T) {
	pool := NewPool(testConfig())
	dispatch(t, pool, Outcome{Kind: OutcomeTurnEnded})
	// A second outcome for a finished turn is invalid and changes nothing.
	if _, err := pool.recordOutcome(validEnvelope().IdempotencyKey, Outcome{Kind: OutcomeTurnEnded}); err == nil {
		t.Fatal("duplicate turn outcome accepted")
	}
	snap, _ := pool.Snapshot(validEnvelope().IdempotencyKey)
	if snap.Turn != TurnEnded {
		t.Fatalf("invalid transition mutated state: %+v", snap)
	}
	// Duplicate dispatch identity is rejected.
	if _, err := pool.Begin(validEnvelope()); err == nil {
		t.Fatal("duplicate idempotency key dispatched")
	}
	// Observation after release cannot reopen a completed dispatch.
	obs := observedPR()
	obs.Draft = false
	obs.State = PRMerged
	obs.MergedIntoExpectedBase = true
	if _, err := pool.Observe(validEnvelope().IdempotencyKey, obs); err != nil {
		t.Fatalf("verified merge: %v", err)
	}
	if _, err := pool.Observe(validEnvelope().IdempotencyKey, obs); err == nil {
		t.Fatal("observation reopened a completed dispatch")
	}
}

// P1-02: genuinely concurrent access. Exactly one dispatch wins
// occupancy; concurrent outcome/observation/snapshot traffic is race-
// free and snapshots are always internally consistent.
func TestConcurrentDispatchSingleWinner(t *testing.T) {
	pool := NewPool(testConfig())
	const contenders = 16
	var wg sync.WaitGroup
	results := make(chan error, contenders)
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			env := validEnvelope()
			env.TaskID = fmt.Sprintf("task-%d", i)
			env.IdempotencyKey = fmt.Sprintf("task-%d-attempt-1", i)
			_, err := pool.Begin(env)
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("occupancy winners = %d, want exactly 1", wins)
	}
}

func TestConcurrentOutcomeObserveSnapshotConsistency(t *testing.T) {
	pool := NewPool(testConfig())
	env := validEnvelope()
	if _, err := pool.Begin(env); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	merged := observedPR()
	merged.Draft = false
	merged.State = PRMerged
	merged.MergedIntoExpectedBase = true

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _ = pool.recordOutcome(env.IdempotencyKey, Outcome{Kind: OutcomeTurnEnded})
		}()
		go func() {
			defer wg.Done()
			_, _ = pool.Observe(env.IdempotencyKey, merged)
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				snap, ok := pool.Snapshot(env.IdempotencyKey)
				if !ok {
					t.Error("snapshot missing")
					return
				}
				// Atomic publication: a completed milestone always
				// carries its merged observation in the same snapshot.
				if snap.Milestone == MilestoneCompletedVerifiedMerge &&
					(snap.Observed == nil || snap.Observed.State != PRMerged) {
					t.Errorf("terminal state observable without evidence: %+v", snap)
					return
				}
				if snap.Occupied() == snap.Milestone.ReleasesOccupancy() {
					t.Errorf("occupancy inconsistent with milestone: %+v", snap)
					return
				}
			}
		}()
	}
	wg.Wait()
	snap, _ := pool.Snapshot(env.IdempotencyKey)
	if snap.Milestone != MilestoneCompletedVerifiedMerge || snap.Occupied() {
		t.Fatalf("final snapshot: %+v, want completed and released", snap)
	}
	// Mutating a returned snapshot must not mutate pool state.
	snap.Observed.State = PROpen
	again, _ := pool.Snapshot(env.IdempotencyKey)
	if again.Observed.State != PRMerged {
		t.Fatal("snapshot mutation escaped into pool state")
	}
}
