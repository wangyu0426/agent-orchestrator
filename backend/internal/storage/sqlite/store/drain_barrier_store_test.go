package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func (f *claimFixture) plan(id, scope string) drainbarrier.Plan {
	return drainbarrier.Plan{PlanID: id, Scope: scope, OwnerRequest: "owner-" + id, Reason: "test"}
}

func registerAllSources(t *testing.T, st interface {
	RegisterDrainSource(drainbarrier.Source, store.DrainInventoryFunc) error
}, inv store.DrainInventoryFunc) {
	t.Helper()
	for _, src := range drainbarrier.Sources {
		if err := st.RegisterDrainSource(src, inv); err != nil {
			t.Fatal(err)
		}
	}
}

func noInventory(context.Context) ([]drainbarrier.Item, error) { return nil, nil }

func (f *claimFixture) activate() {
	f.t.Helper()
	registerAllSources(f.t, f.st, noInventory)
	if err := f.st.ActivateDrainBridge(context.Background(), f.fence, ledgerEpoch); err != nil {
		f.t.Fatal(err)
	}
}

func (f *claimFixture) ackAll(plan string) {
	f.t.Helper()
	for _, s := range drainbarrier.Sources {
		if err := f.st.AckDrainBarrier(context.Background(), f.fence, plan, s, ledgerEpoch); err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestActivationNeedsEverySourceRegisteredWithInventory(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	for _, src := range drainbarrier.Sources[1:] {
		if err := f.st.RegisterDrainSource(src, noInventory); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.RegisterDrainSource(drainbarrier.SourceReview, nil); !errors.Is(err, drainbarrier.ErrInvalid) {
		t.Fatalf("nil inventory err = %v", err)
	}
	err := f.st.ActivateDrainBridge(ctx, f.fence, ledgerEpoch)
	if !errors.Is(err, drainbarrier.ErrSourcesUngated) {
		t.Fatalf("partial registration err = %v", err)
	}
	if n := f.count(`SELECT COUNT(*) FROM drain_bridge`); n != 0 {
		t.Fatalf("refused activation wrote %d rows", n)
	}
}

func TestUnregisteredSourcesHoldBarrierOperations(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	f.activate()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ScopeAll), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	// A restarted daemon has not re-registered its sources yet.
	st2, err := sqlite.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	fence2, err := st2.BeginBoot(ctx, "inc2", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st2.AckDrainBarrier(ctx, fence2, "p", drainbarrier.SourceReview, ledgerEpoch); !errors.Is(err, drainbarrier.ErrSourcesUngated) {
		t.Fatalf("ack err = %v", err)
	}
	if _, err := st2.VerifyDrainQuiescent(ctx, fence2, "p", nil, ledgerEpoch); !errors.Is(err, drainbarrier.ErrSourcesUngated) {
		t.Fatalf("verify err = %v", err)
	}
	if _, _, err := st2.DrainStatus(ctx, "p", nil); !errors.Is(err, drainbarrier.ErrSourcesUngated) {
		t.Fatalf("status err = %v", err)
	}
}

func TestSourceInventoryBlocksQuiescenceAndErrorHolds(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	f.activate()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ProjectScope("p")), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	f.ackAll("p")
	busy := true
	if err := f.st.RegisterDrainSource(drainbarrier.SourceAutomation, func(context.Context) ([]drainbarrier.Item, error) {
		if !busy {
			return nil, nil
		}
		return []drainbarrier.Item{{Kind: "automation_run", ID: "q1", Scope: drainbarrier.ProjectScope("p"), State: drainbarrier.ItemInflight}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	v, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch)
	if err != nil || v.Quiescent || len(v.Blockers) != 1 || v.Blockers[0].ID != "q1" {
		t.Fatalf("busy source verdict = %+v, %v", v, err)
	}
	busy = false
	if v, err = f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch); err != nil || !v.Quiescent {
		t.Fatalf("settled verdict = %+v, %v", v, err)
	}
	boom := errors.New("provider down")
	if err := f.st.RegisterDrainSource(drainbarrier.SourceQuotaWake, func(context.Context) ([]drainbarrier.Item, error) { return nil, boom }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch); !errors.Is(err, boom) {
		t.Fatalf("provider error err = %v", err)
	}
}

func TestDrainBridgeShipsInactive(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	registerAllSources(t, f.st, noInventory)
	if _, err := f.st.CommitDrainBarrier(context.Background(), f.fence, f.plan("p", drainbarrier.ScopeAll), ledgerEpoch); !errors.Is(err, drainbarrier.ErrBridgeInactive) {
		t.Fatalf("inactive bridge err = %v", err)
	}
	if _, err := f.commit(f.request("k", "s1")); err != nil {
		t.Fatalf("inactive bridge held admission: %v", err)
	}
}

func TestBarrierHoldsAdmissionButScopesIt(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t, "s1")
	f.open()
	f.activate()
	// The seed's project is "p".
	b, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("pl", drainbarrier.ProjectScope("other")), ledgerEpoch)
	if err != nil || b.Epoch != 1 || b.State != drainbarrier.StateDraining {
		t.Fatalf("barrier = %+v, %v", b, err)
	}
	if _, err := f.commit(f.request("k", "s1")); err != nil {
		t.Fatalf("unrelated scope blocked: %v", err)
	}
	f2 := f.plan("pl2", drainbarrier.ProjectScope("p"))
	if b2, err := f.st.CommitDrainBarrier(ctx, f.fence, f2, ledgerEpoch); err != nil || b2.Epoch != 2 {
		t.Fatalf("second barrier = %+v, %v", b2, err)
	}
	// Retry of the existing claim converges: not a new admission.
	if _, err := f.commit(f.request("k", "s1")); err != nil {
		t.Fatalf("converging retry held: %v", err)
	}
	if err := f.st.AdmitUnderBarrier(ctx, f.fence, drainbarrier.ProjectScope("p"), drainbarrier.SourceAutomation, func(gen.DBTX) error {
		t.Error("admission ran under a barrier")
		return nil
	}); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("AdmitUnderBarrier err = %v", err)
	}
	ran := false
	if err := f.st.AdmitUnderBarrier(ctx, f.fence, drainbarrier.ProjectScope("free"), drainbarrier.SourceReview, func(gen.DBTX) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("unrelated admit ran=%v err=%v", ran, err)
	}
	if err := f.st.AdmitUnderBarrier(ctx, f.fence, "garbage", drainbarrier.SourceReview, func(gen.DBTX) error { return nil }); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("unknown scope err = %v", err)
	}
	if err := f.st.AdmitUnderBarrier(ctx, f.fence, drainbarrier.ScopeAll, "nope", func(gen.DBTX) error { return nil }); !errors.Is(err, drainbarrier.ErrInvalid) {
		t.Fatalf("bad source err = %v", err)
	}
}

func TestBarrierCommitIsMonotonicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	f.activate()
	p := f.plan("a", drainbarrier.ScopeAll)
	b1, err := f.st.CommitDrainBarrier(ctx, f.fence, p, ledgerEpoch)
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.st.CommitDrainBarrier(ctx, f.fence, p, ledgerEpoch)
	if err != nil || again.Epoch != b1.Epoch {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	p.OwnerRequest = "different"
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, p, ledgerEpoch); !errors.Is(err, drainbarrier.ErrPlanExists) {
		t.Fatalf("different terms err = %v", err)
	}
	b2, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("b", drainbarrier.ScopeAll), ledgerEpoch)
	if err != nil || b2.Epoch != b1.Epoch+1 {
		t.Fatalf("epoch = %+v, %v", b2, err)
	}
}

func TestIdleAloneDoesNotVerifyQuiescence(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	f.activate()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ScopeAll), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	v, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch)
	if err != nil || v.Quiescent || len(v.Missing) != len(drainbarrier.Sources) {
		t.Fatalf("idle verdict = %+v, %v", v, err)
	}
	if err := f.st.ClearDrainBarrier(ctx, f.fence, "p", "owner-p", ledgerEpoch); !errors.Is(err, drainbarrier.ErrNotQuiescent) {
		t.Fatalf("clear before quiescence err = %v", err)
	}
	f.ackAll("p")
	if v, err = f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch); err != nil || !v.Quiescent {
		t.Fatalf("acked verdict = %+v, %v", v, err)
	}
}

func TestInflightClaimBlocksQuiescenceUntilFrozenOrConfirmed(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t, "s1")
	f.open()
	c, err := f.commit(f.request("k", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	f.activate()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ProjectScope("p")), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	f.ackAll("p")
	v, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch)
	if err != nil || v.Quiescent || len(v.Blockers) != 1 || v.Blockers[0].ID != c.ID {
		t.Fatalf("inflight verdict = %+v, %v", v, err)
	}
	// Caller-supplied items from sources with no table also block.
	if err := f.st.FreezeLaunch(ctx, f.fence, c.ID, "manual repair", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	extra := []drainbarrier.Item{{Kind: "automation", ID: "queued", Scope: drainbarrier.ProjectScope("p"), State: drainbarrier.ItemInflight}}
	if v, _ = f.st.VerifyDrainQuiescent(ctx, f.fence, "p", extra, ledgerEpoch); v.Quiescent {
		t.Fatalf("queued automation ignored: %+v", v)
	}
	if v, err = f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch); err != nil || !v.Quiescent {
		t.Fatalf("frozen claim should be adoptable: %+v, %v", v, err)
	}
	b, _, err := f.st.DrainStatus(ctx, "p", nil)
	if err != nil || b.State != drainbarrier.StateQuiescent {
		t.Fatalf("status = %+v, %v", b, err)
	}
}

