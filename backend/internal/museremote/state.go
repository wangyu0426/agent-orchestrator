package museremote

import (
	"fmt"
	"strings"
)

// TurnState is the ACP transport dimension only. It is not the delegated
// lifecycle: the authoritative lifecycle, journal, and admission belong
// to issue #151/#153. In particular, a turn ending is neither delivery
// nor occupancy release. Observed Muse behavior makes this concrete:
// an ACP end_turn may precede asynchronous background messages or human
// decision widgets, so work and approval state can still change after
// the turn result arrives.
type TurnState string

const (
	TurnNotStarted       TurnState = "not_started"
	TurnSubmitted        TurnState = "submitted"
	TurnAwaitingApproval TurnState = "awaiting_approval"
	// TurnEnded means the ACP prompt returned end_turn. It proves
	// nothing about delivery, liveness, or completion.
	TurnEnded TurnState = "turn_ended"
	// TurnNotSubmitted means the transport proved the prompt never
	// reached the remote worker. Occupancy is still retained: release
	// is governed by the delegated contract below, and any re-dispatch
	// reuses the same dispatch identity under #154 semantics.
	TurnNotSubmitted TurnState = "not_submitted"
	// TurnUnknown means the transport outcome is ambiguous after
	// possible submission. It is held for reconciliation, never retried.
	TurnUnknown TurnState = "unknown"
)

// Milestone is the delegated-delivery dimension, classified only from
// independently observed SCM facts (existing observer, #155) or audited
// owner resolution. Transport outcomes can never set a milestone.
type Milestone string

const (
	MilestoneNone Milestone = "none"
	// MilestoneACKObserved: a matching draft PR exists. Draft ACK is
	// correlation only: not liveness, not reviewable, not release.
	MilestoneACKObserved Milestone = "ack_observed"
	// MilestoneReviewable: a matching ready PR at an exact head may
	// enter existing exact-head review. Not release.
	MilestoneReviewable Milestone = "reviewable"
	// MilestoneApprovedAwaitingHuman: current-head approval observed.
	// Approval never merges and never releases occupancy.
	MilestoneApprovedAwaitingHuman Milestone = "approved_awaiting_human"
	// MilestoneBlockedClosedUnmerged: matching PR closed without merge.
	// Completion is never inferred from closure; occupancy is retained
	// pending owner resolution.
	MilestoneBlockedClosedUnmerged Milestone = "blocked_closed_unmerged"
	// MilestoneUnknownHeld: ambiguous or mismatched observation.
	// Occupancy is retained pending reconciliation/owner decision.
	MilestoneUnknownHeld Milestone = "unknown_held"
	// MilestoneCompletedVerifiedMerge: the expected PR was observed
	// merged into the expected base. This releases occupancy.
	MilestoneCompletedVerifiedMerge Milestone = "completed_verified_merge"
	// MilestoneOwnerResolved: explicit audited owner resolution. This
	// releases occupancy.
	MilestoneOwnerResolved Milestone = "owner_resolved"
)

// ReleasesOccupancy reports whether the milestone ends external pool
// occupancy under the #151/#153/#155 contract: verified expected merge
// or explicit audited owner resolution only. Turn end, draft ACK, ready,
// approval, timeout, and closed-unmerged never release.
func (m Milestone) ReleasesOccupancy() bool {
	return m == MilestoneCompletedVerifiedMerge || m == MilestoneOwnerResolved
}

// PRState is the provider-observed pull request state.
type PRState string

const (
	PROpen   PRState = "open"
	PRClosed PRState = "closed"
	PRMerged PRState = "merged"
)

