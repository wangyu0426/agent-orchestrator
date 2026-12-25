// Package launchsettle decides how to settle or adopt a launch that a crash
// left partially complete. A launch claim (package launchclaim) is the dispatch
// identity; the journal records each boundary the launch crossed against it:
// Git preparation, setup, host start, prompt delivery, grant proof, session
// commit, occupied reservation and run outcome. After a restart, Decide reads
// the journal and what the host now shows and returns one verdict.
//
// It ships unwired. It is a pure decision layer: it never creates, repairs or
// removes a checkout, never starts or signals a host, never changes the model
// or provider, and never re-sends a prompt. Every ambiguity holds or freezes;
// unknown means hold. A frozen launch keeps its workspace for manual repair.
//
//ao:lifecycle dormant
package launchsettle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Step is one journaled launch boundary.
type Step string

// Steps, in the only order they may be journaled.
const (
	StepGitPrepared      Step = "git_prepared"
	StepSetupDone        Step = "setup_done"
	StepHostStarted      Step = "host_started"
	StepPromptDelivered  Step = "prompt_delivered"
	StepGrantProven      Step = "grant_proven"
	StepSessionCommitted Step = "session_committed"
	StepReservation      Step = "reservation_occupied"
	StepRunOutcome       Step = "run_outcome"
)

// Order lists every step in journal order.
var Order = []Step{
	StepGitPrepared, StepSetupDone, StepHostStarted, StepPromptDelivered,
	StepGrantProven, StepSessionCommitted, StepReservation, StepRunOutcome,
}

// Index is the position of s in Order, or -1.
func (s Step) Index() int {
	for i, o := range Order {
		if o == s {
			return i
		}
	}
	return -1
}

// Fact keys recorded per step. A step is journaled only with all of its keys.
const (
	FactWorkspace   = "workspace"
	FactBranch      = "branch"
	FactBaseCommit  = "base_commit"
	FactCheckoutID  = "checkout_birth" // identity of the checkout at creation
	FactLaunchID    = "launch_id"
	FactHostID      = "host_identity"
	FactFingerprint = "fingerprint" // provider, model and launch configuration
	FactPromptID    = "prompt_id"
	FactGrantDigest = "grant_digest"
	FactSessionID   = "session_id"
	FactReservation = "reservation"
	FactOutcome     = "outcome"
	FactRunID       = "run_id"
)

var required = map[Step][]string{
	StepGitPrepared:      {FactWorkspace, FactBranch, FactBaseCommit, FactCheckoutID},
	StepSetupDone:        {FactWorkspace},
	StepHostStarted:      {FactLaunchID, FactHostID, FactFingerprint},
	StepPromptDelivered:  {FactPromptID},
	StepGrantProven:      {FactGrantDigest},
	StepSessionCommitted: {FactSessionID},
	StepReservation:      {FactReservation},
	StepRunOutcome:       {FactOutcome, FactRunID},
}

var (
	// ErrInvalidEntry rejects an entry that names an unknown step or lacks a
	// required fact.
	ErrInvalidEntry = errors.New("launchsettle: invalid journal entry")
	// ErrStepOutOfOrder means the predecessor of a step is not journaled.
	ErrStepOutOfOrder = errors.New("launchsettle: step journaled out of order")
	// ErrStepConflict means the step was journaled earlier with different facts.
	ErrStepConflict = errors.New("launchsettle: step already journaled with different facts")
	// ErrSettlementClosed means the launch is frozen or settled and no further
	// boundary may be journaled.
	ErrSettlementClosed = errors.New("launchsettle: settlement is frozen or settled")
	// ErrCompetingRestore means another owner holds the settlement.
	ErrCompetingRestore = errors.New("launchsettle: another owner holds this settlement")
	// ErrFrozen means the launch is frozen for manual repair.
	ErrFrozen = errors.New("launchsettle: launch is frozen")
	// ErrNotSettleable means the owner does not hold an open settlement, or the
	// journal does not yet reach a run outcome.
	ErrNotSettleable = errors.New("launchsettle: launch is not ready to settle")
	// ErrSettlementOpen means a settlement is open or frozen on the claim, so
	// only the settlement may move the claim to a terminal state.
	ErrSettlementOpen = errors.New("launchsettle: an open settlement owns this claim")
	// ErrNoClaim means the launch claim is unknown or already released.
	ErrNoClaim = errors.New("launchsettle: no live launch claim")
)

