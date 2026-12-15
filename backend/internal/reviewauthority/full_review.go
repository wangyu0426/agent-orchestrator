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

// FullReviewSourceSelector is a daemon-owned enrollment decision. It must
// return only an owner-approved source for the project's full review plan.
// A nil selector deliberately leaves native review behavior in legacy mode.
type FullReviewSourceSelector func(context.Context, string, string) (sourceID string, selected bool, err error)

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
	return p.selector(ctx, projectID, prURL)
}

func (p *fullReviewAdmission) Prepare(ctx context.Context, projectID string, run domain.ReviewRun, ledger reviewledger.Ledger) (reviewcontract.RunAuthority, bool, error) {
	if p == nil || p.selector == nil {
		return reviewcontract.RunAuthority{}, false, nil
	}
	if run.TriggerSource != domain.ReviewTriggerAuto {
		return reviewcontract.RunAuthority{}, false, nil
	}
	sourceID, selected, err := p.selector(ctx, projectID, run.PRURL)
	if err != nil || !selected {
		return reviewcontract.RunAuthority{}, selected, err
	}
	if run.EvidencePlan == nil || !run.EvidencePlan.MatchesRun(run) || run.EvidencePlan.Provider != "github" {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: strict full review requires a matching GitHub immutable evidence plan", ErrInvalid)
	}
	if p.owner == nil || projectID == "" || sourceID == "" {
		return reviewcontract.RunAuthority{}, true, errors.New("full review admission requires an owner policy source")
	}
	revision, err := p.owner.Resolve(ctx, projectID, sourceID)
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
		RequiredCoverage: fullCoverageUnits(revision.Policy), PriorFindings: prior,
	}
	if len(authority.RequiredCoverage) == 0 {
		return reviewcontract.RunAuthority{}, true, fmt.Errorf("%w: owner policy does not define full-review coverage", ErrInvalid)
	}
	return authority, true, nil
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
