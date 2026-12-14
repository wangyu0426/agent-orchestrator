package reviewledger

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

// DecisionRequestInput contains a grouped owner request pinned to current lineage.
type DecisionRequestInput struct {
	ExpectedRevision  int64
	TargetSHA         string
	PolicyOwnerID     string
	PolicyRevision    string
	PolicyDigest      string
	CoverageRevision  int64
	PlanDigest        string
	Payload           []byte
	DecisionBasisJSON string
}

// DecisionRequest is the persisted identity and membership of a grouped request.
type DecisionRequest struct {
	Revision          int64
	ExpectedRevision  int64
	LedgerRevision    int64
	FindingIDs        []string
	TargetSHA         string
	PolicyOwnerID     string
	PolicyRevision    string
	PolicyDigest      string
	CoverageRevision  int64
	PlanDigest        string
	PayloadDigest     string
	PayloadJSON       string
	DecisionBasisJSON string
}

// PrepareDecisionRequest validates and versions a grouped owner request.
func PrepareDecisionRequest(current Ledger, in DecisionRequestInput) (DecisionRequest, error) {
	if err := currentLineage(current, in.ExpectedRevision, in.TargetSHA, in.PolicyOwnerID, in.PolicyRevision, in.PolicyDigest, in.CoverageRevision, in.PlanDigest); err != nil {
		return DecisionRequest{}, err
	}
	if len(in.Payload) == 0 || len(in.Payload) > 256*1024 {
		return DecisionRequest{}, fmt.Errorf("%w: grouped owner request payload is empty or exceeds 256 KiB", ErrInvalid)
	}
	findingIDs, err := DecisionRequestFindingIDs(in.Payload)
	if err != nil {
		return DecisionRequest{}, err
	}
	for _, id := range findingIDs {
		finding, exists := current.Findings[id]
		if !exists || !isOutstanding(finding.State) {
			return DecisionRequest{}, fmt.Errorf("%w: grouped owner request references unknown or non-outstanding finding %q", ErrInvalid, id)
		}
	}
	basis, err := normalizeObjectJSON(in.DecisionBasisJSON)
	if err != nil {
		return DecisionRequest{}, fmt.Errorf("%w: decision basis: %w", ErrInvalid, err)
	}
	return DecisionRequest{
		Revision: current.OwnerRequestRevision + 1, ExpectedRevision: current.Revision,
		LedgerRevision: current.Revision + 1, FindingIDs: findingIDs,
		TargetSHA: in.TargetSHA, PolicyOwnerID: in.PolicyOwnerID, PolicyRevision: in.PolicyRevision,
		PolicyDigest: in.PolicyDigest, CoverageRevision: in.CoverageRevision, PlanDigest: in.PlanDigest,
		PayloadDigest: payloadDigest(in.Payload), PayloadJSON: string(in.Payload), DecisionBasisJSON: basis,
	}, nil
}

// DecisionRequestFindingIDs parses the explicit finding membership in a
// persisted grouped request. Other request fields remain presentation data.
func DecisionRequestFindingIDs(payload []byte) ([]string, error) {
	var request struct {
		FindingIDs []string `json:"findingIds"`
	}
	if err := json.Unmarshal(payload, &request); err != nil || len(request.FindingIDs) == 0 {
		return nil, fmt.Errorf("%w: grouped owner request must include findingIds", ErrInvalid)
	}
	seen := make(map[string]struct{}, len(request.FindingIDs))
	for _, id := range request.FindingIDs {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("%w: grouped owner request contains an empty finding id", ErrInvalid)
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, fmt.Errorf("%w: grouped owner request repeats finding id %q", ErrInvalid, id)
		}
		seen[id] = struct{}{}
	}
	return append([]string(nil), request.FindingIDs...), nil
}

// OwnerDispositionInput carries an evidence-backed owner decision.
type OwnerDispositionInput struct {
	DispositionID     string
	FindingID         string
	RequestRevision   int64
	RequestDigest     string
	ExpectedRevision  int64
	TargetSHA         string
	CurrentHeadSHA    string
	PolicyOwnerID     string
	PolicyRevision    string
	PolicyDigest      string
	CoverageRevision  int64
	PlanDigest        string
	Disposition       string
	Evidence          []reviewcontract.EvidenceReference
	DecisionBasisJSON string
	Reason            string
	Actor             string
	DeferralPolicyID  string
	DeferralPredicate string
	Containment       string
	DeferralExpiry    string
	AccountableRole   string
	ExpiresAt         time.Time
	Now               time.Time
}

