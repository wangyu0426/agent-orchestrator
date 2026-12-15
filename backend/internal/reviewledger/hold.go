package reviewledger

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

// ActionRecoverForRereview is the sole owner hold-recovery action: it clears
// the active hold fence for a fresh strict re-review without granting a verdict,
// publishing to GitHub, refunding round budgets, or clearing retained obligations.
const ActionRecoverForRereview = "recover_for_rereview"

// HoldRecoveryInput carries an owner-authorized hold recovery request bound
// to exact PR ledger lineage and verified current-head evidence.
type HoldRecoveryInput struct {
	AdjudicationID            string
	ExpectedRevision          int64
	TargetSHA                 string
	CurrentHeadSHA            string
	ExpectedHoldReason        string
	PolicyOwnerID             string
	PolicyRevision            string
	PolicyDigest              string
	CoverageRevision          int64
	PlanDigest                string
	Evidence                  []reviewcontract.EvidenceReference
	DecisionBasisJSON         string
	Reason                    string
	Actor                     string
	AcknowledgeActiveExposure bool
}

// HoldAdjudication is a validated, immutable owner hold recovery record.
type HoldAdjudication struct {
	ID                        string                             `json:"adjudicationId"`
	ExpectedRevision          int64                              `json:"expectedRevision"`
	LedgerRevision            int64                              `json:"ledgerRevision"`
	TargetSHA                 string                             `json:"targetSha"`
	CurrentHeadSHA            string                             `json:"currentHeadSha"`
	PreviousHoldReason        string                             `json:"previousHoldReason"`
	PolicyOwnerID             string                             `json:"policyOwnerId"`
	PolicyRevision            string                             `json:"policyRevision"`
	PolicyDigest              string                             `json:"policyDigest"`
	CoverageRevision          int64                              `json:"coverageRevision"`
	PlanDigest                string                             `json:"planDigest"`
	Action                    string                             `json:"action"`
	Evidence                  []reviewcontract.EvidenceReference `json:"evidence,omitempty"`
	EvidenceJSON              string                             `json:"evidenceJson"`
	DecisionBasisJSON         string                             `json:"decisionBasisJson"`
	Reason                    string                             `json:"reason"`
	Actor                     string                             `json:"actor"`
	AcknowledgeActiveExposure bool                               `json:"acknowledgeActiveExposure,omitempty"`
	RequestDigest             string                             `json:"requestDigest"`
	CreatedAt                 string                             `json:"createdAt,omitempty"`
}

// PrepareHoldRecovery enforces all strict invariants before clearing hold_active:
//   - an active hold must exist at the exact ExpectedRevision and lineage
//   - non-empty AdjudicationID, Actor, Reason, and current-head evidence are required
//   - active exposure holds require explicit acknowledgement
//   - when CurrentHeadSHA == current.TargetSHA, every StateHeld finding must
//     already have been adjudicated by owner disposition (no unresolved StateHeld
//     findings remain); retained confirmed/open/deferred findings stay in place
//   - when CurrentHeadSHA != current.TargetSHA, retained StateHeld/StateOpen/
//     StateConfirmed/StateDeferred findings stay in the ledger as mandatory
//     PriorFindings for the next strict run on CurrentHeadSHA.
func PrepareHoldRecovery(current Ledger, currentHeadSHA string, in HoldRecoveryInput) (HoldAdjudication, error) {
	if !current.HoldActive {
		return HoldAdjudication{}, fmt.Errorf("%w: no active review hold exists on this PR", ErrConflict)
	}
	if err := currentLineage(current, in.ExpectedRevision, in.TargetSHA, in.PolicyOwnerID, in.PolicyRevision, in.PolicyDigest, in.CoverageRevision, in.PlanDigest); err != nil {
		return HoldAdjudication{}, err
	}
	if strings.TrimSpace(in.ExpectedHoldReason) != "" && in.ExpectedHoldReason != current.HoldReason {
		return HoldAdjudication{}, fmt.Errorf("%w: hold reason %q does not match current hold %q", ErrStale, in.ExpectedHoldReason, current.HoldReason)
	}
	if strings.TrimSpace(in.AdjudicationID) == "" || strings.TrimSpace(in.Actor) == "" || strings.TrimSpace(in.Reason) == "" || len(in.Evidence) == 0 {
		return HoldAdjudication{}, fmt.Errorf("%w: adjudicationId, actor, reason, and verified evidence are required", ErrInvalid)
	}
	if strings.TrimSpace(currentHeadSHA) == "" {
		return HoldAdjudication{}, fmt.Errorf("%w: current PR head SHA is required", ErrStale)
	}
	if current.HoldReason == "verified active exposure" && !in.AcknowledgeActiveExposure {
		return HoldAdjudication{}, fmt.Errorf("%w: active exposure hold requires explicit owner acknowledgement", ErrInvalid)
	}
	if currentHeadSHA == current.TargetSHA {
		for _, finding := range current.Findings {
			if finding.State == StateHeld {
				return HoldAdjudication{}, fmt.Errorf("%w: held finding %q must be adjudicated before recovering on the same commit", ErrConflict, finding.ID)
			}
		}
	}
	policy, err := ledgerPinnedPolicy(current)
	if err != nil {
		return HoldAdjudication{}, err
	}
	if err := reviewcontract.ValidateEvidenceReferences(policy, currentHeadSHA, in.Evidence); err != nil {
		return HoldAdjudication{}, fmt.Errorf("%w: invalid hold recovery evidence: %w", ErrInvalid, err)
	}
	evidenceJSON, err := json.Marshal(in.Evidence)
	if err != nil {
		return HoldAdjudication{}, fmt.Errorf("%w: encode hold recovery evidence: %w", ErrInvalid, err)
	}
	basis, err := normalizeObjectJSON(in.DecisionBasisJSON)
	if err != nil {
		return HoldAdjudication{}, fmt.Errorf("%w: decision basis: %w", ErrInvalid, err)
	}
	in.CurrentHeadSHA = currentHeadSHA
	digest, err := HoldRecoveryDigest(in)
	if err != nil {
		return HoldAdjudication{}, fmt.Errorf("%w: encode hold recovery identity: %w", ErrInvalid, err)
	}
	return HoldAdjudication{
		ID:                        in.AdjudicationID,
		ExpectedRevision:          in.ExpectedRevision,
		LedgerRevision:            current.Revision + 1,
		TargetSHA:                 in.TargetSHA,
		CurrentHeadSHA:            currentHeadSHA,
		PreviousHoldReason:        current.HoldReason,
		PolicyOwnerID:             in.PolicyOwnerID,
		PolicyRevision:            in.PolicyRevision,
		PolicyDigest:              in.PolicyDigest,
		CoverageRevision:          in.CoverageRevision,
		PlanDigest:                in.PlanDigest,
		Action:                    ActionRecoverForRereview,
		Evidence:                  append([]reviewcontract.EvidenceReference(nil), in.Evidence...),
		EvidenceJSON:              string(evidenceJSON),
		DecisionBasisJSON:         basis,
		Reason:                    in.Reason,
		Actor:                     in.Actor,
		AcknowledgeActiveExposure: in.AcknowledgeActiveExposure,
		RequestDigest:             digest,
		CreatedAt:                 time.Now().UTC().Format(time.RFC3339Nano),
	}, nil
}

