// Package chatadopt decides whether a daemon may adopt a detached Chat host
// after the previous controller is gone, and proves that adoption preserved
// continuity.
//
// It ships unwired and disabled. Nothing in the daemon calls it, and the legacy
// host protocol, descriptor decoder and Reconcile behavior are unchanged. The
// package is a pure decision layer over data the host already publishes: the
// authenticated descriptor, the reconnect handshake state and the owning
// session or review. It never starts, signals or terminates a host. Every
// outcome other than Adopt leaves the host running: an unknown protocol drains
// or holds, and unknown means hold.
package chatadopt

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
)

// Kind is the owner class of a host directory name.
type Kind string

// Host kinds.
const (
	KindSession Kind = "session"
	KindReview  Kind = "review"
	KindSide    Kind = "side"
)

const (
	reviewPrefix = "review-"
	sidePrefix   = "btw-"
)

// ClassifyHost maps a host directory name to its owner class.
func ClassifyHost(name string) Kind {
	switch {
	case strings.HasPrefix(name, sidePrefix):
		return KindSide
	case strings.HasPrefix(name, reviewPrefix):
		return KindReview
	default:
		return KindSession
	}
}

// Outcome is the adoption verdict. None of them terminates a host.
type Outcome string

// Outcomes.
const (
	// Adopt means the host may be reattached in reconnect-only mode.
	Adopt Outcome = "adopt"
	// Hold means ownership or state is unknown; leave the host and the session.
	Hold Outcome = "hold"
	// Drain means the host is known but not adoptable by this build. Leave it
	// running to finish its work under the build that launched it.
	Drain Outcome = "drain"
	// Exclude means the host is not part of controller adoption.
	Exclude Outcome = "exclude"
)

// Reasons.
const (
	ReasonDisabled           = "adoption disabled"
	ReasonSideHost           = "side host is owned by its desktop launch"
	ReasonNoOwner            = "no live owner for host"
	ReasonUnknownProtocol    = "host protocol version unknown"
	ReasonUnknownProvider    = "host provider protocol unknown"
	ReasonMissingCapability  = "host lacks a required capability"
	ReasonFingerprint        = "provider launch configuration changed"
	ReasonNoBirth            = "host birth identity not proven"
	ReasonNotExact           = "host process is not the recorded birth"
	ReasonFenceHold          = "controller fence or recovery scope holds"
	ReasonAttached           = "host already has a controller"
	ReasonOldController      = "controller generation is older than the host's"
	ReasonSessionMismatch    = "descriptor names a different session"
	ReasonUnauthenticated    = "descriptor not authenticated"
	ReasonUnsupportedControl = "host requires a newer controller"
)

// Capability levels a host may advertise. A host that predates capabilities has
// none, which is legal for legacy hosts but then qualifies only for exclusive
// detach (see Host.ExclusiveDetach).
const (
	CapBirth   = "chat_host.birth"
	CapReceipt = "chat_host.receipt"
	CapEpoch   = "chat_host.epoch"
)

// Policy is what this controller build supports.
type Policy struct {
	// Enabled gates the whole contract. The zero value adopts nothing.
	Enabled bool
	// ProtocolVersions are the descriptor versions this build can decode,
	// including the retained legacy decoder.
	ProtocolVersions map[int]bool
	// Providers are the host provider protocols this build understands.
	Providers map[string]bool
	// Required are capabilities with the minimum level a host must offer.
	Required map[string]uint32
	// AllowLegacy admits hosts that advertise no capabilities, but only when the
	// host proves exclusive detach with no outstanding writes.
	AllowLegacy bool
}

// Host is the evidence read from one descriptor and its process probe.
type Host struct {
	Name            string
	DescriptorName  string // session ID inside the descriptor
	Authenticated   bool
	Version         int
	Provider        string
	Capabilities    map[string]uint32
	Fingerprint     string
	WantFingerprint string
	// BirthID identifies the host process birth. Empty means unproven.
	BirthID string
	// ProcessExact reports the live process matches the recorded identity.
	ProcessExact bool
	// Attached reports another controller currently owns the host.
	Attached bool
	// ControllerGeneration is the highest generation the host has accepted.
	ControllerGeneration int64
	// ExclusiveDetach is true only when the host proved that no old connection
	// remains and no write is outstanding.
	ExclusiveDetach bool
}

// Request is one adoption question.
type Request struct {
	Host Host
	// HasOwner reports durable state names a live session or recoverable review.
	HasOwner bool
	// ControllerGeneration is the generation this controller will present.
	ControllerGeneration int64
}

// Decision is the verdict with a stable reason.
type Decision struct {
	Name    string
	Kind    Kind
	Outcome Outcome
	Reason  string
}

// Adopter decides adoption. It holds no state of its own.
type Adopter struct {
	policy Policy
	gate   *bootepoch.Gate
}

// New returns an Adopter. A nil gate holds everything: adoption without the
// controller fence is not allowed.
func New(policy Policy, gate *bootepoch.Gate) *Adopter {
	return &Adopter{policy: policy, gate: gate}
}