// OwnerDisposition is a validated owner decision ready for atomic persistence.
type OwnerDisposition struct {
	ID                string
	FindingID         string
	RequestRevision   int64
	ExpectedRevision  int64
	LedgerRevision    int64
	TargetSHA         string
	PolicyOwnerID     string
	PolicyRevision    string
	PolicyDigest      string
	CoverageRevision  int64
	PlanDigest        string
	Disposition       string
	EvidenceJSON      string
	DecisionBasisJSON string
	Reason            string
	Actor             string
	DeferralPolicyID  string
	DeferralPredicate string
	Containment       string
	DeferralExpiry    string
	AccountableRole   string
	ExpiresAt         time.Time
	RequestDigest     string
}

// PrepareOwnerDisposition validates a disposition against the current request, finding, and evidence.
func PrepareOwnerDisposition(current Ledger, finding Finding, request DecisionRequest, in OwnerDispositionInput) (OwnerDisposition, error) {
	if err := currentLineage(current, in.ExpectedRevision, in.TargetSHA, in.PolicyOwnerID, in.PolicyRevision, in.PolicyDigest, in.CoverageRevision, in.PlanDigest); err != nil {
		return OwnerDisposition{}, err
	}
	if in.CurrentHeadSHA == "" || in.CurrentHeadSHA != in.TargetSHA {
		return OwnerDisposition{}, fmt.Errorf("%w: owner decision targets a stale PR head", ErrStale)
	}
	if request.Revision != in.RequestRevision || request.PayloadDigest != in.RequestDigest || request.LedgerRevision > current.Revision ||
		request.TargetSHA != in.TargetSHA || request.PolicyRevision != in.PolicyRevision ||
		request.PolicyDigest != in.PolicyDigest || request.CoverageRevision != in.CoverageRevision || request.PlanDigest != in.PlanDigest ||
		current.OwnerRequestRevision != in.RequestRevision || current.OwnerRequestPayloadDigest != in.RequestDigest {
		return OwnerDisposition{}, fmt.Errorf("%w: owner decision does not match the current grouped request", ErrStale)
	}
	if !contains(request.FindingIDs, in.FindingID) {
		return OwnerDisposition{}, fmt.Errorf("%w: finding %q is outside the grouped owner request", ErrInvalid, in.FindingID)
	}
	if in.DispositionID == "" || in.FindingID == "" || finding.ID != in.FindingID || in.Actor == "" || in.Reason == "" || len(in.Evidence) == 0 {
		return OwnerDisposition{}, fmt.Errorf("%w: finding, accountable actor, reason, and evidence are required", ErrInvalid)
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	if in.Disposition != "confirmed" && in.Disposition != "rejected" && in.Disposition != "resolved" && in.Disposition != "deferred" {
		return OwnerDisposition{}, fmt.Errorf("%w: unknown owner disposition", ErrInvalid)
	}
	currentEvidence := false
	seenEvidence := map[string]struct{}{}
	for _, evidence := range in.Evidence {
		if evidence.ID == "" || evidence.HeadSHA != in.TargetSHA || (evidence.Kind != reviewcontract.EvidenceSourceSpan && evidence.Kind != reviewcontract.EvidenceReceipt) {
			return OwnerDisposition{}, fmt.Errorf("%w: owner disposition evidence must be uniquely identified and pinned to the current head", ErrInvalid)
		}
		if evidence.Kind == reviewcontract.EvidenceSourceSpan && (evidence.Path == "" || evidence.BlobSHA == "" || evidence.ContentSHA256 == "" || evidence.StartLine < 1 || evidence.EndLine < evidence.StartLine) {
			return OwnerDisposition{}, fmt.Errorf("%w: owner source evidence requires a path, content identity, and line range", ErrInvalid)
		}
		if evidence.Kind == reviewcontract.EvidenceReceipt && (evidence.ProducerID == "" || evidence.ReceiptSHA256 == "" || evidence.SubjectSHA256 == "") {
			return OwnerDisposition{}, fmt.Errorf("%w: owner receipt evidence requires producer and receipt digests", ErrInvalid)
		}
		if _, duplicate := seenEvidence[evidence.ID]; duplicate {
			return OwnerDisposition{}, fmt.Errorf("%w: duplicate owner evidence id %q", ErrInvalid, evidence.ID)
		}
		seenEvidence[evidence.ID] = struct{}{}
		currentEvidence = true
	}
	if !currentEvidence {
		return OwnerDisposition{}, fmt.Errorf("%w: current-head evidence is required", ErrInvalid)
	}
	basis, err := normalizeObjectJSON(in.DecisionBasisJSON)
	if err != nil {
		return OwnerDisposition{}, fmt.Errorf("%w: decision basis: %w", ErrInvalid, err)
	}
	if in.Disposition == "deferred" {
		if in.DeferralPolicyID == "" || in.DeferralPredicate == "" || in.Containment == "" || in.DeferralExpiry == "" || in.AccountableRole == "" || in.ExpiresAt.IsZero() || !in.ExpiresAt.After(in.Now) {
			return OwnerDisposition{}, fmt.Errorf("%w: deferral requires containment, accountable role, and a future expiry", ErrInvalid)
		}
		var detail reviewcontract.Finding
		if json.Unmarshal([]byte(finding.FindingJSON), &detail) != nil || detail.Deferrability != reviewcontract.DeferralAllowed ||
			detail.Obligation == reviewcontract.ObligationAcceptance || detail.Obligation == reviewcontract.ObligationProtected ||
			detail.Obligation == reviewcontract.ObligationProjectRule || detail.DeferralPolicyID != in.DeferralPolicyID ||
			detail.DeferralPredicate != in.DeferralPredicate || detail.Containment != in.Containment ||
			detail.DeferralExpiry != in.DeferralExpiry || detail.AccountableRole != in.AccountableRole {
			return OwnerDisposition{}, fmt.Errorf("%w: finding is not deferrable under the pinned owner policy", ErrInvalid)
		}
	} else if in.DeferralPolicyID != "" || in.DeferralPredicate != "" || in.Containment != "" || in.DeferralExpiry != "" || in.AccountableRole != "" || !in.ExpiresAt.IsZero() {
		return OwnerDisposition{}, fmt.Errorf("%w: deferral fields require a deferred disposition", ErrInvalid)
	}
	evidenceJSON, err := json.Marshal(in.Evidence)
	if err != nil {
		return OwnerDisposition{}, fmt.Errorf("%w: encode owner evidence: %w", ErrInvalid, err)
	}
	digest, err := OwnerDispositionDigest(in)
	if err != nil {
		return OwnerDisposition{}, fmt.Errorf("%w: encode owner disposition identity: %w", ErrInvalid, err)
	}
	return OwnerDisposition{ID: in.DispositionID, FindingID: in.FindingID, RequestRevision: in.RequestRevision,
		ExpectedRevision: in.ExpectedRevision, LedgerRevision: current.Revision + 1, TargetSHA: in.TargetSHA,
		PolicyOwnerID: in.PolicyOwnerID, PolicyRevision: in.PolicyRevision, PolicyDigest: in.PolicyDigest,
		CoverageRevision: in.CoverageRevision, PlanDigest: in.PlanDigest, Disposition: in.Disposition,
		EvidenceJSON: string(evidenceJSON), DecisionBasisJSON: basis, Reason: in.Reason, Actor: in.Actor,
		DeferralPolicyID: in.DeferralPolicyID, DeferralPredicate: in.DeferralPredicate,
		Containment: in.Containment, DeferralExpiry: in.DeferralExpiry, AccountableRole: in.AccountableRole,
		ExpiresAt: in.ExpiresAt.UTC(), RequestDigest: digest}, nil
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// OwnerDispositionDigest identifies one exact owner decision for safe replay.
func OwnerDispositionDigest(in OwnerDispositionInput) (string, error) {
	evidenceJSON, err := json.Marshal(in.Evidence)
	if err != nil {
		return "", err
	}
	basis, err := normalizeObjectJSON(in.DecisionBasisJSON)
	if err != nil {
		return "", err
	}
	identity := struct {
		DispositionID     string          `json:"dispositionId"`
		FindingID         string          `json:"findingId"`
		RequestRevision   int64           `json:"requestRevision"`
		ExpectedRevision  int64           `json:"expectedRevision"`
		TargetSHA         string          `json:"targetSha"`
		PolicyOwnerID     string          `json:"policyOwnerId"`
		PolicyRevision    string          `json:"policyRevision"`
		PolicyDigest      string          `json:"policyDigest"`
		CoverageRevision  int64           `json:"coverageRevision"`
		PlanDigest        string          `json:"planDigest"`
		Disposition       string          `json:"disposition"`
		Evidence          json.RawMessage `json:"evidence"`
		DecisionBasis     string          `json:"decisionBasis"`
		RequestDigest     string          `json:"requestDigest"`
		Reason            string          `json:"reason"`
		Actor             string          `json:"actor"`
		DeferralPolicyID  string          `json:"deferralPolicyId,omitempty"`
		DeferralPredicate string          `json:"deferralPredicate,omitempty"`
		Containment       string          `json:"containment,omitempty"`
		DeferralExpiry    string          `json:"deferralExpiry,omitempty"`
		AccountableRole   string          `json:"accountableRole,omitempty"`
		ExpiresAt         string          `json:"expiresAt,omitempty"`
	}{in.DispositionID, in.FindingID, in.RequestRevision, in.ExpectedRevision, in.TargetSHA, in.PolicyOwnerID,
		in.PolicyRevision, in.PolicyDigest, in.CoverageRevision, in.PlanDigest, in.Disposition,
		evidenceJSON, basis, in.RequestDigest, in.Reason, in.Actor, in.DeferralPolicyID, in.DeferralPredicate,
		in.Containment, in.DeferralExpiry, in.AccountableRole, in.ExpiresAt.UTC().Format(time.RFC3339Nano)}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	return payloadDigest(encoded), nil
}

// AdmissionInput identifies one allowance use and its exact late packet.
type AdmissionInput struct {
	ReservationID    string
	AllowanceID      string
	Ordinal          int
	ConfiguredLimit  int
	RunID            string
	TargetSHA        string
	CurrentHeadSHA   string
	PolicyOwnerID    string
	PolicyRevision   string
	PolicyDigest     string
	CoverageRevision int64
	PlanDigest       string
	PacketDigest     string
	ExpectedRevision int64
}

// Admission is the durable unique reservation for one allowance use.
type Admission struct {
	ReservationID   string
	Key             Key
	AllowanceID     string
	Ordinal         int
	ConfiguredLimit int
	RunID           string
	TargetSHA       string
	PolicyOwnerID   string
	PolicyRevision  string
	PolicyDigest    string
	PacketDigest    string
	State           string
	Revision        int64
}

// ValidateAdmission checks a reservation against the current ledger and hold fence.
func (l Ledger) ValidateAdmission(in AdmissionInput) error {
	if l.HoldActive {
		return fmt.Errorf("%w: active ledger hold fences allowance admission", ErrInvalid)
	}
	if in.ReservationID == "" || in.AllowanceID == "" || in.Ordinal < 1 || in.ConfiguredLimit < 1 || in.Ordinal > in.ConfiguredLimit ||
		in.RunID == "" || in.TargetSHA == "" || in.PolicyRevision == "" || in.PolicyDigest == "" || !validDigest(in.PacketDigest) {
		return fmt.Errorf("%w: allowance reservation requires its owner-configured limit and exact packet identity", ErrInvalid)
	}
	if in.ExpectedRevision != l.Revision || in.TargetSHA == "" || in.TargetSHA != l.TargetSHA || in.CurrentHeadSHA != in.TargetSHA ||
		in.PolicyOwnerID != l.PolicyOwnerID || in.PolicyRevision != l.PolicyRevision || in.PolicyDigest != l.PolicyDigest ||
		in.CoverageRevision != l.CoverageRevision || in.PlanDigest != l.PlanDigest {
		return fmt.Errorf("%w: allowance claim is stale", ErrStale)
	}
	return nil
}

func currentLineage(current Ledger, expected int64, head, owner, policyRevision, policyDigest string, coverageRevision int64, planDigest string) error {
	if current.Revision != expected || head == "" || head != current.TargetSHA || owner == "" || owner != current.PolicyOwnerID ||
		policyRevision == "" || policyRevision != current.PolicyRevision || policyDigest == "" || policyDigest != current.PolicyDigest ||
		coverageRevision != current.CoverageRevision || planDigest == "" || planDigest != current.PlanDigest {
		return fmt.Errorf("%w: operation does not match current ledger revision, head, policy, coverage or plan", ErrStale)
	}
	return nil
}

func isOutstanding(state FindingState) bool {
	return state == StateOpen || state == StateHeld || state == StateConfirmed || state == StateDeferred
}

func payloadDigest(payload []byte) string {
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

// DigestPayload returns the lowercase SHA-256 digest used for grouped owner request identity.
func DigestPayload(payload []byte) string { return payloadDigest(payload) }

// NormalizeDecisionBasisJSON canonicalizes a grouped owner request's decision
// basis for exact replay comparison.
func NormalizeDecisionBasisJSON(raw string) (string, error) { return normalizeObjectJSON(raw) }

// NewID creates an opaque daemon-side identifier for a ledger record.
func NewID(prefix string) (string, error) { return randomID(prefix) }

func normalizeObjectJSON(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "{}", nil
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil || value == nil {
		return "", fmt.Errorf("must be a JSON object")
	}
	encoded, err := json.Marshal(value)
	return string(encoded), err
}
