// Package reviewcontract contains the version 1 typed assessment contract used
// at strict review submission. It validates reviewer claims against server-
// issued run authority; it does not qualify evidence or authorize effects.
package reviewcontract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"strings"
)

// Version is the current review assessment contract version.
const Version = 1

// RuleID is a closed identifier from the stable review rule registry.
type RuleID string

// RuleAcceptanceViolation and the other constants are the stable v1 rule IDs.
const (
	RuleAcceptanceViolation RuleID = "acceptance_violation"
	RuleCorrectness         RuleID = "correctness"
	RuleRegression          RuleID = "regression"
	RuleSecurityIntegrity   RuleID = "security_data_integrity"
	RuleAPIArchitecture     RuleID = "api_architecture_contract"
	RuleEssentialTests      RuleID = "essential_test_coverage"
	RuleMandatoryProject    RuleID = "mandatory_project_rule"
)

// SupportedRule reports whether id belongs to the fixed v1 rule registry.
func SupportedRule(id RuleID) bool {
	switch id {
	case RuleAcceptanceViolation, RuleCorrectness, RuleRegression,
		RuleSecurityIntegrity, RuleAPIArchitecture, RuleEssentialTests,
		RuleMandatoryProject:
		return true
	default:
		return false
	}
}

// PolicySourceKind identifies an owner-controlled source for effective policy.
type PolicySourceKind string

// PolicySourceOwnerConfig and PolicySourceProtectedRef are trusted policy sources.
const (
	PolicySourceOwnerConfig  PolicySourceKind = "owner_config"
	PolicySourceProtectedRef PolicySourceKind = "protected_owner_ref"
)

// Obligation describes the kind of requirement a finding evaluates.
type Obligation string

// ObligationAcceptance and the other constants are the supported obligation classes.
const (
	ObligationAcceptance   Obligation = "mandatory_acceptance"
	ObligationProtected    Obligation = "protected_invariant"
	ObligationProjectRule  Obligation = "mandatory_project_rule"
	ObligationContract     Obligation = "ordinary_contract"
	ObligationOptionalGoal Obligation = "optional_goal"
	ObligationDisputed     Obligation = "disputed"
)

// Consequence is a descriptive impact class with no authority semantics.
type Consequence string

// ConsequenceS0 through ConsequenceS4 are descriptive consequence values only.
const (
	ConsequenceS0 Consequence = "S0"
	ConsequenceS1 Consequence = "S1"
	ConsequenceS2 Consequence = "S2"
	ConsequenceS3 Consequence = "S3"
	ConsequenceS4 Consequence = "S4"
)

// Reachability describes whether the reported path applies to supported behavior.
type Reachability string

// ReachSupported and the other constants are the v1 reachability values.
const (
	ReachSupported      Reachability = "supported"
	ReachMalformedInput Reachability = "validation_boundary"
	ReachExcluded       Reachability = "excluded_proven"
	ReachUnknown        Reachability = "unknown"
)

// EvidenceStrength describes the evidence available for one semantic claim.
type EvidenceStrength string

// EvidenceUnsupported and the other constants are the v1 evidence-strength values.
const (
	EvidenceUnsupported        EvidenceStrength = "unsupported_assertion"
	EvidenceAnchoredIncomplete EvidenceStrength = "anchored_incomplete"
	EvidenceCurrentStatic      EvidenceStrength = "current_tree_static_witness"
	EvidencePairedRegression   EvidenceStrength = "paired_static_trusted"
	EvidenceTrustedObservation EvidenceStrength = "trusted_observation"
	EvidenceIncomparable       EvidenceStrength = "incomparable"
)

// Urgency describes the event or time boundary for a finding.
type Urgency string

// UrgencyNone and the other constants are the v1 urgency values.
const (
	UrgencyNone             Urgency = "none"
	UrgencyBeforeAcceptance Urgency = "before_acceptance"
	UrgencyBeforeEvent      Urgency = "before_named_event"
	UrgencyActiveExposure   Urgency = "active_exposure"
)

// Deferrability describes whether owner policy permits postponing an obligation.
type Deferrability string

// DeferralForbidden and the other constants are the v1 deferrability values.
const (
	DeferralForbidden  Deferrability = "forbidden"
	DeferralAllowed    Deferrability = "allowed_by_policy"
	DeferralUnresolved Deferrability = "unresolved"
)

// Attention is an owner-attention proposal independent of consequence.
type Attention string

// AttentionNone and the other constants are the v1 attention values.
const (
	AttentionNone    Attention = "none"
	AttentionGrouped Attention = "grouped"
	AttentionUrgent  Attention = "urgent"
)

// ApprovalDisposition records whether a finding blocks, advises, or holds review.
type ApprovalDisposition string

// ApprovalBlocking and the other constants are the v1 approval dispositions.
const (
	ApprovalBlocking ApprovalDisposition = "blocking"
	ApprovalAdvisory ApprovalDisposition = "advisory"
	ApprovalHold     ApprovalDisposition = "hold"
)

// RepairAuthority records a proposed repair boundary, independently of disposition.
type RepairAuthority string

// RepairNone and the other constants are the v1 repair authorization values.
const (
	RepairNone        RepairAuthority = "none"
	RepairBounded     RepairAuthority = "bounded_local"
	RepairLateBounded RepairAuthority = "late_bounded_local"
)

// Completion distinguishes a completed assessment from an incomplete or failed one.
type Completion string

// CompletionComplete and the other constants are the v1 completion values.
const (
	CompletionComplete     Completion = "complete"
	CompletionIncomplete   Completion = "incomplete"
	CompletionFailed       Completion = "failed"
	CompletionUnverifiable Completion = "unverifiable"
)

// Consistency describes whether evidence identities and comparisons agree.
type Consistency string

// ConsistencyChecked and the other constants are the v1 consistency values.
const (
	ConsistencyChecked   Consistency = "checked"
	ConsistencyUncertain Consistency = "uncertain"
	ConsistencyMismatch  Consistency = "mismatch"
)

// CoverageStatus records whether a required review unit was checked.
type CoverageStatus string

// CoverageChecked and the other constants are the v1 coverage values.
const (
	CoverageChecked CoverageStatus = "checked"
	CoverageGap     CoverageStatus = "gap"
	CoverageUnknown CoverageStatus = "unknown"
)

// EvidenceKind identifies a pinned source span or trusted producer receipt.
type EvidenceKind string

// EvidenceSourceSpan and EvidenceReceipt identify the v1 evidence forms.
const (
	EvidenceSourceSpan EvidenceKind = "pinned_source_span"
	EvidenceReceipt    EvidenceKind = "trusted_producer_receipt"
)

// EvidenceRole describes how a reference supports a finding.
type EvidenceRole string

// EvidenceEntry and the other constants are the v1 evidence roles.
const (
	EvidenceEntry   EvidenceRole = "entry"
	EvidenceBranch  EvidenceRole = "branch"
	EvidenceOutput  EvidenceRole = "output"
	EvidenceFixture EvidenceRole = "fixture"
	EvidenceGuard   EvidenceRole = "guard"
	EvidenceImpact  EvidenceRole = "impact"
	EvidenceRepair  EvidenceRole = "repair"
	EvidenceOther   EvidenceRole = "other"
)

// ComparisonKind identifies a supported regression comparison protocol.
type ComparisonKind string

// ComparisonStaticPair and ComparisonTrustedPair identify the v1 paired
// regression witnesses. Static pairs use pinned tree spans and comparison
// digests; trusted pairs additionally require a producer receipt.
const (
	ComparisonStaticPair  ComparisonKind = "paired_static"
	ComparisonTrustedPair ComparisonKind = "trusted_observation_pair"
)

// PriorTransition records how a server-issued earlier finding is treated.
type PriorTransition string

// PriorRetained and the other constants are the v1 prior-finding transitions.
const (
	PriorRetained PriorTransition = "retained"
	PriorResolved PriorTransition = "resolved"
	PriorReopened PriorTransition = "reopened"
	PriorHeld     PriorTransition = "held"
	PriorAdvisory PriorTransition = "advisory"
	PriorDeferred PriorTransition = "deferred"
)

// FindingOrigin describes when a finding was first discovered.
type FindingOrigin string

// OriginFirstPass and the other constants are the v1 finding origins.
const (
	OriginFirstPass          FindingOrigin = "first_pass"
	OriginLateDiscovery      FindingOrigin = "late_discovery"
	OriginDemonstratedRepeat FindingOrigin = "demonstrated_recurrence"
	OriginUnknown            FindingOrigin = "unknown_origin"
)

// Policy is resolved from owner-controlled configuration outside the proposed
// PR. Digest is SHA-256 over the compact JSON encoding of this exact typed
// value; slice order is significant and maps are intentionally absent.
// Policy contains the owner-controlled rulebook and its bounded authorities.
type Policy struct {
	Version             int                `json:"version"`
	OwnerID             string             `json:"ownerId"`
	Revision            string             `json:"revision"`
	SourceKind          PolicySourceKind   `json:"sourceKind"`
	SourceID            string             `json:"sourceId"`
	TaskClass           string             `json:"taskClass"`
	Rules               []RuleDefinition   `json:"rules"`
	Acceptance          []AcceptanceClause `json:"acceptance"`
	SupportedInputs     []PolicyEntry      `json:"supportedInputs"`
	ExcludedInputs      []PolicyEntry      `json:"excludedInputs"`
	ProtectedInvariants []PolicyEntry      `json:"protectedInvariants"`
	MandatoryRules      []PolicyEntry      `json:"mandatoryRules"`
	EvidenceProducers   []EvidenceProducer `json:"evidenceProducers"`
	RepairBoundaries    []RepairBoundary   `json:"repairBoundaries"`
	Deferrals           []DeferralPolicy   `json:"deferrals"`
	AttentionRules      []AttentionRule    `json:"attentionRules"`
	PerPRAllowances     Allowances         `json:"perPrAllowances"`
}

// RuleDefinition selects a stable rule and supplies its owner-authored scope.
type RuleDefinition struct {
	ID          RuleID `json:"id"`
	Description string `json:"description"`
}

// PolicyEntry is a hash-pinned owner rule, invariant, or input boundary.
type PolicyEntry struct {
	ID         string   `json:"id"`
	Text       string   `json:"text"`
	TextSHA256 string   `json:"textSha256"`
	RuleIDs    []RuleID `json:"ruleIds,omitempty"`
}

// AcceptanceClause pins exact mandatory task acceptance text.
type AcceptanceClause struct {
	ID         string `json:"id"`
	Text       string `json:"text"`
	TextSHA256 string `json:"textSha256"`
}

// EvidenceProducer enumerates a trusted producer allowed by policy.
type EvidenceProducer struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
}

// RepairBoundary is an owner-enumerated local repair class. Per-PR limits are
// policy values; this contract does not supply defaults or infer permission.
// RepairBoundary bounds an owner-authorized local repair proposal.
type RepairBoundary struct {
	ID              string   `json:"id"`
	RuleIDs         []RuleID `json:"ruleIds"`
	PathPatterns    []string `json:"pathPatterns"`
	MaxFiles        int      `json:"maxFiles"`
	MaxChangedLines int      `json:"maxChangedLines"`
	Verification    string   `json:"verification"`
	ForbiddenScopes []string `json:"forbiddenScopes"`
}

// RepairScope is the concrete proposed path and line budget within a boundary.
type RepairScope struct {
	Files        []string `json:"files"`
	ChangedLines int      `json:"changedLines"`
}