// Entry is one journaled boundary.
type Entry struct {
	Step  Step
	Facts map[string]string
}

// Validate checks the step and its required facts.
func (e Entry) Validate() error {
	keys, ok := required[e.Step]
	if !ok {
		return fmt.Errorf("%w: unknown step %q", ErrInvalidEntry, e.Step)
	}
	for _, k := range keys {
		if strings.TrimSpace(e.Facts[k]) == "" {
			return fmt.Errorf("%w: %s needs %s", ErrInvalidEntry, e.Step, k)
		}
	}
	return nil
}

// Canonical is the deterministic JSON of the facts and its digest. Retries of
// the same boundary produce the same digest.
func (e Entry) Canonical() (facts, digest string, err error) {
	keys := make([]string, 0, len(e.Facts))
	for k := range e.Facts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([][2]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, [2]string{k, e.Facts[k]})
	}
	raw, err := json.Marshal(pairs)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(append([]byte(e.Step), raw...))
	return string(raw), hex.EncodeToString(sum[:]), nil
}

// ParseFacts is the inverse of Canonical's facts encoding.
func ParseFacts(facts string) (map[string]string, error) {
	var pairs [][2]string
	if err := json.Unmarshal([]byte(facts), &pairs); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(pairs))
	for _, p := range pairs {
		out[p[0]] = p[1]
	}
	return out, nil
}

// Variant is the kind of launch being settled.
type Variant string

// Variants, mirroring launchclaim.
const (
	VariantWorker   Variant = "worker"
	VariantReviewer Variant = "reviewer"
)

// Action is the verdict.
type Action string

// Actions.
const (
	// Complete means every boundary is journaled; only settlement remains.
	Complete Action = "complete"
	// Resume means the journal and host agree and only the listed steps remain.
	// Steps already journaled are never repeated.
	Resume Action = "resume"
	// Hold means the state is unknown or startup failed. Nothing is repeated,
	// repaired or removed; the workspace and host stay as they are.
	Hold Action = "hold"
	// Freeze means the state contradicts the journal and cannot be proven. The
	// launch is frozen for manual repair; the workspace is preserved.
	Freeze Action = "freeze"
)

// Reasons.
const (
	ReasonBadJournal       = "journal has a gap or an unknown step"
	ReasonCheckoutMissing  = "journaled checkout is not present"
	ReasonCheckoutBirth    = "checkout is not the journaled birth"
	ReasonCheckoutBranch   = "checkout branch differs from the journal"
	ReasonCheckoutBase     = "checkout is not at the journaled base commit"
	ReasonSessionAhead     = "session is committed but the journal has not reached it"
	ReasonCheckoutDirty    = "checkout is dirty before the host started"
	ReasonCheckoutUnknown  = "checkout state is unknown"
	ReasonHostUnknown      = "host state is unknown"
	ReasonHostAmbiguous    = "host is absent but may have started and exited"
	ReasonHostGone         = "journaled host is not present"
	ReasonLaunchID         = "journaled host belongs to a different launch"
	ReasonHostIdentity     = "host is not the journaled birth"
	ReasonStartupFailed    = "async startup failed"
	ReasonFingerprint      = "provider or model configuration changed"
	ReasonGrantMismatch    = "grant does not match the journaled proof"
	ReasonGrantUnknown     = "grant state is unknown"
	ReasonSecondPROwner    = "another session already owns the PR"
	ReasonReviewerPROwner  = "reviewer launch must not own a PR"
	ReasonSessionMismatch  = "committed session differs from the journal"
	ReasonUnjournaledHost  = "host is present but its start is not journaled"
	ReasonRunFailed        = "run outcome is failed"
	ReasonAllBoundaries    = "all boundaries journaled"
	ReasonNothingStarted   = "no boundary journaled"
	ReasonSessionNotCommit = "session commit is unknown"
	ReasonSessionAbsent    = "journaled session commit is absent"
)

