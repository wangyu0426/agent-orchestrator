package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/cmdoutbox"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/launchclaim"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

var receiverKey = bytes.Repeat([]byte("r"), 32)

type claimFixture struct {
	*ledgerFixture
	fence bootepoch.Fence
}

// newClaimFixture opens a store with no receiver key: every no-launch receipt
// is refused.
func newClaimFixture(t *testing.T, sessions ...string) *claimFixture {
	t.Helper()
	return newClaimFixtureWith(t, sessions)
}

// newKeyedClaimFixture opens a store constructed with the receiver key.
func newKeyedClaimFixture(t *testing.T, sessions ...string) *claimFixture {
	t.Helper()
	return newClaimFixtureWith(t, sessions, store.WithLaunchReceiptKey(receiverKey))
}

func newClaimFixtureWith(t *testing.T, sessions []string, opts ...store.Option) *claimFixture {
	t.Helper()
	f := &claimFixture{ledgerFixture: newLedgerFixture(t, opts...)}
	for i, id := range sessions {
		f.add(ledgerSession{id: id, project: "p", issue: fmt.Sprintf("github:acme/app#%d", i+1), workspace: "/w/" + id, hour: i + 1})
	}
	f.backfill(10)
	fence, err := f.st.BeginBoot(context.Background(), "inc", 0)
	if err != nil {
		t.Fatal(err)
	}
	f.fence = fence
	return f
}

func (f *claimFixture) open() {
	f.t.Helper()
	if err := f.st.SetLaunchAdmissionOpen(context.Background(), f.fence, true, ledgerEpoch); err != nil {
		f.t.Fatal(err)
	}
}

func (f *claimFixture) request(key, session string, windows ...workerquota.Window) launchclaim.Request {
	f.t.Helper()
	a, ok, err := f.st.GetSessionTaskAttempt(context.Background(), domain.SessionID(session))
	if err != nil || !ok {
		f.t.Fatalf("attempt for %s: %v %v", session, ok, err)
	}
	return launchclaim.Request{Key: key, Variant: launchclaim.VariantWorker, SessionID: session,
		AttemptID: a.ID, PolicyVersion: "wq-v1", Windows: windows}
}

func window(observed time.Time, remaining float64, floor *float64, exhausted bool) workerquota.Window {
	w := workerquota.Window{BucketID: "b", ObservedAt: observed, ValidUntil: observed.Add(time.Hour),
		Exhausted: exhausted, Remaining: remaining, RemainingKnown: true}
	if floor != nil {
		w.ReserveFloor, w.HasReserveFloor = *floor, true
	}
	return w
}

func (f *claimFixture) commit(req launchclaim.Request) (launchclaim.Claim, error) {
	return f.st.CommitLaunchClaim(context.Background(), f.fence, req, ledgerEpoch)
}

func (f *claimFixture) counts() (claims, intents int) {
	return f.count(`SELECT COUNT(*) FROM launch_claims`), f.count(`SELECT COUNT(*) FROM command_intents`)
}

func TestLaunchClaimShipsClosed(t *testing.T) {
	f := newClaimFixture(t, "s1")
	if open, err := f.st.LaunchAdmissionOpen(context.Background()); err != nil || open {
		t.Fatalf("gate = %v, %v; want closed", open, err)
	}
	if _, err := f.commit(f.request("k", "s1")); !errors.Is(err, launchclaim.ErrAdmissionsDisabled) {
		t.Fatalf("closed gate err = %v", err)
	}
	if c, i := f.counts(); c != 0 || i != 0 {
		t.Fatalf("closed gate wrote %d claims %d intents", c, i)
	}
}

