package execevents

import (
	"regexp"
	"strings"
	"time"
)

// Kind is the closed set of lifecycle points that emit an event.
type Kind string

// Event kinds.
const (
	KindDecision Kind = "decision"
	KindCommit   Kind = "commit"
	KindClaim    Kind = "claim"
	KindSend     Kind = "send"
	KindProof    Kind = "proof"
	KindHold     Kind = "hold"
	KindAdopt    Kind = "adopt"
	KindSwitch   Kind = "switch"
	KindResume   Kind = "resume"
	// KindReceipt closes a chain started by a decision.
	KindReceipt Kind = "receipt"
)

var kinds = map[Kind]bool{
	KindDecision: true, KindCommit: true, KindClaim: true, KindSend: true,
	KindProof: true, KindHold: true, KindAdopt: true, KindSwitch: true,
	KindResume: true, KindReceipt: true,
}

// ActorClass is the authorized actor class. Never a user name.
type ActorClass string

// Actor classes.
const (
	ActorDaemon   ActorClass = "daemon"
	ActorObserver ActorClass = "observer"
	ActorExecutor ActorClass = "executor"
	ActorHuman    ActorClass = "human"
	ActorUnknown  ActorClass = "unknown"
)

var actors = map[ActorClass]bool{
	ActorDaemon: true, ActorObserver: true, ActorExecutor: true,
	ActorHuman: true, ActorUnknown: true,
}

// Event is one redacted structured event. Every field is optional on the wire
// so older readers and writers interoperate; readers must ignore unknown fields.
// There is deliberately no free-text field: only tokens that pass Redact are
// kept, so prompts, diffs, paths and provider frames cannot be carried.
type Event struct {
	Time   time.Time  `json:"time"`
	Kind   Kind       `json:"kind"`
	Scope  string     `json:"scope,omitempty"`
	Reason string     `json:"reason,omitempty"`
	Actor  ActorClass `json:"actor,omitempty"`
	// Disposition is a short outcome token such as applied, held or rejected.
	Disposition string `json:"disposition,omitempty"`
	LatencyMS   int64  `json:"latencyMs,omitempty"`
	AgeMS       int64  `json:"ageMs,omitempty"`

	// Join keys. Kept in restricted logs, never used as metric labels.
	TraceID         string `json:"traceId,omitempty"`
	ParentID        string `json:"parentId,omitempty"`
	TaskID          string `json:"taskId,omitempty"`
	AttemptID       string `json:"attemptId,omitempty"`
	SessionID       string `json:"sessionId,omitempty"`
	DispatchID      string `json:"dispatchId,omitempty"`
	ProjectID       string `json:"projectId,omitempty"`
	RootHash        string `json:"rootHash,omitempty"`
	PRRevision      string `json:"prRevision,omitempty"`
	Generation      uint64 `json:"generation,omitempty"`
	ComponentDigest string `json:"componentDigest,omitempty"`
	PlanID          string `json:"planId,omitempty"`
	// Version is the writing process version, so one chain can be followed
	// across process versions.
	Version string `json:"version,omitempty"`
}

const maxTokenLen = 128

// awsIDRe matches AWS access key ID shapes (four-letter prefix plus 16).
var awsIDRe = regexp.MustCompile(`^[A-Z0-9]{20}$`)

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]+$`)

var tokenRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@+=-]*$`)

// secretPrefixes reject values that look like credentials even though they are
// otherwise token-shaped.
var secretPrefixes = []string{
	"gh" + "p_", "gh" + "o_", "gh" + "u_", "gh" + "s_", "gh" + "r_",
	"github" + "_pat_", "s" + "k-", "xo" + "x", "ak" + "ia", "as" + "ia", "ag" + "pa", "ai" + "da", "ar" + "oa", "ai" + "pa", "an" + "pa", "an" + "va", "a3" + "t", "ai" + "za", "ya" + "29.", "glp" + "at-", "np" + "m_", "pyp" + "i-", "s" + "k_", "r" + "k_", "bear" + "er", "e" + "yj",
}

// RedactedMarker replaces any value that fails validation.
const RedactedMarker = "[redacted]"

// Redact returns v when it is a bounded identifier-shaped token, otherwise the
// marker and false. Slashes, spaces, quotes, "=" assignments of secrets and
// credential prefixes never survive, which excludes paths, environment dumps,
// prompt text and bearer tokens.
func Redact(v string) (string, bool) {
	if v == "" {
		return "", true
	}
	if len(v) > maxTokenLen || !tokenRe.MatchString(v) || strings.Contains(v, "=") {
		return RedactedMarker, false
	}
	if awsIDRe.MatchString(v) && !hexRe.MatchString(v) {
		return RedactedMarker, false
	}
	// Any long non-hex run between separators looks like an opaque credential
	// (OAuth tokens, JWT segments, API keys), whatever its prefix.
	for _, seg := range strings.FieldsFunc(v, func(r rune) bool { return strings.ContainsRune("._:@+-", r) }) {
		if len(seg) >= 24 && !hexRe.MatchString(seg) {
			return RedactedMarker, false
		}
	}
	lower := strings.ToLower(v)
	for _, p := range secretPrefixes {
		if strings.HasPrefix(lower, p) {
			return RedactedMarker, false
		}
	}
	return v, true
}

// Sanitize returns a copy with every string field redacted, an unknown kind
// replaced, and negative durations clamped. The count is how many fields were
// redacted. Sanitize is idempotent.
func Sanitize(e Event) (Event, int) {
	n := 0
	red := func(p *string) {
		v, ok := Redact(*p)
		if !ok {
			n++
		}
		*p = v
	}
	if !kinds[e.Kind] {
		e.Kind = "unknown"
		n++
	}
	if e.Actor != "" && !actors[e.Actor] {
		e.Actor = ActorUnknown
		n++
	}
	for _, p := range []*string{
		&e.Scope, &e.Reason, &e.Disposition, &e.TraceID, &e.ParentID,
		&e.TaskID, &e.AttemptID, &e.SessionID, &e.DispatchID, &e.ProjectID,
		&e.RootHash, &e.PRRevision, &e.ComponentDigest, &e.PlanID, &e.Version,
	} {
		red(p)
	}
	if e.LatencyMS < 0 {
		e.LatencyMS = 0
	}
	if e.AgeMS < 0 {
		e.AgeMS = 0
	}
	e.Time = e.Time.UTC()
	return e, n
}
