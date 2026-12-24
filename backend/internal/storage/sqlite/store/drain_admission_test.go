package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/drainbarrier"
)

func (f *claimFixture) activateProduction() {
	f.t.Helper()
	if err := f.st.RegisterProductionDrainSources(); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.ActivateDrainBridge(context.Background(), f.fence, ledgerEpoch); err != nil {
		f.t.Fatal(err)
	}
}

func TestAdmitIsOpenWithoutABridgeAndForUnrelatedScopes(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	for _, src := range drainbarrier.Sources {
		release, err := f.st.Admit(ctx, drainbarrier.ProjectScope("a"), src)
		if err != nil {
			t.Fatalf("inactive bridge held %s: %v", src, err)
		}
		release()
	}
	f.activateProduction()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ProjectScope("a")), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	for _, src := range drainbarrier.Sources {
		if _, err := f.st.Admit(ctx, drainbarrier.ProjectScope("a"), src); !errors.Is(err, drainbarrier.ErrHeld) {
			t.Fatalf("%s admitted under a barrier: %v", src, err)
		}
		if _, err := f.st.Admit(ctx, "", src); !errors.Is(err, drainbarrier.ErrHeld) {
			t.Fatalf("%s admitted an unknown scope under a barrier: %v", src, err)
		}
		release, err := f.st.Admit(ctx, drainbarrier.ProjectScope("b"), src)
		if err != nil {
			t.Fatalf("%s held an unrelated project: %v", src, err)
		}
		release()
	}
	if _, err := f.st.Admit(ctx, drainbarrier.ProjectScope("a"), "bogus"); !errors.Is(err, drainbarrier.ErrInvalid) {
		t.Fatalf("unknown source err = %v", err)
	}
}

func TestInflightAdmissionBlocksQuiescenceUntilReleased(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	f.activateProduction()
	release, err := f.st.Admit(ctx, drainbarrier.ProjectScope("a"), drainbarrier.SourceManualLaunch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ProjectScope("a")), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	f.ackAll("p")
	v, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if v.Quiescent || len(v.Blockers) != 1 || v.Blockers[0].Kind != "admission:manual_launch" {
		t.Fatalf("an admission begun before the barrier did not block quiescence: %+v", v)
	}
	release()
	release() // idempotent
	if v, err = f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch); err != nil || !v.Quiescent {
		t.Fatalf("settled admission still blocks: %+v, %v", v, err)
	}
}

func TestIdleAloneIsNotQuiescent(t *testing.T) {
	ctx := context.Background()
	f := newClaimFixture(t)
	f.activateProduction()
	if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", drainbarrier.ScopeAll), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	// Nothing in flight, but no source has acknowledged the barrier.
	v, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if v.Quiescent || len(v.Missing) != len(drainbarrier.Sources) {
		t.Fatalf("idle install was called quiescent: %+v", v)
	}
}

// Admissions race a barrier commit. Every admission either returns before the
// commit and is inventoried, or is held; none slips through after the commit.
func TestAdmitRacesBarrierCommit(t *testing.T) {
	ctx := context.Background()
	for round := 0; round < 20; round++ {
		f := newClaimFixture(t)
		f.activateProduction()
		scope := drainbarrier.ProjectScope("a")
		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			admitted int
			held     int
			start    = make(chan struct{})
		)
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, err := f.st.Admit(ctx, scope, drainbarrier.Sources[i%len(drainbarrier.Sources)])
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					admitted++
				case errors.Is(err, drainbarrier.ErrHeld):
					held++
				default:
					t.Errorf("admit: %v", err)
				}
			}(i)
		}
		close(start)
		if _, err := f.st.CommitDrainBarrier(ctx, f.fence, f.plan("p", scope), ledgerEpoch); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		f.ackAll("p")
		v, err := f.st.VerifyDrainQuiescent(ctx, f.fence, "p", nil, ledgerEpoch)
		if err != nil {
			t.Fatal(err)
		}
		if admitted+held != 16 || len(v.Blockers) != admitted {
			t.Fatalf("admitted=%d held=%d blockers=%d", admitted, held, len(v.Blockers))
		}
		// After the commit returned, nothing new is admitted.
		if _, err := f.st.Admit(ctx, scope, drainbarrier.SourceReview); !errors.Is(err, drainbarrier.ErrHeld) {
			t.Fatalf("admitted after commit: %v", err)
		}
	}
}
