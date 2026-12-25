// Package cmdoutbox defines the contract of the command intent outbox: a small
// durable pending row for an authorized effect, appended in the effect owner's
// transaction and settled by a durable receipt. It is not a queue service and
// it never executes anything. Delivery stays with the effect owner; this
// package only fixes identity, payload digest and the sentinel errors.
//
// The outbox ships unwired: no daemon path appends to or claims from it yet.
//
//ao:lifecycle dormant
package cmdoutbox

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
)

// Intent states.
const (
	StatePending      = "pending"
	StateClaimed      = "claimed"
	StateAcknowledged = "acknowledged"
)

var (
	// ErrInvalidIntent rejects an intent missing a required field.
	ErrInvalidIntent = errors.New("cmdoutbox: invalid intent")
	// ErrConflictingPayload means the same origin, kind, target and revision
	// was appended earlier with a different payload digest.
	ErrConflictingPayload = errors.New("cmdoutbox: conflicting payload for existing intent")
	// ErrNotClaimed means an acknowledgement or release does not hold the
	// claim it names (wrong token, wrong epoch, or not claimed).
	ErrNotClaimed = errors.New("cmdoutbox: intent is not claimed by this token")
	// ErrReceiptRequired refuses an acknowledgement without a durable receipt.
	ErrReceiptRequired = errors.New("cmdoutbox: receipt is required")
)

// Intent is one authorized command to deliver.
type Intent struct {
	Origin     string // owning domain scope, the ordering and watermark unit
	Kind       string // effect kind, for example "launch" or "assign"
	Target     string // logical target the effect applies to
	Revision   string // logical revision of that target
	PayloadRef string // restricted reference to the payload, never the payload
	Digest     string // hex SHA-256 of the payload
}

// Validate reports whether the intent can be appended.
func (i Intent) Validate() error {
	for _, f := range []string{i.Origin, i.Kind, i.Target} {
		if strings.TrimSpace(f) == "" {
			return ErrInvalidIntent
		}
	}
	if len(i.Digest) != 64 {
		return ErrInvalidIntent
	}
	if _, err := hex.DecodeString(i.Digest); err != nil {
		return ErrInvalidIntent
	}
	return nil
}

// ID is the deterministic identity of an intent. Retried appends of the same
// logical effect converge on one row.
func (i Intent) ID() string {
	return IntentID(i.Origin, i.Kind, i.Target, i.Revision)
}

// IntentID derives the stable ID from the unique key.
func IntentID(origin, kind, target, revision string) string {
	h := sha256.New()
	for _, part := range []string{origin, kind, target, revision} {
		// Length-prefixed, so no field content can shift a boundary.
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Digest returns the hex SHA-256 of payload.
func Digest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// Row is a stored intent.
type Row struct {
	Seq       int64
	ID        string
	OriginSeq int64
	Intent
	State    string
	Token    string
	Epoch    int64
	Attempts int64
	Receipt  string
}
