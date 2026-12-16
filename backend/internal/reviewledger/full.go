package reviewledger

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	c "github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

const (
	maxVerifiedWitnessEvidence = 10000
	maxEvidenceIDsPerWitness   = 2000
)

// FullRecord is trusted replay data, never decoded from reviewer submissions.
// The evidence resolver attests the exact assessment after checking spans,
// receipts, witness identity, combined impact and owner-authorized exceptions.
type FullRecord struct {
	Scope                string
	VerifiedAssessment   string
	QualificationVersion int
	QualificationDigest  string
	EvidencePlanID       string
	PolicyDigest         string
	QualificationProfile c.QualificationProfile `json:"QualificationProfile,omitempty"`
	VerifiedEvidence     []EvidenceQualification
	DeclaredCoverage     []string `json:"DeclaredCoverage,omitempty"`
	VerifiedCoverage     []string
	HoldReasons          []string
	Witnesses            []Witness
	At                   time.Time
	Reviewer, Author     string
}

// EvidenceQualification records a deterministic, server-side check of one
// assessment reference. A verified span proves its bytes and coordinates only;
// it does not prove the reviewer's semantic claim.
type EvidenceQualification struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

// Witness records the trusted qualification of one assessment finding.
type Witness struct {
	Key               string
	Material          bool
	CombinedRisk      bool
	Disputed          bool
	ActiveUncontained bool
	ExpiresAt         time.Time
	VerifiedEvidence  []string `json:"verifiedEvidence,omitempty"`
}

// SealFullRecord binds the qualified output so persisted decision bases can be
// replayed without changing its identity. It is an integrity digest, not a
// substitute for the evidence resolver that creates the record.
func SealFullRecord(record FullRecord) FullRecord {
	record.QualificationDigest = ""
	encoded, _ := json.Marshal(record)
	record.QualificationDigest = DigestPayload(encoded)
	return record
}