// Verdict is the outcome of Decide.
type Verdict struct {
	Action Action
	Reason string
	// Remaining lists the steps still to run, in order, on Resume.
	Remaining []Step
	// Record lists steps whose boundary is proven by the host but was never
	// journaled (a crash between the effect and its journal write).
	Record []Step
}

// Tri is a three-valued observation. The zero value is unknown.
type Tri int

// Tri values.
const (
	Unknown Tri = iota
	No
	Yes
)

// Checkout is the observed workspace.
type Checkout struct {
	Present Tri
	Path    string
	Branch  string
	BirthID string
	// Head is the checked-out commit; '' when it could not be read.
	Head  string
	Dirty Tri
}

// Host is the observed provider host.
type Host struct {
	Present Tri
	// Identity is the host's birth identity, verified against the launch id.
	LaunchID string
	Identity string
	// StartupFailed reports that async startup ended in failure.
	StartupFailed bool
	// NeverStarted is affirmative proof that no host process was ever started
	// for this launch (for example a clean spawn ledger). A host that is merely
	// absent now may have started and exited, so absence alone proves nothing.
	NeverStarted Tri
	Fingerprint  string
}

// Observation is what the host shows now. Fields left unknown hold.
type Observation struct {
	Checkout Checkout
	Host     Host
	// GrantDigest is the digest of the grant currently bound to the session, ''
	// when none; GrantKnown is false when it could not be read.
	GrantKnown  bool
	GrantDigest string
	// SessionCommitted reports whether a durable session row is committed for
	// the launch.
	SessionCommitted Tri
	// PROwner is the session currently owning the PR, '' when none.
	PROwner string
}

// Request identifies the launch being settled.
type Request struct {
	Variant   Variant
	SessionID string
	LaunchID  string
	// Fingerprint is the configured provider, model and launch configuration.
	// It is compared, never changed: there is no model fallback.
	Fingerprint string
}

// Decide settles a partially completed launch from its journal and the
// observation. It is pure and never repeats a journaled step.
func Decide(req Request, journal []Entry, obs Observation) Verdict {
	done := make(map[Step]map[string]string, len(journal))
	for _, e := range journal {
		if e.Step.Index() < 0 {
			return freeze(ReasonBadJournal)
		}
		done[e.Step] = e.Facts
	}
	for i, s := range Order {
		if _, ok := done[s]; ok && i > 0 {
			if _, prev := done[Order[i-1]]; !prev {
				return freeze(ReasonBadJournal)
			}
		}
	}
	if len(done) == 0 {
		return Verdict{Action: Hold, Reason: ReasonNothingStarted}
	}

	if v, ok := checkPROwner(req, obs); ok {
		return v
	}
	if git, ok := done[StepGitPrepared]; ok {
		if v, ok := checkCheckout(git, done, obs.Checkout, obs.Host); ok {
			return v
		}
	}
	var record []Step
	if _, ok := done[StepHostStarted]; ok {
		if v, ok := checkHost(req, done, obs.Host); ok {
			return v
		}
	} else if v, rec, ok := checkUnjournaledHost(req, done, obs.Host); ok {
		return v
	} else if rec {
		record = append(record, StepHostStarted)
	}
	if grant, ok := done[StepGrantProven]; ok {
		switch {
		case !obs.GrantKnown:
			return hold(ReasonGrantUnknown)
		case obs.GrantDigest != grant[FactGrantDigest]:
			return freeze(ReasonGrantMismatch)
		}
	}
	if _, ok := done[StepSessionCommitted]; !ok && obs.SessionCommitted == Yes {
		// The session row committed but the crash came before its journal write.
		// Record it rather than replay the boundary; hold if the journal has not
		// even reached it.
		if _, granted := done[StepGrantProven]; !granted {
			return hold(ReasonSessionAhead)
		}
		record = append(record, StepSessionCommitted)
	}
	if sess, ok := done[StepSessionCommitted]; ok {
		if sess[FactSessionID] != req.SessionID {
			return freeze(ReasonSessionMismatch)
		}
		switch obs.SessionCommitted {
		case Unknown:
			return hold(ReasonSessionNotCommit)
		case No:
			return freeze(ReasonSessionAbsent)
		}
	}
	if out, ok := done[StepRunOutcome]; ok && out[FactOutcome] != "ok" {
		return hold(ReasonRunFailed)
	}

	have := func(s Step) bool {
		if _, ok := done[s]; ok {
			return true
		}
		for _, r := range record {
			if r == s {
				return true
			}
		}
		return false
	}
	var remaining []Step
	for _, s := range Order {
		if !have(s) {
			remaining = append(remaining, s)
		}
	}
	if len(remaining) == 0 && len(record) == 0 {
		return Verdict{Action: Complete, Reason: ReasonAllBoundaries}
	}
	return Verdict{Action: Resume, Remaining: remaining, Record: record}
}

