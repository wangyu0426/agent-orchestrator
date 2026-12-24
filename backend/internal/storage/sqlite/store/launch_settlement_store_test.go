package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/launchclaim"
	"github.com/aoagents/agent-orchestrator/backend/internal/launchsettle"
)

func settleEntry(s launchsettle.Step) launchsettle.Entry {
	facts := map[launchsettle.Step]map[string]string{
		launchsettle.StepGitPrepared:      {launchsettle.FactWorkspace: "/w", launchsettle.FactBranch: "b", launchsettle.FactBaseCommit: "c", launchsettle.FactCheckoutID: "birth"},
		launchsettle.StepSetupDone:        {launchsettle.FactWorkspace: "/w"},
		launchsettle.StepHostStarted:      {launchsettle.FactLaunchID: "L", launchsettle.FactHostID: "h", launchsettle.FactFingerprint: "fp"},
		launchsettle.StepPromptDelivered:  {launchsettle.FactPromptID: "p"},
		launchsettle.StepGrantProven:      {launchsettle.FactGrantDigest: "g"},
		launchsettle.StepSessionCommitted: {launchsettle.FactSessionID: "s1"},
		launchsettle.StepReservation:      {launchsettle.FactReservation: "unbounded"},
		launchsettle.StepRunOutcome:       {launchsettle.FactOutcome: "ok", launchsettle.FactRunID: "r"},
	}[s]
	return launchsettle.Entry{Step: s, Facts: facts}
}

