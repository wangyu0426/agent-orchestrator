// Package launchclaim defines the contract of the launch admission claim: one
// durable record per launch, committed in the same transaction as the launch
// command intent and bound to the existing session seed and task attempt. It
// records the workerquota policy version and the quota evidence the admission
// rested on. It never selects a route, never changes reserve policy and never
// allocates capacity: with no capacity policy configured the claim records
// admission as unbounded rather than occupying a fabricated slot.
//
// # Trust boundary
//
// The package guards against misuse and stale state, not against deliberate
// tampering by a caller in the same process. Owner decision on PR #318: the
// receiver key, and so the authenticity of a no-launch receipt, is a design
// seam owned by the daemon-side consumer that opens the store and builds the
// receiver adapter. It is not a defense against in-process forgery.
//
// The release path guarantees that a claim is never released while its intent
// is claimed (a send may be under way) or acknowledged (delivered); that an
// intent handed to a deliverer before stays held as ambiguous until a stored
// receipt, verified against the intent and the exact delivery attempt, covers
// every attempt made; that a later attempt voids an earlier receipt; that only
// one pending intent is cancelled in the same transaction as the release; and
// that with no receiver key bound every ambiguous claim stays held.
//
// It does not guarantee authenticity against a caller that deliberately
// supplies the receiver key, or forges a receipt, in-process. Hardening beyond
// this, such as a receiver in a separate process holding a key the daemon
// cannot read, is out of scope here.
//
// The claim ships unwired and behind a closed admission gate: no daemon path
// commits a claim until a caller opts in and the gate is opened.
//
//ao:lifecycle dormant
package launchclaim

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

// Variant is the kind of execution a claim admits.
type Variant string

// Variants.
const (
	VariantWorker   Variant = "worker"
	VariantReviewer Variant = "reviewer"
)

// State of a claim.
const (
	// StateClaimed is committed with the launch outcome still unknown. It is
	// never discarded automatically.
	StateClaimed = "claimed"
	// StateConfirmed means the launch effect was received.
	StateConfirmed = "confirmed"
	// StateReleased means the launch failed or was cancelled, with a reason.
	StateReleased = "released"
)

// CapacityUnbounded is the only capacity mode: no resident-capacity policy
// exists, so no slot is occupied.
const CapacityUnbounded = "unbounded"

// IntentOrigin and IntentKind identify the launch command in the outbox.
const (
	IntentOrigin = "admit"
	IntentKind   = "launch"
)

var (
	// ErrInvalidRequest rejects a request missing a required field.
	ErrInvalidRequest = errors.New("launchclaim: invalid request")
	// ErrAdmissionsDisabled means the admission gate is closed. No new claim
	// is committed; existing claims are untouched.
	ErrAdmissionsDisabled = errors.New("launchclaim: new admissions are disabled")
	// ErrRouteExhausted means fresh evidence shows the route's quota exhausted
	// or at its reserve floor.
	ErrRouteExhausted = errors.New("launchclaim: route quota is exhausted or reserved")
	// ErrStaleEvidence means required quota evidence is missing or stale. The
	// admission is held, never guessed.
	ErrStaleEvidence = errors.New("launchclaim: quota evidence is stale or unavailable")
	// ErrSeedMismatch means the session seed does not exist, is terminated, or
	// is not bound to the named task attempt.
	ErrSeedMismatch = errors.New("launchclaim: session seed is not bound to the task attempt")
	// ErrConflictingRequest means the request key was committed earlier for a
	// different session, attempt, variant or policy.
	ErrConflictingRequest = errors.New("launchclaim: request key already committed with different content")
	// ErrSessionClaimed means the session seed already holds another live claim.
	ErrSessionClaimed = errors.New("launchclaim: session already holds a live launch claim")
	// ErrLaunchInFlight means the launch intent is not pending: a deliverer
	// holds it claimed, so the send may be under way, or it was acknowledged
	// and delivered. The claim stays live and the seed held.
	ErrLaunchInFlight = errors.New("launchclaim: launch intent is in flight")
	// ErrLaunchAmbiguous means the intent was handed to a deliverer, so a
	// timeout or lost response may have left the launch applied. The claim
	// stays live until receiver-side evidence proves no launch occurred.
	ErrLaunchAmbiguous = errors.New("launchclaim: launch outcome is ambiguous without receiver evidence")
	// NeverSent is the no-launch evidence for an intent no deliverer ever held.
	NeverSent = "never-sent"
	// ErrReceiptUntrusted means a no-launch receipt failed authentication, or
	// no verifier is installed. Nothing is held as proven; the claim stays live.
	ErrReceiptUntrusted = errors.New("launchclaim: no-launch receipt is not authenticated")
	// ErrNotSettleable means the claim is unknown or already settled.
	ErrNotSettleable = errors.New("launchclaim: claim is not awaiting settlement")
)

// Request asks to admit one launch.
type Request struct {
	// Key is the caller's idempotency key. Retries reuse it.
	Key       string
	Variant   Variant
	SessionID string // the existing session seed
	AttemptID string // the task attempt bound to that seed
	// PolicyVersion identifies the workerquota policy the decision used.
	PolicyVersion string
	// Windows is the quota evidence the route was assessed on. Empty means the
	// route has no quota evidence.
	Windows []workerquota.Window
	// RequireFresh demands fresh evidence on every window and at least one
	// window, as scheduled intake does. Otherwise the existing ordinary-route
	// rule applies: only a configured reserve floor requires fresh evidence.
	RequireFresh bool
}

