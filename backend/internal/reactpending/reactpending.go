// Package reactpending defines the contract of the durable pending reaction: a
// small row, committed in the same transaction as a canonical PR/check/comment
// observation, that records "lifecycle still owes this PR a reaction at this
// revision". It never executes a reaction. Lifecycle consumes the row by
// revision under the PR's existing claim.
//
// The pending reaction ships disabled and unwired: no observer or lifecycle
// path appends to or consumes it yet, and pending scans stay off until
// historical facts are reconciled against durable signatures.
//
//ao:lifecycle dormant
package reactpending

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Row states.
const (
	StatePending  = "pending"
	StateHeld     = "held"
	StateConsumed = "consumed"
)

// Hold reasons recorded on held rows.
const (
	// HoldUncertainHistorical marks a pre-existing fact whose reaction cannot
	// be proven delivered or undelivered. It is never applied automatically.
	HoldUncertainHistorical = "uncertain-historical"
)

// HistoricalSignature is the signature of a row seeded by reconciliation.
const HistoricalSignature = "historical"

var (
	// ErrInvalidIntent rejects an intent missing a required field.
	ErrInvalidIntent = errors.New("reactpending: invalid intent")
	// ErrScanDisabled means pending scans are off because historical facts have
	// not been reconciled yet.
	ErrScanDisabled = errors.New("reactpending: pending scans are not enabled")
	// ErrUnknownPR means the observation's PR has no claimed row to bind to.
	ErrUnknownPR = errors.New("reactpending: pr is not claimed")
)

// AppendOutcome reports what an append did. Every outcome other than an error
// leaves the observation's facts committed.
type AppendOutcome string

const (
	// Appended recorded a new pending revision.
	Appended AppendOutcome = "appended"
	// Held recorded a revision that must not be applied automatically.
	Held AppendOutcome = "held"
	// Duplicate means the same signature was already recorded; nothing changed.
	Duplicate AppendOutcome = "duplicate"
	// Stale means the observation is older than the recorded one or describes
	// checks that do not belong to its own head, so it owes no reaction.
	Stale AppendOutcome = "stale"
)

// ConsumeOutcome reports what a consume did.
type ConsumeOutcome string

const (
	// Consumed settled the named revision for the current owner.
	Consumed ConsumeOutcome = "consumed"
	// Superseded means a newer revision exists; the caller must reload and
	// apply the current one, not the revision it holds.
	Superseded ConsumeOutcome = "superseded"
	// OwnerChanged means the PR was transferred after the row was written. The
	// row was re-bound to the current owner and stays pending; reload it.
	OwnerChanged ConsumeOutcome = "owner_changed"
	// NotPending means the row is absent, held or already consumed.
	NotPending ConsumeOutcome = "not_pending"
)

// Intent is the reaction owed by one observation.
type Intent struct {
	PRURL string
	// HeadSHA is the head commit the observation was taken at.
	HeadSHA string
	// Signature digests the reaction-relevant facts (see Signature).
	Signature string
	// ObservedAt orders observations; an older one never replaces a newer one.
	ObservedAt time.Time
	// CheckHeads are the commit hashes of the observed checks. When present and
	// none equals HeadSHA, the checks are a replay from an earlier head.
	CheckHeads []string
	// Partial is true when the observation is an incomplete view (a dropped
	// final page, a capped thread window). A partial view adds blockers and
	// never clears one.
	Partial bool
	// Blockers are facts that prevent an automatic conclusion. Blockers whose
	// meaning is unknown are kept as is, never dropped or interpreted.
	Blockers []string
	// Hold, when set, records the revision as held instead of pending.
	Hold string
}

// Validate reports whether the intent can be appended.
func (i Intent) Validate() error {
	if strings.TrimSpace(i.PRURL) == "" || strings.TrimSpace(i.Signature) == "" || i.ObservedAt.IsZero() {
		return ErrInvalidIntent
	}
	return nil
}

// Row is a stored pending reaction.
type Row struct {
	PRURL      string
	SessionID  string
	Revision   int64
	State      string
	Signature  string
	HeadSHA    string
	ObservedAt time.Time
	Partial    bool
	Blockers   []string
	HoldReason string
}

// Signature digests ordered parts with length prefixes so no part can shift a
// boundary.
func Signature(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CheckHeadsStale reports whether the observed checks belong to a head other
// than the observation's own.
func CheckHeadsStale(headSHA string, checkHeads []string) bool {
	if headSHA == "" || len(checkHeads) == 0 {
		return false
	}
	for _, c := range checkHeads {
		if c == headSHA {
			return false
		}
	}
	return true
}

// MergeBlockers returns the union of two blocker lists, in first-seen order.
func MergeBlockers(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range [][]string{a, b} {
		for _, x := range list {
			if x == "" || seen[x] {
				continue
			}
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