// ValidFullRecordDigest checks the deterministic qualification envelope.
func ValidFullRecordDigest(record FullRecord) bool {
	want := record.QualificationDigest
	return want != "" && SealFullRecord(record).QualificationDigest == want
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

// FullPlanDigest binds the server-issued full coverage plan before launch. The
// plan's eventual coverage outcome is excluded because it is an atomic result
// recorded after this immutable launch authority has been used.
func FullPlanDigest(in CommitInput) string {
	authority := in.Authority
	authority.PlanDigest = ""
	if in.Run.ReviewPlan != nil {
		plan := *in.Run.ReviewPlan
		plan.CoverageOutcome = ""
		return c.TextDigest(marshalString(struct {
			Scope              string
			Evidence           *domain.ReviewEvidencePlan
			ReviewPlan         domain.ReviewPlan
			Authority          c.RunAuthority
			Revision, Coverage int64
		}{"full", in.Run.EvidencePlan, plan, authority, in.ExpectedRevision, in.CoverageRevision}))
	}
	return c.TextDigest(marshalString(struct {
		Scope              string
		Evidence           *domain.ReviewEvidencePlan
		Authority          c.RunAuthority
		Revision, Coverage int64
	}{"full", in.Run.EvidencePlan, authority, in.ExpectedRevision, in.CoverageRevision}))
}

func checkRecord(l Ledger, in CommitInput, u Usage) error {
	r, a := in.Full, in.Assessment
	profile := c.EffectiveQualificationProfile(in.Authority.QualificationProfile)
	recordProfile := c.EffectiveQualificationProfile(func() c.QualificationProfile {
		if r == nil {
			return ""
		}
		return r.QualificationProfile
	}())
	if !c.ValidQualificationProfile(profile) || profile != recordProfile ||
		(l.QualificationProfile != "" && c.EffectiveQualificationProfile(l.QualificationProfile) != profile) {
		return fmt.Errorf("%w: strict review qualification profile changed or does not match its sealed record", ErrInvalid)
	}
	if (in.Run.ReviewPlan == nil && profile == c.QualificationProfileStructuralOnly) ||
		(in.Run.ReviewPlan != nil && c.EffectiveQualificationProfile(in.Run.ReviewPlan.QualificationProfile) != profile) {
		return fmt.Errorf("%w: strict review plan does not pin the qualification profile", ErrInvalid)
	}
	if _, err := in.Authority.ReviewerContext(); err != nil {
		return fmt.Errorf("%w: strict review authority profile is invalid: %w", ErrInvalid, err)
	}
	if l.HoldActive || r == nil || a == nil || r.Scope != "full" || r.At.IsZero() || in.Run.TriggerSource != domain.ReviewTriggerAuto ||
		in.Run.EvidencePlan == nil || in.Run.EvidencePlan.Provider != "github" || in.Run.StrictPlanDigest != FullPlanDigest(in) || in.Authority.PlanDigest != in.Run.StrictPlanDigest ||
		!reflect.DeepEqual(in.Authority.Acceptance, in.Authority.Policy.Acceptance) || len(in.Authority.RequiredCoverage) == 0 ||
		r.VerifiedAssessment != c.TextDigest(marshalString(a)) || r.QualificationVersion != 1 || !ValidFullRecordDigest(*r) ||
		r.EvidencePlanID != in.Run.EvidencePlan.EvidenceID || r.PolicyDigest != a.Policy.Digest || len(r.Witnesses) != len(a.Findings) ||
		min(u.InitialPackets, u.InitialIDs, u.LatePackets, u.LateIDs) < 0 || u.RoundsLeft < 1 || in.CoverageRevision <= l.CoverageRevision {
		return fmt.Errorf("%w: incomplete or mismatched full review record", ErrInvalid)
	}
	if err := validateIncrementalPlanScope(l, in); err != nil {
		return err
	}
	if len(r.VerifiedEvidence) > 2000 || len(r.DeclaredCoverage) > 1000 || len(r.VerifiedCoverage) > 1000 || len(r.HoldReasons) > 32 {
		return fmt.Errorf("%w: full review qualification exceeds its bounded shape", ErrInvalid)
	}
	refs := make(map[string]c.EvidenceReference, len(a.Evidence))
	for _, ref := range a.Evidence {
		refs[ref.ID] = ref
	}
	verifiedEvidence := make(map[string]bool, len(r.VerifiedEvidence))
	for _, item := range r.VerifiedEvidence {
		ref, ok := refs[item.ID]
		if !ok || verifiedEvidence[item.ID] || item.Digest != c.TextDigest(marshalString(ref)) {
			return fmt.Errorf("%w: full review qualification contains an unknown or mismatched evidence reference", ErrInvalid)
		}
		verifiedEvidence[item.ID] = true
	}
	witnessEvidenceCount := 0
	for i, witness := range r.Witnesses {
		if len(witness.VerifiedEvidence) > maxEvidenceIDsPerWitness {
			return fmt.Errorf("%w: full review witness evidence exceeds its bounded shape", ErrInvalid)
		}
		witnessEvidenceCount += len(witness.VerifiedEvidence)
		if witnessEvidenceCount > maxVerifiedWitnessEvidence {
			return fmt.Errorf("%w: full review witness evidence exceeds its bounded shape", ErrInvalid)
		}
		seen := map[string]bool{}
		for _, id := range witness.VerifiedEvidence {
			if !verifiedEvidence[id] || !contains(a.Findings[i].EvidenceIDs, id) || seen[id] {
				return fmt.Errorf("%w: full review witness contains an unqualified evidence reference", ErrInvalid)
			}
			seen[id] = true
		}
	}
	declaredCoverageIDs := r.DeclaredCoverage
	if len(declaredCoverageIDs) == 0 && profile == c.QualificationProfileReceiptQualified {
		// Prior-version records treated the verified list as the only accepted
		// coverage projection.
		declaredCoverageIDs = r.VerifiedCoverage
	}
	declaredCoverage := make(map[string]bool, len(declaredCoverageIDs))
	for _, id := range declaredCoverageIDs {
		if id == "" || declaredCoverage[id] {
			return fmt.Errorf("%w: full review qualification contains duplicate declared coverage", ErrInvalid)
		}
		declaredCoverage[id] = true
	}
	verifiedCoverage := make(map[string]bool, len(r.VerifiedCoverage))
	for _, id := range r.VerifiedCoverage {
		if id == "" || verifiedCoverage[id] || !declaredCoverage[id] {
			return fmt.Errorf("%w: full review qualification contains duplicate coverage", ErrInvalid)
		}
		verifiedCoverage[id] = true
	}
	coverageIDs := make(map[string]bool, len(a.Coverage))
	coverageUnits := make(map[string]c.CoverageUnit, len(a.Coverage))
	for _, unit := range a.Coverage {
		if coverageIDs[unit.ID] {
			return fmt.Errorf("%w: duplicate assessment coverage unit", ErrInvalid)
		}
		coverageIDs[unit.ID] = true
		coverageUnits[unit.ID] = unit
		if declaredCoverage[unit.ID] {
			if unit.Status != c.CoverageChecked || len(unit.EvidenceIDs) == 0 {
				return fmt.Errorf("%w: declared coverage does not match a checked evidence-backed unit", ErrInvalid)
			}
			for _, id := range unit.EvidenceIDs {
				if !verifiedEvidence[id] {
					return fmt.Errorf("%w: declared coverage references unqualified evidence", ErrInvalid)
				}
			}
		}
		if verifiedCoverage[unit.ID] {
			if unit.Status != c.CoverageChecked || len(unit.EvidenceIDs) == 0 {
				return fmt.Errorf("%w: verified coverage does not match a checked evidence-backed unit", ErrInvalid)
			}
			for _, id := range unit.EvidenceIDs {
				if !verifiedEvidence[id] {
					return fmt.Errorf("%w: verified coverage references unqualified evidence", ErrInvalid)
				}
			}
		}
	}
	for _, id := range r.VerifiedCoverage {
		if !coverageIDs[id] {
			return fmt.Errorf("%w: full review qualification contains unknown coverage", ErrInvalid)
		}
	}
	for _, id := range declaredCoverageIDs {
		if !coverageIDs[id] {
			return fmt.Errorf("%w: full review qualification contains unknown declared coverage", ErrInvalid)
		}
	}
	if profile == c.QualificationProfileStructuralOnly {
		requiredReceiptCoverage := map[string]bool{}
		for _, requirement := range in.Authority.RequiredReceiptRequirements {
			for _, id := range requirement.Coverage {
				requiredReceiptCoverage[id] = true
			}
		}
		for id := range verifiedCoverage {
			if !requiredReceiptCoverage[id] {
				return fmt.Errorf("%w: structural-only qualification marked non-deterministic coverage as verified", ErrInvalid)
			}
		}
		for _, requirement := range in.Authority.RequiredReceiptRequirements {
			for _, unitID := range requirement.Coverage {
				if !verifiedCoverage[unitID] {
					continue
				}
				unit, exists := coverageUnits[unitID]
				if !exists {
					return fmt.Errorf("%w: verified deterministic coverage has no assessment unit", ErrInvalid)
				}
				expectedSubject := fullCoverageSubjectDigest(in, unit)
				receiptFound := false
				for _, id := range unit.EvidenceIDs {
					ref, exists := refs[id]
					if exists && verifiedEvidence[id] && ref.Kind == c.EvidenceReceipt && ref.ProducerID == requirement.ProducerID &&
						ref.ReceiptSHA256 != "" && ref.SubjectSHA256 == expectedSubject {
						receiptFound = true
						break
					}
				}
				if !receiptFound {
					return fmt.Errorf("%w: verified deterministic coverage lacks its trusted producer evidence reference", ErrInvalid)
				}
			}
		}
	}
	for _, reason := range r.HoldReasons {
		if reason == "" || len(reason) > 128 {
			return fmt.Errorf("%w: invalid full review qualification hold reason", ErrInvalid)
		}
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

func fullCoverageSubjectDigest(in CommitInput, unit c.CoverageUnit) string {
	ids := append([]string(nil), unit.EvidenceIDs...)
	sort.Strings(ids)
	return c.TextDigest(marshalString(struct {
		RunID, PRURL, TargetSHA, PlanDigest, PolicyDigest, UnitID string
		EvidenceIDs                                               []string
	}{in.Run.ID, in.Run.PRURL, in.Run.TargetSHA, in.Run.StrictPlanDigest, in.Assessment.Policy.Digest, unit.ID, ids}))
}

func validateIncrementalPlanScope(ledger Ledger, in CommitInput) error {
	plan := in.Run.ReviewPlan
	if plan == nil {
		return nil
	}
	if plan.Mode != domain.ReviewPlanModeIncremental {
		if plan.Impact != nil {
			return fmt.Errorf("%w: non-incremental run carries an impact plan", ErrInvalid)
		}
		return nil
	}
	if c.EffectiveQualificationProfile(in.Authority.QualificationProfile) == c.QualificationProfileStructuralOnly {
		return fmt.Errorf("%w: structural-only qualification cannot use an incremental review plan", ErrInvalid)
	}
	if plan.Impact == nil || !domain.ValidReviewImpactPlan(*plan.Impact) || in.Run.EvidencePlan == nil ||
		plan.Impact.BaselineRunID != plan.BaselineRunID || plan.Impact.BaselineSHA != plan.BaselineSHA ||
		plan.Impact.CurrentEvidenceID != in.Run.EvidencePlan.EvidenceID || plan.Impact.TargetSHA != in.Run.TargetSHA ||
		plan.PolicyHash == "" {
		return fmt.Errorf("%w: incremental plan identity is incomplete", ErrInvalid)
	}
	impact := plan.Impact
	active := make([]string, 0)
	for id, finding := range ledger.Findings {
		switch finding.State {
		case StateOpen, StateHeld, StateConfirmed, StateDeferred:
			active = append(active, id)
		}
	}
	sort.Strings(active)
	if !sameStringSlice(active, impact.OutstandingFindingIDs) {
		return fmt.Errorf("%w: incremental plan omitted or changed an outstanding finding", ErrInvalid)
	}
	expected := append(append([]string{}, impact.OutstandingFindingIDs...), impact.RelevantResolvedIDs...)
	sort.Strings(expected)
	actual := make([]string, 0, len(in.Authority.PriorFindings))
	for _, prior := range in.Authority.PriorFindings {
		actual = append(actual, prior.ID)
	}
	sort.Strings(actual)
	if !sameStringSlice(expected, actual) {
		return fmt.Errorf("%w: incremental plan and prior finding authority differ", ErrInvalid)
	}
	for _, id := range impact.RelevantResolvedIDs {
		if finding, ok := ledger.Findings[id]; !ok || finding.State != StateResolved {
			return fmt.Errorf("%w: incremental plan includes an unknown resolved finding", ErrInvalid)
		}
	}
	allowed := make(map[string]bool, len(impact.SelectedPaths))
	for _, path := range impact.SelectedPaths {
		allowed[path] = true
	}
	violatesScope := false
	for _, ref := range in.Assessment.Evidence {
		if ref.Kind == c.EvidenceSourceSpan &&
			(!allowed[ref.Path] || (ref.HeadSHA != impact.TargetSHA && ref.HeadSHA != impact.BaselineSHA)) {
			violatesScope = true
			break
		}
	}
	if violatesScope && !contains(in.Full.HoldReasons, "impact_scope_violation") {
		return fmt.Errorf("%w: impact scope violation was not held by qualification", ErrInvalid)
	}
	return nil
}

func sameStringSlice(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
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
	if len(in.Full.HoldReasons) > 0 {
		return hold(in.Full.HoldReasons[0])
	}
	if p.HoldActive || hasHold(a) {
		return hold("incomplete or uncertain assessment")
	}
	profile := c.EffectiveQualificationProfile(in.Authority.QualificationProfile)
	declaredCoverage := in.Full.DeclaredCoverage
	if len(declaredCoverage) == 0 && profile == c.QualificationProfileReceiptQualified {
		declaredCoverage = in.Full.VerifiedCoverage
	}
	for _, unit := range a.Coverage {
		if unit.Status != c.CoverageChecked {
			return hold("coverage gap")
		}
		if profile == c.QualificationProfileReceiptQualified {
			if !contains(in.Full.VerifiedCoverage, unit.ID) {
				return hold("coverage lacks a trusted producer receipt")
			}
		} else if !contains(declaredCoverage, unit.ID) {
			return hold("coverage is not structurally supported")
		}
	}
	if profile == c.QualificationProfileReceiptQualified {
		for _, id := range in.Authority.RequiredCoverage {
			if !contains(in.Full.VerifiedCoverage, id) {
				return hold("required coverage lacks a trusted producer receipt")
			}
		}
	} else {
		for _, requirement := range in.Authority.RequiredReceiptRequirements {
			for _, id := range requirement.Coverage {
				if !contains(in.Full.VerifiedCoverage, id) {
					return hold("required deterministic receipt is unavailable")
				}
			}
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
			if f.RepairAuthorization != c.RepairBounded || l.LegacyHistoryUnknown || l.CoverageRevision < 1 || l.VerifiedCoverageHeadSHA == "" || f.Comparison == nil || f.Comparison.BaselineSHA != l.VerifiedCoverageHeadSHA || f.Comparison.BaselineSHA == a.TargetSHA {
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
