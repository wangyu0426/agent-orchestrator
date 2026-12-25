package crashcampaign

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	MaybeRunChild()
	os.Exit(m.Run())
}

func cfg(t *testing.T, per int) Config {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Config{Exe: exe, Work: t.TempDir(), Seed: 211, PerBoundary: per, RetainDir: filepath.Join(t.TempDir(), "retain")}
}

func codes(bs []Breach) string {
	var s []string
	for _, b := range bs {
		s = append(s, b.Code)
	}
	return strings.Join(s, ",")
}

func TestSchedulesAreDeterministicAndCoverEveryBoundary(t *testing.T) {
	if len(Boundaries()) != 14 {
		t.Fatalf("boundaries = %d", len(Boundaries()))
	}
	for _, b := range Boundaries() {
		a, c := Schedules(211, b, 100), Schedules(211, b, 100)
		if !reflect.DeepEqual(a, c) || len(a) != 100 {
			t.Fatalf("%s not deterministic or short", b)
		}
		if reflect.DeepEqual(a, Schedules(212, b, 100)) {
			t.Fatalf("%s ignores the seed", b)
		}
	}
}

func TestCampaignMeetsCountWithZeroBreaches(t *testing.T) {
	per := 100
	if testing.Short() {
		per = 10
	}
	c := cfg(t, per)
	rep, err := Run(c)
	if err != nil {
		t.Fatal(err)
	}
	if !testing.Short() && !rep.Meets(100) {
		t.Fatalf("fault schedule count not met: %v", rep.PerBound)
	}
	if rep.Total != per*len(Boundaries()) {
		t.Fatalf("total = %d", rep.Total)
	}
	if rep.Unreached != 0 || rep.Crashed != rep.Total {
		t.Fatalf("%d schedules did not reach their boundary (crashed %d of %d)", rep.Unreached, rep.Crashed, rep.Total)
	}
	if rep.SyncFailCases == 0 {
		t.Fatal("no auxiliary sync-failure cases ran")
	}
	if rep.Blocked || len(rep.Failures) > 0 {
		t.Fatalf("invariant breach: %d failures, first: %+v", len(rep.Failures), rep.Failures[0])
	}
}

// The checker is only trustworthy if it catches defects seeded on purpose.
func TestSeededDefectsAreDetectedMinimizedAndBlockPromotion(t *testing.T) {
	cases := []struct {
		name string
		d    Defects
		want string
	}{
		{"double owner", Defects{NoFence: true}, BDoubleOwner},
		{"duplicate effect", Defects{NoFence: true}, BDuplicateEffect},
		{"lost receipt", Defects{SkipReceipt: true}, BLostReceipt},
		{"fabricated receipt", Defects{FabricateReceipt: true}, BReceiptWithoutProof},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg(t, 8)
			c.Defects = tc.d
			rep, err := Run(c)
			if err != nil {
				t.Fatal(err)
			}
			if !rep.Blocked {
				t.Fatal("seeded defect did not block promotion")
			}
			found := false
			for _, f := range rep.Failures {
				for _, b := range f.Breaches {
					found = found || b.Code == tc.want
				}
				if f.File == "" || len(f.Ledger) == 0 {
					t.Fatalf("failure not minimized or retained: %+v", f)
				}
				if again, err := Replay(c, f.File); err != nil || !again {
					t.Fatalf("retained failure does not reproduce: %v %v", again, err)
				}
			}
			if !found {
				t.Fatalf("%s not detected; blocked by %v", tc.want, rep.BlockedBy)
			}
		})
	}
}

func TestEachScheduleRunsInAFreshImage(t *testing.T) {
	c := cfg(t, 1)
	if _, _, err := RunSchedule(c, Schedule{ID: "x", Boundary: "send_after", Effects: 1, Hit: 1}); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(c.Work)
	if len(left) != 0 {
		t.Fatalf("image not reset: %v", left)
	}
	if _, _, err := RunSchedule(c, Schedule{Boundary: "bogus"}); err == nil {
		t.Fatal("unknown boundary accepted")
	}
}

func run1(t *testing.T, s Schedule) ([]Breach, Image) {
	t.Helper()
	c := cfg(t, 1)
	dir := t.TempDir()
	b, _, err := runIn(c, s, dir)
	if err != nil {
		t.Fatal(err)
	}
	return b, Image{Dir: dir}
}