func hold(reason string) Verdict   { return Verdict{Action: Hold, Reason: reason} }
func freeze(reason string) Verdict { return Verdict{Action: Freeze, Reason: reason} }

// checkPROwner never lets adoption create or keep a second PR owner.
func checkPROwner(req Request, obs Observation) (Verdict, bool) {
	if obs.PROwner == "" {
		return Verdict{}, false
	}
	if req.Variant == VariantReviewer {
		return freeze(ReasonReviewerPROwner), true
	}
	if obs.PROwner != req.SessionID {
		return freeze(ReasonSecondPROwner), true
	}
	return Verdict{}, false
}

// checkCheckout requires the journaled birth. A dirty checkout is held, never
// repaired; once a host has started the checkout is expected to change.
func checkCheckout(git map[string]string, done map[Step]map[string]string, c Checkout, h Host) (Verdict, bool) {
	switch c.Present {
	case Unknown:
		return hold(ReasonCheckoutUnknown), true
	case No:
		return freeze(ReasonCheckoutMissing), true
	}
	if c.Path != git[FactWorkspace] || c.BirthID != git[FactCheckoutID] {
		return freeze(ReasonCheckoutBirth), true
	}
	if c.Branch != git[FactBranch] {
		return freeze(ReasonCheckoutBranch), true
	}
	if _, started := done[StepHostStarted]; !started && h.Present != Yes {
		switch {
		case c.Head == "":
			return hold(ReasonCheckoutUnknown), true
		case c.Head != git[FactBaseCommit]:
			return freeze(ReasonCheckoutBase), true
		}
		switch c.Dirty {
		case Unknown:
			return hold(ReasonCheckoutUnknown), true
		case Yes:
			return hold(ReasonCheckoutDirty), true
		}
	}
	return Verdict{}, false
}

// checkHost verifies a journaled host start against the live host.
func checkHost(req Request, done map[Step]map[string]string, h Host) (Verdict, bool) {
	hs := done[StepHostStarted]
	if hs[FactLaunchID] != req.LaunchID {
		return freeze(ReasonLaunchID), true
	}
	if hs[FactFingerprint] != req.Fingerprint {
		return hold(ReasonFingerprint), true
	}
	if h.StartupFailed {
		return hold(ReasonStartupFailed), true
	}
	switch h.Present {
	case Unknown:
		return hold(ReasonHostUnknown), true
	case No:
		// A host that was journaled and is now gone may have run the prompt:
		// never relaunch automatically.
		return hold(ReasonHostGone), true
	}
	if h.LaunchID != hs[FactLaunchID] || h.Identity != hs[FactHostID] {
		return freeze(ReasonHostIdentity), true
	}
	if h.Fingerprint != "" && h.Fingerprint != hs[FactFingerprint] {
		return hold(ReasonFingerprint), true
	}
	return Verdict{}, false
}

