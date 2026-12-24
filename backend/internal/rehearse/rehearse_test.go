package rehearse

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestSchedulingTwoRootsChainAndInvalidRoot(t *testing.T) {
	w := NewWorld(DefaultFixture(), ToolUse)
	// 101 and 201 are assigned sessions already; 102 is active; 103 is gated;
	// root 300 is invalid and unapproved.
	if got := w.Eligible(); len(got) != 0 {
		t.Fatalf("nothing should be eligible yet, got %v", got)
	}
	if err := w.HumanMerge(102, "owner"); err != nil {
		t.Fatal(err)
	}
	if got := w.Eligible(); !reflect.DeepEqual(got, []int{103}) {
		t.Fatalf("downstream must progress after human merge, got %v", got)
	}
	for _, n := range w.Eligible() {
		if n == 301 || n == 302 {
			t.Fatal("invalid root released work")
		}
	}
}

func TestMergeRequiresHuman(t *testing.T) {
	w := NewWorld(DefaultFixture(), Review)
	for _, who := range []string{"worker", "ao", "planner", ""} {
		if err := w.HumanMerge(102, who); !errors.Is(err, ErrNotHuman) {
			t.Fatalf("%q merged: %v", who, err)
		}
	}
	if len(w.Eligible()) != 0 {
		t.Fatal("chain advanced without a human merge")
	}
}

func TestEditedRootReleasesNothingAndStaleEvidenceRefused(t *testing.T) {
	fx := DefaultFixture()
	w := NewWorld(fx, ToolUse)
	w.HumanMerge(102, "owner") //nolint:errcheck
	ev, err := w.Evidence(103)
	if err != nil {
		t.Fatal(err)
	}
	// An unapproved edit supersedes the evidence and blocks the root.
	w.EditRoot(100, Manifest(map[int][]int{101: {}, 102: {}, 103: {102}, 104: {}}))
	if err := w.Assign(ev); !errors.Is(err, ErrStale) {
		t.Fatalf("stale evidence assigned: %v", err)
	}
	if len(w.Eligible()) != 0 {
		t.Fatalf("edited, unapproved root released %v", w.Eligible())
	}
}

func TestSwapDoesNotRevalidateStaleEvidence(t *testing.T) {
	w := NewWorld(DefaultFixture(), CIFailure)
	w.HumanMerge(102, "owner") //nolint:errcheck
	ev, _ := w.Evidence(103)
	w.HumanMerge(101, "owner") // newer completion evidence supersedes ev
	if err := w.Swap(Controller, "v2", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Assign(ev); !errors.Is(err, ErrStale) {
		t.Fatalf("swap revived stale release: %v", err)
	}
	fresh, _ := w.Evidence(103)
	if err := w.Assign(fresh); err != nil {
		t.Fatalf("fresh evidence refused: %v", err)
	}
}

func TestPlannerIsDeniedAndNeverNeeded(t *testing.T) {
	w := NewWorld(DefaultFixture(), ToolUse)
	if err := w.Planner("replan"); !errors.Is(err, ErrPlannerDenied) {
		t.Fatal(err)
	}
	res, err := Run(DefaultFixture())
	if err != nil {
		t.Fatal(err)
	}
	if res.PlannerAttempts != 0 {
		t.Fatalf("rehearsal reached for the planner %d times", res.PlannerAttempts)
	}
}

func TestOneComponentAtATimeEveryPhase(t *testing.T) {
	for _, ph := range Phases {
		for _, c := range Components {
			w := NewWorld(DefaultFixture(), ph)
			before := w.Snapshot()
			var inner error
			err := w.Swap(c, "v2", func(w *World) {
				// A second swap while one is in flight must be refused.
				inner = w.Swap(Gateway, "v2", nil)
			})
			if c == Poller {
				if !errors.Is(err, ErrQuarantined) {
					t.Fatalf("%s/%s: want quarantine, got %v", ph, c, err)
				}
				if !reflect.DeepEqual(w.Releases(), DefaultFixture().Current) {
					t.Fatal("quarantined swap changed a release")
				}
				continue
			}
			if err != nil || !errors.Is(inner, ErrBusy) {
				t.Fatalf("%s/%s: err=%v inner=%v", ph, c, err, inner)
			}
			if d := before.Diff(w.Snapshot()); len(d) > 0 {
				t.Fatalf("%s/%s drifted: %v", ph, c, d)
			}
			if err := w.Revert(c); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(w.Releases(), DefaultFixture().Current) {
				t.Fatalf("%s/%s: revert did not restore releases", ph, c)
			}
		}
	}
}

func TestDriftHoldsWorld(t *testing.T) {
	faults := map[string]Fault{
		"identity": func(w *World) {
			w.Mutate(func(s map[string]*Session, _ map[string]bool, _ map[string]int) { s["s-102"].Identity = "other" })
		},
		"dirty": func(w *World) {
			w.Mutate(func(s map[string]*Session, _ map[string]bool, _ map[string]int) { s["s-102"].Dirty = "" })
		},
		"grants": func(w *World) {
			w.Mutate(func(s map[string]*Session, _ map[string]bool, _ map[string]int) { s["s-102"].Grants = nil })
		},
		"pending": func(w *World) {
			w.Mutate(func(s map[string]*Session, p map[string]bool, _ map[string]int) {
				s["s-102"].Pending = ""
				delete(p, "ask-1")
			})
		},
		"lost session": func(w *World) {
			w.Mutate(func(s map[string]*Session, _ map[string]bool, _ map[string]int) { delete(s, "s-101") })
		},
	}
	for name, f := range faults {
		w := NewWorld(DefaultFixture(), PendingInput)
		if err := w.Swap(Controller, "v2", f); !errors.Is(err, ErrHeld) {
			t.Fatalf("%s: drift not detected: %v", name, err)
		}
		if w.Held() == "" {
			t.Fatalf("%s: world not held", name)
		}
		if err := w.Revert(Controller); !errors.Is(err, ErrHeld) {
			t.Fatalf("%s: held world accepted a change: %v", name, err)
		}
		if err := w.Assign(Evidence{}); !errors.Is(err, ErrHeld) {
			t.Fatalf("%s: held world admitted work", name)
		}
	}
}

func TestFeedbackDeliveredOnceAcrossSwap(t *testing.T) {
	for _, ph := range []Phase{CIFailure, Review} {
		w := NewWorld(DefaultFixture(), ph)
		if !w.Feedback("s-102", "k") {
			t.Fatal("first delivery dropped")
		}
		w.Swap(Gateway, "v2", nil) //nolint:errcheck
		if w.Feedback("s-102", "k") {
			t.Fatal("feedback delivered twice after swap")
		}
		w.Revert(Gateway) //nolint:errcheck
		if w.Feedback("s-102", "k") || w.FeedbackCount("s-102", "k") != 1 {
			t.Fatal("feedback redelivered after revert")
		}
	}
}

func TestUnsupportedCombinationQuarantined(t *testing.T) {
	w := NewWorld(DefaultFixture(), Review)
	if err := w.Swap(Poller, "v2", nil); !errors.Is(err, ErrQuarantined) {
		t.Fatal(err)
	}
	if w.Held() != "" {
		t.Fatal("quarantine must refuse, not hold")
	}
	if err := w.Swap(Controller, "v9", nil); !errors.Is(err, ErrQuarantined) {
		t.Fatal("unknown release applied")
	}
}

func TestConcurrentSwapsSerialize(t *testing.T) {
	w := NewWorld(DefaultFixture(), ToolUse)
	var wg sync.WaitGroup
	ok := make(chan struct{}, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w.Swap(Controller, "v2", nil) == nil {
				ok <- struct{}{}
			}
		}()
	}
	wg.Wait()
	if w.Held() != "" {
		t.Fatal(w.Held())
	}
}