// DeferralPolicy specifies owner-approved conditions for deferring an obligation.
type DeferralPolicy struct {
	ID              string   `json:"id"`
	RuleIDs         []RuleID `json:"ruleIds"`
	Predicate       string   `json:"predicate"`
	Containment     string   `json:"containment"`
	ExpiryEvent     string   `json:"expiryEvent"`
	AccountableRole string   `json:"accountableRole"`
}

// AttentionRule specifies when a finding may request owner attention.
type AttentionRule struct {
	ID               string    `json:"id"`
	RuleIDs          []RuleID  `json:"ruleIds"`
	Trigger          string    `json:"trigger"`
	RequiredEvidence []string  `json:"requiredEvidence"`
	AccountableRole  string    `json:"accountableRole"`
	Level            Attention `json:"level"`
}

// AttentionEvidenceSourceSpan and AttentionEvidenceReceipt are attention evidence kinds.
const (
	AttentionEvidenceSourceSpan = "pinned_source_span"
	AttentionEvidenceReceipt    = "trusted_producer_receipt"
)

// Allowances holds optional owner-configured per-PR metadata. The v1 reference
// validator enforces only LateRepairFindingIDs, within one assessment. Other
// fields are reserved until the submission boundary supplies the required PR
// identity, durable counters, or raw request bytes.
type Allowances struct {
	PacketObligations    *int `json:"packetObligations,omitempty"`
	InitialPackets       *int `json:"initialPackets,omitempty"`       // Reserved until server-owned PR packet accounting is available.
	InitialFindings      *int `json:"initialFindings,omitempty"`      // Reserved until server-owned PR finding accounting is available.
	LateRepairPackets    *int `json:"lateRepairPackets,omitempty"`    // Reserved until server-owned PR packet accounting is available.
	LateRepairFindingIDs *int `json:"lateRepairFindingIds,omitempty"` // Enforced per assessment by the v1 reference validator.
	PacketSize           *int `json:"packetSize,omitempty"`           // Reserved until the submission boundary can measure raw request bytes.
}

// PolicyPin identifies the owner policy revision and its exact digest.
type PolicyPin struct {
	OwnerID    string           `json:"ownerId"`
	Revision   string           `json:"revision"`
	SourceKind PolicySourceKind `json:"sourceKind" enum:"owner_config,protected_owner_ref"`
	SourceID   string           `json:"sourceId"`
	Digest     string           `json:"digest"`
}

