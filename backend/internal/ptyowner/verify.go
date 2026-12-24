package ptyowner

import (
	"context"
	"errors"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/bootepoch"
	"github.com/aoagents/agent-orchestrator/backend/internal/processidentity"
)

// Prober inspects a PID against its recorded identity.
// processidentity.Inspect is the production prober.
type Prober func(pid int, expected processidentity.Identity) processidentity.Evidence

// State is the proven relation between a launch record and the live system.
type State string

// Ownership states. Only Owned permits input; only Gone is death.
const (
	// Owned: host and workload are both the recorded processes.
	Owned State = "owned"
	// HostOnly: the host is exact but the workload is not proven present. This
	// is held, not death: the workload may be a child that outlived its record.
	HostOnly State = "host_only"
	// Foreign: a recorded PID now belongs to a different process.
	Foreign State = "foreign"
	// Gone: the host boot ended, which proves every process from it ended.
	Gone State = "gone"
	// Unknown: evidence is missing or inconclusive. Hold; never infer death.
	Unknown State = "unknown"
)

// Verify classifies the launch. A missing PID on the same boot, PID zero, an
// empty identity and legacy records are Unknown, never Gone.
func Verify(l Launch, probe Prober) State {
	if l.Legacy || l.Validate() != nil {
		return Unknown
	}
	host := probe(l.Host.PID, l.Host.Identity)
	work := probe(l.Workload.PID, l.Workload.Identity)
	switch {
	case host == processidentity.PreviousBoot || work == processidentity.PreviousBoot:
		return Gone
	case host == processidentity.PIDReused || work == processidentity.PIDReused:
		return Foreign
	case host == processidentity.Exact && work == processidentity.Exact:
		return Owned
	case host == processidentity.Exact:
		return HostOnly
	default:
		return Unknown
	}
}

// ErrNotOwned means the launch is not proven owned, so input is held.
var ErrNotOwned = errors.New("terminal is not proven owned by this launch")

// Admitter is the controller fence; *bootepoch.Gate satisfies it.
type Admitter interface {
	Admit(ctx context.Context, scope string, action bootepoch.Action) error
}

// RequireOwned admits action under the controller fence and proves ownership.
func RequireOwned(ctx context.Context, gate Admitter, probe Prober, l Launch, action bootepoch.Action) error {
	if err := gate.Admit(ctx, l.SessionID, action); err != nil {
		return err
	}
	if st := Verify(l, probe); st != Owned {
		return fmt.Errorf("%w: %s", ErrNotOwned, st)
	}
	return nil
}

// TransferProof is the evidence that a live terminal may move to a new
// controller fence.
type TransferProof struct {
	LaunchID string
	// From is the fence the launch is currently bound to.
	From bootepoch.Fence
}

// Transfer rebinds a live launch to a new controller fence. It requires proof
// naming this launch and its current fence, a newer fence, and a live Owned
// verification; anything else is refused and the original binding is kept, so
// the previous launch path stays available.
func Transfer(l Launch, to bootepoch.Fence, proof *TransferProof, probe Prober) (Launch, error) {
	switch {
	case proof == nil:
		return l, fmt.Errorf("%w: no proof", ErrTransferUnproven)
	case l.Legacy:
		return l, fmt.Errorf("%w: legacy record", ErrTransferUnproven)
	case proof.LaunchID != l.LaunchID || proof.From != l.Fence:
		return l, fmt.Errorf("%w: proof names another launch or fence", ErrTransferUnproven)
	case !to.Valid() || to.Epoch <= l.Fence.Epoch:
		return l, fmt.Errorf("%w: target fence is not newer", ErrTransferUnproven)
	}
	if st := Verify(l, probe); st != Owned {
		return l, fmt.Errorf("%w: ownership is %s", ErrTransferUnproven, st)
	}
	l.Fence = to
	return l, nil
}