func (f *claimFixture) bareClaim() launchclaim.Claim {
	f.t.Helper()
	f.open()
	c, err := f.commit(f.request("k", "s1"))
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

// liveClaim commits a claim whose settlement is held by owner "orig".
func (f *claimFixture) liveClaim() launchclaim.Claim {
	f.t.Helper()
	c := f.bareClaim()
	if err := f.st.BeginLaunchSettlement(context.Background(), f.fence, c.ID, "orig", ledgerEpoch); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *claimFixture) record(id string, s launchsettle.Step) error {
	return f.st.RecordLaunchStep(context.Background(), f.fence, id, "orig", settleEntry(s), ledgerEpoch)
}

func TestLaunchJournalIsOrderedIdempotentAndConflictChecked(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.liveClaim()
	if err := f.record(c.ID, launchsettle.StepSetupDone); !errors.Is(err, launchsettle.ErrStepOutOfOrder) {
		t.Fatalf("out of order err = %v", err)
	}
	for _, s := range launchsettle.Order[:3] {
		if err := f.record(c.ID, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.record(c.ID, launchsettle.StepGitPrepared); err != nil {
		t.Fatalf("identical retry err = %v", err)
	}
	other := settleEntry(launchsettle.StepGitPrepared)
	other.Facts[launchsettle.FactCheckoutID] = "birth2"
	if err := f.st.RecordLaunchStep(context.Background(), f.fence, c.ID, "orig", other, ledgerEpoch); !errors.Is(err, launchsettle.ErrStepConflict) {
		t.Fatalf("conflict err = %v", err)
	}
	j, err := f.st.LaunchJournal(context.Background(), c.ID)
	if err != nil || len(j) != 3 || j[2].Step != launchsettle.StepHostStarted || j[0].Facts[launchsettle.FactCheckoutID] != "birth" {
		t.Fatalf("journal = %+v, %v", j, err)
	}
	if err := f.record("missing", launchsettle.StepGitPrepared); !errors.Is(err, launchsettle.ErrNoClaim) {
		t.Fatalf("unknown claim err = %v", err)
	}
	if _, err := f.db.Exec(`UPDATE launch_journal SET facts = 'x'`); err == nil {
		t.Fatal("journal accepted an update")
	}
	if _, err := f.db.Exec(`DELETE FROM launch_journal`); err == nil {
		t.Fatal("journal accepted a delete")
	}
}

func TestCompetingExplicitRestoreHasOneWinner(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.bareClaim()
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			owner := "restore-a"
			if i%2 == 1 {
				owner = "restore-b"
			}
			errs[i] = f.st.BeginLaunchSettlement(context.Background(), f.fence, c.ID, owner, ledgerEpoch)
		}()
	}
	wg.Wait()
	wins := map[bool]int{}
	for _, err := range errs {
		switch {
		case err == nil:
			wins[true]++
		case errors.Is(err, launchsettle.ErrCompetingRestore):
			wins[false]++
		default:
			t.Fatal(err)
		}
	}
	if wins[true] == 0 || wins[false] == 0 {
		t.Fatalf("wins = %v", wins)
	}
	st, ok, err := f.st.GetLaunchSettlement(context.Background(), c.ID)
	if err != nil || !ok || st.State != "settling" || (st.Owner != "restore-a" && st.Owner != "restore-b") {
		t.Fatalf("settlement = %+v %v %v", st, ok, err)
	}
	loser := "restore-a"
	if st.Owner == "restore-a" {
		loser = "restore-b"
	}
	if err := f.st.SettleLaunch(context.Background(), f.fence, c.ID, loser, ledgerEpoch); !errors.Is(err, launchsettle.ErrCompetingRestore) {
		t.Fatalf("loser settle err = %v", err)
	}
}

func TestSettleConfirmsClaimOnlyAfterSuccessfulRunOutcome(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.liveClaim()
	ctx := context.Background()
	if err := f.st.SettleLaunch(ctx, f.fence, c.ID, "orig", ledgerEpoch); !errors.Is(err, launchsettle.ErrNotSettleable) {
		t.Fatalf("no settlement err = %v", err)
	}
	if err := f.st.BeginLaunchSettlement(ctx, f.fence, c.ID, "orig", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	for _, s := range launchsettle.Order[:len(launchsettle.Order)-1] {
		if err := f.record(c.ID, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.SettleLaunch(ctx, f.fence, c.ID, "orig", ledgerEpoch); !errors.Is(err, launchsettle.ErrNotSettleable) {
		t.Fatalf("early settle err = %v", err)
	}
	if err := f.record(c.ID, launchsettle.StepRunOutcome); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SettleLaunch(ctx, f.fence, c.ID, "orig", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SettleLaunch(ctx, f.fence, c.ID, "orig", ledgerEpoch); err != nil {
		t.Fatalf("settle retry err = %v", err)
	}
	got, _, _ := f.st.GetLaunchClaim(ctx, "k")
	if got.State != launchclaim.StateConfirmed || got.Receipt == "" {
		t.Fatalf("claim = %+v", got)
	}
	if err := f.record(c.ID, launchsettle.StepRunOutcome); !errors.Is(err, launchsettle.ErrSettlementClosed) {
		t.Fatalf("journal after settle err = %v", err)
	}
	if err := f.st.BeginLaunchSettlement(ctx, f.fence, c.ID, "restore", ledgerEpoch); !errors.Is(err, launchsettle.ErrSettlementClosed) {
		t.Fatalf("restore after settle err = %v", err)
	}
}

func TestFrozenLaunchRefusesRestoreAndKeepsClaimLive(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.liveClaim()
	ctx := context.Background()
	if err := f.record(c.ID, launchsettle.StepGitPrepared); err != nil {
		t.Fatal(err)
	}
	if err := f.st.FreezeLaunch(ctx, f.fence, c.ID, "checkout birth differs", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.FreezeLaunch(ctx, f.fence, c.ID, "again", ledgerEpoch); err != nil {
		t.Fatalf("freeze retry err = %v", err)
	}
	if err := f.st.BeginLaunchSettlement(ctx, f.fence, c.ID, "restore", ledgerEpoch); !errors.Is(err, launchsettle.ErrFrozen) {
		t.Fatalf("restore err = %v", err)
	}
	if err := f.st.SettleLaunch(ctx, f.fence, c.ID, "restore", ledgerEpoch); !errors.Is(err, launchsettle.ErrFrozen) {
		t.Fatalf("settle err = %v", err)
	}
	if err := f.record(c.ID, launchsettle.StepSetupDone); !errors.Is(err, launchsettle.ErrSettlementClosed) {
		t.Fatalf("journal err = %v", err)
	}
	live, err := f.st.ListLiveLaunchClaims(ctx)
	if err != nil || len(live) != 1 {
		t.Fatalf("frozen claim must stay live: %v %v", live, err)
	}
}

func TestFreezeSurvivesAfterSettledIsRefused(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.liveClaim()
	ctx := context.Background()
	if err := f.st.FreezeLaunch(ctx, f.fence, "missing", "r", ledgerEpoch); !errors.Is(err, launchsettle.ErrNoClaim) {
		t.Fatalf("unknown claim err = %v", err)
	}
	if err := f.st.FreezeLaunch(ctx, f.fence, c.ID, "", ledgerEpoch); !errors.Is(err, launchsettle.ErrInvalidEntry) {
		t.Fatalf("empty reason err = %v", err)
	}
}

func TestOnlySettlementOwnerAdvancesJournal(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.bareClaim()
	ctx := context.Background()
	if err := f.st.RecordLaunchStep(ctx, f.fence, c.ID, "orig", settleEntry(launchsettle.StepGitPrepared), ledgerEpoch); !errors.Is(err, launchsettle.ErrNotSettleable) {
		t.Fatalf("no settlement err = %v", err)
	}
	if err := f.st.BeginLaunchSettlement(ctx, f.fence, c.ID, "orig", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RecordLaunchStep(ctx, f.fence, c.ID, "intruder", settleEntry(launchsettle.StepGitPrepared), ledgerEpoch); !errors.Is(err, launchsettle.ErrCompetingRestore) {
		t.Fatalf("intruder err = %v", err)
	}
	if j, _ := f.st.LaunchJournal(ctx, c.ID); len(j) != 0 {
		t.Fatalf("intruder journaled %d steps", len(j))
	}
}

func TestOpenSettlementOwnsTerminalClaimTransitions(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.liveClaim()
	ctx := context.Background()
	for _, s := range launchsettle.Order {
		if err := f.record(c.ID, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.ConfirmLaunchClaim(ctx, f.fence, c.ID, "other-receipt", ledgerEpoch); !errors.Is(err, launchsettle.ErrSettlementOpen) {
		t.Fatalf("confirm err = %v", err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c.ID, "r", ledgerEpoch); !errors.Is(err, launchsettle.ErrSettlementOpen) {
		t.Fatalf("release err = %v", err)
	}
	if err := f.st.SettleLaunch(ctx, f.fence, c.ID, "orig", ledgerEpoch); err != nil {
		t.Fatalf("settle err = %v", err)
	}
	got, _, _ := f.st.GetLaunchClaim(ctx, "k")
	if got.State != launchclaim.StateConfirmed {
		t.Fatalf("claim = %+v", got)
	}
}

func TestFrozenLaunchClaimCannotBeConfirmedOrReleased(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.liveClaim()
	ctx := context.Background()
	if err := f.st.FreezeLaunch(ctx, f.fence, c.ID, "unprovable", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ConfirmLaunchClaim(ctx, f.fence, c.ID, "r", ledgerEpoch); !errors.Is(err, launchsettle.ErrSettlementOpen) {
		t.Fatalf("confirm err = %v", err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c.ID, "r", ledgerEpoch); !errors.Is(err, launchsettle.ErrSettlementOpen) {
		t.Fatalf("release err = %v", err)
	}
}

func TestBeginSettlementRefusesConfirmedClaim(t *testing.T) {
	f := newClaimFixture(t, "s1")
	c := f.bareClaim()
	ctx := context.Background()
	if err := f.st.ConfirmLaunchClaim(ctx, f.fence, c.ID, "receipt", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.BeginLaunchSettlement(ctx, f.fence, c.ID, "orig", ledgerEpoch); !errors.Is(err, launchsettle.ErrNotSettleable) {
		t.Fatalf("begin err = %v", err)
	}
	if _, ok, _ := f.st.GetLaunchSettlement(ctx, c.ID); ok {
		t.Fatal("settlement opened for a confirmed claim")
	}
}