// HoldRecoveryDigest identifies one exact owner hold recovery action for safe idempotent replay.
func HoldRecoveryDigest(in HoldRecoveryInput) (string, error) {
	evidenceJSON, err := json.Marshal(in.Evidence)
	if err != nil {
		return "", err
	}
	basis, err := normalizeObjectJSON(in.DecisionBasisJSON)
	if err != nil {
		return "", err
	}
	identity := struct {
		AdjudicationID            string          `json:"adjudicationId"`
		ExpectedRevision          int64           `json:"expectedRevision"`
		TargetSHA                 string          `json:"targetSha"`
		ExpectedHoldReason        string          `json:"expectedHoldReason,omitempty"`
		PolicyOwnerID             string          `json:"policyOwnerId"`
		PolicyRevision            string          `json:"policyRevision"`
		PolicyDigest              string          `json:"policyDigest"`
		CoverageRevision          int64           `json:"coverageRevision"`
		PlanDigest                string          `json:"planDigest"`
		Action                    string          `json:"action"`
		Evidence                  json.RawMessage `json:"evidence"`
		DecisionBasis             string          `json:"decisionBasis"`
		Reason                    string          `json:"reason"`
		Actor                     string          `json:"actor"`
		AcknowledgeActiveExposure bool            `json:"acknowledgeActiveExposure,omitempty"`
	}{
		AdjudicationID:            in.AdjudicationID,
		ExpectedRevision:          in.ExpectedRevision,
		TargetSHA:                 in.TargetSHA,
		ExpectedHoldReason:        in.ExpectedHoldReason,
		PolicyOwnerID:             in.PolicyOwnerID,
		PolicyRevision:            in.PolicyRevision,
		PolicyDigest:              in.PolicyDigest,
		CoverageRevision:          in.CoverageRevision,
		PlanDigest:                in.PlanDigest,
		Action:                    ActionRecoverForRereview,
		Evidence:                  evidenceJSON,
		DecisionBasis:             basis,
		Reason:                    in.Reason,
		Actor:                     in.Actor,
		AcknowledgeActiveExposure: in.AcknowledgeActiveExposure,
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	return payloadDigest(encoded), nil
}

// HoldSnapshot captures the durable finding ledger, grouped decision request,
// transitions, owner dispositions, and hold adjudications for one PR.
type HoldSnapshot struct {
	LedgerExists    bool
	Ledger          Ledger
	CurrentHeadSHA  string
	DecisionRequest *DecisionRequest
	Transitions     []TransitionRecord
	Adjudications   []HoldAdjudication
}

// OwnerDispositionLookup bundles one stored owner disposition with its parent
// grouped decision request metadata for idempotent replay verification.
type OwnerDispositionLookup struct {
	Disposition             OwnerDisposition
	Key                     Key
	RequestExpectedRevision int64
	RequestPayloadDigest    string
}