func TestLaunchClaimRecordsPolicyAndEvidenceForBothVariants(t *testing.T) {
	f := newClaimFixture(t, "s1", "s2")
	f.open()
	w := window(ledgerEpoch.Add(-time.Minute), 50, nil, false)
	worker, err := f.commit(f.request("k1", "s1", w))
	if err != nil {
		t.Fatal(err)
	}
	if worker.PolicyVersion != "wq-v1" || worker.Decision != string(workerquota.DecisionAllowed) || worker.Evidence == "" ||
		worker.Capacity != launchclaim.CapacityUnbounded || worker.State != launchclaim.StateClaimed || worker.Variant != launchclaim.VariantWorker {
		t.Fatalf("worker claim = %+v", worker)
	}
	rev := f.request("k2", "s2")
	rev.Variant = launchclaim.VariantReviewer
	reviewer, err := f.commit(rev)
	if err != nil {
		t.Fatal(err)
	}
	if reviewer.Variant != launchclaim.VariantReviewer || reviewer.Evidence != "" || reviewer.Capacity != launchclaim.CapacityUnbounded {
		t.Fatalf("reviewer claim = %+v", reviewer)
	}
}

func TestLaunchClaimConcurrentDuplicatesLeaveOneClaimAndIntent(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	req := f.request("k", "s1")
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := f.commit(req)
			if err != nil {
				t.Error(err)
			}
			ids[i] = c.ID
		}()
	}
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("ids diverged: %v", ids)
		}
	}
	if c, i := f.counts(); c != 1 || i != 1 {
		t.Fatalf("claims=%d intents=%d, want 1/1", c, i)
	}
}

func TestLaunchClaimDistinctKeysForOneSeedLeaveOneClaim(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.commit(f.request("k"+string(rune('a'+i)), "s1"))
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, launchclaim.ErrSessionClaimed):
			t.Fatalf("unexpected err %v", err)
		}
	}
	if c, i := f.counts(); won != 1 || c != 1 || i != 1 {
		t.Fatalf("won=%d claims=%d intents=%d", won, c, i)
	}
}