// Decide returns the verdict for one host. Checks run in a fixed order and the
// first non-adopt result wins.
func (a *Adopter) Decide(ctx context.Context, req Request) Decision {
	h := req.Host
	d := Decision{Name: h.Name, Kind: ClassifyHost(h.Name)}
	out := func(o Outcome, reason string) Decision { d.Outcome, d.Reason = o, reason; return d }

	if !a.policy.Enabled {
		return out(Hold, ReasonDisabled)
	}
	// Side hosts belong to their desktop launch; controller adoption must never
	// claim or retire them.
	if d.Kind == KindSide {
		return out(Exclude, ReasonSideHost)
	}
	if !req.HasOwner {
		return out(Hold, ReasonNoOwner)
	}
	if !h.Authenticated {
		return out(Hold, ReasonUnauthenticated)
	}
	if h.DescriptorName != h.Name {
		return out(Hold, ReasonSessionMismatch)
	}
	if !a.policy.ProtocolVersions[h.Version] {
		return out(Drain, ReasonUnknownProtocol)
	}
	if !a.policy.Providers[h.Provider] {
		return out(Drain, ReasonUnknownProvider)
	}
	if h.WantFingerprint != "" && h.Fingerprint != h.WantFingerprint {
		return out(Drain, ReasonFingerprint)
	}
	if h.BirthID == "" {
		return out(Hold, ReasonNoBirth)
	}
	if !h.ProcessExact {
		return out(Hold, ReasonNotExact)
	}
	if reason := a.capabilityGap(h); reason != "" {
		// A host that advertises nothing predates capabilities. It qualifies only
		// when it proves exclusive detach; otherwise it drains untouched.
		legacy := len(h.Capabilities) == 0
		if !(legacy && a.policy.AllowLegacy && h.ExclusiveDetach) {
			return out(Drain, reason)
		}
	}
	if h.Attached {
		return out(Hold, ReasonAttached)
	}
	if req.ControllerGeneration < h.ControllerGeneration {
		return out(Hold, ReasonOldController)
	}
	if a.gate == nil {
		return out(Hold, ReasonFenceHold)
	}
	if err := a.gate.Admit(ctx, h.Name, bootepoch.ActionSend); err != nil {
		return out(Hold, fmt.Sprintf("%s: %v", ReasonFenceHold, err))
	}
	return out(Adopt, "")
}

func (a *Adopter) capabilityGap(h Host) string {
	for name, min := range a.policy.Required {
		if h.Capabilities[name] < min {
			return fmt.Sprintf("%s: %s", ReasonMissingCapability, name)
		}
	}
	return ""
}

// Continuity is the controller-visible state a host holds across daemon loss.
type Continuity struct {
	// NativeTurnActive reports a provider turn in flight.
	NativeTurnActive bool
	// PendingResultEventID is the unacknowledged prompt result, if any.
	PendingResultEventID string
	// AckedResultEventID is the most recent result the daemon durably committed
	// and acknowledged. It is the only evidence that lets a pending result go.
	AckedResultEventID string
	// PendingInteractions are persistent request IDs awaiting a human answer.
	PendingInteractions []string
	// NextRequestID is the request high-water mark.
	NextRequestID int64
	// JournalAckedThrough is the highest journal position the daemon committed.
	JournalAckedThrough int64
	// JournalBytes and JournalLimit describe journal capacity.
	JournalBytes int64
	JournalLimit int64
}

// ErrContinuity wraps every continuity violation.
var ErrContinuity = errors.New("chat continuity violated")

// VerifyContinuity checks that state seen after reconnect preserved everything
// recorded before daemon loss. Any violation means the controller must hold the
// session; it never justifies killing the host.
func VerifyContinuity(before, after Continuity) error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%w: "+format, append([]any{ErrContinuity}, args...)...))
	}
	if before.NativeTurnActive && !after.NativeTurnActive && after.PendingResultEventID == "" {
		bad("native turn ended without a retained result")
	}
	if p := before.PendingResultEventID; p != "" && after.PendingResultEventID != p {
		switch {
		case after.PendingResultEventID != "":
			bad("pending result changed from %q to %q", p, after.PendingResultEventID)
		case after.AckedResultEventID != p:
			bad("pending result %q disappeared without ACK evidence", p)
		}
	}
	have := make(map[string]bool, len(after.PendingInteractions))
	for _, id := range after.PendingInteractions {
		have[id] = true
	}
	for _, id := range before.PendingInteractions {
		if !have[id] {
			bad("pending human interaction %q lost", id)
		}
	}
	if after.NextRequestID < before.NextRequestID {
		bad("request high-water regressed from %d to %d", before.NextRequestID, after.NextRequestID)
	}
	if after.JournalAckedThrough < before.JournalAckedThrough {
		bad("journal ACK regressed from %d to %d", before.JournalAckedThrough, after.JournalAckedThrough)
	}
	return errors.Join(errs...)
}

// Backpressure classifies journal capacity. Exhausted means the host cannot
// journal more provider output; the controller must reattach and ACK before it
// sends more work, and must not terminate the host.
func Backpressure(c Continuity) (exhausted bool) {
	return c.JournalLimit > 0 && c.JournalBytes >= c.JournalLimit
}