// checkUnjournaledHost handles a host that exists although its start was never
// journaled. Only a host proven to be this launch is recorded; any other is held.
func checkUnjournaledHost(req Request, done map[Step]map[string]string, h Host) (v Verdict, record, stop bool) {
	if _, git := done[StepGitPrepared]; !git {
		return Verdict{}, false, false
	}
	if _, setup := done[StepSetupDone]; !setup {
		return Verdict{}, false, false
	}
	switch h.Present {
	case Unknown:
		return hold(ReasonHostUnknown), false, true
	case No:
		if h.StartupFailed {
			return hold(ReasonStartupFailed), false, true
		}
		if h.NeverStarted != Yes {
			return hold(ReasonHostAmbiguous), false, true
		}
		return Verdict{}, false, false
	}
	if h.StartupFailed {
		return hold(ReasonStartupFailed), false, true
	}
	if h.LaunchID != req.LaunchID || h.Identity == "" {
		return hold(ReasonUnjournaledHost), false, true
	}
	if h.Fingerprint != req.Fingerprint {
		return hold(ReasonFingerprint), false, true
	}
	return Verdict{}, true, false
}

// CleanupVerdict says whether an abandoned launch's workspace may be removed.
type CleanupVerdict struct {
	Eligible bool
	Reason   string
}

// Cleanup reports whether the workspace of a launch that never got further than
// Git preparation or setup may be cleaned. It is conservative: any host
// evidence, unknown probe, dirty checkout or checkout that is not the journaled
// birth keeps the workspace. Eligible is a precondition for a caller, never a
// command, and a competing restore is checked by the store.
func Cleanup(journal []Entry, obs Observation) CleanupVerdict {
	keep := func(r string) CleanupVerdict { return CleanupVerdict{Reason: r} }
	var git map[string]string
	for _, e := range journal {
		switch e.Step {
		case StepGitPrepared:
			git = e.Facts
		case StepSetupDone:
		default:
			return keep("a later boundary is journaled")
		}
	}
	if git == nil {
		return keep(ReasonNothingStarted)
	}
	if obs.Host.Present != No || obs.Host.StartupFailed || obs.Host.NeverStarted != Yes {
		return keep(ReasonHostUnknown)
	}
	c := obs.Checkout
	if c.Present != Yes || c.Dirty != No {
		return keep(ReasonCheckoutUnknown)
	}
	if c.Path != git[FactWorkspace] || c.BirthID != git[FactCheckoutID] || c.Branch != git[FactBranch] {
		return keep(ReasonCheckoutBirth)
	}
	if c.Head == "" || c.Head != git[FactBaseCommit] {
		return keep(ReasonCheckoutBase)
	}
	if obs.PROwner != "" {
		return keep(ReasonSecondPROwner)
	}
	return CleanupVerdict{Eligible: true, Reason: "abandoned before any host started"}
}

// LegacyClass classifies a seed that predates the journal.
type LegacyClass string

// Legacy classes.
const (
	// LegacyComplete: a committed session with a present workspace and a live
	// host. Left alone.
	LegacyComplete LegacyClass = "complete"
	// LegacyPartial: workspace present but no committed session or host. Held,
	// workspace preserved.
	LegacyPartial LegacyClass = "partial"
	// LegacyFrozen: contradictory or unknown facts. Frozen for manual repair.
	LegacyFrozen LegacyClass = "frozen"
)

// LegacySeed carries the existing checks' results for a pre-journal seed.
type LegacySeed struct {
	Terminated       bool
	WorkspacePresent Tri
	SessionCommitted Tri
	HostLive         Tri
}

// ClassifyLegacy classifies a seed using only facts the existing checks
// produce. Anything not provable is frozen rather than adopted.
func ClassifyLegacy(s LegacySeed) LegacyClass {
	if s.WorkspacePresent == Unknown || s.SessionCommitted == Unknown || s.HostLive == Unknown {
		return LegacyFrozen
	}
	switch {
	case s.WorkspacePresent == Yes && s.SessionCommitted == Yes && s.HostLive == Yes:
		return LegacyComplete
	case s.WorkspacePresent == Yes && s.SessionCommitted == No && s.HostLive == No:
		return LegacyPartial
	case s.Terminated && s.HostLive == No && s.SessionCommitted == Yes:
		return LegacyComplete
	}
	return LegacyFrozen
}