// Pin validates p and computes its immutable policy identity.
func (p Policy) Pin() (PolicyPin, error) {
	if err := p.Validate(); err != nil {
		return PolicyPin{}, err
	}
	encoded, err := json.Marshal(p)
	if err != nil {
		return PolicyPin{}, fmt.Errorf("encode policy: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return PolicyPin{
		OwnerID: p.OwnerID, Revision: p.Revision, SourceKind: p.SourceKind,
		SourceID: p.SourceID, Digest: "sha256:" + hex.EncodeToString(sum[:]),
	}, nil
}

// TextDigest returns the SHA-256 digest of text using the contract format.
func TextDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SnapshotDigest returns the SHA-256 digest of an ordered acceptance snapshot.
func SnapshotDigest(clauses []AcceptanceClause) (string, error) {
	encoded, err := json.Marshal(clauses)
	if err != nil {
		return "", fmt.Errorf("encode acceptance snapshot: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// RunMode is selected by the server before a review run starts.
type RunMode string

// RunModeLegacy and RunModeStrict are the supported server-selected modes.
const (
	RunModeLegacy RunMode = "legacy"
	RunModeStrict RunMode = "strict"
)

// QualificationProfile selects the server-owned evidence threshold for a
// strict full review. Empty values from persisted pre-profile runs retain the
// original receipt-qualified behavior.
type QualificationProfile string

const (
	// QualificationProfileReceiptQualified requires trusted receipts for every coverage unit and semantic finding.
	QualificationProfileReceiptQualified QualificationProfile = "receipt_qualified"
	// QualificationProfileStructuralOnly accepts structurally verified reviewer findings without a semantic receipt.
	QualificationProfileStructuralOnly QualificationProfile = "structural_only"
)

// EffectiveQualificationProfile preserves the original receipt-qualified
// semantics for authorities written before qualification profiles existed.
func EffectiveQualificationProfile(profile QualificationProfile) QualificationProfile {
	if profile == "" {
		return QualificationProfileReceiptQualified
	}
	return profile
}

// ValidQualificationProfile reports whether profile is a supported strict
// full-review qualification profile.
func ValidQualificationProfile(profile QualificationProfile) bool {
	switch EffectiveQualificationProfile(profile) {
	case QualificationProfileReceiptQualified, QualificationProfileStructuralOnly:
		return true
	default:
		return false
	}
}

// DeterministicReceiptRequirement pins the daemon-owned producer and exact
// coverage units whose independently verified receipts are mandatory in a
// structural-only review. New runs carry none (CI is a merge gate, not a review
// gate); the field remains so already-pinned runs keep their original contract.
type DeterministicReceiptRequirement struct {
	ProducerID   string   `json:"producerId"`
	ProducerKind string   `json:"producerKind"`
	Coverage     []string `json:"coverage"`
}

// RunAuthority is populated by the server before launch. It is deliberately
// absent from the submitted JSON: clients cannot select strictness or replace
// the effective owner policy.
// RunAuthority is server-issued context used to validate a submitted assessment.
type RunAuthority struct {
	Mode                        RunMode                           `json:"mode"`
	RunID                       string                            `json:"runId"`
	TargetSHA                   string                            `json:"targetSha"`
	Policy                      Policy                            `json:"policy"`
	Acceptance                  []AcceptanceClause                `json:"acceptance"`
	PlanDigest                  string                            `json:"planDigest"`
	QualificationProfile        QualificationProfile              `json:"qualificationProfile,omitempty"`
	RequiredReceiptRequirements []DeterministicReceiptRequirement `json:"requiredReceiptRequirements,omitempty"`
	RequiredCoverage            []string                          `json:"requiredCoverage"`
	PriorFindings               []PriorFindingAuthority           `json:"priorFindings"`
}

// AssessmentContext is the server-issued, reviewer-visible subset of a strict
// run authority. It contains references the reviewer must echo in Assessment;
// it is never accepted as authority from a submission.
type AssessmentContext struct {
	Version                     int                               `json:"version"`
	RunID                       string                            `json:"runId"`
	TargetSHA                   string                            `json:"targetSha"`
	Policy                      PolicyPin                         `json:"policy"`
	PolicyDefinition            Policy                            `json:"policyDefinition"`
	Acceptance                  []AcceptanceClause                `json:"acceptance"`
	AcceptanceDigest            string                            `json:"acceptanceDigest"`
	PlanDigest                  string                            `json:"planDigest"`
	QualificationProfile        QualificationProfile              `json:"qualificationProfile"`
	RequiredReceiptRequirements []DeterministicReceiptRequirement `json:"requiredReceiptRequirements"`
	RequiredCoverage            []string                          `json:"requiredCoverage"`
	PriorFindings               []PriorFindingAuthority           `json:"priorFindings"`
}

// ReviewerContext produces the values a reviewer needs to construct a strict
// assessment, after checking that the stored server authority is coherent.
func (a RunAuthority) ReviewerContext() (AssessmentContext, error) {
	if a.Mode != RunModeStrict || strings.TrimSpace(a.RunID) == "" || !validObjectID(a.TargetSHA) || !validDigest(a.PlanDigest) {
		return AssessmentContext{}, invalid(CodeAuthorityMismatch, "run", "strict run id, head, and plan digest are required")
	}
	if err := a.Policy.Validate(); err != nil {
		return AssessmentContext{}, err
	}
	if !reflect.DeepEqual(a.Acceptance, a.Policy.Acceptance) {
		return AssessmentContext{}, invalid(CodeAuthorityMismatch, "run.acceptance", "task acceptance differs from the server-pinned policy")
	}
	pin, err := a.Policy.Pin()
	if err != nil {
		return AssessmentContext{}, err
	}
	acceptanceDigest, err := SnapshotDigest(a.Acceptance)
	if err != nil {
		return AssessmentContext{}, err
	}
	if len(a.RequiredCoverage) == 0 {
		return AssessmentContext{}, invalid(CodeAuthorityMismatch, "run.requiredCoverage", "strict run requires at least one coverage unit")
	}
	profile := EffectiveQualificationProfile(a.QualificationProfile)
	if !ValidQualificationProfile(profile) {
		return AssessmentContext{}, invalid(CodeAuthorityMismatch, "run.qualificationProfile", "unknown strict qualification profile")
	}
	if err := validateRequiredReceiptRequirements(a, profile); err != nil {
		return AssessmentContext{}, err
	}
	receiptRequirements := make([]DeterministicReceiptRequirement, len(a.RequiredReceiptRequirements))
	for i, requirement := range a.RequiredReceiptRequirements {
		receiptRequirements[i] = requirement
		receiptRequirements[i].Coverage = append([]string(nil), requirement.Coverage...)
	}
	return AssessmentContext{
		Version: Version, RunID: a.RunID, TargetSHA: a.TargetSHA, Policy: pin, PolicyDefinition: a.Policy,
		Acceptance: append([]AcceptanceClause{}, a.Acceptance...), AcceptanceDigest: acceptanceDigest,
		PlanDigest: a.PlanDigest, RequiredCoverage: append([]string{}, a.RequiredCoverage...),
		QualificationProfile: profile, RequiredReceiptRequirements: receiptRequirements,
		PriorFindings: append([]PriorFindingAuthority{}, a.PriorFindings...),
	}, nil
}

func validateRequiredReceiptRequirements(authority RunAuthority, profile QualificationProfile) error {
	if profile == QualificationProfileReceiptQualified {
		if len(authority.RequiredReceiptRequirements) != 0 {
			return invalid(CodeAuthorityMismatch, "run.requiredReceiptRequirements", "deterministic receipt requirements are valid only for structural-only qualification")
		}
		return nil
	}
	// Zero requirements is valid: CI/check receipts are a merge gate, not a
	// review prerequisite. Runs pinned before this change keep their non-empty
	// requirements and are validated (and enforced) exactly as before.
	requiredCoverage := make(map[string]bool, len(authority.RequiredCoverage))
	for _, id := range authority.RequiredCoverage {
		requiredCoverage[id] = true
	}
	producerKinds := make(map[string]string, len(authority.Policy.EvidenceProducers))
	for _, producer := range authority.Policy.EvidenceProducers {
		producerKinds[producer.ID] = producer.Kind
	}
	seenProducers := map[string]bool{}
	seenCoverage := map[string]bool{}
	for i, requirement := range authority.RequiredReceiptRequirements {
		field := fmt.Sprintf("run.requiredReceiptRequirements[%d]", i)
		if requirement.ProducerID == "" || requirement.ProducerKind == "" || producerKinds[requirement.ProducerID] != requirement.ProducerKind || len(requirement.Coverage) == 0 {
			return invalid(CodeAuthorityMismatch, field, "deterministic receipt requirement must match a policy producer and cover at least one unit")
		}
		if seenProducers[requirement.ProducerID] {
			return invalid(CodeAuthorityMismatch, field+".producerId", "deterministic receipt producer must be listed once")
		}
		seenProducers[requirement.ProducerID] = true
		for _, id := range requirement.Coverage {
			if id == "" || !requiredCoverage[id] || seenCoverage[id] {
				return invalid(CodeAuthorityMismatch, field+".coverage", "deterministic receipt coverage must be unique and part of required coverage")
			}
			seenCoverage[id] = true
		}
	}
	return nil
}

// PriorFindingAuthority identifies an earlier finding and its trusted disposition.
type PriorFindingAuthority struct {
	ID          string              `json:"id"`
	Disposition ApprovalDisposition `json:"disposition"`
	RuleID      RuleID              `json:"ruleId"`
}

// Submission mirrors the existing single or batch review-submit envelope.
// Its optional assessment is accepted only when the server selected strict
// mode for the referenced run.
type Submission struct {
	RunID          string              `json:"runId,omitempty"`
	Verdict        string              `json:"verdict,omitempty"`
	Event          string              `json:"event,omitempty"`
	Body           string              `json:"body,omitempty"`
	GithubReviewID string              `json:"githubReviewId,omitempty"`
	Comments       []SubmissionComment `json:"comments,omitempty"`
	Assessment     *Assessment         `json:"assessment,omitempty"`
	Reviews        []Submission        `json:"reviews,omitempty"`
}

// SubmissionComment mirrors one existing inline comment in a review-submit item.
type SubmissionComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// Assessment is a versioned review result pinned to its run and target head.
type Assessment struct {
	Version          int                 `json:"version"`
	RunID            string              `json:"runId"`
	TargetSHA        string              `json:"targetSha"`
	Policy           PolicyPin           `json:"policy"`
	Acceptance       []AcceptanceClause  `json:"acceptance"`
	AcceptanceDigest string              `json:"acceptanceDigest"`
	PlanDigest       string              `json:"planDigest"`
	Completion       Completion          `json:"completion" enum:"complete,incomplete,failed,unverifiable"`
	Consistency      Consistency         `json:"consistency" enum:"checked,uncertain,mismatch"`
	Coverage         []CoverageUnit      `json:"coverage"`
	Evidence         []EvidenceReference `json:"evidence"`
	Prior            []PriorFinding      `json:"prior"`
	Findings         []Finding           `json:"findings"`
	Uncertainty      []string            `json:"uncertainty,omitempty"`
}

// UnmarshalJSON closes the assessment schema, including all nested objects.
// The surrounding legacy submit envelope remains forward-compatible, while a
// typed assessment cannot silently lose misspelled or unsupported fields.
func (a *Assessment) UnmarshalJSON(data []byte) error {
	type assessmentJSON Assessment
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var decoded assessmentJSON
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("decode review assessment: %s", DecodeHint(err))
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			return errors.New("decode review assessment: multiple JSON values")
		}
		return fmt.Errorf("decode review assessment: %w", err)
	}
	*a = Assessment(decoded)
	return nil
}

// CoverageUnit records review coverage and its evidence or gap reason.
type CoverageUnit struct {
	ID          string         `json:"id"`
	Status      CoverageStatus `json:"status" enum:"checked,gap,unknown"`
	EvidenceIDs []string       `json:"evidenceIds,omitempty"`
	Reason      string         `json:"reason,omitempty"`
}

// PriorFinding records the transition and evidence for a server-issued finding ID.
type PriorFinding struct {
	ID                string          `json:"id"`
	Transition        PriorTransition `json:"transition" enum:"retained,resolved,reopened,held,advisory,deferred"`
	EvidenceIDs       []string        `json:"evidenceIds,omitempty"`
	Reason            string          `json:"reason,omitempty"`
	DeferralPolicyID  string          `json:"deferralPolicyId,omitempty"`
	DeferralPredicate string          `json:"deferralPredicate,omitempty"`
	Containment       string          `json:"containment,omitempty"`
	DeferralExpiry    string          `json:"deferralExpiry,omitempty"`
	AccountableRole   string          `json:"accountableRole,omitempty"`
}

// Finding keeps approval, repair, attention, impact, reach, and evidence decisions separate.
type Finding struct {
	ID                  string              `json:"id"`
	RuleID              RuleID              `json:"ruleId" enum:"acceptance_violation,correctness,regression,security_data_integrity,api_architecture_contract,essential_test_coverage,mandatory_project_rule"`
	PolicyEntryID       string              `json:"policyEntryId,omitempty"`
	AcceptanceClauseID  string              `json:"acceptanceClauseId,omitempty"`
	CoverageUnitID      string              `json:"coverageUnitId"`
	PriorID             string              `json:"priorId,omitempty"`
	Origin              FindingOrigin       `json:"origin" enum:"first_pass,late_discovery,demonstrated_recurrence,unknown_origin"`
	Disposition         ApprovalDisposition `json:"disposition" enum:"blocking,advisory,hold"`
	RepairAuthorization RepairAuthority     `json:"repairAuthorization" enum:"none,bounded_local,late_bounded_local"`
	RepairBoundaryID    string              `json:"repairBoundaryId,omitempty"`
	RepairScope         *RepairScope        `json:"repairScope,omitempty"`
	OwnerAttention      Attention           `json:"ownerAttention" enum:"none,grouped,urgent"`
	AttentionRuleID     string              `json:"attentionRuleId,omitempty"`
	Obligation          Obligation          `json:"obligation" enum:"mandatory_acceptance,protected_invariant,mandatory_project_rule,ordinary_contract,optional_goal,disputed"`
	Consequence         Consequence         `json:"consequence" enum:"S0,S1,S2,S3,S4"`
	Reachability        Reachability        `json:"reachability" enum:"supported,validation_boundary,excluded_proven,unknown"`
	EvidenceStrength    EvidenceStrength    `json:"evidenceStrength" enum:"unsupported_assertion,anchored_incomplete,current_tree_static_witness,paired_static_trusted,trusted_observation,incomparable"`
	Urgency             Urgency             `json:"urgency" enum:"none,before_acceptance,before_named_event,active_exposure"`
	Deferrability       Deferrability       `json:"deferrability" enum:"forbidden,allowed_by_policy,unresolved"`
	DeferralPolicyID    string              `json:"deferralPolicyId,omitempty"`
	DeferralPredicate   string              `json:"deferralPredicate,omitempty"`
	Containment         string              `json:"containment,omitempty"`
	DeferralExpiry      string              `json:"deferralExpiry,omitempty"`
	AccountableRole     string              `json:"accountableRole,omitempty"`
	Claim               SemanticClaim       `json:"claim"`
	EvidenceIDs         []string            `json:"evidenceIds"`
	Comparison          *ComparisonEvidence `json:"comparison,omitempty"`
}

// SemanticClaim carries reviewer judgment. EvidenceReference carries the
// mechanically checkable object and receipt coordinates; neither proves the
// semantic claim by itself.
// SemanticClaim contains reviewer judgments that cannot be established by hashes alone.
type SemanticClaim struct {
	Title                 string `json:"title"`
	Trigger               string `json:"trigger,omitempty"`
	Preconditions         string `json:"preconditions,omitempty"`
	Expected              string `json:"expected,omitempty"`
	Oracle                string `json:"oracle,omitempty"`
	Actual                string `json:"actual,omitempty"`
	Impact                string `json:"impact,omitempty"`
	Affected              string `json:"affected,omitempty"`
	ConsideredGuards      string `json:"consideredGuards,omitempty"`
	WhyDeferralFails      string `json:"whyDeferralFails,omitempty"`
	ProposedRepair        string `json:"proposedRepair,omitempty"`
	RepairBoundary        string `json:"repairBoundary,omitempty"`
	Verification          string `json:"verification,omitempty"`
	UncertaintyReason     string `json:"uncertaintyReason,omitempty"`
	DeferralApplicability string `json:"deferralApplicability,omitempty"`
}

// EvidenceReference points to exact source coordinates or a trusted producer receipt.
type EvidenceReference struct {
	ID            string       `json:"id"`
	Kind          EvidenceKind `json:"kind" enum:"pinned_source_span,trusted_producer_receipt"`
	Role          EvidenceRole `json:"role" enum:"entry,branch,output,fixture,guard,impact,repair,other"`
	HeadSHA       string       `json:"headSha,omitempty"`
	Path          string       `json:"path,omitempty"`
	BlobSHA       string       `json:"blobSha,omitempty"`
	StartLine     int          `json:"startLine,omitempty"`
	EndLine       int          `json:"endLine,omitempty"`
	ContentSHA256 string       `json:"contentSha256,omitempty"`
	ProducerID    string       `json:"producerId,omitempty"`
	ReceiptSHA256 string       `json:"receiptSha256,omitempty"`
	SubjectSHA256 string       `json:"subjectSha256,omitempty"`
}

// ComparisonEvidence binds a regression claim to comparable baseline and target inputs.
type ComparisonEvidence struct {
	Kind              ComparisonKind `json:"kind" enum:"paired_static,trusted_observation_pair"`
	BaselineSHA       string         `json:"baselineSha"`
	TargetSHA         string         `json:"targetSha"`
	InputSHA256       string         `json:"inputSha256"`
	OracleSHA256      string         `json:"oracleSha256"`
	FixtureSHA256     string         `json:"fixtureSha256"`
	EnvironmentSHA256 string         `json:"environmentSha256"`
	ProducerID        string         `json:"producerId,omitempty"`
	ReceiptSHA256     string         `json:"receiptSha256,omitempty"`
}

// ValidationCode is a stable category for contract validation failures.
type ValidationCode string

// CodeInvalidPolicy and the other constants identify structural validation errors.
const (
	CodeInvalidPolicy         ValidationCode = "invalid_policy"
	CodeInvalidSchema         ValidationCode = "invalid_schema"
	CodeUnknownRule           ValidationCode = "unknown_rule"
	CodeMissingRule           ValidationCode = "missing_rule"
	CodeMissingEvidence       ValidationCode = "missing_evidence"
	CodeInvalidClassification ValidationCode = "invalid_classification"
	CodeAuthorityMismatch     ValidationCode = "authority_mismatch"
	CodeIncomplete            ValidationCode = "incomplete"
	CodeInvalidReference      ValidationCode = "invalid_reference"
)

// ValidationError reports a machine-readable contract validation failure.
type ValidationError struct {
	Code  ValidationCode
	Field string
	Why   string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return fmt.Sprintf("review contract %s: %s", e.Code, e.Why)
	}
	return fmt.Sprintf("review contract %s at %s: %s", e.Code, e.Field, e.Why)
}

func invalid(code ValidationCode, field, why string) error {
	return &ValidationError{Code: code, Field: field, Why: why}
}

// ErrorCode returns the typed validation code in err, if present.
func ErrorCode(err error) ValidationCode {
	var validationErr *ValidationError
	if errors.As(err, &validationErr) {
		return validationErr.Code
	}
	return ""
}

// Validate checks policy structure and owner authority references.
func (p Policy) Validate() error {
	if p.Version != Version || strings.TrimSpace(p.OwnerID) == "" || strings.TrimSpace(p.Revision) == "" || strings.TrimSpace(p.SourceID) == "" || strings.TrimSpace(p.TaskClass) == "" {
		return invalid(CodeInvalidPolicy, "policy", "version, owner, revision, source, and task class are required")
	}
	if p.SourceKind != PolicySourceOwnerConfig && p.SourceKind != PolicySourceProtectedRef {
		return invalid(CodeInvalidPolicy, "policy.sourceKind", "policy must come from owner-controlled configuration or a protected owner ref")
	}
	if len(p.Rules) == 0 {
		return invalid(CodeMissingRule, "policy.rules", "at least one supported rule must be selected by the owner")
	}
	if len(p.Acceptance) == 0 {
		return invalid(CodeInvalidPolicy, "policy.acceptance", "the policy must pin at least one mandatory acceptance clause")
	}
	rules := make(map[RuleID]struct{}, len(p.Rules))
	for i, rule := range p.Rules {
		if !SupportedRule(rule.ID) {
			return invalid(CodeUnknownRule, fmt.Sprintf("policy.rules[%d].id", i), "rule id is not in the version 1 registry")
		}
		if _, exists := rules[rule.ID]; exists {
			return invalid(CodeInvalidPolicy, fmt.Sprintf("policy.rules[%d].id", i), "duplicate rule id")
		}
		if strings.TrimSpace(rule.Description) == "" {
			return invalid(CodeInvalidPolicy, fmt.Sprintf("policy.rules[%d].description", i), "owner description is required")
		}
		rules[rule.ID] = struct{}{}
	}
	if _, ok := rules[RuleAcceptanceViolation]; !ok {
		return invalid(CodeMissingRule, "policy.rules", "mandatory acceptance clauses require the acceptance-violation rule")
	}
	if err := validateAcceptanceClauses(p.Acceptance); err != nil {
		return err
	}
	if err := validateEntries("supportedInputs", p.SupportedInputs, rules, false); err != nil {
		return err
	}
	if err := validateEntries("excludedInputs", p.ExcludedInputs, rules, false); err != nil {
		return err
	}
	if err := validateEntries("protectedInvariants", p.ProtectedInvariants, rules, true); err != nil {
		return err
	}
	if err := validateEntries("mandatoryRules", p.MandatoryRules, rules, true); err != nil {
		return err
	}
	for i, entry := range p.MandatoryRules {
		hasMandatoryProjectRule := false
		for _, id := range entry.RuleIDs {
			if id == RuleMandatoryProject {
				hasMandatoryProjectRule = true
				break
			}
		}
		if !hasMandatoryProjectRule {
			return invalid(CodeInvalidPolicy, fmt.Sprintf("mandatoryRules[%d].ruleIds", i), "mandatory rule entries must include the mandatory-project rule")
		}
	}
	producers := map[string]struct{}{}
	for i, producer := range p.EvidenceProducers {
		if producer.ID == "" || producer.Kind == "" || producer.Description == "" {
			return invalid(CodeInvalidPolicy, fmt.Sprintf("evidenceProducers[%d]", i), "producer id, kind, and description are required")
		}
		if _, exists := producers[producer.ID]; exists {
			return invalid(CodeInvalidPolicy, fmt.Sprintf("evidenceProducers[%d].id", i), "duplicate evidence producer")
		}
		producers[producer.ID] = struct{}{}
	}
	if err := validateRepairBoundaries(p.RepairBoundaries, rules); err != nil {
		return err
	}
	if err := validateDeferrals(p.Deferrals, rules); err != nil {
		return err
	}
	if err := validateAttentionRules(p.AttentionRules, rules); err != nil {
		return err
	}
	for _, allowance := range []*int{
		p.PerPRAllowances.InitialPackets, p.PerPRAllowances.InitialFindings,
		p.PerPRAllowances.LateRepairPackets, p.PerPRAllowances.LateRepairFindingIDs,
		p.PerPRAllowances.PacketSize, p.PerPRAllowances.PacketObligations,
	} {
		if allowance != nil && *allowance < 0 {
			return invalid(CodeInvalidPolicy, "perPrAllowances", "configured allowances must be non-negative")
		}
	}
	return nil
}

func validateEntries(field string, entries []PolicyEntry, rules map[RuleID]struct{}, requireHash bool) error {
	seen := map[string]struct{}{}
	for i, entry := range entries {
		p := fmt.Sprintf("%s[%d]", field, i)
		if strings.TrimSpace(entry.ID) == "" || strings.TrimSpace(entry.Text) == "" {
			return invalid(CodeInvalidPolicy, p, "entry id and exact text are required")
		}
		if _, exists := seen[entry.ID]; exists {
			return invalid(CodeInvalidPolicy, p+".id", "duplicate policy entry id")
		}
		seen[entry.ID] = struct{}{}
		if requireHash && entry.TextSHA256 != TextDigest(entry.Text) {
			return invalid(CodeInvalidPolicy, p+".textSha256", "hash must match the exact owner-approved text")
		}
		for _, id := range entry.RuleIDs {
			if !SupportedRule(id) {
				return invalid(CodeUnknownRule, p+".ruleIds", "rule id is not in the version 1 registry")
			}
			if _, selected := rules[id]; !selected {
				return invalid(CodeInvalidPolicy, p+".ruleIds", "entry refers to a rule not selected by the owner")
			}
		}
	}
	return nil
}

func validateAcceptanceClauses(clauses []AcceptanceClause) error {
	seen := map[string]struct{}{}
	for i, clause := range clauses {
		p := fmt.Sprintf("acceptance[%d]", i)
		if strings.TrimSpace(clause.ID) == "" || strings.TrimSpace(clause.Text) == "" || clause.TextSHA256 != TextDigest(clause.Text) {
			return invalid(CodeInvalidPolicy, p, "clause id, exact text, and matching text hash are required")
		}
		if _, duplicate := seen[clause.ID]; duplicate {
			return invalid(CodeInvalidPolicy, p+".id", "duplicate acceptance clause id")
		}
		seen[clause.ID] = struct{}{}
	}
	return nil
}

func validateRepairBoundaries(boundaries []RepairBoundary, rules map[RuleID]struct{}) error {
	seen := map[string]struct{}{}
	for i, boundary := range boundaries {
		p := fmt.Sprintf("repairBoundaries[%d]", i)
		if boundary.ID == "" || len(boundary.RuleIDs) == 0 || len(boundary.PathPatterns) == 0 || boundary.MaxFiles <= 0 || boundary.MaxChangedLines <= 0 || boundary.Verification == "" {
			return invalid(CodeInvalidPolicy, p, "id, rules, path bounds, file/line limits, and verification are required")
		}
		if _, exists := seen[boundary.ID]; exists {
			return invalid(CodeInvalidPolicy, p+".id", "duplicate repair boundary")
		}
		seen[boundary.ID] = struct{}{}
		if err := validateSelectedRules(boundary.RuleIDs, rules, p+".ruleIds"); err != nil {
			return err
		}
		for _, pattern := range boundary.PathPatterns {
			if !safeRepoPath(pattern) {
				return invalid(CodeInvalidPolicy, p+".pathPatterns", "patterns must be non-empty repository-relative paths")
			}
			if _, err := path.Match(pattern, "reviewcontract-sentinel"); err != nil {
				return invalid(CodeInvalidPolicy, p+".pathPatterns", "path pattern is invalid")
			}
		}
		for _, pattern := range boundary.ForbiddenScopes {
			if !safeRepoPath(pattern) {
				return invalid(CodeInvalidPolicy, p+".forbiddenScopes", "patterns must be non-empty repository-relative paths")
			}
			if _, err := path.Match(pattern, "reviewcontract-sentinel"); err != nil {
				return invalid(CodeInvalidPolicy, p+".forbiddenScopes", "path pattern is invalid")
			}
		}
	}
	return nil
}

func validateDeferrals(deferrals []DeferralPolicy, rules map[RuleID]struct{}) error {
	seen := map[string]struct{}{}
	for i, deferral := range deferrals {
		p := fmt.Sprintf("deferrals[%d]", i)
		if deferral.ID == "" || len(deferral.RuleIDs) == 0 || deferral.Predicate == "" || deferral.Containment == "" || deferral.ExpiryEvent == "" || deferral.AccountableRole == "" {
			return invalid(CodeInvalidPolicy, p, "predicate, containment, expiry event, and accountable role are required")
		}
		if _, exists := seen[deferral.ID]; exists {
			return invalid(CodeInvalidPolicy, p+".id", "duplicate deferral policy")
		}
		seen[deferral.ID] = struct{}{}
		if err := validateSelectedRules(deferral.RuleIDs, rules, p+".ruleIds"); err != nil {
			return err
		}
	}
	return nil
}

func validateAttentionRules(attentionRules []AttentionRule, rules map[RuleID]struct{}) error {
	seen := map[string]struct{}{}
	for i, attentionRule := range attentionRules {
		p := fmt.Sprintf("attentionRules[%d]", i)
		if attentionRule.ID == "" || len(attentionRule.RuleIDs) == 0 || attentionRule.Trigger == "" || len(attentionRule.RequiredEvidence) == 0 || attentionRule.AccountableRole == "" || !validAttention(attentionRule.Level) || attentionRule.Level == AttentionNone {
			return invalid(CodeInvalidPolicy, p, "trigger, required evidence, rule ids, non-none level, and accountable role are required")
		}
		for _, required := range attentionRule.RequiredEvidence {
			if required != AttentionEvidenceSourceSpan && required != AttentionEvidenceReceipt {
				return invalid(CodeInvalidPolicy, p+".requiredEvidence", "unknown typed attention evidence requirement")
			}
		}
		if _, exists := seen[attentionRule.ID]; exists {
			return invalid(CodeInvalidPolicy, p+".id", "duplicate attention rule")
		}
		seen[attentionRule.ID] = struct{}{}
		if err := validateSelectedRules(attentionRule.RuleIDs, rules, p+".ruleIds"); err != nil {
			return err
		}
	}
	return nil
}

func validateSelectedRules(ids []RuleID, selected map[RuleID]struct{}, field string) error {
	for _, id := range ids {
		if !SupportedRule(id) {
			return invalid(CodeUnknownRule, field, "rule id is not in the version 1 registry")
		}
		if _, ok := selected[id]; !ok {
			return invalid(CodeInvalidPolicy, field, "rule is not selected by the owner")
		}
	}
	return nil
}

func (p Policy) selectedRules() map[RuleID]struct{} {
	selected := make(map[RuleID]struct{}, len(p.Rules))
	for _, rule := range p.Rules {
		selected[rule.ID] = struct{}{}
	}
	return selected
}

func (p Policy) hasAcceptance(id string) bool {
	for _, clause := range p.Acceptance {
		if clause.ID == id {
			return true
		}
	}
	return false
}

func (p Policy) hasEntry(entries []PolicyEntry, id string, rule RuleID) bool {
	for _, entry := range entries {
		if entry.ID != id {
			continue
		}
		for _, entryRule := range entry.RuleIDs {
			if entryRule == rule {
				return true
			}
		}
	}
	return false
}

func (p Policy) findRepairBoundary(id string, rule RuleID) *RepairBoundary {
	for _, boundary := range p.RepairBoundaries {
		if boundary.ID == id && containsRule(boundary.RuleIDs, rule) {
			return &boundary
		}
	}
	return nil
}

func validateRepairScope(boundary *RepairBoundary, scope *RepairScope, evidenceIDs []string, refs map[string]EvidenceReference, targetSHA, field string) error {
	if scope == nil || len(scope.Files) == 0 || scope.ChangedLines <= 0 {
		return invalid(CodeMissingEvidence, field, "authorized repair requires concrete files and a positive changed-line estimate")
	}
	if len(scope.Files) > boundary.MaxFiles || scope.ChangedLines > boundary.MaxChangedLines {
		return invalid(CodeAuthorityMismatch, field, "repair scope exceeds owner-configured file or line limits")
	}
	seen := map[string]struct{}{}
	for _, file := range scope.Files {
		if !safeRepoPath(file) {
			return invalid(CodeInvalidReference, field+".files", "repair paths must be normalized repository-relative paths")
		}
		if _, duplicate := seen[file]; duplicate {
			return invalid(CodeInvalidReference, field+".files", "repair paths cannot be duplicated")
		}
		seen[file] = struct{}{}
		allowed := false
		for _, pattern := range boundary.PathPatterns {
			matched, err := path.Match(pattern, file)
			if err != nil {
				return invalid(CodeInvalidPolicy, "policy.repairBoundaries.pathPatterns", "path pattern is invalid")
			}
			allowed = allowed || matched
		}
		if !allowed {
			return invalid(CodeAuthorityMismatch, field+".files", "repair path is outside the owner-enumerated boundary")
		}
		for _, pattern := range boundary.ForbiddenScopes {
			forbidden, err := path.Match(pattern, file)
			if err != nil {
				return invalid(CodeInvalidPolicy, "policy.repairBoundaries.forbiddenScopes", "path pattern is invalid")
			}
			if forbidden {
				return invalid(CodeAuthorityMismatch, field+".files", "repair path overlaps an owner-forbidden scope")
			}
		}
		if !hasSourcePathAtHead(evidenceIDs, refs, EvidenceRepair, targetSHA, file) {
			return invalid(CodeMissingEvidence, field+".files", "each repair path requires a target-pinned repair source span")
		}
	}
	return nil
}

func (p Policy) findDeferral(id string, rule RuleID) *DeferralPolicy {
	for i := range p.Deferrals {
		deferral := &p.Deferrals[i]
		if deferral.ID == id && containsRule(deferral.RuleIDs, rule) {
			return deferral
		}
	}
	return nil
}

// MatchesDeferralTerms reports whether the exact deferral terms are authorized
// for rule by this policy revision.
func (p Policy) MatchesDeferralTerms(id string, rule RuleID, predicate, containment, expiryEvent, accountableRole string) bool {
	deferral := p.findDeferral(id, rule)
	return deferral != nil && deferral.Predicate == predicate && deferral.Containment == containment &&
		deferral.ExpiryEvent == expiryEvent && deferral.AccountableRole == accountableRole
}

func (p Policy) attentionRule(id string, rule RuleID, level Attention) *AttentionRule {
	for _, rulePolicy := range p.AttentionRules {
		if rulePolicy.ID == id && rulePolicy.Level == level && containsRule(rulePolicy.RuleIDs, rule) {
			return &rulePolicy
		}
	}
	return nil
}

func containsRule(ids []RuleID, target RuleID) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

// ValidateAssessment checks an assessment against server-issued run authority.
func ValidateAssessment(authority RunAuthority, assessment *Assessment) error {
	return validateAssessment(authority, assessment, false)
}

// ValidateFullAssessment validates proposals for the full ledger reducer only.
// The reducer must still verify prior obligations and covered regression baselines
// before granting ordinary repair authority outside the first pass.
func ValidateFullAssessment(authority RunAuthority, assessment *Assessment) error {
	return validateAssessment(authority, assessment, true)
}

func validateAssessment(authority RunAuthority, assessment *Assessment, full bool) error {
	if authority.Mode != RunModeLegacy && authority.Mode != RunModeStrict {
		return invalid(CodeAuthorityMismatch, "run.mode", "mode must be selected by the server before launch")
	}
	if assessment == nil {
		if authority.Mode == RunModeStrict {
			return invalid(CodeIncomplete, "assessment", "strict run requires a version 1 assessment; legacy fallback is not allowed")
		}
		return nil
	}
	if authority.Mode != RunModeStrict {
		return invalid(CodeAuthorityMismatch, "assessment", "a full assessment is accepted only for a server-selected strict run")
	}
	if _, err := authority.ReviewerContext(); err != nil {
		return err
	}
	if err := authority.Policy.Validate(); err != nil {
		return err
	}
	policyPin, err := authority.Policy.Pin()
	if err != nil {
		return err
	}
	if assessment.Version != Version {
		return invalid(CodeInvalidSchema, "assessment.version", "unsupported version")
	}
	if assessment.Acceptance == nil || assessment.Coverage == nil || assessment.Evidence == nil || assessment.Prior == nil || assessment.Findings == nil {
		return invalid(CodeInvalidSchema, "assessment", "acceptance, coverage, evidence, prior, and findings must be arrays, using [] when empty")
	}
	if assessment.RunID != authority.RunID || assessment.TargetSHA != authority.TargetSHA || assessment.Policy != policyPin || assessment.PlanDigest != authority.PlanDigest {
		return invalid(CodeAuthorityMismatch, "assessment.context", "run, exact head, trusted policy pin, or plan digest does not match the server-issued run authority")
	}
	if !validObjectID(assessment.TargetSHA) || !validDigest(assessment.PlanDigest) {
		return invalid(CodeInvalidReference, "assessment.context", "target SHA and plan digest must be full content identities")
	}
	if !reflect.DeepEqual(assessment.Acceptance, authority.Acceptance) {
		return invalid(CodeAuthorityMismatch, "assessment.acceptance", "task acceptance clauses differ from the pinned server snapshot")
	}
	if err := validateAcceptanceClauses(authority.Acceptance); err != nil {
		return err
	}
	acceptanceDigest, err := SnapshotDigest(authority.Acceptance)
	if err != nil {
		return err
	}
	if assessment.AcceptanceDigest != acceptanceDigest {
		return invalid(CodeAuthorityMismatch, "assessment.acceptanceDigest", "acceptance digest does not match the pinned task snapshot")
	}
	if !validCompletion(assessment.Completion) {
		return invalid(CodeInvalidSchema, "assessment.completion", fmt.Sprintf("got %q; must be one of complete, incomplete, failed, unverifiable", assessment.Completion))
	}
	if !validConsistency(assessment.Consistency) {
		return invalid(CodeInvalidSchema, "assessment.consistency", fmt.Sprintf("got %q; must be one of checked, uncertain, mismatch", assessment.Consistency))
	}
	if err := validatePrior(authority.Policy, authority.PriorFindings, assessment.Prior, assessment.Findings); err != nil {
		return err
	}
	refs, err := validateEvidence(authority.Policy, assessment)
	if err != nil {
		return err
	}
	if err := validatePriorEvidence(authority.PriorFindings, assessment.Prior, refs, assessment.TargetSHA); err != nil {
		return err
	}
	if err := validateCoverage(authority.RequiredCoverage, assessment.TargetSHA, assessment, refs); err != nil {
		return err
	}
	if err := validateFindings(authority.Policy, assessment, refs, full); err != nil {
		return err
	}
	if assessment.Completion == CompletionComplete && assessment.Consistency != ConsistencyChecked && !hasHold(assessment.Findings) {
		return invalid(CodeIncomplete, "assessment.consistency", "an uncertain or mismatched assessment must retain an explicit hold finding")
	}
	if assessment.Completion == CompletionComplete && len(assessment.Uncertainty) > 0 && !hasHold(assessment.Findings) {
		return invalid(CodeIncomplete, "assessment.uncertainty", "unresolved uncertainty must remain an explicit hold")
	}
	return nil
}

func validatePrior(policy Policy, authority []PriorFindingAuthority, submitted []PriorFinding, findings []Finding) error {
	allowed := make(map[string]PriorFindingAuthority, len(authority))
	for _, prior := range authority {
		if prior.ID == "" {
			return invalid(CodeAuthorityMismatch, "run.priorFindings", "server prior finding ids cannot be empty")
		}
		allowed[prior.ID] = prior
	}
	seen := map[string]struct{}{}
	for i, prior := range submitted {
		p := fmt.Sprintf("assessment.prior[%d]", i)
		previous, exists := allowed[prior.ID]
		if !exists {
			return invalid(CodeAuthorityMismatch, p+".id", "prior finding id is not in the server-issued plan")
		}
		if _, exists := seen[prior.ID]; exists {
			return invalid(CodeInvalidSchema, p+".id", "duplicate prior finding id")
		}
		seen[prior.ID] = struct{}{}
		if !validPriorTransition(prior.Transition) {
			return invalid(CodeInvalidSchema, p+".transition", "unknown prior finding transition")
		}
		if (previous.Disposition == ApprovalBlocking || previous.Disposition == ApprovalHold) && prior.Transition == PriorAdvisory {
			return invalid(CodeAuthorityMismatch, p+".transition", "a prior blocker or hold cannot become advisory through reviewer reclassification")
		}
		if (prior.Transition == PriorResolved || prior.Transition == PriorReopened) && len(prior.EvidenceIDs) == 0 {
			return invalid(CodeMissingEvidence, p+".evidenceIds", "resolution and reopening require current evidence")
		}
		if prior.Transition == PriorDeferred {
			deferral := policy.findDeferral(prior.DeferralPolicyID, previous.RuleID)
			if deferral == nil || prior.DeferralPredicate != deferral.Predicate || prior.Containment != deferral.Containment || prior.DeferralExpiry != deferral.ExpiryEvent || prior.AccountableRole != deferral.AccountableRole {
				return invalid(CodeAuthorityMismatch, p+".deferralPolicyId", "deferred prior finding must match an owner-approved deferral policy and its predicate, containment, expiry, and accountable role")
			}
			if prior.Reason == "" || len(prior.EvidenceIDs) == 0 {
				return invalid(CodeMissingEvidence, p, "deferred prior finding requires an applicability reason and current evidence")
			}
		} else if prior.DeferralPolicyID != "" || prior.DeferralPredicate != "" || prior.Containment != "" || prior.DeferralExpiry != "" || prior.AccountableRole != "" {
			return invalid(CodeInvalidSchema, p, "deferral details are valid only for a deferred prior finding")
		}
		if prior.Transition == PriorHeld && prior.Reason == "" {
			return invalid(CodeMissingEvidence, p+".reason", "held prior finding requires a reason")
		}
	}
	if len(seen) != len(allowed) {
		return invalid(CodeIncomplete, "assessment.prior", "every server-issued prior finding must be present")
	}
	for i, finding := range findings {
		if finding.PriorID != "" {
			if _, exists := allowed[finding.PriorID]; !exists {
				return invalid(CodeAuthorityMismatch, fmt.Sprintf("assessment.findings[%d].priorId", i), "finding refers to an unknown prior id")
			}
		}
	}
	return nil
}

func validatePriorEvidence(authority []PriorFindingAuthority, submitted []PriorFinding, refs map[string]EvidenceReference, targetSHA string) error {
	previous := make(map[string]PriorFindingAuthority, len(authority))
	for _, item := range authority {
		previous[item.ID] = item
	}
	for i, prior := range submitted {
		if err := requireEvidenceIDs(prior.EvidenceIDs, refs, fmt.Sprintf("assessment.prior[%d].evidenceIds", i)); err != nil {
			return err
		}
		previousFinding := previous[prior.ID]
		priorRequiresEvidence := previousFinding.Disposition == ApprovalBlocking || previousFinding.Disposition == ApprovalHold
		requiresTargetEvidence := prior.Transition == PriorDeferred ||
			(priorRequiresEvidence && (prior.Transition == PriorResolved || prior.Transition == PriorReopened))
		if !requiresTargetEvidence {
			continue
		}
		current := false
		for _, id := range prior.EvidenceIDs {
			ref := refs[id]
			if ref.HeadSHA == targetSHA && (ref.Kind == EvidenceSourceSpan || ref.Kind == EvidenceReceipt) {
				current = true
			}
		}
		if !current {
			message := "prior blocker or hold resolution or reopening requires current target evidence"
			if prior.Transition == PriorDeferred {
				message = "prior deferral requires evidence pinned to the current target head"
			}
			return invalid(CodeMissingEvidence, fmt.Sprintf("assessment.prior[%d].evidenceIds", i), message)
		}
	}
	return nil
}

func validateEvidence(policy Policy, assessment *Assessment) (map[string]EvidenceReference, error) {
	refs := make(map[string]EvidenceReference, len(assessment.Evidence))
	for i, ref := range assessment.Evidence {
		p := fmt.Sprintf("assessment.evidence[%d]", i)
		if ref.ID == "" {
			return nil, invalid(CodeInvalidReference, p+".id", "reference id is required")
		}
		if _, duplicate := refs[ref.ID]; duplicate {
			return nil, invalid(CodeInvalidReference, p+".id", "duplicate evidence id")
		}
		if !validEvidenceRole(ref.Role) {
			return nil, invalid(CodeInvalidReference, p+".role", fmt.Sprintf("got %q; must be one of entry, branch, output, fixture, guard, impact, repair, other", ref.Role))
		}
		switch ref.Kind {
		case EvidenceSourceSpan:
			if !validObjectID(ref.HeadSHA) || !validObjectID(ref.BlobSHA) || !validDigest(ref.ContentSHA256) || !safeRepoPath(ref.Path) || ref.StartLine < 1 || ref.EndLine < ref.StartLine {
				return nil, invalid(CodeInvalidReference, p, "source spans require pinned tree/blob/content digests and a repository-relative line range")
			}
			if ref.ProducerID != "" || ref.ReceiptSHA256 != "" || ref.SubjectSHA256 != "" {
				return nil, invalid(CodeInvalidReference, p, "source span cannot carry producer receipt fields")
			}
		case EvidenceReceipt:
			if !knownProducer(policy, ref.ProducerID) || !validDigest(ref.ReceiptSHA256) || !validDigest(ref.SubjectSHA256) || !validObjectID(ref.HeadSHA) {
				return nil, invalid(CodeInvalidReference, p, "receipt must identify a policy-approved producer, exact head, and content digests")
			}
			if ref.Path != "" || ref.BlobSHA != "" || ref.StartLine != 0 || ref.EndLine != 0 || ref.ContentSHA256 != "" {
				return nil, invalid(CodeInvalidReference, p, "producer receipt cannot substitute for a pinned source span")
			}
		default:
			return nil, invalid(CodeInvalidReference, p+".kind", "unknown evidence kind")
		}
		refs[ref.ID] = ref
	}
	return refs, nil
}

// ValidateEvidenceReferences applies the v1 evidence reference rules to
// evidence used by a persisted owner decision. A nil policy still validates
// pinned source spans; trusted producer receipts require a supplied policy
// that enumerates their producer.
func ValidateEvidenceReferences(policy *Policy, targetSHA string, evidence []EvidenceReference) error {
	if !validObjectID(targetSHA) {
		return invalid(CodeInvalidReference, "targetSha", "target head must be a valid Git object ID")
	}
	effectivePolicy := Policy{}
	if policy != nil {
		if _, err := policy.Pin(); err != nil {
			return err
		}
		effectivePolicy = *policy
	}
	if _, err := validateEvidence(effectivePolicy, &Assessment{Evidence: evidence}); err != nil {
		return err
	}
	for i, ref := range evidence {
		if ref.HeadSHA != targetSHA {
			return invalid(CodeAuthorityMismatch, fmt.Sprintf("evidence[%d].headSha", i), "owner evidence must be pinned to the exact current head")
		}
	}
	return nil
}

func validateCoverage(required []string, targetSHA string, assessment *Assessment, refs map[string]EvidenceReference) error {
	units := make(map[string]CoverageUnit, len(assessment.Coverage))
	for i, unit := range assessment.Coverage {
		p := fmt.Sprintf("assessment.coverage[%d]", i)
		if unit.ID == "" {
			return invalid(CodeInvalidSchema, p+".id", "coverage unit id is required")
		}
		if _, duplicate := units[unit.ID]; duplicate {
			return invalid(CodeInvalidSchema, p+".id", "duplicate coverage unit")
		}
		if !validCoverage(unit.Status) {
			return invalid(CodeInvalidSchema, p+".status", fmt.Sprintf("got %q; must be one of checked, gap, unknown", unit.Status))
		}
		if unit.Status == CoverageChecked && len(unit.EvidenceIDs) == 0 {
			return invalid(CodeMissingEvidence, p+".evidenceIds", "checked coverage requires evidence references")
		}
		if unit.Status == CoverageChecked && !hasEvidenceAtHead(unit.EvidenceIDs, refs, targetSHA) {
			return invalid(CodeAuthorityMismatch, p+".evidenceIds", "checked coverage must include evidence pinned to the exact target head")
		}
		if (unit.Status == CoverageGap || unit.Status == CoverageUnknown) && unit.Reason == "" {
			return invalid(CodeMissingEvidence, p+".reason", "gap or unknown coverage requires an explicit reason")
		}
		if err := requireEvidenceIDs(unit.EvidenceIDs, refs, p+".evidenceIds"); err != nil {
			return err
		}
		units[unit.ID] = unit
	}
	for _, id := range required {
		unit, exists := units[id]
		if !exists {
			return invalid(CodeIncomplete, "assessment.coverage", "required coverage unit is missing: "+id)
		}
		if assessment.Completion == CompletionComplete && unit.Status != CoverageChecked {
			return invalid(CodeIncomplete, "assessment.coverage."+id, "a complete review requires every required coverage unit to be checked")
		}
	}
	if assessment.Completion == CompletionComplete {
		for _, unit := range units {
			if unit.Status != CoverageChecked {
				return invalid(CodeIncomplete, "assessment.coverage."+unit.ID, "a complete review cannot contain a gap or unknown unit")
			}
		}
	}
	return nil
}

func validateFindings(policy Policy, assessment *Assessment, refs map[string]EvidenceReference, full bool) error {
	selected := policy.selectedRules()
	seen := map[string]struct{}{}
	lateRepairFindingIDs := 0
	for i, finding := range assessment.Findings {
		p := fmt.Sprintf("assessment.findings[%d]", i)
		if finding.ID == "" || finding.CoverageUnitID == "" || finding.Claim.Title == "" {
			return invalid(CodeInvalidSchema, p, "finding id, coverage unit, and title are required")
		}
		if !validFindingOrigin(finding.Origin) {
			return invalid(CodeInvalidSchema, p+".origin", "finding origin must use a version 1 enum")
		}
		if _, duplicate := seen[finding.ID]; duplicate {
			return invalid(CodeInvalidSchema, p+".id", "duplicate finding id")
		}
		seen[finding.ID] = struct{}{}
		if finding.RepairAuthorization == RepairLateBounded {
			lateRepairFindingIDs++
		}
		if !hasCoverageUnit(assessment.Coverage, finding.CoverageUnitID) {
			return invalid(CodeAuthorityMismatch, p+".coverageUnitId", "finding must belong to a declared coverage unit")
		}
		if finding.RuleID == "" {
			return invalid(CodeMissingRule, p+".ruleId", "finding must cite a rule")
		}
		if !SupportedRule(finding.RuleID) {
			return invalid(CodeUnknownRule, p+".ruleId", "rule id is not in the version 1 registry")
		}
		if _, ok := selected[finding.RuleID]; !ok {
			return invalid(CodeUnknownRule, p+".ruleId", "rule is not selected by the pinned owner policy")
		}
		if !validDisposition(finding.Disposition) {
			return invalid(CodeInvalidClassification, p+".disposition", "disposition must be blocking, advisory, or hold")
		}
		if !validRepairAuthority(finding.RepairAuthorization) || !validAttention(finding.OwnerAttention) || !validObligation(finding.Obligation) || !validConsequence(finding.Consequence) || !validReachability(finding.Reachability) || !validEvidenceStrength(finding.EvidenceStrength) || !validUrgency(finding.Urgency) || !validDeferrability(finding.Deferrability) {
			return invalid(CodeInvalidSchema, p, "finding contains an unknown typed decision-axis value")
		}
		if err := validateObligation(policy, assessment.Acceptance, finding, p); err != nil {
			return err
		}
		if err := validateFindingEvidence(policy, assessment.TargetSHA, finding, refs, p); err != nil {
			return err
		}
		if err := validateDisposition(policy, assessment.TargetSHA, finding, refs, p); err != nil {
			return err
		}
		ledgerCheck := full && (finding.PriorID != "" || finding.RuleID == RuleRegression)
		if finding.RepairAuthorization == RepairBounded && finding.Origin != OriginFirstPass && !ledgerCheck {
			return invalid(CodeAuthorityMismatch, p+".repairAuthorization", "ordinary bounded repair requires a first-pass finding or full ledger evaluation")
		}
	}
	if lateRepairFindingIDs > 0 && (policy.PerPRAllowances.LateRepairFindingIDs == nil || lateRepairFindingIDs > *policy.PerPRAllowances.LateRepairFindingIDs) {
		return invalid(CodeAuthorityMismatch, "assessment.findings", "late-repair finding IDs exceed the owner-configured per-assessment limit")
	}
	return nil
}

func validateObligation(policy Policy, taskAcceptance []AcceptanceClause, finding Finding, p string) error {
	if finding.RuleID == RuleAcceptanceViolation && finding.Obligation != ObligationAcceptance {
		return invalid(CodeAuthorityMismatch, p+".obligation", "acceptance violation rules must use the mandatory acceptance obligation")
	}
	if finding.RuleID == RuleMandatoryProject && finding.Obligation != ObligationProjectRule {
		return invalid(CodeAuthorityMismatch, p+".obligation", "mandatory project rule findings must use the owner-enumerated project rule obligation")
	}
	switch finding.Obligation {
	case ObligationAcceptance:
		if finding.RuleID != RuleAcceptanceViolation || finding.AcceptanceClauseID == "" || !policy.hasAcceptance(finding.AcceptanceClauseID) || !hasAcceptanceClause(taskAcceptance, finding.AcceptanceClauseID) {
			return invalid(CodeAuthorityMismatch, p+".acceptanceClauseId", "mandatory acceptance findings require a clause from the pinned policy")
		}
		if err := validateMandatoryObligationDisposition(finding, p); err != nil {
			return err
		}
	case ObligationProtected:
		if finding.PolicyEntryID == "" || !policy.hasEntry(policy.ProtectedInvariants, finding.PolicyEntryID, finding.RuleID) {
			return invalid(CodeAuthorityMismatch, p+".policyEntryId", "protected invariant must match a pinned policy entry")
		}
		if err := validateMandatoryObligationDisposition(finding, p); err != nil {
			return err
		}
	case ObligationProjectRule:
		if finding.RuleID != RuleMandatoryProject || finding.PolicyEntryID == "" || !policy.hasEntry(policy.MandatoryRules, finding.PolicyEntryID, finding.RuleID) {
			return invalid(CodeAuthorityMismatch, p+".policyEntryId", "mandatory project rule must match an owner-enumerated policy entry")
		}
		if err := validateMandatoryObligationDisposition(finding, p); err != nil {
			return err
		}
	case ObligationContract, ObligationOptionalGoal, ObligationDisputed:
		// Stable rule membership is sufficient for ordinary and disputed claims.
	default:
		return invalid(CodeInvalidSchema, p+".obligation", "unknown obligation type")
	}
	return nil
}

func validateMandatoryObligationDisposition(finding Finding, p string) error {
	if finding.Disposition == ApprovalAdvisory {
		return invalid(CodeInvalidClassification, p+".disposition", "mandatory acceptance, protected invariant, and project rule findings cannot be advisory")
	}
	return nil
}

func hasAcceptanceClause(clauses []AcceptanceClause, id string) bool {
	for _, clause := range clauses {
		if clause.ID == id {
			return true
		}
	}
	return false
}

func validateFindingEvidence(policy Policy, targetSHA string, finding Finding, refs map[string]EvidenceReference, p string) error {
	if len(finding.EvidenceIDs) == 0 {
		if finding.Disposition == ApprovalBlocking {
			return invalid(CodeMissingEvidence, p+".evidenceIds", "blockers require concrete evidence references")
		}
		if finding.Disposition == ApprovalHold && finding.Claim.UncertaintyReason == "" {
			return invalid(CodeMissingEvidence, p+".claim.uncertaintyReason", "hold requires an explicit uncertainty reason")
		}
	} else if err := requireEvidenceIDs(finding.EvidenceIDs, refs, p+".evidenceIds"); err != nil {
		return err
	}
	if finding.Disposition == ApprovalBlocking {
		claim := finding.Claim
		if claim.Trigger == "" || claim.Preconditions == "" || claim.Expected == "" || claim.Oracle == "" || claim.Actual == "" || claim.Impact == "" || claim.Affected == "" || claim.ConsideredGuards == "" || claim.WhyDeferralFails == "" || claim.ProposedRepair == "" || claim.RepairBoundary == "" || claim.Verification == "" {
			return invalid(CodeMissingEvidence, p+".claim", "blockers require trigger, expected/oracle, actual, impact, affected reach, considered guards, deferral reason, repair boundary, and verification")
		}
	}
	for _, id := range finding.EvidenceIDs {
		ref := refs[id]
		if ref.Kind == EvidenceReceipt && !knownProducer(policy, ref.ProducerID) {
			return invalid(CodeInvalidReference, p+".evidenceIds", "receipt producer is not allowed by the pinned policy")
		}
	}
	if finding.EvidenceStrength == EvidenceCurrentStatic {
		for _, id := range finding.EvidenceIDs {
			ref := refs[id]
			if ref.Kind == EvidenceSourceSpan && ref.HeadSHA != targetSHA {
				return invalid(CodeAuthorityMismatch, p+".evidenceIds", "current-tree witness span is not pinned to the exact target head")
			}
		}
	}
	if finding.Disposition == ApprovalBlocking {
		if !hasSourceRoleAtHead(finding.EvidenceIDs, refs, EvidenceEntry, targetSHA) || !hasSourceRoleAtHead(finding.EvidenceIDs, refs, EvidenceBranch, targetSHA) || !hasSourceRoleAtHead(finding.EvidenceIDs, refs, EvidenceOutput, targetSHA) {
			return invalid(CodeMissingEvidence, p+".evidenceIds", "blockers require target-pinned entry, branch, and output spans")
		}
	}
	if finding.EvidenceStrength == EvidenceTrustedObservation && !hasReceipt(finding.EvidenceIDs, refs) {
		return invalid(CodeMissingEvidence, p+".evidenceIds", "trusted observation requires a policy-approved producer receipt")
	}
	if finding.EvidenceStrength == EvidencePairedRegression {
		if finding.RuleID != RuleRegression || finding.Comparison == nil {
			return invalid(CodeMissingEvidence, p+".comparison", "regression claims require paired comparison evidence")
		}
		if err := validateComparison(policy, targetSHA, finding, refs, p); err != nil {
			return err
		}
	}
	if finding.Comparison != nil && finding.EvidenceStrength != EvidencePairedRegression {
		return invalid(CodeInvalidSchema, p+".comparison", "comparison evidence requires paired regression strength")
	}
	if finding.RuleID == RuleRegression && finding.Disposition == ApprovalBlocking && finding.EvidenceStrength != EvidencePairedRegression {
		return invalid(CodeMissingEvidence, p+".comparison", "regression claims require comparable baseline and target evidence")
	}
	if finding.RuleID == RuleRegression && finding.EvidenceStrength != EvidencePairedRegression &&
		(finding.Disposition != ApprovalHold || finding.EvidenceStrength != EvidenceIncomparable) {
		return invalid(CodeInvalidClassification, p+".disposition", "a regression without paired comparison evidence must remain held with incomparable evidence")
	}
	if finding.EvidenceStrength == EvidenceUnsupported || finding.EvidenceStrength == EvidenceAnchoredIncomplete || finding.EvidenceStrength == EvidenceIncomparable {
		if finding.Disposition != ApprovalHold || finding.RepairAuthorization != RepairNone {
			return invalid(CodeInvalidClassification, p+".disposition", "unsupported, incomplete, or incomparable evidence must remain held without repair authority")
		}
		if finding.Claim.UncertaintyReason == "" {
			return invalid(CodeMissingEvidence, p+".claim.uncertaintyReason", "uncertain evidence must state what is unknown")
		}
	}
	return nil
}

func validateComparison(policy Policy, targetSHA string, finding Finding, refs map[string]EvidenceReference, p string) error {
	c := finding.Comparison
	if c == nil || (c.Kind != ComparisonStaticPair && c.Kind != ComparisonTrustedPair) || !validObjectID(c.BaselineSHA) || c.TargetSHA != targetSHA || !validObjectID(c.TargetSHA) || !validDigest(c.InputSHA256) || !validDigest(c.OracleSHA256) || !validDigest(c.FixtureSHA256) || !validDigest(c.EnvironmentSHA256) {
		return invalid(CodeInvalidReference, p+".comparison", "comparison requires pinned distinct trees and comparable input, oracle, fixture, and environment digests")
	}
	if c.BaselineSHA == c.TargetSHA {
		return invalid(CodeInvalidReference, p+".comparison", "baseline and target trees must differ for a regression claim")
	}
	baselineSpan, targetSpan := false, false
	for _, id := range finding.EvidenceIDs {
		ref := refs[id]
		if ref.Kind == EvidenceSourceSpan && ref.HeadSHA == c.BaselineSHA {
			baselineSpan = true
		}
		if ref.Kind == EvidenceSourceSpan && ref.HeadSHA == c.TargetSHA {
			targetSpan = true
		}
	}
	if !baselineSpan || !targetSpan {
		return invalid(CodeMissingEvidence, p+".evidenceIds", "paired regression evidence needs pinned spans from baseline and target")
	}
	switch c.Kind {
	case ComparisonStaticPair:
		if c.ProducerID != "" || c.ReceiptSHA256 != "" {
			return invalid(CodeInvalidSchema, p+".comparison", "a static pair cannot claim a trusted producer or receipt")
		}
	case ComparisonTrustedPair:
		if !knownProducer(policy, c.ProducerID) || !validDigest(c.ReceiptSHA256) {
			return invalid(CodeInvalidReference, p+".comparison", "trusted comparison must identify a policy-approved producer and receipt digest")
		}
		if !hasReceipt(finding.EvidenceIDs, refs) {
			return invalid(CodeMissingEvidence, p+".comparison", "trusted comparison requires an approved producer and receipt")
		}
		if !hasComparisonReceipt(finding.EvidenceIDs, refs, c) {
			return invalid(CodeInvalidReference, p+".comparison", "producer receipt does not attest this exact comparison")
		}
	}
	return nil
}

func validateDisposition(policy Policy, targetSHA string, finding Finding, refs map[string]EvidenceReference, p string) error {
	if finding.Disposition == ApprovalAdvisory && finding.RepairAuthorization != RepairNone {
		return invalid(CodeInvalidClassification, p+".repairAuthorization", "advisories never authorize rework")
	}
	if finding.Disposition != ApprovalBlocking && finding.RepairAuthorization != RepairNone {
		return invalid(CodeInvalidClassification, p+".repairAuthorization", "only a blocker may carry a repair authorization proposal")
	}
	if finding.Disposition == ApprovalHold && finding.Claim.UncertaintyReason == "" {
		return invalid(CodeMissingEvidence, p+".claim.uncertaintyReason", "hold requires an explicit uncertainty reason")
	}
	if finding.RepairAuthorization != RepairNone {
		boundary := policy.findRepairBoundary(finding.RepairBoundaryID, finding.RuleID)
		if boundary == nil || finding.Claim.RepairBoundary == "" || finding.Claim.Verification == "" {
			return invalid(CodeAuthorityMismatch, p+".repairBoundaryId", "repair authority must match an owner-enumerated bounded repair policy")
		}
		if err := validateRepairScope(boundary, finding.RepairScope, finding.EvidenceIDs, refs, targetSHA, p+".repairScope"); err != nil {
			return err
		}
		if finding.RepairAuthorization == RepairLateBounded && (policy.PerPRAllowances.LateRepairFindingIDs == nil || *policy.PerPRAllowances.LateRepairFindingIDs <= 0) {
			return invalid(CodeAuthorityMismatch, p+".repairAuthorization", "late repair is unavailable without a positive owner-configured finding-ID allowance")
		}
		if finding.RepairAuthorization == RepairLateBounded && finding.Origin != OriginLateDiscovery && finding.Origin != OriginDemonstratedRepeat && finding.Origin != OriginUnknown {
			return invalid(CodeAuthorityMismatch, p+".repairAuthorization", "late repair applies only to late, repeated, or unknown-origin findings")
		}
	} else if finding.RepairBoundaryID != "" || finding.RepairScope != nil {
		return invalid(CodeInvalidClassification, p+".repairScope", "repair scope requires a repair authorization")
	}
	if finding.Deferrability == DeferralAllowed {
		deferral := policy.findDeferral(finding.DeferralPolicyID, finding.RuleID)
		if deferral == nil || finding.DeferralPredicate != deferral.Predicate || finding.Containment != deferral.Containment || finding.DeferralExpiry != deferral.ExpiryEvent || finding.AccountableRole != deferral.AccountableRole {
			return invalid(CodeAuthorityMismatch, p+".deferralPolicyId", "allowed deferral must match the owner policy predicate, containment, expiry, and accountable role")
		}
		if finding.Claim.DeferralApplicability == "" {
			return invalid(CodeMissingEvidence, p+".claim.deferralApplicability", "allowed deferral requires a reviewer explanation of why the policy predicate applies")
		}
	} else if finding.DeferralPolicyID != "" || finding.DeferralPredicate != "" || finding.Containment != "" || finding.DeferralExpiry != "" || finding.AccountableRole != "" || finding.Claim.DeferralApplicability != "" {
		return invalid(CodeInvalidSchema, p+".deferrability", "deferral policy terms and applicability claim are valid only when deferrability is allowed")
	}
	if finding.OwnerAttention == AttentionNone {
		if finding.AttentionRuleID != "" {
			return invalid(CodeAuthorityMismatch, p+".attentionRuleId", "none attention cannot cite an escalation rule")
		}
	} else {
		rule := policy.attentionRule(finding.AttentionRuleID, finding.RuleID, finding.OwnerAttention)
		if rule == nil {
			return invalid(CodeAuthorityMismatch, p+".attentionRuleId", "attention must match a pinned owner attention rule")
		}
		for _, required := range rule.RequiredEvidence {
			if required == AttentionEvidenceSourceSpan && !hasSourceSpan(finding.EvidenceIDs, refs) {
				return invalid(CodeMissingEvidence, p+".evidenceIds", "attention policy requires a pinned source span")
			}
			if required == AttentionEvidenceReceipt && !hasReceipt(finding.EvidenceIDs, refs) {
				return invalid(CodeMissingEvidence, p+".evidenceIds", "attention policy requires a trusted producer receipt")
			}
		}
	}
	return nil
}

func hasSourceSpan(ids []string, refs map[string]EvidenceReference) bool {
	for _, id := range ids {
		if refs[id].Kind == EvidenceSourceSpan {
			return true
		}
	}
	return false
}

func hasEvidenceAtHead(ids []string, refs map[string]EvidenceReference, headSHA string) bool {
	return hasRoleAtHead(ids, refs, "", headSHA)
}

func hasRoleAtHead(ids []string, refs map[string]EvidenceReference, role EvidenceRole, headSHA string) bool {
	for _, id := range ids {
		ref := refs[id]
		if ref.HeadSHA == headSHA && (role == "" || ref.Role == role) {
			return true
		}
	}
	return false
}

func hasSourceRoleAtHead(ids []string, refs map[string]EvidenceReference, role EvidenceRole, headSHA string) bool {
	for _, id := range ids {
		ref := refs[id]
		if ref.Kind == EvidenceSourceSpan && ref.HeadSHA == headSHA && ref.Role == role {
			return true
		}
	}
	return false
}

func hasSourcePathAtHead(ids []string, refs map[string]EvidenceReference, role EvidenceRole, headSHA, file string) bool {
	for _, id := range ids {
		ref := refs[id]
		if ref.Kind == EvidenceSourceSpan && ref.HeadSHA == headSHA && ref.Role == role && ref.Path == file {
			return true
		}
	}
	return false
}

func validateSubmissionVerdict(verdict string, authority RunAuthority, assessment *Assessment, fieldPath string) error {
	if verdict != "approved" || assessment == nil {
		return nil
	}
	if assessment.Completion != CompletionComplete {
		return invalid(CodeIncomplete, fieldPath+".assessment.completion", "approved verdict requires a complete review assessment")
	}
	for i, finding := range assessment.Findings {
		switch finding.Disposition {
		case ApprovalBlocking:
			return invalid(CodeInvalidClassification, fmt.Sprintf("%s.assessment.findings[%d].disposition", fieldPath, i), "approved verdict cannot contain a blocking finding")
		case ApprovalHold:
			return invalid(CodeInvalidClassification, fmt.Sprintf("%s.assessment.findings[%d].disposition", fieldPath, i), "approved verdict cannot contain a held finding")
		}
	}
	priorDispositions := make(map[string]ApprovalDisposition, len(authority.PriorFindings))
	for _, prior := range authority.PriorFindings {
		priorDispositions[prior.ID] = prior.Disposition
	}
	for i, prior := range assessment.Prior {
		previous := priorDispositions[prior.ID]
		retainsPriorBlock := (prior.Transition == PriorRetained || prior.Transition == PriorReopened) &&
			(previous == ApprovalBlocking || previous == ApprovalHold)
		if prior.Transition == PriorHeld || retainsPriorBlock {
			return invalid(CodeInvalidClassification, fmt.Sprintf("%s.assessment.prior[%d].transition", fieldPath, i), "approved verdict cannot retain, reopen, or hold a prior blocking or held finding")
		}
	}
	return nil
}

// Validate checks every single or batch result against server-issued authority.
func (s Submission) Validate(authorities map[string]RunAuthority) error {
	if len(s.Reviews) == 0 {
		if s.RunID == "" || !validVerdict(s.Verdict) {
			return invalid(CodeInvalidSchema, "submission", "single submission requires a run id and approved or changes_requested verdict")
		}
		if err := validateSubmissionFields(s.Verdict, s.Event, s.Comments, "submission"); err != nil {
			return err
		}
		authority, exists := authorities[s.RunID]
		if !exists || authority.RunID != s.RunID {
			return invalid(CodeAuthorityMismatch, "submission.runId", "run is absent from server-issued authority")
		}
		if err := ValidateAssessment(authority, s.Assessment); err != nil {
			return err
		}
		return validateSubmissionVerdict(s.Verdict, authority, s.Assessment, "submission")
	}
	if s.RunID != "" || s.Assessment != nil || s.Verdict != "" ||
		s.Event != "" || s.Body != "" || s.GithubReviewID != "" || len(s.Comments) != 0 {
		return invalid(CodeInvalidSchema, "submission", "batch cannot also contain single-submission fields")
	}
	seen := map[string]struct{}{}
	for i, item := range s.Reviews {
		if item.RunID == "" || !validVerdict(item.Verdict) || len(item.Reviews) != 0 {
			return invalid(CodeInvalidSchema, fmt.Sprintf("submission.reviews[%d]", i), "batch item requires a run id and verdict and must be a single run result")
		}
		if _, duplicate := seen[item.RunID]; duplicate {
			return invalid(CodeInvalidSchema, fmt.Sprintf("submission.reviews[%d].runId", i), "duplicate run id")
		}
		seen[item.RunID] = struct{}{}
		authority, exists := authorities[item.RunID]
		if !exists || authority.RunID != item.RunID {
			return invalid(CodeAuthorityMismatch, fmt.Sprintf("submission.reviews[%d].runId", i), "run is absent from server-issued authority")
		}
		if err := validateSubmissionFields(item.Verdict, item.Event, item.Comments, fmt.Sprintf("submission.reviews[%d]", i)); err != nil {
			return err
		}
		if err := ValidateAssessment(authority, item.Assessment); err != nil {
			return fmt.Errorf("batch item %s: %w", item.RunID, err)
		}
		if err := validateSubmissionVerdict(item.Verdict, authority, item.Assessment, fmt.Sprintf("submission.reviews[%d]", i)); err != nil {
			return fmt.Errorf("batch item %s: %w", item.RunID, err)
		}
	}
	return nil
}

func validateSubmissionFields(verdict, event string, comments []SubmissionComment, fieldPath string) error {
	switch strings.ToUpper(strings.TrimSpace(event)) {
	case "":
	case "APPROVE":
		if verdict != "approved" {
			return invalid(CodeInvalidSchema, fieldPath+".event", "APPROVE requires approved verdict")
		}
	case "REQUEST_CHANGES":
		if verdict != "changes_requested" {
			return invalid(CodeInvalidSchema, fieldPath+".event", "REQUEST_CHANGES requires changes_requested verdict")
		}
	case "COMMENT":
	default:
		return invalid(CodeInvalidSchema, fieldPath+".event", "event must be APPROVE, REQUEST_CHANGES, or COMMENT")
	}
	for i, comment := range comments {
		if strings.TrimSpace(comment.Path) == "" || comment.Line < 1 ||
			(strings.ToUpper(strings.TrimSpace(comment.Side)) != "LEFT" && strings.ToUpper(strings.TrimSpace(comment.Side)) != "RIGHT") ||
			strings.TrimSpace(comment.Body) == "" {
			return invalid(CodeInvalidSchema, fmt.Sprintf("%s.comments[%d]", fieldPath, i), "inline comment requires path, positive line, LEFT/RIGHT side, and body")
		}
	}
	return nil
}

// DecodeSubmission parses one closed-schema JSON submission.
func DecodeSubmission(r io.Reader) (Submission, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var submission Submission
	if err := dec.Decode(&submission); err != nil {
		return Submission{}, fmt.Errorf("decode review submission contract: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		if err == nil {
			return Submission{}, errors.New("decode review submission contract: multiple JSON values")
		}
		return Submission{}, fmt.Errorf("decode review submission contract: %w", err)
	}
	return submission, nil
}

func requireEvidenceIDs(ids []string, refs map[string]EvidenceReference, field string) error {
	for _, id := range ids {
		if id == "" {
			return invalid(CodeInvalidReference, field, "evidence id cannot be empty")
		}
		if _, ok := refs[id]; !ok {
			return invalid(CodeInvalidReference, field, "evidence id is not declared: "+id)
		}
	}
	return nil
}

func hasReceipt(ids []string, refs map[string]EvidenceReference) bool {
	for _, id := range ids {
		if refs[id].Kind == EvidenceReceipt {
			return true
		}
	}
	return false
}

func hasComparisonReceipt(ids []string, refs map[string]EvidenceReference, comparison *ComparisonEvidence) bool {
	encoded, err := json.Marshal(comparison)
	if err != nil {
		return false
	}
	subjectDigest := TextDigest(string(encoded))
	for _, id := range ids {
		ref := refs[id]
		if ref.Kind == EvidenceReceipt && ref.HeadSHA == comparison.TargetSHA && ref.ProducerID == comparison.ProducerID && ref.ReceiptSHA256 == comparison.ReceiptSHA256 && ref.SubjectSHA256 == subjectDigest {
			return true
		}
	}
	return false
}

func knownProducer(policy Policy, id string) bool {
	if id == "" {
		return false
	}
	for _, producer := range policy.EvidenceProducers {
		if producer.ID == id {
			return true
		}
	}
	return false
}

func hasHold(findings []Finding) bool {
	for _, finding := range findings {
		if finding.Disposition == ApprovalHold {
			return true
		}
	}
	return false
}

func validObjectID(value string) bool {
	if (len(value) != 40 && len(value) != 64) || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validDigest(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}

func safeRepoPath(value string) bool {
	if value == "" || strings.Contains(value, "\\") || path.IsAbs(value) {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func hasCoverageUnit(units []CoverageUnit, id string) bool {
	for _, unit := range units {
		if unit.ID == id {
			return true
		}
	}
	return false
}

func validEvidenceRole(value EvidenceRole) bool {
	switch value {
	case EvidenceEntry, EvidenceBranch, EvidenceOutput, EvidenceFixture, EvidenceGuard, EvidenceImpact, EvidenceRepair, EvidenceOther:
		return true
	default:
		return false
	}
}

func validCompletion(value Completion) bool {
	switch value {
	case CompletionComplete, CompletionIncomplete, CompletionFailed, CompletionUnverifiable:
		return true
	default:
		return false
	}
}

func validConsistency(value Consistency) bool {
	switch value {
	case ConsistencyChecked, ConsistencyUncertain, ConsistencyMismatch:
		return true
	default:
		return false
	}
}

func validCoverage(value CoverageStatus) bool {
	switch value {
	case CoverageChecked, CoverageGap, CoverageUnknown:
		return true
	default:
		return false
	}
}

func validDisposition(value ApprovalDisposition) bool {
	return value == ApprovalBlocking || value == ApprovalAdvisory || value == ApprovalHold
}

func validRepairAuthority(value RepairAuthority) bool {
	return value == RepairNone || value == RepairBounded || value == RepairLateBounded
}

func validAttention(value Attention) bool {
	return value == AttentionNone || value == AttentionGrouped || value == AttentionUrgent
}

func validObligation(value Obligation) bool {
	switch value {
	case ObligationAcceptance, ObligationProtected, ObligationProjectRule, ObligationContract, ObligationOptionalGoal, ObligationDisputed:
		return true
	default:
		return false
	}
}

func validConsequence(value Consequence) bool {
	switch value {
	case ConsequenceS0, ConsequenceS1, ConsequenceS2, ConsequenceS3, ConsequenceS4:
		return true
	default:
		return false
	}
}

func validReachability(value Reachability) bool {
	switch value {
	case ReachSupported, ReachMalformedInput, ReachExcluded, ReachUnknown:
		return true
	default:
		return false
	}
}

func validEvidenceStrength(value EvidenceStrength) bool {
	switch value {
	case EvidenceUnsupported, EvidenceAnchoredIncomplete, EvidenceCurrentStatic, EvidencePairedRegression, EvidenceTrustedObservation, EvidenceIncomparable:
		return true
	default:
		return false
	}
}

func validUrgency(value Urgency) bool {
	switch value {
	case UrgencyNone, UrgencyBeforeAcceptance, UrgencyBeforeEvent, UrgencyActiveExposure:
		return true
	default:
		return false
	}
}

func validDeferrability(value Deferrability) bool {
	return value == DeferralForbidden || value == DeferralAllowed || value == DeferralUnresolved
}

func validPriorTransition(value PriorTransition) bool {
	switch value {
	case PriorRetained, PriorResolved, PriorReopened, PriorHeld, PriorAdvisory, PriorDeferred:
		return true
	default:
		return false
	}
}

func validVerdict(value string) bool {
	return value == "approved" || value == "changes_requested"
}

func validFindingOrigin(value FindingOrigin) bool {
	switch value {
	case OriginFirstPass, OriginLateDiscovery, OriginDemonstratedRepeat, OriginUnknown:
		return true
	default:
		return false
	}
}