// ObservedPR is one pull request as independently observed by the
// existing SCM observer. This package does not poll GitHub and does not
// implement a second SCM observer; it only classifies observations the
// observer supplies. PR body labels and dispatch metadata are
// correlation only and are deliberately not fields here.
type ObservedPR struct {
	Repository string
	Number     int
	URL        string
	// AuthorLogin is the actual PR author identity.
	AuthorLogin string
	// HeadRepository is the repository the head branch lives in. It must
	// equal Repository: fork heads do not bind to a dispatch.
	HeadRepository string
	HeadRef        string
	// HeadSHA is the current exact head.
	HeadSHA string
	BaseRef string
	// BaseSHA is the current exact base head, when observed.
	BaseSHA string
	Draft   bool
	State   PRState
	// MergedIntoExpectedBase is true only when the observer verified the
	// merge landed in the expected base branch. A merged flag alone, or
	// closure, is not completion.
	MergedIntoExpectedBase bool
	// LinkedIssueNumber is the issue the PR is observed to link, or 0.
	LinkedIssueNumber int
	// ReviewApproved reports a current-head approval from the existing
	// review contract. The observer/review layer owns its validity; a
	// head change invalidates it (see Pool.Observe).
	ReviewApproved bool
}

// ClassifyObservation validates one observed PR against the envelope and
// worker identity and returns its delegated milestone. Any mismatch is
// an error and must be treated as held/ambiguous, never as completion.
func ClassifyObservation(cfg Config, env Envelope, obs ObservedPR) (Milestone, error) {
	if err := validateObservation(cfg, env, obs); err != nil {
		return MilestoneUnknownHeld, err
	}
	switch obs.State {
	case PROpen:
		if obs.Draft {
			return MilestoneACKObserved, nil
		}
		if obs.ReviewApproved {
			return MilestoneApprovedAwaitingHuman, nil
		}
		return MilestoneReviewable, nil
	case PRClosed:
		return MilestoneBlockedClosedUnmerged, nil
	case PRMerged:
		if !obs.MergedIntoExpectedBase {
			return MilestoneUnknownHeld,
				fmt.Errorf("PR #%d merged but not verified into expected base %q", obs.Number, env.BaseRef)
		}
		return MilestoneCompletedVerifiedMerge, nil
	default:
		return MilestoneUnknownHeld, fmt.Errorf("unknown observed PR state %q", obs.State)
	}
}

func validateObservation(cfg Config, env Envelope, obs ObservedPR) error {
	if !strings.EqualFold(obs.Repository, env.Repository) {
		return fmt.Errorf("observed repository %q does not match envelope %q", obs.Repository, env.Repository)
	}
	if obs.Number <= 0 {
		return fmt.Errorf("observed PR number must be positive")
	}
	if strings.TrimSpace(obs.URL) == "" {
		return fmt.Errorf("observed PR URL is required")
	}
	if !strings.EqualFold(obs.AuthorLogin, cfg.WorkerLogin) {
		return fmt.Errorf("observed PR author %q is not the configured remote worker %q", obs.AuthorLogin, cfg.WorkerLogin)
	}
	if !strings.EqualFold(obs.HeadRepository, env.Repository) {
		return fmt.Errorf("observed PR head repository %q is not the dispatch repository %q", obs.HeadRepository, env.Repository)
	}
	if obs.HeadRef != env.Branch {
		return fmt.Errorf("observed PR head branch %q does not match expected branch %q", obs.HeadRef, env.Branch)
	}
	if obs.BaseRef != env.BaseRef {
		return fmt.Errorf("observed PR base %q does not match expected base %q", obs.BaseRef, env.BaseRef)
	}
	if !commitSHAPattern.MatchString(obs.HeadSHA) {
		return fmt.Errorf("observed PR head SHA must be a full 40-hex commit SHA")
	}
	if obs.BaseSHA != "" && !commitSHAPattern.MatchString(obs.BaseSHA) {
		return fmt.Errorf("observed PR base SHA must be a full 40-hex commit SHA")
	}
	if env.IssueNumber > 0 && obs.LinkedIssueNumber != env.IssueNumber {
		return fmt.Errorf("observed PR linked issue #%d does not match dispatch issue #%d",
			obs.LinkedIssueNumber, env.IssueNumber)
	}
	return nil
}

// OwnerResolution is an explicit audited owner decision ending occupancy
// without verified merge. Actor and reason are both required.
type OwnerResolution struct {
	Actor  string
	Reason string
}

func (r OwnerResolution) validate() error {
	if strings.TrimSpace(r.Actor) == "" {
		return fmt.Errorf("owner resolution actor is required")
	}
	if strings.TrimSpace(r.Reason) == "" {
		return fmt.Errorf("owner resolution reason is required")
	}
	return nil
}
