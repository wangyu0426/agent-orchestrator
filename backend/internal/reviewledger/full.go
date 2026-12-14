package reviewledger

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	c "github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

// FullRecord is trusted replay data, never decoded from reviewer submissions.
// The evidence resolver attests the exact assessment after checking spans,
// receipts, witness identity, combined impact and owner-authorized exceptions.
type FullRecord struct {
	Scope              string
	VerifiedAssessment string
	Witnesses          []Witness
	At                 time.Time
	Reviewer, Author   string
}

// Witness records the trusted qualification of one assessment finding.
type Witness struct {
	Key               string
	Material          bool
	CombinedRisk      bool
	Disputed          bool
	ActiveUncontained bool
	ExpiresAt         time.Time
}

// Usage snapshots cumulative reservations and remaining rounds before this verdict.
type Usage struct {
	LatePackets, LateIDs, InitialPackets, InitialIDs int
	RoundsLeft                                       int
}

// FullDecision separates provider display, worker instructions and owner attention.
type FullDecision struct {
	Verdict    domain.ReviewVerdict
	Attention  c.Attention
	Reason     string
	Feedback   string
	Summary    string
	IDs        []string
	LateIDs    []string
	InitialIDs []string
}

// FullPlanDigest binds the server-issued full coverage plan before launch.
func FullPlanDigest(in CommitInput) string {
	authority := in.Authority
	authority.PlanDigest = ""
	return c.TextDigest(marshalString(struct {
		Scope              string
		Evidence           *domain.ReviewEvidencePlan
		Authority          c.RunAuthority
		Revision, Coverage int64
	}{"full", in.Run.EvidencePlan, authority, in.ExpectedRevision, in.CoverageRevision}))
}

func checkRecord(l Ledger, in CommitInput, u Usage) error {
	r, a := in.Full, in.Assessment
	if l.HoldActive || r == nil || a == nil || r.Scope != "full" || r.At.IsZero() || in.Run.TriggerSource != domain.ReviewTriggerAuto ||
		in.Run.EvidencePlan == nil || in.Run.EvidencePlan.Provider != "github" || in.Run.StrictPlanDigest != FullPlanDigest(in) || in.Authority.PlanDigest != in.Run.StrictPlanDigest ||
		!reflect.DeepEqual(in.Authority.Acceptance, in.Authority.Policy.Acceptance) || len(in.Authority.RequiredCoverage) == 0 ||
		r.VerifiedAssessment != c.TextDigest(marshalString(a)) || len(r.Witnesses) != len(a.Findings) ||
		min(u.InitialPackets, u.InitialIDs, u.LatePackets, u.LateIDs) < 0 || u.RoundsLeft < 1 || in.CoverageRevision <= l.CoverageRevision {
		return fmt.Errorf("%w: incomplete or mismatched full review record", ErrInvalid)
	}
	if limit := in.Authority.Policy.PerPRAllowances.PacketSize; limit != nil && len(marshalString(a)) > *limit {
		return fmt.Errorf("%w: assessment exceeds packet limit", ErrInvalid)
	}
	for _, p := range a.Prior {
		old := l.Findings[p.ID]
		if old.State == StateDeferred && p.Transition != c.PriorDeferred && p.Transition != c.PriorResolved && p.Transition != c.PriorHeld {
			return fmt.Errorf("%w: deferred risk needs a current disposition", ErrInvalid)
		}
		if p.Transition == c.PriorDeferred && (old.State != StateDeferred || old.DeferralPolicyID != p.DeferralPolicyID || old.LatestPolicyDigest != a.Policy.Digest) {
			return fmt.Errorf("%w: prior deferral requires an existing owner exception", ErrInvalid)
		}
		if p.Transition == c.PriorReopened && (old.ResolutionEvidenceJSON == "" || old.ResolutionEvidenceJSON == "[]" || old.LatestHeadSHA == a.TargetSHA) {
			return fmt.Errorf("%w: recurrence lacks a prior resolution", ErrInvalid)
		}
	}
	return nil
}