func TestLaunchClaimRetryConvergesWhileGateClosedButConflictRejects(t *testing.T) {
	f := newClaimFixture(t, "s1", "s2")
	f.open()
	first, err := f.commit(f.request("k", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetLaunchAdmissionOpen(context.Background(), f.fence, false, ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	again, err := f.commit(f.request("k", "s1"))
	if err != nil || again.ID != first.ID {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	if _, err := f.commit(f.request("k", "s2")); !errors.Is(err, launchclaim.ErrConflictingRequest) {
		t.Fatalf("conflict err = %v", err)
	}
	if _, err := f.commit(f.request("new", "s2")); !errors.Is(err, launchclaim.ErrAdmissionsDisabled) {
		t.Fatalf("new admission err = %v", err)
	}
	// Closing the gate discarded nothing.
	live, err := f.st.ListLiveLaunchClaims(context.Background())
	if err != nil || len(live) != 1 || live[0].State != launchclaim.StateClaimed {
		t.Fatalf("live = %+v, %v", live, err)
	}
}

func TestLaunchClaimInterruptedCommitLeavesNothing(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	// A stale fence is a superseded controller: nothing commits.
	stale := f.fence
	if _, err := f.st.BeginBoot(context.Background(), "inc", f.fence.Epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CommitLaunchClaim(context.Background(), stale, f.request("k", "s1"), ledgerEpoch); !errors.Is(err, bootepoch.ErrStaleEpoch) {
		t.Fatalf("stale fence err = %v", err)
	}
	if c, i := f.counts(); c != 0 || i != 0 {
		t.Fatalf("interrupted commit left %d claims %d intents", c, i)
	}
}

func TestLaunchClaimRefusesExhaustedStaleAndUnboundSeeds(t *testing.T) {
	f := newClaimFixture(t, "s1", "s2")
	f.open()
	fresh := ledgerEpoch.Add(-time.Minute)
	floor := 10.0
	cases := []struct {
		name string
		req  launchclaim.Request
		want error
	}{
		{"exhausted", f.request("e", "s1", window(fresh, 0, nil, true)), launchclaim.ErrRouteExhausted},
		{"at reserve floor", f.request("r", "s1", window(fresh, 5, &floor, false)), launchclaim.ErrRouteExhausted},
		{"stale evidence under floor", f.request("s", "s1", window(ledgerEpoch.Add(-3*time.Hour), 50, &floor, false)), launchclaim.ErrStaleEvidence},
		{"no evidence when required", func() launchclaim.Request {
			r := f.request("n", "s1")
			r.RequireFresh = true
			return r
		}(), launchclaim.ErrStaleEvidence},
		{"seed attempt mismatch", func() launchclaim.Request {
			r := f.request("m", "s1")
			r.AttemptID = f.request("m2", "s2").AttemptID
			return r
		}(), launchclaim.ErrSeedMismatch},
		{"unknown seed", func() launchclaim.Request { r := f.request("u", "s1"); r.SessionID = "ghost"; return r }(), launchclaim.ErrSeedMismatch},
		{"invalid", launchclaim.Request{}, launchclaim.ErrInvalidRequest},
	}
	for _, tc := range cases {
		if _, err := f.commit(tc.req); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if c, i := f.counts(); c != 0 || i != 0 {
		t.Fatalf("refused admissions wrote %d claims %d intents", c, i)
	}
}

func TestLaunchClaimFailedLaunchRollbackCancelsIntentAndFreesSeed(t *testing.T) {
	f := newKeyedClaimFixture(t, "s1", "s2")
	f.open()
	ctx := context.Background()
	c1, err := f.commit(f.request("k1", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	c2, err := f.commit(f.request("k2", "s2"))
	if err != nil {
		t.Fatal(err)
	}
	// The first intent is claimed by a deliverer, then the launch fails.
	rows, err := f.st.ClaimCommandIntents(ctx, f.fence, "tok", []string{launchclaim.IntentKind}, 1)
	if err != nil || len(rows) != 1 || rows[0].ID != c1.IntentID {
		t.Fatalf("claim = %+v, %v", rows, err)
	}
	// While the send may be in flight the claim and the seed stay held.
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c1.ID, "launch failed", ledgerEpoch); !errors.Is(err, launchclaim.ErrLaunchInFlight) {
		t.Fatalf("release of in-flight intent = %v", err)
	}
	if _, err := f.commit(f.request("k1x", "s1")); !errors.Is(err, launchclaim.ErrSessionClaimed) {
		t.Fatalf("seed not held during in-flight send: %v", err)
	}
	// The deliverer reports the failed send, returning the intent to pending.
	if err := f.st.ReleaseCommandIntent(ctx, f.fence, c1.IntentID, "tok", "send failed"); err != nil {
		t.Fatal(err)
	}
	// A returned send is ambiguous: the receiver may have launched. Held.
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c1.ID, "launch failed", ledgerEpoch); !errors.Is(err, launchclaim.ErrLaunchAmbiguous) {
		t.Fatalf("release of returned send without receipt = %v", err)
	}
	if _, err := f.commit(f.request("k1y", "s1")); !errors.Is(err, launchclaim.ErrSessionClaimed) {
		t.Fatalf("seed not held while ambiguous: %v", err)
	}
	// A receipt must authenticate. With no verifier, or with a forged value,
	// nothing is stored and the seed stays held.
	if err := f.st.RecordLaunchNoLaunchReceipt(ctx, f.fence, c1.IntentID, "", "x", ledgerEpoch); !errors.Is(err, cmdoutbox.ErrReceiptRequired) {
		t.Fatalf("empty receiver accepted: %v", err)
	}
	if err := f.st.RecordLaunchNoLaunchReceipt(ctx, f.fence, c1.IntentID, "host", "forged", ledgerEpoch); !errors.Is(err, launchclaim.ErrReceiptUntrusted) {
		t.Fatalf("forged receipt accepted: %v", err)
	}
	if err := f.st.RecordLaunchNoLaunchReceipt(ctx, f.fence, c1.IntentID, "host", launchclaim.SignNoLaunch(bytes.Repeat([]byte("o"), 32), c1.IntentID, 1, "host"), ledgerEpoch); !errors.Is(err, launchclaim.ErrReceiptUntrusted) {
		t.Fatalf("receipt signed by the wrong key accepted: %v", err)
	}
	// A row written around the verifier is not honored at release.
	f.exec(`INSERT INTO launch_no_launch_receipts (intent_id, receiver, receipt, covers_attempts, recorded_at) VALUES (?, 'host', 'forged', 1, CURRENT_TIMESTAMP)`, c1.IntentID)
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c1.ID, "launch failed", ledgerEpoch); !errors.Is(err, launchclaim.ErrLaunchAmbiguous) {
		t.Fatalf("manufactured row released the claim: %v", err)
	}
	f.exec(`DELETE FROM launch_no_launch_receipts`)
	if err := f.st.RecordLaunchNoLaunchReceipt(ctx, f.fence, c1.IntentID, "host", launchclaim.SignNoLaunch(receiverKey, c1.IntentID, 1, "host"), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	// A later delivery attempt voids the receipt.
	if rows, err := f.st.ClaimCommandIntents(ctx, f.fence, "tok3", []string{launchclaim.IntentKind}, 1); err != nil || len(rows) != 1 {
		t.Fatalf("reclaim = %+v, %v", rows, err)
	}
	if err := f.st.ReleaseCommandIntent(ctx, f.fence, c1.IntentID, "tok3", "send failed again"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c1.ID, "launch failed", ledgerEpoch); !errors.Is(err, launchclaim.ErrLaunchAmbiguous) {
		t.Fatalf("stale receipt released the claim: %v", err)
	}
	// The attempt-1 receipt cannot be replayed for attempt 2.
	if err := f.st.RecordLaunchNoLaunchReceipt(ctx, f.fence, c1.IntentID, "host", launchclaim.SignNoLaunch(receiverKey, c1.IntentID, 1, "host"), ledgerEpoch); !errors.Is(err, launchclaim.ErrReceiptUntrusted) {
		t.Fatalf("replayed receipt accepted: %v", err)
	}
	if err := f.st.RecordLaunchNoLaunchReceipt(ctx, f.fence, c1.IntentID, "host", launchclaim.SignNoLaunch(receiverKey, c1.IntentID, 2, "host"), ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c1.ID, "launch failed", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c1.ID, "again", ledgerEpoch); !errors.Is(err, launchclaim.ErrNotSettleable) {
		t.Fatalf("double release = %v", err)
	}
	// The cancelled intent cannot be claimed or acked, and the next is not blocked.
	if err := f.st.AckCommandIntent(ctx, f.fence, c1.IntentID, "tok", "late"); err == nil {
		t.Fatal("ack of a cancelled intent succeeded")
	}
	next, err := f.st.ClaimCommandIntents(ctx, f.fence, "tok2", []string{launchclaim.IntentKind}, 5)
	if err != nil || len(next) != 1 || next[0].ID != c2.IntentID {
		t.Fatalf("next claim = %+v, %v", next, err)
	}
	// The seed can be admitted again under a new request.
	if _, err := f.commit(f.request("k1b", "s1")); err != nil {
		t.Fatalf("re-admit after release: %v", err)
	}
	if got, ok, _ := f.st.GetLaunchClaim(ctx, "k1"); !ok || got.State != launchclaim.StateReleased || got.ReleaseReason != "launch failed" {
		t.Fatalf("released claim = %+v", got)
	}
}

func TestLaunchClaimConfirmNeedsReceiptAndSettlesOnce(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	ctx := context.Background()
	c, err := f.commit(f.request("k", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ConfirmLaunchClaim(ctx, f.fence, c.ID, " ", ledgerEpoch); err == nil {
		t.Fatal("confirm without receipt succeeded")
	}
	if err := f.st.ConfirmLaunchClaim(ctx, f.fence, c.ID, "r1", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ConfirmLaunchClaim(ctx, f.fence, c.ID, "r2", ledgerEpoch); !errors.Is(err, launchclaim.ErrNotSettleable) {
		t.Fatalf("second confirm = %v", err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c.ID, "x", ledgerEpoch); !errors.Is(err, launchclaim.ErrNotSettleable) {
		t.Fatalf("release of confirmed = %v", err)
	}
}

func TestLaunchClaimReconstructionFromInventory(t *testing.T) {
	f := newClaimFixture(t, "s1", "s2", "legacy")
	f.open()
	if _, err := f.commit(f.request("k1", "s1")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.commit(f.request("k2", "s2")); err != nil {
		t.Fatal(err)
	}
	rec, err := f.st.ReconcileLaunchClaims(context.Background(), launchclaim.Inventory{
		Sessions: map[string]bool{"s1": true, "legacy": true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Orphans) != 1 || rec.Orphans[0].SessionID != "s2" {
		t.Fatalf("orphans = %+v", rec.Orphans)
	}
	if len(rec.Unclaimed) != 1 || rec.Unclaimed[0] != "legacy" {
		t.Fatalf("unclaimed = %v", rec.Unclaimed)
	}
	if c, _ := f.counts(); c != 2 {
		t.Fatalf("reconstruction discarded claims: %d", c)
	}
}

func TestLaunchClaimReleaseRefusesDeliveredIntent(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	ctx := context.Background()
	c, err := f.commit(f.request("k", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ClaimCommandIntents(ctx, f.fence, "tok", []string{launchclaim.IntentKind}, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.st.AckCommandIntent(ctx, f.fence, c.IntentID, "tok", "delivered"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c.ID, "launch failed", ledgerEpoch); !errors.Is(err, launchclaim.ErrLaunchInFlight) {
		t.Fatalf("release of delivered intent = %v", err)
	}
	if _, err := f.commit(f.request("k2", "s1")); !errors.Is(err, launchclaim.ErrSessionClaimed) {
		t.Fatalf("seed not held after delivery: %v", err)
	}
	if got, _, _ := f.st.GetLaunchClaim(ctx, "k"); got.State != launchclaim.StateClaimed {
		t.Fatalf("claim state = %s", got.State)
	}
}

func TestLaunchClaimReleaseOfNeverSentIntentNeedsNoReceipt(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	ctx := context.Background()
	c, err := f.commit(f.request("k", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c.ID, "cancelled before delivery", ledgerEpoch); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := f.st.GetLaunchClaim(ctx, "k"); got.State != launchclaim.StateReleased {
		t.Fatalf("claim = %+v", got)
	}
	if n := f.count(`SELECT COUNT(*) FROM launch_claims WHERE no_launch_receipt = 'never-sent'`); n != 1 {
		t.Fatalf("never-sent evidence rows = %d", n)
	}
}

func TestLaunchClaimWithoutReceiverKeyRefusesEveryReceipt(t *testing.T) {
	f := newClaimFixture(t, "s1")
	f.open()
	ctx := context.Background()
	c, err := f.commit(f.request("k", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ClaimCommandIntents(ctx, f.fence, "tok", []string{launchclaim.IntentKind}, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReleaseCommandIntent(ctx, f.fence, c.IntentID, "tok", "send failed"); err != nil {
		t.Fatal(err)
	}
	// Even a correctly signed receipt is refused: no key was bound at construction.
	good := launchclaim.SignNoLaunch(receiverKey, c.IntentID, 1, "host")
	if err := f.st.RecordLaunchNoLaunchReceipt(ctx, f.fence, c.IntentID, "host", good, ledgerEpoch); !errors.Is(err, launchclaim.ErrReceiptUntrusted) {
		t.Fatalf("receipt accepted without a bound key: %v", err)
	}
	if err := f.st.ReleaseLaunchClaim(ctx, f.fence, c.ID, "x", ledgerEpoch); !errors.Is(err, launchclaim.ErrLaunchAmbiguous) {
		t.Fatalf("claim released without a bound key: %v", err)
	}
	// A key shorter than the minimum is ignored rather than weakening the check.
	short := newLedgerFixture(t, store.WithLaunchReceiptKey([]byte("short")))
	if short.st == nil {
		t.Fatal("store not opened")
	}
}
