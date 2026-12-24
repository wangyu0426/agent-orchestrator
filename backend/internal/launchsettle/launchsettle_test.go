package launchsettle

import (
	"errors"
	"reflect"
	"testing"
)

var req = Request{Variant: VariantWorker, SessionID: "s1", LaunchID: "L1", Fingerprint: "fp"}

func entry(s Step) Entry {
	facts := map[Step]map[string]string{
		StepGitPrepared:      {FactWorkspace: "/w/s1", FactBranch: "b", FactBaseCommit: "c0", FactCheckoutID: "birth1"},
		StepSetupDone:        {FactWorkspace: "/w/s1"},
		StepHostStarted:      {FactLaunchID: "L1", FactHostID: "h1", FactFingerprint: "fp"},
		StepPromptDelivered:  {FactPromptID: "p1"},
		StepGrantProven:      {FactGrantDigest: "g1"},
		StepSessionCommitted: {FactSessionID: "s1"},
		StepReservation:      {FactReservation: "unbounded"},
		StepRunOutcome:       {FactOutcome: "ok", FactRunID: "r1"},
	}[s]
	return Entry{Step: s, Facts: facts}
}

func journal(upTo Step) []Entry {
	var out []Entry
	for _, s := range Order {
		out = append(out, entry(s))
		if s == upTo {
			break
		}
	}
	return out
}

// beforeSession is goodObs for a launch that has not committed its session yet.
func beforeSession() Observation {
	o := goodObs()
	o.SessionCommitted = No
	return o
}

func goodObs() Observation {
	return Observation{
		Checkout:         Checkout{Present: Yes, Path: "/w/s1", Branch: "b", BirthID: "birth1", Head: "c0", Dirty: No},
		Host:             Host{Present: Yes, LaunchID: "L1", Identity: "h1", Fingerprint: "fp"},
		GrantKnown:       true,
		GrantDigest:      "g1",
		SessionCommitted: Yes,
	}
}

func TestEntryValidateAndCanonicalDigest(t *testing.T) {
	if err := (Entry{Step: "nope"}).Validate(); !errors.Is(err, ErrInvalidEntry) {
		t.Fatal(err)
	}
	e := entry(StepGitPrepared)
	delete(e.Facts, FactCheckoutID)
	if err := e.Validate(); !errors.Is(err, ErrInvalidEntry) {
		t.Fatal(err)
	}
	a, b := entry(StepRunOutcome), entry(StepRunOutcome)
	_, da, _ := a.Canonical()
	_, db, _ := b.Canonical()
	if da != db {
		t.Fatal("digest is not deterministic")
	}
	b.Facts[FactRunID] = "r2"
	_, db, _ = b.Canonical()
	if da == db {
		t.Fatal("digest ignores facts")
	}
}

