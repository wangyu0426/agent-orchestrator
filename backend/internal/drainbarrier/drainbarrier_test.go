package drainbarrier

import (
	"errors"
	"testing"
)

func ackedAll() []Source { return append([]Source(nil), Sources...) }

func TestCoversUnknownScopeHolds(t *testing.T) {
	cases := []struct {
		barrier, adm string
		want         bool
	}{
		{ScopeAll, "project:a", true},
		{ProjectScope("a"), "project:a", true},
		{ProjectScope("a"), "project:b", false},
		{ProjectScope("a"), "", true},
		{ProjectScope("a"), "garbage", true},
	}
	for _, c := range cases {
		if got := Covers(c.barrier, c.adm); got != c.want {
			t.Errorf("Covers(%q,%q) = %v", c.barrier, c.adm, got)
		}
	}
}

func TestUnknownStateIsActive(t *testing.T) {
	if !State("weird").Active() || !StateDraining.Active() || !StateQuiescent.Active() ||
		StateCleared.Active() || StateCancelled.Active() {
		t.Fatal("state activity wrong")
	}
}

func TestIdleAloneIsNotQuiescent(t *testing.T) {
	b := Barrier{PlanID: "p", Scope: ScopeAll, State: StateDraining}
	v := Check(b, nil)
	if v.Quiescent || len(v.Missing) != len(Sources) {
		t.Fatalf("no acks, no items verdict = %+v", v)
	}
}

func TestQuiescenceChecksScopeAndStates(t *testing.T) {
	b := Barrier{PlanID: "p", Scope: ProjectScope("a"), State: StateDraining, Acks: ackedAll()}
	items := []Item{
		{Kind: "launch_claim", ID: "other", Scope: ProjectScope("b"), State: ItemInflight},
		{Kind: "launch_claim", ID: "frozen", Scope: ProjectScope("a"), State: ItemAdoptable},
		{Kind: "x", ID: "done", Scope: ProjectScope("a"), State: ItemSettled},
	}
	if v := Check(b, items); !v.Quiescent {
		t.Fatalf("unrelated scope blocked: %+v", v)
	}
	items = append(items, Item{Kind: "automation", ID: "q1", Scope: ProjectScope("a"), State: ItemInflight},
		Item{Kind: "automation", ID: "q2", Scope: ProjectScope("a"), State: "mystery"})
	if v := Check(b, items); v.Quiescent || len(v.Blockers) != 2 {
		t.Fatalf("in-scope work verdict = %+v", v)
	}
}

func TestReleasedBarrierIsNeverQuiescent(t *testing.T) {
	for _, s := range []State{StateCleared, StateCancelled} {
		if Check(Barrier{PlanID: "p", Scope: ScopeAll, State: s, Acks: ackedAll()}, nil).Quiescent {
			t.Fatalf("%s reported quiescent", s)
		}
	}
}

func TestPlanValidationAndOwnerMatch(t *testing.T) {
	for _, p := range []Plan{{}, {PlanID: "p", Scope: ScopeAll}, {PlanID: "p", Scope: "project:", OwnerRequest: "o"}, {PlanID: "p", Scope: "x", OwnerRequest: "o"}} {
		if err := p.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v err = %v", p, err)
		}
	}
	if err := (Plan{PlanID: "p", Scope: ScopeAll, OwnerRequest: "o"}).Validate(); err != nil {
		t.Fatal(err)
	}
	d := OwnerDigest("req")
	if !MatchOwner(d, "req") || MatchOwner(d, "other") || MatchOwner(d, "") || MatchOwner("", "") {
		t.Fatal("owner match wrong")
	}
}

func TestUnknownStateIsNeverQuiescent(t *testing.T) {
	if Check(Barrier{PlanID: "p", Scope: ScopeAll, State: "future", Acks: ackedAll()}, nil).Quiescent {
		t.Fatal("unknown state reported quiescent")
	}
}

func TestCheckGatedNeedsEverySource(t *testing.T) {
	if err := CheckGated(Sources); err != nil {
		t.Fatal(err)
	}
	if err := CheckGated(Sources[1:]); !errors.Is(err, ErrSourcesUngated) {
		t.Fatalf("err = %v", err)
	}
}

func TestScopeForProjectEmptyIsUnknownAndHeld(t *testing.T) {
	for _, id := range []string{"", "  "} {
		if got := ScopeForProject(id); got != "" || !Covers(ProjectScope("p"), got) {
			t.Fatalf("ScopeForProject(%q) = %q, not held by a project barrier", id, got)
		}
	}
	if !Covers(ProjectScope("p"), ProjectScope("")) {
		t.Fatal("malformed project: scope escaped a project barrier")
	}
	if ScopeForProject("p") != ProjectScope("p") {
		t.Fatal("non-empty project scope changed")
	}
}
