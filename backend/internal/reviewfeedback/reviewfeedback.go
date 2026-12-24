// Package reviewfeedback defines the contract that binds one authoritative
// review verdict to ordered effect evidence: the existing budget debit, the
// publication of the review, and the handoff to the worker. Each step is one
// command intent in the command outbox, ordered per pull request, so a crash
// between steps resumes at the next unsettled step and a redelivery converges
// on the same rows.
//
// It introduces no new verdict, no finding ledger and no retry authority: the
// budget debit stays owned by the existing round budget, and this package only
// names the effect, fixes its identity and decides, from current evidence,
// whether a handoff may be delivered. Unknown evidence holds.
//
// It ships unwired: no daemon path plans or delivers through it yet.
package reviewfeedback

import (
	"errors"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/cmdoutbox"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Effect kinds, in the order they are delivered for one verdict.
const (
	KindDebit   = "review.debit"
	KindPublish = "review.publish"
	KindHandoff = "review.handoff"
)

// Kinds lists every kind this contract appends, for claiming.
var Kinds = []string{KindDebit, KindPublish, KindHandoff}

// ErrNotAuthoritative rejects a verdict that does not consume a round.
var ErrNotAuthoritative = errors.New("reviewfeedback: verdict is not authoritative")

// Verdict is one terminal automatic review verdict.
type Verdict struct {
	PRURL     string
	RunID     string
	TargetSHA string
	Verdict   domain.ReviewVerdict
	// Payload is the restricted reference to the review body; never the body.
	PayloadRef string
	// BodyDigest is the hex SHA-256 of the review body published.
	BodyDigest string
}

// Origin is the ordering and watermark scope: one lane per pull request.
func Origin(prURL string) string { return "review:" + prURL }

// Plan returns the three ordered intents for the verdict. Only approved and
// changes_requested are authoritative; anything else returns
// ErrNotAuthoritative so a failed, cancelled or interrupted run is never
// debited or handed off. Revision is the run ID, so each authoritative verdict
// has exactly one debit and a redelivered verdict converges on the same rows.
func Plan(v Verdict) ([]cmdoutbox.Intent, error) {
	if v.Verdict != domain.VerdictApproved && v.Verdict != domain.VerdictChangesRequested {
		return nil, ErrNotAuthoritative
	}
	if strings.TrimSpace(v.PRURL) == "" || strings.TrimSpace(v.RunID) == "" || strings.TrimSpace(v.TargetSHA) == "" {
		return nil, cmdoutbox.ErrInvalidIntent
	}
	mk := func(kind string, fields ...string) cmdoutbox.Intent {
		return cmdoutbox.Intent{
			Origin: Origin(v.PRURL), Kind: kind, Target: v.PRURL, Revision: v.RunID,
			PayloadRef: v.PayloadRef,
			Digest:     cmdoutbox.Digest([]byte(strings.Join(append([]string{kind}, fields...), "\x00"))),
		}
	}
	verdict := string(v.Verdict)
	return []cmdoutbox.Intent{
		mk(KindDebit, v.RunID, v.TargetSHA, verdict),
		mk(KindPublish, v.RunID, v.TargetSHA, verdict, v.BodyDigest),
		mk(KindHandoff, v.RunID, v.TargetSHA, verdict, v.BodyDigest),
	}, nil
}

// Decision is the outcome of Gate.
type Decision string

const (
	// Deliver means the handoff may be sent now.
	Deliver Decision = "deliver"
	// Skip means the handoff is settled without sending: stale or duplicate.
	Skip Decision = "skip"
	// Hold means leave the intent pending and retry later.
	Hold Decision = "hold"
)

// Evidence is the current state consulted before a worker handoff.
type Evidence struct {
	TargetSHA string // head the verdict reviewed
	// CurrentHead is the PR head now. Empty means unknown.
	CurrentHead string
	// Delivered reports that a receipt for this run's handoff already exists.
	Delivered bool
	// InputBlocked reports that the worker's TUI is at a blocked-input prompt.
	InputBlocked bool
	// OperatorRequestPending reports an open operator interaction request.
	OperatorRequestPending bool
	// ReportPending reports an undelivered pending report for the worker.
	ReportPending bool
	// WorkerLive reports the worker can be addressed. False holds.
	WorkerLive bool
}

// Gate decides whether the worker handoff may be delivered. A duplicate or a
// handoff for a superseded head is skipped; a blocked input, an open operator
// request, a pending report or an unaddressable worker holds, preserving those
// existing checks. Unknown evidence holds rather than guessing.
func Gate(e Evidence) (Decision, string) {
	switch {
	case e.Delivered:
		return Skip, "already_delivered"
	case e.TargetSHA == "" || e.CurrentHead == "":
		return Hold, "head_unknown"
	case e.TargetSHA != e.CurrentHead:
		return Skip, "stale_head"
	case e.InputBlocked:
		return Hold, "input_blocked"
	case e.OperatorRequestPending:
		return Hold, "operator_request_pending"
	case e.ReportPending:
		return Hold, "report_pending"
	case !e.WorkerLive:
		return Hold, "worker_unavailable"
	}
	return Deliver, ""
}

// Receipt composes the durable receipt text for a settled step.
func Receipt(kind, runID, detail string) string {
	return fmt.Sprintf("%s:%s:%s", kind, runID, detail)
}
