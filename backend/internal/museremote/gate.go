package museremote

import (
	"context"
	"fmt"
	"sync"
)

// Gate enforces concurrency one for the single remote worker account:
// at most one submission may be active, awaiting approval, or held
// unknown at a time. The slot is released only by a terminal state.
//
// This in-memory gate defines the semantics; live dispatch must back it
// with the durable submission ledger so a daemon restart still sees the
// in-flight or held submission and refuses a second dispatch.
type Gate struct {
	mu     sync.Mutex
	active *Submission
}

// Acquire claims the single slot for sub. It fails while another
// submission is active or held, including unknown-held: ambiguity keeps
// the slot until reconciliation or operator resolution.
func (g *Gate) Acquire(sub *Submission) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != nil && !g.active.State.Terminal() {
		return fmt.Errorf(
			"muse remote worker busy: submission %s is %s (concurrency is one; reconcile or resolve it before dispatching another)",
			g.active.Envelope.TaskID, g.active.State)
	}
	g.active = sub
	return nil
}

// Release frees the slot if sub is the holder and has reached a terminal
// state. Releasing a non-terminal submission is refused so a held or
// active submission can never be silently dropped.
func (g *Gate) Release(sub *Submission) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != sub {
		return fmt.Errorf("muse remote worker: submission %s does not hold the slot", sub.Envelope.TaskID)
	}
	if !sub.State.Terminal() {
		return fmt.Errorf(
			"muse remote worker: submission %s is %s, not terminal; slot stays held",
			sub.Envelope.TaskID, sub.State)
	}
	g.active = nil
	return nil
}

// Active returns the current slot holder, or nil.
func (g *Gate) Active() *Submission {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

// OutcomeKind classifies one transport prompt result.
type OutcomeKind string

const (
	// OutcomeCompleted: the remote agent claims completion. The claim
	// completes the submission only with verified Evidence.
	OutcomeCompleted OutcomeKind = "completed"
	// OutcomeAwaitingApproval: blocked on human approval remotely.
	OutcomeAwaitingApproval OutcomeKind = "awaiting_approval"
	// OutcomeNotSubmitted: proof the prompt never reached the worker.
	OutcomeNotSubmitted OutcomeKind = "not_submitted"
	// OutcomeUnknown: anything ambiguous after possible submission.
	OutcomeUnknown OutcomeKind = "unknown"
)

// Outcome is one transport result. Evidence is set only when delivery
// facts were independently observed, never copied from agent prose.
type Outcome struct {
	Kind     OutcomeKind
	Evidence *Evidence
}

// Transport is the communication-only ACP seam. Implementations speak
// ACP to the local adapter process; they execute nothing locally, hold
// no repository credentials, and never auto-approve remote requests.
type Transport interface {
	Prompt(ctx context.Context, env Envelope) (Outcome, error)
}

// FakeTransport is a deterministic Transport for contract tests. It is
// not a Muse session and must never be registered as a live worker.
type FakeTransport struct {
	Outcome Outcome
	Err     error
	Calls   int
}

// Prompt returns the configured outcome.
func (f *FakeTransport) Prompt(_ context.Context, _ Envelope) (Outcome, error) {
	f.Calls++
	return f.Outcome, f.Err
}

// Submit validates, claims the single-flight slot, dispatches through
// the transport, and classifies the result into the state machine:
//
//   - completed with verified evidence -> completed, slot released
//   - completed without valid evidence -> unknown-held, slot retained
//   - awaiting approval -> awaiting-approval, slot retained
//   - not submitted (proven) -> failed-not-submitted, slot released
//   - transport error or unknown -> unknown-held, slot retained
//
// Submit never retries. Callers must persist the submission before
// calling Submit and after it returns.
func Submit(ctx context.Context, cfg Config, gate *Gate, transport Transport, sub *Submission) error {
	if err := sub.Envelope.Validate(cfg); err != nil {
		return err
	}
	if err := gate.Acquire(sub); err != nil {
		return err
	}
	if err := sub.MarkSubmitted(); err != nil {
		return err
	}
	outcome, err := transport.Prompt(ctx, sub.Envelope)
	if err != nil {
		// The prompt may have reached the remote worker. Hold for
		// reconciliation; do not retry and do not release the slot.
		_ = sub.MarkUnknownHeld()
		return fmt.Errorf("muse remote transport outcome unknown, held for reconciliation: %w", err)
	}
	switch outcome.Kind {
	case OutcomeCompleted:
		if outcome.Evidence == nil {
			_ = sub.MarkUnknownHeld()
			return fmt.Errorf("muse remote completion claimed without evidence, held for reconciliation")
		}
		if err := sub.MarkCompleted(cfg, *outcome.Evidence); err != nil {
			_ = sub.MarkUnknownHeld()
			return fmt.Errorf("muse remote completion evidence rejected, held for reconciliation: %w", err)
		}
		return gate.Release(sub)
	case OutcomeAwaitingApproval:
		return sub.MarkAwaitingApproval()
	case OutcomeNotSubmitted:
		if err := sub.MarkFailedNotSubmitted(); err != nil {
			return err
		}
		return gate.Release(sub)
	default:
		_ = sub.MarkUnknownHeld()
		return fmt.Errorf("muse remote outcome %q is ambiguous, held for reconciliation", outcome.Kind)
	}
}