func TestAmbiguousExternalEffectHoldsInsteadOfResending(t *testing.T) {
	// Crash after the write-ahead send record, before any ack: the provider
	// cannot say what it got, so the effect must be held, never resent.
	b, img := run1(t, Schedule{ID: "amb", Boundary: "send_before", Effects: 1, Hit: 1, Opaque: true})
	if len(b) != 0 {
		t.Fatalf("breach: %v", b)
	}
	recs, _ := img.Read()
	var held bool
	for _, r := range recs {
		held = held || (r.Kind == KHold && r.Reason == "ambiguous_external")
	}
	dels, _ := img.Deliveries()
	if !held || len(dels) != 0 {
		t.Fatalf("held=%v deliveries=%v", held, dels)
	}
	for _, r := range recs {
		if r.Kind == KBarrierClear {
			t.Fatal("barrier cleared with a held effect")
		}
	}
}

func TestQuotaAndCredentialDenialHoldWithoutDelivery(t *testing.T) {
	for _, deny := range []string{"quota", "credential"} {
		b, img := run1(t, Schedule{ID: deny, Boundary: "ack_after", Effects: 2, Hit: 1, Deny: deny})
		dels, _ := img.Deliveries()
		recs, _ := img.Read()
		holds := 0
		for _, r := range recs {
			if r.Kind == KHold && r.Reason == deny {
				holds++
			}
		}
		if len(b) != 0 || len(dels) != 0 || holds == 0 {
			t.Fatalf("%s: breaches=%v deliveries=%v holds=%d", deny, b, dels, holds)
		}
	}
}

func TestSyncFailureBeforeSendNeverSends(t *testing.T) {
	// The Nth journal sync fails: the worker stops, and what it never made
	// durable it must not have sent.
	for hit := 1; hit <= 8; hit++ {
		if b, _ := run1(t, Schedule{ID: "sf", Boundary: "sync_before", Effects: 2, Hit: hit, SyncFail: true}); len(b) != 0 {
			t.Fatalf("hit %d: %v", hit, b)
		}
	}
}

func TestStaleContenderIsFenced(t *testing.T) {
	b, img := run1(t, Schedule{ID: "c", Boundary: "release_after", Effects: 2, Hit: 1, Contender: true})
	if len(b) != 0 {
		t.Fatalf("breach: %v", b)
	}
	dels, _ := img.Deliveries()
	if len(dels) != 2 {
		t.Fatalf("deliveries = %v", dels)
	}
}

func TestRollbackNeverRewindsAndRefusesUnreadableRecords(t *testing.T) {
	_, img := run1(t, Schedule{ID: "r", Boundary: "resume_after", Effects: 1, Hit: 1})
	before, _ := img.Read()
	old := map[string]bool{KLease: true, KRelease: true, KIntent: true, KSendBegin: true, KReceipt: true, KHold: true, KBarrierSet: true, KBarrierClear: true}
	if err := Rollback(img, "A", old); err != nil {
		t.Fatal(err)
	}
	if s, _ := img.Selector(); s != "A" {
		t.Fatalf("selector = %q", s)
	}
	after, _ := img.Read()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("rollback rewrote the ledger")
	}
	// A newer writer stored a kind the previous release cannot honor.
	if err := img.Append(Record{Kind: "plan_v2", Gen: 99}, Defects{NoFence: true}, nil); err != nil {
		t.Fatal(err)
	}
	_ = img.SetSelector("B")
	if err := Rollback(img, "A", old); !errors.Is(err, ErrRollbackRefused) {
		t.Fatalf("err = %v", err)
	}
	if s, _ := img.Selector(); s != "B" {
		t.Fatalf("refused rollback still moved the selector to %q", s)
	}
}