// Validate reports whether the request is well formed.
func (r Request) Validate() error {
	for _, f := range []string{r.Key, r.SessionID, r.AttemptID, r.PolicyVersion} {
		if strings.TrimSpace(f) == "" {
			return ErrInvalidRequest
		}
	}
	if r.Variant != VariantWorker && r.Variant != VariantReviewer {
		return ErrInvalidRequest
	}
	return nil
}

// ID is the deterministic claim identity derived from the request key.
func ID(key string) string {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(key)))
	h := sha256.New()
	_, _ = h.Write([]byte("launch-claim"))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(key))
	return hex.EncodeToString(h.Sum(nil))
}

// Admission is the evaluated decision recorded on the claim.
type Admission struct {
	Decision    workerquota.Decision
	EvidenceRaw string // JSON of the assessed windows, '' when none
	ObservedAt  time.Time
	ValidUntil  time.Time
}

// Evaluate applies the existing workerquota assessment at now. It returns the
// admission to record, or ErrRouteExhausted or ErrStaleEvidence. It adds no
// policy of its own.
func Evaluate(r Request, now time.Time) (Admission, error) {
	assessment := workerquota.Assess(r.Windows, now, r.RequireFresh)
	switch assessment.Decision {
	case workerquota.DecisionQuotaExhausted, workerquota.DecisionQuotaReserved:
		return Admission{}, fmt.Errorf("%w: %s", ErrRouteExhausted, assessment.Decision)
	case workerquota.DecisionEvidenceUnknown:
		return Admission{}, fmt.Errorf("%w", ErrStaleEvidence)
	}
	a := Admission{Decision: assessment.Decision}
	if len(assessment.Windows) == 0 {
		return a, nil
	}
	raw, err := json.Marshal(assessment.Windows)
	if err != nil {
		return Admission{}, err
	}
	a.EvidenceRaw = string(raw)
	for _, w := range assessment.Windows {
		if a.ObservedAt.IsZero() || w.ObservedAt.After(a.ObservedAt) {
			a.ObservedAt = w.ObservedAt
		}
		if a.ValidUntil.IsZero() || (!w.ValidUntil.IsZero() && w.ValidUntil.Before(a.ValidUntil)) {
			a.ValidUntil = w.ValidUntil
		}
	}
	return a, nil
}

// Claim is a stored launch claim.
type Claim struct {
	ID            string
	Key           string
	Variant       Variant
	SessionID     string
	AttemptID     string
	IntentID      string
	PolicyVersion string
	Decision      string
	Evidence      string
	ObservedAt    time.Time
	ValidUntil    time.Time
	Capacity      string
	State         string
	Receipt       string
	ReleaseReason string
	CreatedAt     time.Time
}

// Inventory is what the host actually has, by session seed ID.
type Inventory struct {
	Sessions map[string]bool
}

// Reconciliation reconstructs the picture from claims and inventory without
// writing anything.
type Reconciliation struct {
	// Orphans are live claims whose session is absent from inventory. They are
	// held for an explicit release, never discarded.
	Orphans []Claim
	// Unclaimed are inventory sessions with no live claim: legacy in-flight
	// launches, accounted for rather than adopted.
	Unclaimed []string
}

// Reconcile compares live claims with the inventory.
func Reconcile(live []Claim, inv Inventory) Reconciliation {
	var out Reconciliation
	claimed := make(map[string]bool, len(live))
	for _, c := range live {
		claimed[c.SessionID] = true
		if !inv.Sessions[c.SessionID] {
			out.Orphans = append(out.Orphans, c)
		}
	}
	for id := range inv.Sessions {
		if !claimed[id] {
			out.Unclaimed = append(out.Unclaimed, id)
		}
	}
	sort.Strings(out.Unclaimed)
	return out
}

// The store honors no-launch receipts only through HMACVerifier, installed once
// with a receiver key. Proof must come from the receiver, not the caller; with
// no key installed every ambiguous claim stays held.

// HMACVerifier authenticates receipts signed with a key shared with the
// receiver's adapter. The receiver signs only after durably recording that it
// did not launch, so a receipt cannot be produced by a store caller.
type HMACVerifier struct{ Key []byte }

// SignNoLaunch returns the receipt a receiver issues for an intent and attempt.
func SignNoLaunch(key []byte, intentID string, attempt int64, receiver string) string {
	m := hmac.New(sha256.New, key)
	for _, part := range []string{"no-launch", intentID, receiver} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		_, _ = m.Write(n[:])
		_, _ = m.Write([]byte(part))
	}
	attemptText := strconv.FormatInt(attempt, 10)
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(attemptText)))
	_, _ = m.Write(n[:])
	_, _ = m.Write([]byte(attemptText))
	return hex.EncodeToString(m.Sum(nil))
}

// VerifyNoLaunch implements ReceiptVerifier.
func (v HMACVerifier) VerifyNoLaunch(intentID string, attempt int64, receiver, receipt string) error {
	if len(v.Key) == 0 || receiver == "" {
		return ErrReceiptUntrusted
	}
	want := SignNoLaunch(v.Key, intentID, attempt, receiver)
	if !hmac.Equal([]byte(want), []byte(receipt)) {
		return ErrReceiptUntrusted
	}
	return nil
}