func TestKillAfterWorktreeCreationResumesSameCheckoutWithoutRepeatingGit(t *testing.T) {
	v := Decide(req, journal(StepGitPrepared), Observation{
		Checkout: Checkout{Present: Yes, Path: "/w/s1", Branch: "b", BirthID: "birth1", Head: "c0", Dirty: No},
		Host:     Host{Present: No, NeverStarted: Yes},
	})
	if v.Action != Resume || v.Remaining[0] != StepSetupDone || len(v.Remaining) != len(Order)-1 {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestKillAfterProviderStartBeforeCommitResumesWithoutDuplicatePromptOrSetup(t *testing.T) {
	v := Decide(req, journal(StepPromptDelivered), beforeSession())
	want := []Step{StepGrantProven, StepSessionCommitted, StepReservation, StepRunOutcome}
	if v.Action != Resume || !reflect.DeepEqual(v.Remaining, want) {
		t.Fatalf("verdict = %+v", v)
	}
	// Host started but the prompt was never journaled: only the prompt remains
	// pending, setup is not repeated.
	v = Decide(req, journal(StepHostStarted), beforeSession())
	if v.Remaining[0] != StepPromptDelivered {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestCrashBetweenHostStartAndItsJournalIsRecordedNotRestarted(t *testing.T) {
	obs := beforeSession()
	v := Decide(req, journal(StepSetupDone), obs)
	if v.Action != Resume || !reflect.DeepEqual(v.Record, []Step{StepHostStarted}) || v.Remaining[0] != StepPromptDelivered {
		t.Fatalf("verdict = %+v", v)
	}
	obs.Host.LaunchID = "other"
	if v := Decide(req, journal(StepSetupDone), obs); v.Action != Hold || v.Reason != ReasonUnjournaledHost {
		t.Fatalf("foreign host verdict = %+v", v)
	}
}

func TestCompleteJournalIsComplete(t *testing.T) {
	if v := Decide(req, journal(StepRunOutcome), goodObs()); v.Action != Complete {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestAdoptionRequiresSameBirthAndCheckout(t *testing.T) {
	cases := map[string]func(*Observation){
		"checkout missing": func(o *Observation) { o.Checkout.Present = No },
		"other birth":      func(o *Observation) { o.Checkout.BirthID = "birth2" },
		"other path":       func(o *Observation) { o.Checkout.Path = "/w/other" },
		"other branch":     func(o *Observation) { o.Checkout.Branch = "x" },
		"other host":       func(o *Observation) { o.Host.Identity = "h2" },
		"other grant":      func(o *Observation) { o.GrantDigest = "g2" },
	}
	for name, mutate := range cases {
		o := goodObs()
		mutate(&o)
		if v := Decide(req, journal(StepGrantProven), o); v.Action != Freeze {
			t.Errorf("%s: verdict = %+v", name, v)
		}
	}
}

func TestUnknownHoldsAndFailedStartupHolds(t *testing.T) {
	cases := map[string]func(*Observation){
		"checkout unknown": func(o *Observation) { o.Checkout.Present = Unknown },
		"host unknown":     func(o *Observation) { o.Host.Present = Unknown },
		"host gone":        func(o *Observation) { o.Host.Present = No },
		"startup failed":   func(o *Observation) { o.Host.StartupFailed = true },
		"grant unknown":    func(o *Observation) { o.GrantKnown = false },
	}
	for name, mutate := range cases {
		o := goodObs()
		mutate(&o)
		if v := Decide(req, journal(StepGrantProven), o); v.Action != Hold {
			t.Errorf("%s: verdict = %+v", name, v)
		}
	}
	// No automatic relaunch of a failed async startup that was never journaled.
	o := goodObs()
	o.Host = Host{Present: No, StartupFailed: true}
	if v := Decide(req, journal(StepSetupDone), o); v.Action != Hold || v.Reason != ReasonStartupFailed {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestDirtyCheckoutBeforeHostStartHoldsNeverRepairs(t *testing.T) {
	o := beforeSession()
	o.Host = Host{Present: No, NeverStarted: Yes}
	o.Checkout.Dirty = Yes
	if v := Decide(req, journal(StepSetupDone), o); v.Action != Hold || v.Reason != ReasonCheckoutDirty {
		t.Fatalf("verdict = %+v", v)
	}
	// After the host started, edits are expected.
	o = beforeSession()
	o.Checkout.Dirty = Yes
	if v := Decide(req, journal(StepPromptDelivered), o); v.Action != Resume {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestNoModelFallback(t *testing.T) {
	r := req
	r.Fingerprint = "fp-other-model"
	if v := Decide(r, journal(StepPromptDelivered), goodObs()); v.Action != Hold || v.Reason != ReasonFingerprint {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestNoSecondPROwner(t *testing.T) {
	o := goodObs()
	o.PROwner = "someone-else"
	if v := Decide(req, journal(StepSessionCommitted), o); v.Action != Freeze || v.Reason != ReasonSecondPROwner {
		t.Fatalf("worker verdict = %+v", v)
	}
	o.PROwner = "s1"
	if v := Decide(req, journal(StepSessionCommitted), o); v.Action != Resume {
		t.Fatalf("own PR verdict = %+v", v)
	}
	r := req
	r.Variant = VariantReviewer
	if v := Decide(r, journal(StepSessionCommitted), o); v.Action != Freeze || v.Reason != ReasonReviewerPROwner {
		t.Fatalf("reviewer verdict = %+v", v)
	}
}

func TestJournalGapFreezes(t *testing.T) {
	j := []Entry{entry(StepGitPrepared), entry(StepHostStarted)}
	if v := Decide(req, j, goodObs()); v.Action != Freeze || v.Reason != ReasonBadJournal {
		t.Fatalf("verdict = %+v", v)
	}
	if v := Decide(req, nil, goodObs()); v.Action != Hold {
		t.Fatalf("empty verdict = %+v", v)
	}
}

func TestFailedRunOutcomeHolds(t *testing.T) {
	j := journal(StepRunOutcome)
	j[len(j)-1].Facts[FactOutcome] = "failed"
	if v := Decide(req, j, goodObs()); v.Action != Hold || v.Reason != ReasonRunFailed {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestCleanupIsConservative(t *testing.T) {
	obs := Observation{
		Checkout: Checkout{Present: Yes, Path: "/w/s1", Branch: "b", BirthID: "birth1", Head: "c0", Dirty: No},
		Host:     Host{Present: No, NeverStarted: Yes},
	}
	if c := Cleanup(journal(StepSetupDone), obs); !c.Eligible {
		t.Fatalf("clean abandoned launch: %+v", c)
	}
	cases := map[string]func(*Observation){
		"host unknown":    func(o *Observation) { o.Host.Present = Unknown },
		"host present":    func(o *Observation) { o.Host.Present = Yes },
		"startup failed":  func(o *Observation) { o.Host.StartupFailed = true },
		"dirty":           func(o *Observation) { o.Checkout.Dirty = Yes },
		"dirty unknown":   func(o *Observation) { o.Checkout.Dirty = Unknown },
		"other birth":     func(o *Observation) { o.Checkout.BirthID = "x" },
		"pr owned":        func(o *Observation) { o.PROwner = "s1" },
		"checkout absent": func(o *Observation) { o.Checkout.Present = No },
	}
	for name, mutate := range cases {
		o := obs
		mutate(&o)
		if c := Cleanup(journal(StepSetupDone), o); c.Eligible {
			t.Errorf("%s: cleanup eligible", name)
		}
	}
	if c := Cleanup(journal(StepHostStarted), obs); c.Eligible {
		t.Fatal("cleanup eligible after host start journaled")
	}
	if c := Cleanup(nil, obs); c.Eligible {
		t.Fatal("cleanup eligible with empty journal")
	}
}

func TestClassifyLegacy(t *testing.T) {
	cases := []struct {
		s    LegacySeed
		want LegacyClass
	}{
		{LegacySeed{WorkspacePresent: Yes, SessionCommitted: Yes, HostLive: Yes}, LegacyComplete},
		{LegacySeed{WorkspacePresent: Yes, SessionCommitted: No, HostLive: No}, LegacyPartial},
		{LegacySeed{WorkspacePresent: Yes, SessionCommitted: No, HostLive: Yes}, LegacyFrozen},
		{LegacySeed{WorkspacePresent: No, SessionCommitted: No, HostLive: No}, LegacyFrozen},
		{LegacySeed{WorkspacePresent: Yes, SessionCommitted: Unknown, HostLive: No}, LegacyFrozen},
		{LegacySeed{Terminated: true, WorkspacePresent: No, SessionCommitted: Yes, HostLive: No}, LegacyComplete},
	}
	for i, c := range cases {
		if got := ClassifyLegacy(c.s); got != c.want {
			t.Errorf("case %d = %s, want %s", i, got, c.want)
		}
	}
}

func TestJournaledSessionCommitContradictedByAbsentSession(t *testing.T) {
	o := goodObs()
	o.SessionCommitted = No
	if v := Decide(req, journal(StepSessionCommitted), o); v.Action != Freeze || v.Reason != ReasonSessionAbsent {
		t.Fatalf("verdict = %+v", v)
	}
	o.SessionCommitted = Unknown
	if v := Decide(req, journal(StepRunOutcome), o); v.Action != Hold {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestJournaledHostOfAnotherLaunchFreezes(t *testing.T) {
	r := req
	r.LaunchID = "L2"
	if v := Decide(r, journal(StepRunOutcome), goodObs()); v.Action != Freeze || v.Reason != ReasonLaunchID {
		t.Fatalf("verdict = %+v", v)
	}
}

func TestCrashAfterSessionCommitBeforeItsJournalIsRecordedNotReplayed(t *testing.T) {
	v := Decide(req, journal(StepGrantProven), goodObs())
	want := []Step{StepReservation, StepRunOutcome}
	if v.Action != Resume || !reflect.DeepEqual(v.Record, []Step{StepSessionCommitted}) || !reflect.DeepEqual(v.Remaining, want) {
		t.Fatalf("verdict = %+v", v)
	}
	// The journal has not reached the session boundary: hold, never replay.
	if v := Decide(req, journal(StepPromptDelivered), goodObs()); v.Action != Hold || v.Reason != ReasonSessionAhead {
		t.Fatalf("ahead verdict = %+v", v)
	}
}

func TestCheckoutBaseCommitIsBoundBeforeHostStart(t *testing.T) {
	o := goodObs()
	o.Host = Host{Present: No, NeverStarted: Yes}
	o.Checkout.Head = "c1"
	if v := Decide(req, journal(StepSetupDone), o); v.Action != Freeze || v.Reason != ReasonCheckoutBase {
		t.Fatalf("verdict = %+v", v)
	}
	o.Checkout.Head = ""
	if v := Decide(req, journal(StepSetupDone), o); v.Action != Hold {
		t.Fatalf("unknown head verdict = %+v", v)
	}
	// After the host started the head legitimately moves.
	o = beforeSession()
	o.Checkout.Head = "c1"
	if v := Decide(req, journal(StepPromptDelivered), o); v.Action != Resume {
		t.Fatalf("moved head verdict = %+v", v)
	}
	co := Observation{Checkout: Checkout{Present: Yes, Path: "/w/s1", Branch: "b", BirthID: "birth1", Head: "c1", Dirty: No}, Host: Host{Present: No}}
	if c := Cleanup(journal(StepSetupDone), co); c.Eligible {
		t.Fatal("cleanup eligible on a different base commit")
	}
}

func TestExitedUnjournaledHostIsAmbiguousNotRepeated(t *testing.T) {
	o := beforeSession()
	o.Host = Host{Present: No} // may have started and exited before its journal write
	if v := Decide(req, journal(StepSetupDone), o); v.Action != Hold || v.Reason != ReasonHostAmbiguous {
		t.Fatalf("verdict = %+v", v)
	}
	o.Host.NeverStarted = No
	if v := Decide(req, journal(StepSetupDone), o); v.Action != Hold {
		t.Fatalf("known-started verdict = %+v", v)
	}
	co := Observation{Checkout: Checkout{Present: Yes, Path: "/w/s1", Branch: "b", BirthID: "birth1", Head: "c0", Dirty: No}, Host: Host{Present: No}}
	if c := Cleanup(journal(StepSetupDone), co); c.Eligible {
		t.Fatal("cleanup eligible without proof the host never started")
	}
}
