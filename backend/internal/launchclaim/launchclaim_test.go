package launchclaim

import (
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

var now = time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)

func TestEvaluateFollowsExistingAssessment(t *testing.T) {
	fresh := workerquota.Window{ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Hour), Remaining: 5, RemainingKnown: true}
	stale := workerquota.Window{ObservedAt: now.Add(-3 * time.Hour), ValidUntil: now.Add(-time.Hour)}
	floor := fresh
	floor.ReserveFloor, floor.HasReserveFloor = 10, true
	staleFloor := stale
	staleFloor.ReserveFloor, staleFloor.HasReserveFloor = 10, true
	exhausted := fresh
	exhausted.Exhausted = true

	for _, tc := range []struct {
		name string
		req  Request
		want error
	}{
		{"no evidence, ordinary route", Request{}, nil},
		{"fresh window", Request{Windows: []workerquota.Window{fresh}}, nil},
		{"stale without floor is recorded not blocked", Request{Windows: []workerquota.Window{stale}}, nil},
		{"exhausted", Request{Windows: []workerquota.Window{exhausted}}, ErrRouteExhausted},
		{"at floor", Request{Windows: []workerquota.Window{floor}}, ErrRouteExhausted},
		{"stale under floor", Request{Windows: []workerquota.Window{staleFloor}}, ErrStaleEvidence},
		{"required but absent", Request{RequireFresh: true}, ErrStaleEvidence},
		{"required but stale", Request{RequireFresh: true, Windows: []workerquota.Window{stale}}, ErrStaleEvidence},
	} {
		_, err := Evaluate(tc.req, now)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestValidateAndIDAreStrict(t *testing.T) {
	ok := Request{Key: "k", Variant: VariantReviewer, SessionID: "s", AttemptID: "a", PolicyVersion: "v"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Variant = "orchestrator"
	if !errors.Is(bad.Validate(), ErrInvalidRequest) {
		t.Fatal("unknown variant accepted")
	}
	again := ID("a")
	if ID("a") == ID("b") || ID("a") != again {
		t.Fatal("ID is not a deterministic function of the key")
	}
}

func TestReconcileSeparatesOrphansFromUnclaimed(t *testing.T) {
	rec := Reconcile([]Claim{{SessionID: "a"}, {SessionID: "b"}},
		Inventory{Sessions: map[string]bool{"a": true, "z": true, "c": true}})
	if len(rec.Orphans) != 1 || rec.Orphans[0].SessionID != "b" {
		t.Fatalf("orphans = %+v", rec.Orphans)
	}
	if len(rec.Unclaimed) != 2 || rec.Unclaimed[0] != "c" || rec.Unclaimed[1] != "z" {
		t.Fatalf("unclaimed = %v", rec.Unclaimed)
	}
}

func TestHMACVerifierBindsIntentAttemptAndReceiver(t *testing.T) {
	v := HMACVerifier{Key: []byte("k")}
	r := SignNoLaunch([]byte("k"), "i", 2, "host")
	if err := v.VerifyNoLaunch("i", 2, "host", r); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"other intent":   v.VerifyNoLaunch("j", 2, "host", r),
		"other attempt":  v.VerifyNoLaunch("i", 3, "host", r),
		"other receiver": v.VerifyNoLaunch("i", 2, "x", r),
		"empty receipt":  v.VerifyNoLaunch("i", 2, "host", ""),
		"no key":         HMACVerifier{}.VerifyNoLaunch("i", 2, "host", r),
	} {
		if !errors.Is(err, ErrReceiptUntrusted) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}