func mandatory(o c.Obligation) bool {
	return o == c.ObligationAcceptance || o == c.ObligationProjectRule || o == c.ObligationProtected
}

func decide(l Ledger, in CommitInput, a *c.Assessment, p Prepared, u Usage) FullDecision {
	hold := func(reason string) FullDecision { return FullDecision{Attention: c.AttentionGrouped, Reason: reason} }
	for i, f := range a.Findings {
		if in.Full.Witnesses[i].Material && f.OwnerAttention == c.AttentionUrgent && f.Urgency == c.UrgencyActiveExposure && in.Full.Witnesses[i].ActiveUncontained && f.Disposition != c.ApprovalAdvisory {
			return FullDecision{Attention: c.AttentionUrgent, Reason: "verified active exposure"}
		}
	}
	if p.HoldActive || hasHold(a) {
		return hold("incomplete or uncertain assessment")
	}
	for _, unit := range a.Coverage {
		if unit.Status != c.CoverageChecked {
			return hold("coverage gap")
		}
	}
	d := FullDecision{Verdict: domain.VerdictApproved, Attention: c.AttentionNone}
	seen := map[string]bool{}
	admitted := map[string]bool{}
	var body strings.Builder
	for i, f := range a.Findings {
		w := in.Full.Witnesses[i]
		if strings.TrimSpace(w.Key) == "" || seen[w.Key] || w.CombinedRisk || w.Disputed || f.Obligation == c.ObligationDisputed || f.Reachability == c.ReachUnknown || f.Deferrability == c.DeferralUnresolved || f.OwnerAttention != c.AttentionNone || f.Urgency == c.UrgencyActiveExposure || f.Claim.UncertaintyReason != "" {
			return hold("unresolved witness, scope or remedy")
		}
		seen[w.Key] = true
		if f.Disposition == c.ApprovalAdvisory {
			if f.PriorID != "" {
				return hold("prior finding cannot be downgraded")
			}
			if w.Material || mandatory(f.Obligation) || (f.Deferrability == c.DeferralAllowed && !w.ExpiresAt.After(in.Full.At)) || (f.Obligation != c.ObligationOptionalGoal && f.Deferrability != c.DeferralAllowed && f.Reachability != c.ReachExcluded) {
				return hold("unverified residual risk")
			}
			continue
		}
		if f.Disposition != c.ApprovalBlocking || !w.Material || f.RepairAuthorization == c.RepairNone || f.Deferrability != c.DeferralForbidden || (f.Reachability != c.ReachSupported && f.Reachability != c.ReachMalformedInput) {
			return hold("no bounded repair authority")
		}
		if f.PriorID != "" {
			if l.Findings[f.ID].State == StateDeferred || f.RepairAuthorization != c.RepairBounded {
				return hold("retained obligation requires ordinary repair authority")
			}
			var old c.Finding
			if json.Unmarshal([]byte(l.Findings[f.ID].FindingJSON), &old) != nil || old.Obligation != f.Obligation || old.PolicyEntryID != f.PolicyEntryID || old.AcceptanceClauseID != f.AcceptanceClauseID {
				return hold("prior obligation changed")
			}
		} else if f.RuleID == c.RuleRegression {
			if f.RepairAuthorization != c.RepairBounded || l.LegacyHistoryUnknown || l.CoverageRevision < 1 || f.Comparison == nil || f.Comparison.BaselineSHA != l.TargetSHA || f.Comparison.BaselineSHA == a.TargetSHA {
				return hold("unverified regression baseline")
			}
		} else if f.Origin == c.OriginFirstPass {
			d.InitialIDs = append(d.InitialIDs, f.ID)
		} else {
			if !mandatory(f.Obligation) || f.RepairAuthorization != c.RepairLateBounded || f.EvidenceStrength != c.EvidenceCurrentStatic {
				return hold("late work outside policy")
			}
			d.LateIDs = append(d.LateIDs, f.ID)
		}
		admitted[f.ID] = true
		d.IDs = append(d.IDs, f.ID)
		fmt.Fprintf(&body, "[%s] %s — %s\nExpected %s. Observed %s. Repair %s. Verify %s.\n", f.ID, f.RuleID, marshalString(f.Claim.Title), marshalString(f.Claim.Expected), marshalString(f.Claim.Actual), marshalString(f.Claim.ProposedRepair), marshalString(f.Claim.Verification))
		for _, e := range a.Evidence {
			if contains(f.EvidenceIDs, e.ID) && e.Kind == c.EvidenceSourceSpan && e.HeadSHA == a.TargetSHA {
				fmt.Fprintf(&body, "%s:%d-%d (%s)\n", e.Path, e.StartLine, e.EndLine, e.Role)
			}
		}
	}
	for _, f := range p.Findings {
		switch f.State {
		case StateDeferred:
			expiry, err := time.Parse(time.RFC3339Nano, f.DeferralExpiresAt)
			var old c.Finding
			if err != nil || !expiry.After(in.Full.At) || json.Unmarshal([]byte(f.FindingJSON), &old) != nil || mandatory(old.Obligation) || old.Deferrability != c.DeferralAllowed || !in.Authority.Policy.MatchesDeferralTerms(f.DeferralPolicyID, f.RuleID, f.DeferralPredicate, f.DeferralContainment, f.DeferralExpiry, f.DeferralAccountableRole) {
				return hold("expired or unauthorized exception")
			}
		case StateOpen, StateConfirmed:
			if !admitted[f.ID] {
				return hold("outstanding obligation lacks a current repair")
			}
		case StateAdvisory, StateResolved, StateRejected:
			if admitted[f.ID] {
				return hold("inconsistent prior transition")
			}
		default:
			return hold("outstanding uncertainty")
		}
	}
	d.Summary = "Full review complete. No outstanding blockers."
	if len(d.IDs) > 0 {
		d.Summary = domain.SanitizeControlChars(body.String())
	}
	for _, f := range a.Findings {
		if f.Disposition == c.ApprovalAdvisory {
			d.Summary += "\nAdvisory " + f.ID + " — " + domain.SanitizeControlChars(f.Claim.Title)
		}
	}
	if len(d.Summary) > 65000 {
		return hold("review summary overflow")
	}
	if len(d.IDs) == 0 {
		return d
	}
	limits := in.Authority.Policy.PerPRAllowances
	over := func(limit *int, used, n int) bool { return limit != nil && n > *limit-used }
	if over(limits.PacketObligations, 0, len(d.IDs)) || body.Len() > 65000 {
		return hold("repair packet overflow")
	}
	if len(d.InitialIDs) > 0 && (over(limits.InitialPackets, u.InitialPackets, 1) || over(limits.InitialFindings, u.InitialIDs, len(d.InitialIDs))) {
		return hold("initial allowance exhausted")
	}
	if len(d.LateIDs) > 0 && (limits.LateRepairPackets == nil || limits.LateRepairFindingIDs == nil || over(limits.LateRepairPackets, u.LatePackets, 1) || over(limits.LateRepairFindingIDs, u.LateIDs, len(d.LateIDs))) {
		return hold("late allowance exhausted")
	}
	d.Verdict = domain.VerdictChangesRequested
	if u.RoundsLeft == 1 {
		d.Attention = c.AttentionGrouped
		d.Reason = "automatic review round limit reached"
	} else if in.AutoInjectReview {
		d.Feedback = domain.SanitizeControlChars(body.String())
	}
	return d
}

// FullFingerprint binds both projections and the verified provider identities.
func FullFingerprint(run domain.ReviewRun, feedback string) string {
	return DigestPayload([]byte(marshalString([]string{run.ID, run.PRURL, run.TargetSHA, run.StrictPlanDigest, string(run.Verdict), run.GithubReviewEvent, run.GithubReviewExpectedActor, run.GithubReviewPRAuthor, run.Body, feedback})))
}
