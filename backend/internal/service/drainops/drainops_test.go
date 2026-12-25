package drainops_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/drainops"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const owner = "owner-2026-12-25"

func newOps(t *testing.T, register bool) (*drainops.Service, interface {
	Admit(context.Context, string, drainbarrier.Source) (func(), error)
}) {
	t.Helper()
	st := sqlitetest.MustOpen(t)
	if register {
		if err := st.RegisterProductionDrainSources(); err != nil {
			t.Fatal(err)
		}
	}
	return drainops.New(st, "inc-lab"), st
}

func TestLabRehearsalActivateCommitAckVerifyClear(t *testing.T) {
	ctx := context.Background()
	ops, guard := newOps(t, true)

	// Dormant: nothing is held before activation, and no barrier can commit.
	if _, err := ops.Commit(ctx, drainbarrier.Plan{PlanID: "p", Scope: drainbarrier.ProjectScope("a"), OwnerRequest: owner}); !errors.Is(err, drainbarrier.ErrBridgeInactive) {
		t.Fatalf("commit before activation err = %v", err)
	}
	if err := ops.Activate(ctx, " "); !errors.Is(err, drainbarrier.ErrInvalid) {
		t.Fatalf("activation without owner err = %v", err)
	}
	if err := ops.Activate(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := ops.Activate(ctx, owner); err != nil {
		t.Fatalf("activation is not idempotent: %v", err)
	}

	// An admission section in scope is open when the barrier commits.
	release, err := guard.Admit(ctx, drainbarrier.ProjectScope("a"), drainbarrier.SourceReview)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Commit(ctx, drainbarrier.Plan{PlanID: "p", Scope: drainbarrier.ProjectScope("a"), OwnerRequest: owner}); err != nil {
		t.Fatal(err)
	}
	// Held in scope, free elsewhere, unknown scope held.
	if _, err := guard.Admit(ctx, drainbarrier.ProjectScope("a"), drainbarrier.SourceReview); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("in-scope admit err = %v", err)
	}
	if _, err := guard.Admit(ctx, drainbarrier.ScopeForProject(""), drainbarrier.SourceReview); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("empty-project admit err = %v", err)
	}
	other, err := guard.Admit(ctx, drainbarrier.ProjectScope("b"), drainbarrier.SourceReview)
	if err != nil {
		t.Fatalf("unrelated scope held: %v", err)
	}
	other()

	// Idle alone fails: nothing acked yet.
	if v, err := ops.Verify(ctx, "p"); err != nil || v.Quiescent || len(v.Missing) != len(drainbarrier.Sources) {
		t.Fatalf("unacked verdict = %+v, %v", v, err)
	}
	if err := ops.Clear(ctx, "p", owner); !errors.Is(err, drainbarrier.ErrNotQuiescent) {
		t.Fatalf("clear before verify err = %v", err)
	}
	if failed := ops.AckAll(ctx, "p"); len(failed) != 0 {
		t.Fatalf("acks failed: %v", failed)
	}
	// Every source acked, but the open section is still in flight.
	v, err := ops.Verify(ctx, "p")
	if err != nil || v.Quiescent || len(v.Missing) != 0 || len(v.Blockers) != 1 {
		t.Fatalf("in-flight verdict = %+v, %v", v, err)
	}
	if err := ops.Clear(ctx, "p", owner); !errors.Is(err, drainbarrier.ErrNotQuiescent) {
		t.Fatalf("clear with in-flight err = %v", err)
	}
	release()
	if v, err = ops.Verify(ctx, "p"); err != nil || !v.Quiescent {
		t.Fatalf("settled verdict = %+v, %v", v, err)
	}
	if err := ops.Clear(ctx, "p", "someone else"); !errors.Is(err, drainbarrier.ErrOwnerMismatch) {
		t.Fatalf("wrong owner err = %v", err)
	}
	if err := ops.Clear(ctx, "other-plan", owner); !errors.Is(err, drainbarrier.ErrUnknownPlan) {
		t.Fatalf("wrong plan err = %v", err)
	}
	if err := ops.Clear(ctx, "p", owner); err != nil {
		t.Fatal(err)
	}
	reopened, err := guard.Admit(ctx, drainbarrier.ProjectScope("a"), drainbarrier.SourceReview)
	if err != nil {
		t.Fatalf("admission still held after clear: %v", err)
	}
	reopened()
}

func TestAckRequiresSourceToObserveBarrier(t *testing.T) {
	ctx := context.Background()
	ops, _ := newOps(t, true)
	if err := ops.Activate(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Commit(ctx, drainbarrier.Plan{PlanID: "p", Scope: drainbarrier.ScopeAll, OwnerRequest: owner}); err != nil {
		t.Fatal(err)
	}
	if err := ops.Ack(ctx, "p", "bogus"); !errors.Is(err, drainbarrier.ErrInvalid) {
		t.Fatalf("bogus source err = %v", err)
	}
	if err := ops.Ack(ctx, "missing", drainbarrier.SourceReview); !errors.Is(err, drainbarrier.ErrUnknownPlan) {
		t.Fatalf("unknown plan err = %v", err)
	}
	if err := ops.Cancel(ctx, "p", owner); err != nil {
		t.Fatal(err)
	}
	if err := ops.Ack(ctx, "p", drainbarrier.SourceReview); !errors.Is(err, drainbarrier.ErrReleased) {
		t.Fatalf("ack after cancel err = %v", err)
	}
}

func TestActivationRefusedWithUnwiredSources(t *testing.T) {
	ops, _ := newOps(t, false)
	if err := ops.Activate(context.Background(), owner); !errors.Is(err, drainbarrier.ErrSourcesUngated) {
		t.Fatalf("activation with unwired sources err = %v", err)
	}
}
