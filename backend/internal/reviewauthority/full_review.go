package reviewauthority

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewadmission"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

// FullReviewSelection is a daemon-owned enrollment decision. It pins the
// owner-approved policy source and qualification requirements for one run.
type FullReviewSelection struct {
	SourceID                    string
	QualificationProfile        reviewcontract.QualificationProfile
	RequiredReceiptRequirements []reviewcontract.DeterministicReceiptRequirement
}

// FullReviewSourceSelector returns only an owner-selected full-review plan. A
// nil selector deliberately leaves native review behavior in legacy mode.
type FullReviewSourceSelector func(context.Context, string, string) (FullReviewSelection, bool, error)

type fullReviewAdmission struct {
	owner    *Provider
	selector FullReviewSourceSelector
}

// NewFullReviewPlanProvider adapts trusted owner policy snapshots to the
// launcher's full-only admission seam. Production wiring leaves selector nil
// until an explicit owner-controlled rollout supplies enrollment.
func NewFullReviewPlanProvider(owner *Provider, selector FullReviewSourceSelector) reviewadmission.Provider {
	return &fullReviewAdmission{owner: owner, selector: selector}
}

func (p *fullReviewAdmission) SelectedSource(ctx context.Context, projectID, prURL string) (string, bool, error) {
	if p == nil || p.selector == nil {
		return "", false, nil
	}
	selection, selected, err := p.selector(ctx, projectID, prURL)
	if err != nil || !selected {
		return "", selected, err
	}
	return selection.SourceID, true, nil
}

func (p *fullReviewAdmission) Prepare(ctx context.Context, projectID string, run domain.ReviewRun, ledger reviewledger.Ledger) (reviewcontract.RunAuthority, bool, error) {
	if p == nil || p.selector == nil {
		return reviewcontract.RunAuthority{}, false, nil
	}
	if run.TriggerSource != domain.ReviewTriggerAuto {
		return reviewcontract.RunAuthority{}, false, nil
	}
	selection, selected, err := p.selector(ctx, projectID, run.PRURL)
	if err != nil || !selected {
		return reviewcontract.RunAuthority{}, selected, err
	}
	profile := reviewcontract.EffectiveQualificationProfile(selection.QualificationProfile)
	if !reviewcontract.ValidQualificationProfile(profile) {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: unsupported qualification profile %q", ErrInvalid, selection.QualificationProfile)
	}
	if ledger.QualificationProfile != "" && reviewcontract.EffectiveQualificationProfile(ledger.QualificationProfile) != profile {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: strict review qualification profile cannot change from %q to %q", ErrInvalid, ledger.QualificationProfile, profile)
	}
	if run.EvidencePlan == nil || !run.EvidencePlan.MatchesRun(run) || run.EvidencePlan.Provider != "github" {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: strict full review requires a matching GitHub immutable evidence plan", ErrInvalid)
	}
	if p.owner == nil || projectID == "" || selection.SourceID == "" {
		return reviewcontract.RunAuthority{}, true, errors.New("full review admission requires an owner policy source")
	}
	revision, err := p.owner.Resolve(ctx, projectID, selection.SourceID)
	if err != nil {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("resolve owner review policy: %w", err)
	}
	if len(revision.Policy.Acceptance) == 0 {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: owner policy does not define immutable acceptance clauses", ErrInvalid)
	}
	prior := reviewledger.PriorAuthority(ledger)
	if err := reviewledger.ValidatePriorAuthority(ledger, prior); err != nil {
		return reviewcontract.RunAuthority{}, true, err
	}
	authority := reviewcontract.RunAuthority{
		Mode: reviewcontract.RunModeStrict, RunID: run.ID, TargetSHA: run.TargetSHA,
		Policy: revision.Policy, Acceptance: append([]reviewcontract.AcceptanceClause{}, revision.Policy.Acceptance...),
		QualificationProfile:        profile,
		RequiredReceiptRequirements: cloneReceiptRequirements(selection.RequiredReceiptRequirements),
		RequiredCoverage:            fullCoverageUnits(revision.Policy), PriorFindings: prior,
	}
	if len(authority.RequiredCoverage) == 0 {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: owner policy does not define full-review coverage", ErrInvalid)
	}
	validationAuthority := authority
	validationAuthority.PlanDigest = reviewcontract.TextDigest("strict-review-selection-validation")
	if _, err := validationAuthority.ReviewerContext(); err != nil {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: invalid full-review selection: %w", ErrInvalid, err)
	}
	return authority, true, nil
}