func TestClearAndCancelNeedMatchingPlanAndOwner(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t, "s1")
	f.open()
	f.activate()
	for _, id := range []string{"a", "b"} {
		if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan(id, drainbarrier.ScopeAll), ledgerEpoch); err != nil {
			t.Fatal(err)
		}
	}
	f.ackAll("a")
	if _, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "a", nil, ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ClearDrainBarrier(ctx, f.fence, "a", "owner-b", ledgerEpoch); !errors.Is(err, drainbarrier.ErrOwnerMismatch) {
		t.Fatalf("wrong owner err = %v", err)
	}
	if err := f.st.ClearDrainBarrier(ctx, f.fence, "a", "", ledgerEpoch); !errors.Is(err, drainbarrier.ErrOwnerMismatch) {
		t.Fatalf("empty owner err = %v", err)
	}
	if err := f.st.ClearDrainBarrier(ctx, f.fence, "nope", "owner-a", ledgerEpoch); !errors.Is(err, drainbarrier.ErrUnknownPlan) {
		t.Fatalf("unknown plan err = %v", err)
	}
	if err := f.st.ClearDrainBarrier(ctx, f.fence, "a", "owner-a", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ClearDrainBarrier(ctx, f.fence, "a", "owner-a", ledgerEpoch); err != nil {
		t.Fatalf("second clear should converge: %v", err)
	}
	// Plan b still holds, so clearing a opened nothing.
	if _, err := f.commit(f.request("k", "s1")); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("claim under remaining barrier err = %v", err)
	}
	if err := f.st.CancelDrainBarrier(ctx, f.fence, "a", "owner-a", ledgerEpoch); !errors.Is(err, drainbarrier.ErrReleased) {
		t.Fatalf("cancel of cleared err = %v", err)
	}
	if err := f.st.CancelDrainBarrier(ctx, f.fence, "b", "owner-b", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.commit(f.request("k", "s1")); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
	if err := f.st.AckDrainBarrier(ctx, f.fence, "b", drainbarrier.SourceReview, ledgerEpoch); !errors.Is(err, drainbarrier.ErrReleased) {
		t.Fatalf("ack of released err = %v", err)
	}
}

func TestUnknownBarrierStateHolds(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t, "s1")
	f.open()
	f.activate()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ScopeAll), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	// A barrier row from a newer writer carries a state this reader does not
	// know. The CHECK refuses it at write time; a reader must still hold.
	if _, err := f.db.Exec(`UPDATE drain_barriers SET state = 'future'`); err == nil {
		t.Fatal("unknown state accepted by the schema")
	}
	if _, err := f.commit(f.request("k", "s1")); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("err = %v", err)
	}
}

func TestBarrierSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t, "s1")
	f.open()
	f.activate()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ScopeAll), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	st2, err := sqlite.Open(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	fence2, err := st2.BeginBoot(ctx, "inc2", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st2.CommitLaunchClaim(ctx, fence2, f.request("k", "s1"), ledgerEpoch); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("admission after restart err = %v", err)
	}
	registerAllSources(t, st2, noInventory)
	b, _, err := st2.DrainStatus(ctx, "p", nil)
	if err != nil || b.State != drainbarrier.StateDraining || b.Epoch != 1 {
		t.Fatalf("barrier after restart = %+v, %v", b, err)
	}
}

// TestAdmissionRacesBarrierCommit races claim commits and generic admissions
// against the barrier commit. Every admission that committed is in the
// inventory or generic count taken after the barrier: none lands later.
func TestAdmissionRacesBarrierCommit(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t, "s1", "s2", "s3", "s4")
	f.open()
	f.activate()
	if _, err := f.db.Exec(`CREATE TABLE race_effects (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, s := range []string{"s1", "s2", "s3", "s4"} {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if _, err := f.commit(f.request("k"+s, s)); err != nil && !errors.Is(err, drainbarrier.ErrHeld) {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			err := f.st.AdmitUnderBarrier(ctx, f.fence, drainbarrier.ProjectScope("p"), drainbarrier.Sources[i], func(db gen.DBTX) error {
				_, err := db.ExecContext(ctx, `INSERT INTO race_effects (n) VALUES (1)`)
				return err
			})
			if err != nil && !errors.Is(err, drainbarrier.ErrHeld) {
				t.Error(err)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ScopeAll), ledgerEpoch); err != nil {
			t.Error(err)
		}
	}()
	close(start)
	wg.Wait()
	claims, _ := f.counts()
	effects := f.count(`SELECT COUNT(*) FROM race_effects`)
	// After the barrier commits, nothing new may land.
	if _, err := f.commit(f.request("late", "s1")); !errors.Is(err, drainbarrier.ErrHeld) && err == nil {
		// s1 may already hold a claim from the race; that converges only for the same key.
		t.Fatalf("late admission committed")
	}
	if err := f.st.AdmitUnderBarrier(ctx, f.fence, drainbarrier.ProjectScope("p"), drainbarrier.SourceReview, func(gen.DBTX) error { return nil }); !errors.Is(err, drainbarrier.ErrHeld) {
		t.Fatalf("late generic admission err = %v", err)
	}
	items, err := f.st.DrainInventory(ctx)
	if err != nil || len(items) != claims {
		t.Fatalf("inventory has %d items for %d claims, %v", len(items), claims, err)
	}
	if after := f.count(`SELECT COUNT(*) FROM race_effects`); after != effects {
		t.Fatalf("effects grew after barrier: %d -> %d", effects, after)
	}
}
