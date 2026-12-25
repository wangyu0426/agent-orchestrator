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

// TransferAuthority is independent evidence that the controller owning fence
// "to" may take over launchID from fence "from". It is supplied by the
// controller side, never built from the launch record being moved.
type TransferAuthority interface {
	AuthorizeTransfer(ctx context.Context, launchID string, from, to bootepoch.Fence) error
}

// CurrentFenceAuthority authorizes a transfer only to the fence the durable
// store still confirms as the live controller boot, so a caller cannot pick an
// arbitrary higher fence.
type CurrentFenceAuthority struct{ Store bootepoch.Store }

// AuthorizeTransfer implements TransferAuthority.
func (a CurrentFenceAuthority) AuthorizeTransfer(ctx context.Context, _ string, _, to bootepoch.Fence) error {
	if a.Store == nil {
		return errors.New("no fence store")
	}
	return a.Store.CheckFence(ctx, to)
}

// Transfer rebinds a live launch to a new controller fence. It requires
// authority independent of l, a newer fence, and a live Owned verification;
// anything else is refused and the original binding is kept, so the previous
// launch path stays available.
func Transfer(ctx context.Context, l Launch, to bootepoch.Fence, auth TransferAuthority, probe Prober) (Launch, error) {
	switch {
	case auth == nil:
		return l, fmt.Errorf("%w: no authority", ErrTransferUnproven)
	case l.Legacy:
		return l, fmt.Errorf("%w: legacy record", ErrTransferUnproven)
	case !to.Valid() || to.Epoch <= l.Fence.Epoch:
		return l, fmt.Errorf("%w: target fence is not newer", ErrTransferUnproven)
	}
	if st := Verify(l, probe); st != Owned {
		return l, fmt.Errorf("%w: ownership is %s", ErrTransferUnproven, st)
	}
	if err := auth.AuthorizeTransfer(ctx, l.LaunchID, l.Fence, to); err != nil {
		return l, fmt.Errorf("%w: %w", ErrTransferUnproven, err)
	}
	l.Fence = to
	return l, nil
}