func cloneReceiptRequirements(in []reviewcontract.DeterministicReceiptRequirement) []reviewcontract.DeterministicReceiptRequirement {
	if len(in) == 0 {
		return nil
	}
	out := make([]reviewcontract.DeterministicReceiptRequirement, len(in))
	for i, requirement := range in {
		out[i] = requirement
		out[i].Coverage = append([]string(nil), requirement.Coverage...)
	}
	return out
}

func (p *fullReviewAdmission) Pin(ctx context.Context, projectID string, run domain.ReviewRun) error {
	if p == nil || p.owner == nil {
		return ErrMissing
	}
	if err := validateStrictRunAuthority(run); err != nil {
		return err
	}
	pin, err := p.owner.PinRun(ctx, run.ID, projectID, run.AssessmentAuthority.Policy.SourceID)
	if err != nil {
		return err
	}
	return validateStrictRunPin(projectID, run, pin)
}

func (p *fullReviewAdmission) Revalidate(ctx context.Context, projectID string, run domain.ReviewRun) error {
	if p == nil || p.owner == nil {
		return ErrMissing
	}
	if err := validateStrictRunAuthority(run); err != nil {
		return err
	}
	pin, err := p.owner.RevalidateRun(ctx, run.ID)
	if err != nil {
		return err
	}
	return validateStrictRunPin(projectID, run, pin)
}

func validateStrictRunAuthority(run domain.ReviewRun) error {
	if run.AssessmentAuthority == nil || run.StrictPlanDigest == "" ||
		run.AssessmentAuthority.Mode != reviewcontract.RunModeStrict ||
		run.AssessmentAuthority.RunID != run.ID || run.AssessmentAuthority.TargetSHA != run.TargetSHA ||
		run.AssessmentAuthority.PlanDigest != run.StrictPlanDigest || run.AssessmentAuthority.Policy.SourceID == "" {
		return fmt.Errorf("%w: strict review run has no matching full authority", ErrInvalid)
	}
	profile := reviewcontract.EffectiveQualificationProfile(run.AssessmentAuthority.QualificationProfile)
	if !reviewcontract.ValidQualificationProfile(profile) ||
		(run.ReviewPlan == nil && profile == reviewcontract.QualificationProfileStructuralOnly) ||
		(run.ReviewPlan != nil && reviewcontract.EffectiveQualificationProfile(run.ReviewPlan.QualificationProfile) != profile) {
		return fmt.Errorf("%w: strict review run has no matching pinned qualification profile", ErrInvalid)
	}
	if _, err := run.AssessmentAuthority.ReviewerContext(); err != nil {
		return fmt.Errorf("%w: invalid strict review authority: %w", ErrInvalid, err)
	}
	return nil
}

func validateStrictRunPin(projectID string, run domain.ReviewRun, pin RunPin) error {
	authority := run.AssessmentAuthority
	policyPin, err := authority.Policy.Pin()
	if err != nil {
		return err
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(authority.Acceptance)
	if err != nil {
		return err
	}
	if err := ValidateRunPin(pin); err != nil {
		return err
	}
	if pin.RunID != run.ID || pin.PRURL != run.PRURL || pin.TargetSHA != run.TargetSHA || pin.ProjectID != projectID ||
		pin.SourceID != authority.Policy.SourceID || pin.PolicyDigest != policyPin.Digest || pin.AcceptanceDigest != acceptanceDigest ||
		pin.Snapshot.PolicyPin != policyPin || !reflect.DeepEqual(pin.Snapshot.Policy, authority.Policy) || pin.Snapshot.AcceptanceDigest != acceptanceDigest {
		return ErrStale
	}
	return nil
}

func fullCoverageUnits(policy reviewcontract.Policy) []string {
	units := make([]string, 0, len(policy.Acceptance)+len(policy.Rules)+len(policy.SupportedInputs)+len(policy.ExcludedInputs)+len(policy.ProtectedInvariants)+len(policy.MandatoryRules))
	for _, item := range policy.Acceptance {
		units = append(units, "acceptance:"+item.ID)
	}
	for _, item := range policy.Rules {
		units = append(units, "rule:"+string(item.ID))
	}
	for _, item := range policy.SupportedInputs {
		units = append(units, "supported-input:"+item.ID)
	}
	for _, item := range policy.ExcludedInputs {
		units = append(units, "excluded-input:"+item.ID)
	}
	for _, item := range policy.ProtectedInvariants {
		units = append(units, "invariant:"+item.ID)
	}
	for _, item := range policy.MandatoryRules {
		units = append(units, "mandatory-rule:"+item.ID)
	}
	return units
}
