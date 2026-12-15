package museremote

import (
	"fmt"
	"strings"
)

// State is the durable outcome state of one remote submission. The core
// rule, shared with the delegated-execution design in issue #151: an
// ambiguous outcome is held for reconciliation, never retried. A model
// claim, a timeout, or a lost acknowledgement is not proof of execution
// or of failure.
type State string

const (
	// StateCreated: intent recorded, nothing dispatched yet.
	StateCreated State = "created"
	// StateSubmitted: prompt handed to the transport; outcome pending.
	StateSubmitted State = "submitted"
	// StateAwaitingApproval: the remote worker is blocked on a human
	// approval in its own UI. AO never auto-approves and never injects
	// input into a blocked session.
	StateAwaitingApproval State = "awaiting_approval"
	// StateCompleted: delivery evidence was observed and verified.
	StateCompleted State = "completed"
	// StateFailedNotSubmitted: the transport proved the prompt was never
	// submitted, so no remote work can exist. Only this failure may
	// release the single-flight slot for a fresh, explicit submission.
	StateFailedNotSubmitted State = "failed_not_submitted"
	// StateCancelledConfirmed: cancellation is confirmed by evidence,
	// not merely requested.
	StateCancelledConfirmed State = "cancelled_confirmed"
	// StateUnknownHeld: the outcome is ambiguous (disconnect, timeout,
	// stall, cancel without terminal result, or completion claimed
	// without evidence). The slot stays held until reconciliation from
	// observed GitHub facts or explicit operator resolution.
	StateUnknownHeld State = "unknown_held"
)

// Terminal reports whether the state ends the submission and releases
// the single-flight slot. Unknown-held is not terminal.
func (s State) Terminal() bool {
	switch s {
	case StateCompleted, StateFailedNotSubmitted, StateCancelledConfirmed:
		return true
	default:
		return false
	}
}

// Evidence is provider-observed delivery proof. Chat/ACP claims from the
// remote agent are never evidence; completion requires the pull request
// object read back from GitHub, pinned to its head SHA and author.
type Evidence struct {
	Repository  string
	Branch      string
	PRURL       string
	HeadSHA     string
	AuthorLogin string
}

// ValidateEvidence checks observed evidence against the envelope and the
// configured worker identity. Attribution follows the actual PR author:
// evidence authored by anyone else (operator, Worker App, reviewer)
// does not complete a remote submission.
func ValidateEvidence(cfg Config, env Envelope, ev Evidence) error {
	if !strings.EqualFold(ev.Repository, env.Repository) {
		return fmt.Errorf("evidence repository %q does not match envelope %q", ev.Repository, env.Repository)
	}
	if ev.Branch != env.Branch {
		return fmt.Errorf("evidence branch %q does not match envelope branch %q", ev.Branch, env.Branch)
	}
	if strings.TrimSpace(ev.PRURL) == "" {
		return fmt.Errorf("evidence PR URL is required")
	}
	if !commitSHAPattern.MatchString(ev.HeadSHA) {
		return fmt.Errorf("evidence head SHA must be a full 40-hex commit SHA")
	}
	if !strings.EqualFold(ev.AuthorLogin, cfg.WorkerLogin) {
		return fmt.Errorf("evidence author %q is not the configured remote worker %q", ev.AuthorLogin, cfg.WorkerLogin)
	}
	return nil
}

// Submission tracks one envelope through the outcome state machine. In
// production this record must be durable (persisted before dispatch);
// this type defines the transitions that durable record must enforce.
type Submission struct {
	Envelope Envelope
	State    State
	Evidence *Evidence
}

// NewSubmission records intent for an envelope. Callers must persist the
// submission before dispatching so a crash cannot lose the intent.
func NewSubmission(env Envelope) *Submission {
	return &Submission{Envelope: env, State: StateCreated}
}

// MarkSubmitted records that the prompt was handed to the transport.
func (s *Submission) MarkSubmitted() error {
	return s.transition(StateSubmitted, StateCreated)
}

// MarkAwaitingApproval records a remote human-approval block. The
// submission stays active and keeps its slot.
func (s *Submission) MarkAwaitingApproval() error {
	return s.transition(StateAwaitingApproval, StateSubmitted, StateAwaitingApproval)
}

// MarkCompleted completes the submission only with verified evidence.
func (s *Submission) MarkCompleted(cfg Config, ev Evidence) error {
	if err := ValidateEvidence(cfg, s.Envelope, ev); err != nil {
		return err
	}
	if err := s.transition(StateCompleted,
		StateSubmitted, StateAwaitingApproval, StateUnknownHeld); err != nil {
		return err
	}
	evidence := ev
	s.Evidence = &evidence
	return nil
}

// MarkFailedNotSubmitted records proof that nothing was submitted. It is
// only reachable before a successful hand-off classification; once a
// submission may have reached the remote worker, failure is unknown.
func (s *Submission) MarkFailedNotSubmitted() error {
	return s.transition(StateFailedNotSubmitted, StateCreated, StateSubmitted)
}

// MarkUnknownHeld holds an ambiguous outcome for reconciliation. There
// is deliberately no transition from unknown-held back to submitted:
// retrying could duplicate remote execution.
func (s *Submission) MarkUnknownHeld() error {
	return s.transition(StateUnknownHeld,
		StateSubmitted, StateAwaitingApproval, StateUnknownHeld)
}

// ResolveUnknownCancelled records operator/evidence-confirmed
// cancellation of a held submission.
func (s *Submission) ResolveUnknownCancelled() error {
	return s.transition(StateCancelledConfirmed, StateUnknownHeld, StateAwaitingApproval)
}

func (s *Submission) transition(to State, from ...State) error {
	for _, allowed := range from {
		if s.State == allowed {
			s.State = to
			return nil
		}
	}
	return fmt.Errorf("muse remote submission: invalid transition %s -> %s", s.State, to)
}