func TestRunIsRepeatableAndResultsImmutable(t *testing.T) {
	a, err := Run(DefaultFixture())
	if err != nil {
		t.Fatal(err)
	}
	b, err := Run(DefaultFixture())
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest() != b.Digest() {
		t.Fatal("rehearsal is not repeatable")
	}
	if !a.FeedbackOnce {
		t.Fatal("feedback was not delivered exactly once")
	}
	if !reflect.DeepEqual(a.Eligible, []int(nil)) && len(a.Eligible) != 0 {
		t.Fatalf("unexpected initial frontier %v", a.Eligible)
	}
	if !reflect.DeepEqual(a.AfterMerge, []int{103}) {
		t.Fatalf("downstream did not progress: %v", a.AfterMerge)
	}
	if len(a.Quarantined) != len(Phases) {
		t.Fatalf("poller combination quarantined %d times", len(a.Quarantined))
	}
	dir := t.TempDir()
	p, err := Store(dir, a)
	if err != nil {
		t.Fatal(err)
	}
	if p2, err := Store(dir, b); err != nil || p2 != p {
		t.Fatalf("identical result not idempotent: %v", err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o600); err == nil {
		t.Fatal("stored result is writable")
	}
	os.Chmod(p, 0o600)                         //nolint:errcheck
	os.WriteFile(p, []byte("tampered"), 0o600) //nolint:errcheck
	if _, err := Store(dir, a); err == nil {
		t.Fatal("tampered immutable result was accepted")
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(matches) != 1 {
		t.Fatalf("expected one result, got %v", matches)
	}
}

func TestEvidenceBoundToItsRoot(t *testing.T) {
	w := NewWorld(DefaultFixture(), ToolUse)
	w.HumanMerge(102, "owner") //nolint:errcheck // fixture human
	good, err := w.Evidence(103)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := w.Evidence(201)
	// Root 200's valid hash and epoch paired with an issue eligible under root 100.
	forged := Evidence{Root: other.Root, Hash: other.Hash, Epoch: other.Epoch, Issue: 103}
	if err := w.Assign(forged); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("cross-root evidence assigned: %v", err)
	}
	if err := w.Assign(good); err != nil {
		t.Fatal(err)
	}
}
