package store_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reactpending"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

const reactURL = "https://example/pr/9"

type reactEnv struct {
	s     *sqlite.Store
	owner domain.SessionID
	base  time.Time
}

func newReactEnv(t *testing.T) reactEnv {
	t.Helper()
	s := newTestStore(t)
	seedProject(t, s, "rx")
	rec, err := s.CreateSession(context.Background(), sampleRecord("rx"))
	if err != nil {
		t.Fatal(err)
	}
	return reactEnv{s: s, owner: rec.ID, base: time.Now().UTC().Truncate(time.Second)}
}

func (e reactEnv) write(t *testing.T, head string, in reactpending.Intent) reactpending.AppendOutcome {
	t.Helper()
	pr := domain.PullRequest{URL: reactURL, SessionID: e.owner, Number: 9, HeadSHA: head, UpdatedAt: e.base}
	checks := []domain.PullRequestCheck{{Name: "build", CommitHash: head, Status: "failed", CreatedAt: e.base}}
	in.PRURL = reactURL
	if in.HeadSHA == "" {
		in.HeadSHA = head
	}
	out, err := e.s.WriteSCMObservationWithReaction(context.Background(), pr, checks, nil, nil, nil, ports.ReviewWritePreserve, in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (e reactEnv) enable(t *testing.T) {
	t.Helper()
	if _, _, err := e.s.ReconcileHistoricalReactions(context.Background(), e.base); err != nil {
		t.Fatal(err)
	}
}

func intentAt(sig string, at time.Time) reactpending.Intent {
	return reactpending.Intent{Signature: sig, ObservedAt: at}
}

// Observation and pending reaction commit together: the reaction is durable
// when no lifecycle callback ever ran (the crash window), and a repeated
// observation does not owe a second reaction.
func TestObservationAndPendingReactionCommitTogether(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	e.enable(t)
	if got := e.write(t, "h1", intentAt("sig1", e.base)); got != reactpending.Appended {
		t.Fatalf("got %s", got)
	}
	// "Crash": nothing consumed. A reopened reader still sees pending work and the PR facts.
	pending, err := e.s.ListPendingReactions(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].Revision != 1 || pending[0].SessionID != string(e.owner) {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
	if checks, _ := e.s.ListChecks(ctx, reactURL); len(checks) != 1 {
		t.Fatalf("observation facts missing: %+v", checks)
	}
	if got := e.write(t, "h1", intentAt("sig1", e.base)); got != reactpending.Duplicate {
		t.Fatalf("replayed observation: %s", got)
	}
	if p, _ := e.s.ListPendingReactions(ctx, 10); len(p) != 1 || p[0].Revision != 1 {
		t.Fatalf("duplicate advanced revision: %+v", p)
	}
}

// An unusable intent fails the whole transaction: no observation facts land
// without their pending reaction.
func TestInvalidIntentRollsBackObservation(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	pr := domain.PullRequest{URL: reactURL, SessionID: e.owner, Number: 9, UpdatedAt: e.base}
	_, err := e.s.WriteSCMObservationWithReaction(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve, reactpending.Intent{PRURL: reactURL})
	if !errors.Is(err, reactpending.ErrInvalidIntent) {
		t.Fatalf("err=%v", err)
	}
	if _, ok, _ := e.s.GetPR(ctx, reactURL); ok {
		t.Fatal("observation committed without its reaction")
	}
}

// An old check replayed after a force-push owes no reaction and does not
// displace the newer revision.
func TestReplayedOldCheckAfterForcePushIsStale(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	e.enable(t)
	e.write(t, "new", intentAt("fresh", e.base.Add(time.Minute)))
	// Same-head observation whose checks are for the pre-push commit.
	stale := intentAt("old", e.base.Add(2*time.Minute))
	stale.HeadSHA = "new"
	stale.CheckHeads = []string{"old"}
	if got := e.write(t, "new", stale); got != reactpending.Stale {
		t.Fatalf("old-head checks: %s", got)
	}
	// An observation timestamped before the recorded one is stale too.
	if got := e.write(t, "old", intentAt("older", e.base)); got != reactpending.Stale {
		t.Fatalf("older observation: %s", got)
	}
	row, _, _ := e.s.GetPendingReaction(ctx, reactURL)
	if row.Revision != 1 || row.Signature != "fresh" || row.HeadSHA != "new" {
		t.Fatalf("stale replay displaced current row: %+v", row)
	}
}

// A burst collapses: only the newest revision is consumable and applies once.
func TestConsumeByRevisionAppliesCurrentOnce(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	e.enable(t)
	e.write(t, "h1", intentAt("a", e.base))
	e.write(t, "h1", intentAt("b", e.base.Add(time.Second)))
	if _, out, _ := e.s.ConsumePendingReaction(ctx, reactURL, 1); out != reactpending.Superseded {
		t.Fatalf("old revision: %s", out)
	}
	row, out, err := e.s.ConsumePendingReaction(ctx, reactURL, 2)
	if err != nil || out != reactpending.Consumed || row.Signature != "b" {
		t.Fatalf("out=%s row=%+v err=%v", out, row, err)
	}
	if _, out, _ := e.s.ConsumePendingReaction(ctx, reactURL, 2); out != reactpending.NotPending {
		t.Fatalf("second consume: %s", out)
	}
	if p, _ := e.s.ListPendingReactions(ctx, 10); len(p) != 0 {
		t.Fatalf("still pending: %+v", p)
	}
}

// Ownership transferred between persistence and consumption: the row is
// re-bound to the new owner, nothing is consumed for the old one, and the
// reaction then applies once for the new owner.
func TestOwnershipTransferDuringRecoveryRebindsThenConsumes(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	e.enable(t)
	e.write(t, "h1", intentAt("a", e.base))
	rec2, err := e.s.CreateSession(ctx, sampleRecord("rx"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.ClaimPR(ctx, domain.PullRequest{URL: reactURL, SessionID: rec2.ID, Number: 9, UpdatedAt: e.base}, nil, nil, nil, nil, ports.ReviewWritePreserve, true); err != nil {
		t.Fatal(err)
	}
	row, out, err := e.s.ConsumePendingReaction(ctx, reactURL, 1)
	if err != nil || out != reactpending.OwnerChanged || row.SessionID != string(rec2.ID) {
		t.Fatalf("out=%s row=%+v err=%v", out, row, err)
	}
	if p, _ := e.s.ListPendingReactions(ctx, 10); len(p) != 1 || p[0].SessionID != string(rec2.ID) {
		t.Fatalf("not re-bound and pending: %+v", p)
	}
	if _, out, _ := e.s.ConsumePendingReaction(ctx, reactURL, 1); out != reactpending.Consumed {
		t.Fatalf("new owner consume: %s", out)
	}
}

// A dropped final page never clears a blocker, unknown ones survive, and only a
// full observation replaces the list.
func TestPartialObservationPreservesUnknownBlockers(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	e.enable(t)
	full := intentAt("a", e.base)
	full.Blockers = []string{"unknown:provider-gate", "ci"}
	e.write(t, "h1", full)
	part := intentAt("b", e.base.Add(time.Second))
	part.Partial = true
	part.Blockers = []string{"page-dropped"}
	e.write(t, "h1", part)
	row, _, _ := e.s.GetPendingReaction(ctx, reactURL)
	if !row.Partial || !reflect.DeepEqual(row.Blockers, []string{"unknown:provider-gate", "ci", "page-dropped"}) {
		t.Fatalf("partial dropped blockers: %+v", row)
	}
	fullAgain := intentAt("c", e.base.Add(2*time.Second))
	fullAgain.Blockers = []string{"ci"}
	e.write(t, "h1", fullAgain)
	row, _, _ = e.s.GetPendingReaction(ctx, reactURL)
	if row.Partial || !reflect.DeepEqual(row.Blockers, []string{"ci"}) {
		t.Fatalf("full observation should replace: %+v", row)
	}
}

// Merge is never inferred: the row carries no merge/terminal state and the PR
// state is whatever the observation wrote, even for a partial one.
func TestPendingReactionNeverChangesPRState(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	e.enable(t)
	part := intentAt("a", e.base)
	part.Partial = true
	e.write(t, "h1", part)
	pr, ok, err := e.s.GetPR(ctx, reactURL)
	if err != nil || !ok || pr.Merged || pr.Closed {
		t.Fatalf("pr=%+v ok=%v err=%v", pr, ok, err)
	}
}

func TestReconcileHoldsUncertainHistoricalAndGatesScans(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	if _, err := e.s.ListPendingReactions(ctx, 1); !errors.Is(err, reactpending.ErrScanDisabled) {
		t.Fatalf("scan before reconcile: %v", err)
	}
	mk := func(url string, ci domain.CIState, sig string) {
		t.Helper()
		if err := e.s.WritePR(ctx, domain.PullRequest{URL: url, SessionID: e.owner, Number: 1, CI: ci, UpdatedAt: e.base}, nil, nil); err != nil {
			t.Fatal(err)
		}
		if sig != "" {
			if err := e.s.UpdatePRLastNudgeSignature(ctx, url, sig); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("https://example/pr/1", domain.CIFailing, "")   // owes, unproven -> held
	mk("https://example/pr/2", domain.CIFailing, "{}") // owes, durable signature -> consumed
	mk("https://example/pr/3", domain.CIPassing, "")   // owes nothing -> consumed
	consumed, held, err := e.s.ReconcileHistoricalReactions(ctx, e.base)
	if err != nil || consumed != 2 || held != 1 {
		t.Fatalf("consumed=%d held=%d err=%v", consumed, held, err)
	}
	row, _, _ := e.s.GetPendingReaction(ctx, "https://example/pr/1")
	if row.State != reactpending.StateHeld || row.HoldReason != reactpending.HoldUncertainHistorical {
		t.Fatalf("not held: %+v", row)
	}
	if p, err := e.s.ListPendingReactions(ctx, 10); err != nil || len(p) != 0 {
		t.Fatalf("historical surfaced as pending: %+v err=%v", p, err)
	}
	if _, out, _ := e.s.ConsumePendingReaction(ctx, "https://example/pr/1", 1); out != reactpending.NotPending {
		t.Fatalf("held row consumed: %s", out)
	}
	if c, h, err := e.s.ReconcileHistoricalReactions(ctx, e.base); err != nil || c+h != 0 {
		t.Fatalf("rerun not idempotent: %d %d %v", c, h, err)
	}
	// A fresh full observation is current evidence and releases the hold.
	in := intentAt("fresh", e.base.Add(time.Minute))
	in.PRURL = "https://example/pr/1"
	pr := domain.PullRequest{URL: in.PRURL, SessionID: e.owner, Number: 1, CI: domain.CIFailing, UpdatedAt: e.base}
	if out, err := e.s.WriteSCMObservationWithReaction(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve, in); err != nil || out != reactpending.Appended {
		t.Fatalf("out=%s err=%v", out, err)
	}
	if p, _ := e.s.ListPendingReactions(ctx, 10); len(p) != 1 || p[0].Revision != 2 {
		t.Fatalf("hold not released: %+v", p)
	}
}

// An observation under a URL alias (renamed repository) binds its pending
// reaction to the canonical stored PR instead of failing and rolling back.
func TestAliasObservationBindsReactionToCanonicalPR(t *testing.T) {
	e := newReactEnv(t)
	ctx := context.Background()
	e.enable(t)
	oldURL := "https://github.com/old-owner/example/pull/30"
	currentURL := "https://github.com/new-owner/example/pull/30"
	if err := e.s.WriteSCMObservation(ctx, domain.PullRequest{
		URL: currentURL, URLAlias: oldURL, SessionID: e.owner, Number: 30, Provider: "github", Host: "github.com", ProviderID: "PR_stable_30", UpdatedAt: e.base,
	}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	// Legacy/weak observation: only the old URL, no provider identity.
	in := intentAt("alias", e.base.Add(time.Minute))
	in.PRURL = oldURL
	out, err := e.s.WriteSCMObservationWithReaction(ctx,
		domain.PullRequest{URL: oldURL, SessionID: e.owner, Number: 30, CI: domain.CIFailing, UpdatedAt: e.base.Add(time.Minute)},
		nil, nil, nil, nil, ports.ReviewWritePreserve, in)
	if err != nil || out != reactpending.Appended {
		t.Fatalf("out=%s err=%v", out, err)
	}
	row, ok, _ := e.s.GetPendingReaction(ctx, currentURL)
	if !ok || row.Revision != 1 {
		t.Fatalf("reaction not bound to canonical URL: %+v ok=%v", row, ok)
	}
	if _, ok, _ := e.s.GetPendingReaction(ctx, oldURL); ok {
		t.Fatal("reaction stored under alias")
	}
}