func TestStaleAuthorityCannotResume(t *testing.T) {
	_, img := run1(t, Schedule{ID: "a", Boundary: "resume_before", Effects: 1, Hit: 1})
	gen, _ := img.currentGen()
	now := time.Unix(1000, 0)
	good := Authority{Nonce: "n1", Gen: gen, Expires: now.Add(time.Minute)}
	for name, a := range map[string]Authority{
		"old generation": {Nonce: "n2", Gen: gen - 1, Expires: now.Add(time.Minute)},
		"expired":        {Nonce: "n3", Gen: gen, Expires: now.Add(-time.Second)},
		"no nonce":       {Gen: gen, Expires: now.Add(time.Minute)},
	} {
		if err := Resume(img, a, now); !errors.Is(err, ErrAuthorityStale) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if err := Resume(img, good, now); err != nil {
		t.Fatal(err)
	}
	if err := Resume(img, good, now); !errors.Is(err, ErrAuthorityStale) {
		t.Fatalf("reuse: %v", err)
	}
	if b := Check(img); len(b) != 0 {
		t.Fatalf("breach: %v", b)
	}
}

func TestResumeRefusedWhileEffectHeld(t *testing.T) {
	_, img := run1(t, Schedule{ID: "h", Boundary: "ack_before", Effects: 1, Hit: 1, Opaque: true})
	gen, _ := img.currentGen()
	if err := Resume(img, Authority{Nonce: "n", Gen: gen, Expires: time.Now().Add(time.Hour)}, time.Now()); !errors.Is(err, ErrUnsafeResume) {
		t.Fatalf("err = %v", err)
	}
}

func TestUnsupportedTupleAndBrokerRefusal(t *testing.T) {
	n := Tuple{"1.4", "1.4", "1.4"}
	prev := Tuple{"1.4", "1.3", "1.3"}
	m := Matrix{Supported: map[Tuple]map[string]bool{n: {"read": true, "launch": true}, prev: {"read": true}}}
	if err := m.Admit(n, "launch"); err != nil {
		t.Fatal(err)
	}
	if err := m.Admit(prev, "launch"); !errors.Is(err, ErrBrokerNotPermitted) {
		t.Fatalf("err = %v", err)
	}
	if err := m.Admit(Tuple{"1.4", "1.2", "1.4"}, "read"); !errors.Is(err, ErrUnsupportedTuple) {
		t.Fatalf("N-2: %v", err)
	}
	if err := (Matrix{}).Admit(n, "read"); !errors.Is(err, ErrUnsupportedTuple) {
		t.Fatalf("empty matrix must refuse: %v", err)
	}
}

func TestCheckerOnCleanAndCorruptImages(t *testing.T) {
	img := Image{Dir: t.TempDir()}
	if b := Check(img); len(b) != 0 {
		t.Fatalf("empty image: %v", b)
	}
	_ = os.WriteFile(img.ledger(), []byte(`{"kind":"lease","gen":1}`), 0o600) // torn tail
	if c := codes(Check(img)); c != BLedgerCorrupt {
		t.Fatalf("codes = %s", c)
	}
}

func TestMinimizeShrinksToTheSmallestBreachingSchedule(t *testing.T) {
	c := cfg(t, 1)
	c.Defects = Defects{SkipReceipt: true}
	big := Schedule{ID: "big", Boundary: "ack_before", Effects: 3, Hit: 2, Contender: true, RecoverTwice: true}
	if b, _, err := RunSchedule(c, big); err != nil || len(b) == 0 {
		t.Fatalf("seed schedule must breach: %v %v", b, err)
	}
	got, err := Minimize(c, big)
	if err != nil {
		t.Fatal(err)
	}
	if got.Effects != 1 || got.Hit != 1 || got.Contender || got.RecoverTwice {
		t.Fatalf("not minimal: %+v", got)
	}
}

func TestFenceRejectsFutureAndPreLeaseGenerations(t *testing.T) {
	img := Image{Dir: t.TempDir()}
	if err := img.Append(Record{Kind: KIntent, Gen: 1, Effect: "e"}, Defects{}, nil); !errors.Is(err, ErrFenced) {
		t.Fatalf("pre-lease write: %v", err)
	}
	g, err := img.Take("a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := img.Append(Record{Kind: KIntent, Gen: g + 1, Effect: "e"}, Defects{}, nil); !errors.Is(err, ErrFenced) {
		t.Fatalf("future generation: %v", err)
	}
	if err := img.Append(Record{Kind: KIntent, Gen: g, Effect: "e"}, Defects{}, nil); err != nil {
		t.Fatal(err)
	}
	// The checker also catches a future-generation record that got through.
	if err := img.Append(Record{Kind: KHold, Gen: g + 5, Effect: "e"}, Defects{NoFence: true}, nil); err != nil {
		t.Fatal(err)
	}
	if c := codes(Check(img)); !strings.Contains(c, BDoubleOwner) {
		t.Fatalf("codes = %s", c)
	}
}

func TestOversizedLedgerLineIsAnError(t *testing.T) {
	img := Image{Dir: t.TempDir()}
	big := `{"kind":"hold","gen":1,"reason":"` + strings.Repeat("x", 200<<10) + `"}` + "\n"
	if err := os.WriteFile(img.ledger(), []byte(`{"kind":"lease","gen":1}`+"\n"+big), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := img.Read(); err == nil {
		t.Fatal("oversized line silently truncated the ledger")
	}
	if c := codes(Check(img)); c != BLedgerCorrupt {
		t.Fatalf("codes = %s", c)
	}
	if err := Recover(img, Defects{}, false); err == nil {
		t.Fatal("recovery proceeded on an unreadable ledger")
	}
}

func TestRollbackIsSerializedWithWriters(t *testing.T) {
	img := Image{Dir: t.TempDir()}
	if _, err := img.Take("a", nil); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(img.lock())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- Rollback(img, "A", map[string]bool{KLease: true}) }()
	select {
	case <-done:
		t.Fatal("rollback ran while a writer held the ledger lock")
	case <-time.After(150 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
