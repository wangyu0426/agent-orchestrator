package review

import (
	"context"
	//nolint:gosec // Git's 40-character object format uses SHA-1 for object identity.
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

const (
	// MaxQualificationPacketBytes caps the typed assessment packet accepted by the qualifier.
	MaxQualificationPacketBytes     = 1 << 20
	maxQualificationEvidence        = 2000
	maxQualificationFindings        = 500
	maxQualificationCoverage        = 1000
	maxQualificationWitnessEvidence = 10000
	maxQualificationSourceFileBytes = 8 << 20
)

// ErrQualificationBounds reports that a typed review packet exceeds deterministic bounds.
var ErrQualificationBounds = errors.New("review qualification exceeds configured bounds")

// ReceiptQuery is the exact server-side identity a trusted producer adapter
// must resolve. The query is derived from pinned run and policy data plus a
// reference in the validated assessment.
type ReceiptQuery struct {
	RunID, PRURL, TargetSHA   string
	PlanDigest, PolicyDigest  string
	ProducerID, ReceiptSHA256 string
}

// TrustedReceipt is returned only by a daemon-owned provider that authenticates
// the producer record before resolving it. Assessment JSON cannot populate
// this type. FindingDigest, ComparisonDigest, and CoverageUnitIDs identify the
// exact claim or coverage unit the producer actually attested.
type TrustedReceipt struct {
	RunID, PRURL, TargetSHA         string
	PlanDigest, PolicyDigest        string
	ProducerID, ProducerKind        string
	ReceiptSHA256, SubjectSHA256    string
	FindingDigest, ComparisonDigest string
	CoverageUnitIDs                 []string
	VerifiedEvidence                []EvidenceAttestation
	ActiveExposure                  bool
	Contained                       bool
}

// EvidenceAttestation identifies an exact assessment reference whose content
// a trusted producer verified, such as a baseline span from a comparable run.
type EvidenceAttestation struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

// TrustedReceiptProvider resolves an authenticated producer record from
// daemon-owned storage. Implementations must never trust a receipt body or
// boolean supplied by the reviewer; they must verify producer identity and
// the receipt digest before returning it.
type TrustedReceiptProvider interface {
	ResolveTrustedReceipt(context.Context, ReceiptQuery) (TrustedReceipt, bool, error)
}

// StrictReceiptRef aliases domain.StrictReceiptRef for review engine usage.
type StrictReceiptRef = domain.StrictReceiptRef

// StrictReceiptProducer runs configured daemon-owned receipt producers for a
// pinned strict review run and lists verified receipt coordinates for a run.
type StrictReceiptProducer interface {
	ProduceForRun(context.Context, domain.ReviewRun) error
	ListRunReceiptRefs(context.Context, string) ([]StrictReceiptRef, error)
}

// FullQualificationInput contains typed values read from server-owned stores.
// Assessment remains reviewer-authored and is accepted only after validation
// against Authority.
type FullQualificationInput struct {
	Run        domain.ReviewRun
	Authority  reviewcontract.RunAuthority
	Assessment reviewcontract.Assessment
	PolicyPin  reviewauthority.RunPin
	Ledger     reviewledger.Ledger
	CurrentPR  domain.PullRequest
	Evidence   EvidenceStore
	Receipts   TrustedReceiptProvider
}

// FullQualification is deterministic for a run, its pinned inputs and trusted
// provider responses. A hold reason means the reducer must not grant a verdict
// from this record.
type FullQualification struct {
	Record     reviewledger.FullRecord
	Run        domain.ReviewRun
	Authority  reviewcontract.RunAuthority
	Assessment reviewcontract.Assessment
	PolicyPin  reviewauthority.RunPin
	Ledger     reviewledger.Ledger
	CurrentPR  domain.PullRequest
}

// QualifyFullAssessment verifies run and policy identity, the current provider
// observation, retained Git evidence, trusted producer records and the exact
// prior obligations before constructing a reducer record.
func QualifyFullAssessment(ctx context.Context, in FullQualificationInput) (FullQualification, error) {
	if err := ctx.Err(); err != nil {
		return FullQualification{}, err
	}
	if err := validateQualificationIdentity(in); err != nil {
		return FullQualification{}, err
	}
	profile := reviewcontract.EffectiveQualificationProfile(in.Authority.QualificationProfile)
	if in.Evidence == nil {
		return FullQualification{}, errors.New("review qualification: immutable evidence provider is not configured")
	}
	if len(in.Assessment.Evidence) > maxQualificationEvidence || len(in.Assessment.Findings) > maxQualificationFindings ||
		len(in.Assessment.Coverage) > maxQualificationCoverage {
		return FullQualification{}, ErrQualificationBounds
	}
	assessmentJSON, err := json.Marshal(in.Assessment)
	if err != nil {
		return FullQualification{}, fmt.Errorf("encode assessment for qualification: %w", err)
	}
	if len(assessmentJSON) > MaxQualificationPacketBytes {
		return FullQualification{}, ErrQualificationBounds
	}
	if err := reviewcontract.ValidateFullAssessment(in.Authority, &in.Assessment); err != nil {
		return FullQualification{}, fmt.Errorf("validate full assessment: %w", err)
	}
	if err := reviewledger.ValidatePriorAuthority(in.Ledger, in.Authority.PriorFindings); err != nil {
		return FullQualification{}, fmt.Errorf("validate authoritative prior obligations: %w", err)
	}
	if err := validateIncrementalAuthority(in); err != nil {
		return FullQualification{}, err
	}
	if in.Ledger.Key != (reviewledger.Key{}) {
		key, err := reviewledger.CanonicalPR(in.Run.PRURL)
		if err != nil || in.Ledger.Key != key {
			return FullQualification{}, errors.New("review qualification: prior ledger belongs to another canonical PR")
		}
	}
	planInput := reviewledger.CommitInput{Run: in.Run, Authority: in.Authority,
		ExpectedRevision: in.Ledger.Revision, CoverageRevision: in.Ledger.CoverageRevision + 1}
	if reviewledger.FullPlanDigest(planInput) != in.Run.StrictPlanDigest {
		return FullQualification{}, errors.New("review qualification: full plan digest does not bind the current ledger and coverage revision")
	}

	policyPin, err := in.Authority.Policy.Pin()
	snapshotPolicyPin, snapshotPolicyErr := in.PolicyPin.Snapshot.Policy.Pin()
	if err := reviewauthority.ValidateRunPin(in.PolicyPin); err != nil {
		return FullQualification{}, fmt.Errorf("review qualification: owner policy pin is invalid: %w", err)
	}
	if err != nil || snapshotPolicyErr != nil || policyPin.Digest != in.PolicyPin.PolicyDigest || in.PolicyPin.Snapshot.PolicyPin != policyPin ||
		snapshotPolicyPin != in.PolicyPin.Snapshot.PolicyPin || !reflect.DeepEqual(in.PolicyPin.Snapshot.Policy, in.Authority.Policy) ||
		!equalAcceptance(in.PolicyPin.Snapshot.Policy.Acceptance, in.Authority.Acceptance) ||
		!equalAcceptance(in.PolicyPin.Snapshot.Policy.Acceptance, in.Authority.Policy.Acceptance) {
		return FullQualification{}, errors.New("review qualification: policy snapshot does not match server run authority")
	}
	if in.Ledger.HoldActive {
		return FullQualification{}, errors.New("review qualification: an authoritative prior ledger hold is active")
	}

	plan := *in.Run.EvidencePlan
	view, resolveErr := in.Evidence.Resolve(ctx, plan)
	if resolveErr != nil {
		if err := ctx.Err(); err != nil {
			return FullQualification{}, err
		}
		return unqualifiedRecord(in, assessmentJSON, impactScopeHoldReasons(in, "pinned_evidence_unavailable")), nil
	}
	impactPaths := map[string]bool(nil)
	if in.Run.ReviewPlan != nil && in.Run.ReviewPlan.Mode == domain.ReviewPlanModeIncremental {
		scoped, ok := in.Evidence.(reviewImpactScopeStore)
		if !ok || in.Run.ReviewPlan.Impact == nil {
			return unqualifiedRecord(in, assessmentJSON, impactScopeHoldReasons(in, "impact_scope_unavailable")), nil
		}
		scope, err := scoped.ResolveImpactScope(ctx, plan, *in.Run.ReviewPlan.Impact)
		if err != nil {
			if ctx.Err() != nil {
				return FullQualification{}, ctx.Err()
			}
			return unqualifiedRecord(in, assessmentJSON, impactScopeHoldReasons(in, "impact_scope_unavailable")), nil
		}
		view.WorkspacePath = scope.WorkspacePath
		impactPaths = make(map[string]bool, len(in.Run.ReviewPlan.Impact.SelectedPaths))
		for _, path := range in.Run.ReviewPlan.Impact.SelectedPaths {
			impactPaths[path] = true
		}
	}

	refs := make(map[string]reviewcontract.EvidenceReference, len(in.Assessment.Evidence))
	verified := make(map[string]bool, len(in.Assessment.Evidence))
	receipts := make(map[string]TrustedReceipt)
	reasons := make(map[string]struct{})
	if impactPaths != nil {
		for _, ref := range in.Assessment.Evidence {
			if ref.Kind == reviewcontract.EvidenceSourceSpan &&
				(!impactPaths[ref.Path] || (ref.HeadSHA != plan.TargetSHA && ref.HeadSHA != in.Run.ReviewPlan.Impact.BaselineSHA)) {
				reasons["impact_scope_violation"] = struct{}{}
			}
		}
	}
	for _, ref := range in.Assessment.Evidence {
		refs[ref.ID] = ref
	}
	for _, ref := range in.Assessment.Evidence {
		if err := ctx.Err(); err != nil {
			return FullQualification{}, err
		}
		ok := false
		switch ref.Kind {
		case reviewcontract.EvidenceSourceSpan:
			if pathTargetsGitlink(ref.Path, view.Gitlinks) {
				reasons["gitlink_nested_content_unavailable"] = struct{}{}
				continue
			}
			if ref.HeadSHA == plan.TargetSHA {
				ok = verifyPinnedSpan(view.WorkspacePath, plan.TargetSHA, ref)
			}
		case reviewcontract.EvidenceReceipt:
			if in.Receipts == nil {
				reasons["trusted_receipt_unavailable"] = struct{}{}
			} else {
				producer, allowed := producerByID(in.Authority.Policy, ref.ProducerID)
				if allowed && ref.HeadSHA == plan.TargetSHA {
					query := ReceiptQuery{RunID: in.Run.ID, PRURL: in.Run.PRURL, TargetSHA: plan.TargetSHA,
						PlanDigest: in.Run.StrictPlanDigest, PolicyDigest: in.Assessment.Policy.Digest,
						ProducerID: ref.ProducerID, ReceiptSHA256: ref.ReceiptSHA256}
					receipt, found, verifyErr := in.Receipts.ResolveTrustedReceipt(ctx, query)
					if verifyErr != nil {
						return FullQualification{}, fmt.Errorf("resolve trusted producer receipt: %w", verifyErr)
					}
					ok = found && validReceipt(receipt, query, producer.Kind, ref.SubjectSHA256) &&
						receiptMatchesAssessment(receipt, refs, in.Assessment.Coverage)
					if ok {
						receipts[ref.ID] = receipt
					}
				}
				if !ok {
					reasons["trusted_receipt_unverified"] = struct{}{}
				}
			}
		}
		if !ok {
			continue
		}
		verified[ref.ID] = true
	}

	qualifyComparisonBaselineEvidence(in, refs, receipts, verified)
	qualifications := make([]reviewledger.EvidenceQualification, 0, len(verified))
	for _, ref := range in.Assessment.Evidence {
		if verified[ref.ID] {
			qualifications = append(qualifications, reviewledger.EvidenceQualification{ID: ref.ID, Digest: evidenceReferenceDigest(ref)})
		} else if ref.Kind == reviewcontract.EvidenceSourceSpan {
			reasons["pinned_span_unverified"] = struct{}{}
		}
	}

	declaredCoverage := declareCoverage(in, refs, verified)
	var verifiedCoverage []string
	if profile == reviewcontract.QualificationProfileReceiptQualified {
		verifiedCoverage = qualifyCoverage(in, refs, verified, receipts)
		if len(verifiedCoverage) != len(in.Authority.RequiredCoverage) {
			reasons["coverage_unverified"] = struct{}{}
		}
		for _, id := range in.Authority.RequiredCoverage {
			if !contains(verifiedCoverage, id) {
				reasons["coverage_unverified"] = struct{}{}
				break
			}
		}
	} else {
		verifiedCoverage = qualifyDeterministicReceiptCoverage(in, refs, verified, receipts)
		for _, id := range in.Authority.RequiredCoverage {
			if !contains(declaredCoverage, id) {
				reasons["coverage_declaration_unverified"] = struct{}{}
				break
			}
		}
		for _, requirement := range in.Authority.RequiredReceiptRequirements {
			for _, id := range requirement.Coverage {
				if !contains(verifiedCoverage, id) {
					reasons["required_receipt_unverified"] = struct{}{}
				}
			}
		}
	}
	if in.Assessment.Completion != reviewcontract.CompletionComplete || in.Assessment.Consistency != reviewcontract.ConsistencyChecked || len(in.Assessment.Uncertainty) != 0 {
		reasons["assessment_uncertain"] = struct{}{}
	}

	witnesses := make([]reviewledger.Witness, len(in.Assessment.Findings))
	witnessEvidenceCount := 0
	for i, finding := range in.Assessment.Findings {
		verifiedSet := make(map[string]bool, len(finding.EvidenceIDs))
		verifiedIDs := make([]string, 0, len(finding.EvidenceIDs))
		allEvidenceVerified := true
		for _, id := range finding.EvidenceIDs {
			if verified[id] {
				if !verifiedSet[id] {
					verifiedSet[id] = true
					verifiedIDs = append(verifiedIDs, id)
				}
			} else {
				allEvidenceVerified = false
			}
		}
		witnessEvidenceCount += len(verifiedIDs)
		if witnessEvidenceCount > maxQualificationWitnessEvidence {
			return FullQualification{}, ErrQualificationBounds
		}
		sort.Strings(verifiedIDs)
		findingHash := reviewcontract.TextDigest(string(mustJSON(finding)))
		receiptSupportsFinding := false
		activeUncontained := false
		for _, id := range finding.EvidenceIDs {
			receipt, ok := receipts[id]
			if !ok || receipt.FindingDigest != findingHash {
				continue
			}
			receiptSupportsFinding = true
			activeUncontained = activeUncontained || receipt.ActiveExposure && !receipt.Contained
		}
		hasCurrentSourceSpan := false
		for _, id := range finding.EvidenceIDs {
			ref := refs[id]
			if ref.Kind == reviewcontract.EvidenceSourceSpan && ref.HeadSHA == plan.TargetSHA && verified[id] {
				hasCurrentSourceSpan = true
				break
			}
		}
		semanticReceiptRequired := profile == reviewcontract.QualificationProfileReceiptQualified
		structuralSourceSpanMissing := profile == reviewcontract.QualificationProfileStructuralOnly && !hasCurrentSourceSpan
		uncertain := !allEvidenceVerified || structuralSourceSpanMissing || (semanticReceiptRequired && !receiptSupportsFinding) || finding.Claim.UncertaintyReason != "" ||
			finding.Obligation == reviewcontract.ObligationDisputed || finding.Reachability == reviewcontract.ReachUnknown ||
			finding.Deferrability == reviewcontract.DeferralUnresolved || finding.EvidenceStrength == reviewcontract.EvidenceUnsupported ||
			finding.EvidenceStrength == reviewcontract.EvidenceAnchoredIncomplete || finding.EvidenceStrength == reviewcontract.EvidenceIncomparable
		keyInput := struct {
			RunID, AssessmentDigest string
			Index                   int
			FindingDigest           string
		}{in.Run.ID, reviewcontract.TextDigest(string(assessmentJSON)), i, findingHash}
		key := reviewcontract.TextDigest(string(mustJSON(keyInput)))
		witnesses[i] = reviewledger.Witness{
			Key: key, Material: finding.Disposition == reviewcontract.ApprovalBlocking && allEvidenceVerified && hasCurrentSourceSpan && (!semanticReceiptRequired || receiptSupportsFinding),
			Disputed: uncertain, ActiveUncontained: activeUncontained, VerifiedEvidence: verifiedIDs,
		}
		if uncertain {
			reasons["finding_semantics_unverified"] = struct{}{}
		}
	}

	if !regressionsComparable(in, refs, receipts, verified) {
		reasons["regression_witness_unverified"] = struct{}{}
	}
	record := reviewledger.FullRecord{
		Scope: "full", VerifiedAssessment: reviewcontract.TextDigest(string(assessmentJSON)),
		QualificationVersion: 1, EvidencePlanID: plan.EvidenceID, PolicyDigest: in.Assessment.Policy.Digest,
		QualificationProfile: profile, VerifiedEvidence: qualifications,
		DeclaredCoverage: declaredCoverage, VerifiedCoverage: verifiedCoverage,
		HoldReasons: sortedKeys(reasons), Witnesses: witnesses, At: in.Run.CreatedAt.UTC(),
	}
	record = reviewledger.SealFullRecord(record)
	return fullQualification(in, record), nil
}

func impactScopeHoldReasons(in FullQualificationInput, reason string) []string {
	reasons := []string{reason}
	plan := in.Run.ReviewPlan
	if plan == nil || plan.Mode != domain.ReviewPlanModeIncremental || plan.Impact == nil {
		return reasons
	}
	allowed := make(map[string]bool, len(plan.Impact.SelectedPaths))
	for _, path := range plan.Impact.SelectedPaths {
		allowed[path] = true
	}
	for _, ref := range in.Assessment.Evidence {
		if ref.Kind == reviewcontract.EvidenceSourceSpan &&
			(!allowed[ref.Path] || (ref.HeadSHA != plan.TargetSHA && ref.HeadSHA != plan.Impact.BaselineSHA)) {
			return append(reasons, "impact_scope_violation")
		}
	}
	return reasons
}

func validateQualificationIdentity(in FullQualificationInput) error {
	run, plan, authority := in.Run, in.Run.EvidencePlan, in.Authority
	profile := reviewcontract.EffectiveQualificationProfile(authority.QualificationProfile)
	if run.ID == "" || run.TriggerSource != domain.ReviewTriggerAuto || run.Status != domain.ReviewRunRunning ||
		run.Verdict != domain.VerdictNone || run.StrictPlanDigest == "" || plan == nil ||
		run.AssessmentAuthority == nil || !reflect.DeepEqual(*run.AssessmentAuthority, authority) || authority.Mode != reviewcontract.RunModeStrict ||
		!reviewcontract.ValidQualificationProfile(profile) ||
		authority.RunID != run.ID || authority.TargetSHA != run.TargetSHA || authority.PlanDigest != run.StrictPlanDigest ||
		in.Assessment.RunID != run.ID || in.Assessment.TargetSHA != run.TargetSHA || in.Assessment.PlanDigest != run.StrictPlanDigest ||
		plan.RunID != run.ID || !plan.MatchesRun(run) || plan.TargetSHA != authority.TargetSHA ||
		in.PolicyPin.RunID != run.ID || in.PolicyPin.TargetSHA != run.TargetSHA || in.PolicyPin.PRURL != run.PRURL ||
		in.PolicyPin.PinnedAt.IsZero() || !in.PolicyPin.Snapshot.Active || run.CreatedAt.IsZero() {
		return errors.New("review qualification: run, PR, head, plan, or policy identity mismatch")
	}
	if (run.ReviewPlan == nil && profile == reviewcontract.QualificationProfileStructuralOnly) ||
		(run.ReviewPlan != nil && reviewcontract.EffectiveQualificationProfile(run.ReviewPlan.QualificationProfile) != profile) {
		return errors.New("review qualification: run plan does not pin the server-selected qualification profile")
	}
	key, err := reviewledger.CanonicalPR(run.PRURL)
	if err != nil || key.Provider != plan.Provider || key.Host != plan.Host || key.Repository != plan.Repository || key.Number != plan.PRNumber ||
		in.CurrentPR.URL == "" || in.CurrentPR.Closed || in.CurrentPR.Merged || in.CurrentPR.Number != plan.PRNumber || in.CurrentPR.HeadSHA != run.TargetSHA || in.CurrentPR.BaseSHA != plan.BaseSHA ||
		!strings.EqualFold(in.CurrentPR.Provider, plan.Provider) || !strings.EqualFold(in.CurrentPR.Host, plan.Host) ||
		!strings.EqualFold(in.CurrentPR.Repo, plan.Repository) || !strings.EqualFold(in.CurrentPR.HeadRepo, plan.HeadRepository) ||
		!sameCanonicalPR(in.CurrentPR.URL, run.PRURL) ||
		!safeWorkspaceRepositoryPath(plan.WorkspaceRepositoryPath) {
		return errors.New("review qualification: current PR or child repository identity is stale or mismatched")
	}
	if plan.BaseSHA == "" || plan.MergeBaseSHA == "" || plan.TargetSHA == "" || plan.TargetTreeSHA == "" || plan.EvidenceID == "" ||
		!validGitObjectID(plan.BaseSHA) || !validGitObjectID(plan.MergeBaseSHA) || !validGitObjectID(plan.TargetSHA) || !validGitObjectID(plan.TargetTreeSHA) ||
		!validGitObjectID(plan.EvidenceID) || !validGitObjectID(plan.ArchiveSHA256) || !validGitObjectID(plan.SnapshotSHA256) || !validGitObjectID(plan.PatchSHA256) ||
		(plan.GitlinksSHA256 != "" && !validSHA256Hex(plan.GitlinksSHA256)) ||
		!strings.EqualFold(plan.Provider, "github") {
		return errors.New("review qualification: immutable evidence plan is incomplete")
	}
	if run.ReviewPlan != nil {
		if run.ReviewPlan.Mode == domain.ReviewPlanModeIncremental {
			impact := run.ReviewPlan.Impact
			if impact == nil || !domain.ValidReviewImpactPlan(*impact) || impact.BaselineRunID != run.ReviewPlan.BaselineRunID ||
				impact.BaselineSHA != run.ReviewPlan.BaselineSHA || impact.CurrentEvidenceID != plan.EvidenceID ||
				impact.TargetSHA != plan.TargetSHA || run.ReviewPlan.PolicyHash == "" {
				return errors.New("review qualification: incremental impact plan is missing, stale, or untrusted")
			}
		} else if run.ReviewPlan.Impact != nil {
			return errors.New("review qualification: non-incremental run carries an impact selection")
		}
	}
	return nil
}

func validateIncrementalAuthority(in FullQualificationInput) error {
	plan := in.Run.ReviewPlan
	if plan == nil || plan.Mode != domain.ReviewPlanModeIncremental {
		return nil
	}
	impact := plan.Impact
	if impact == nil || !domain.ValidReviewImpactPlan(*impact) || impact.TargetSHA != in.Run.TargetSHA || impact.CurrentEvidenceID != in.Run.EvidencePlan.EvidenceID {
		return errors.New("review qualification: incremental impact plan is invalid")
	}
	active := make([]string, 0)
	for id, finding := range in.Ledger.Findings {
		if isOutstandingImpactFinding(finding.State) {
			active = append(active, id)
		}
	}
	sort.Strings(active)
	if !equalSortedStrings(active, impact.OutstandingFindingIDs) {
		return errors.New("review qualification: impact plan omitted or changed an outstanding finding")
	}
	expected := append(append([]string{}, impact.OutstandingFindingIDs...), impact.RelevantResolvedIDs...)
	sort.Strings(expected)
	actual := make([]string, 0, len(in.Authority.PriorFindings))
	for _, finding := range in.Authority.PriorFindings {
		actual = append(actual, finding.ID)
	}
	sort.Strings(actual)
	if !equalSortedStrings(expected, actual) {
		return errors.New("review qualification: impact plan and strict prior finding authority differ")
	}
	for _, id := range impact.RelevantResolvedIDs {
		if finding, ok := in.Ledger.Findings[id]; !ok || finding.State != reviewledger.StateResolved {
			return errors.New("review qualification: impact plan includes an unknown resolved finding")
		}
	}
	return nil
}

func equalSortedStrings(left, right []string) bool {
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

func unqualifiedRecord(in FullQualificationInput, encoded []byte, reasons []string) FullQualification {
	witnesses := make([]reviewledger.Witness, len(in.Assessment.Findings))
	for i, finding := range in.Assessment.Findings {
		witnesses[i] = reviewledger.Witness{Key: reviewcontract.TextDigest(string(mustJSON([]any{in.Run.ID, i, finding.ID}))), Disputed: true}
	}
	record := reviewledger.FullRecord{Scope: "full", VerifiedAssessment: reviewcontract.TextDigest(string(encoded)),
		QualificationVersion: 1, EvidencePlanID: in.Run.EvidencePlan.EvidenceID, PolicyDigest: in.Assessment.Policy.Digest,
		QualificationProfile: reviewcontract.EffectiveQualificationProfile(in.Authority.QualificationProfile),
		HoldReasons:          reasons, Witnesses: witnesses, At: in.Run.CreatedAt.UTC()}
	return fullQualification(in, reviewledger.SealFullRecord(record))
}

func fullQualification(in FullQualificationInput, record reviewledger.FullRecord) FullQualification {
	return FullQualification{
		Record: record, Run: in.Run, Authority: in.Authority, Assessment: in.Assessment,
		PolicyPin: in.PolicyPin, Ledger: in.Ledger, CurrentPR: in.CurrentPR,
	}
}

func verifyPinnedSpan(root, targetSHA string, ref reviewcontract.EvidenceReference) bool {
	return VerifyPinnedSpan(root, targetSHA, ref)
}

// VerifyPinnedSpan verifies that ref matches an immutable regular file inside root
// pinned to targetSHA, checking its Git blob OID and exact line span SHA-256.
func VerifyPinnedSpan(root, targetSHA string, ref reviewcontract.EvidenceReference) bool {
	if root == "" || ref.HeadSHA != targetSHA || !safeQualificationPath(ref.Path) {
		return false
	}
	content, err := readRegularRepoFile(root, ref.Path)
	if err != nil {
		return false
	}
	return VerifySourceSpanContent(content, targetSHA, ref)
}

// VerifySourceSpanContent checks ref against already-read immutable blob bytes.
func VerifySourceSpanContent(content []byte, targetSHA string, ref reviewcontract.EvidenceReference) bool {
	if ref.HeadSHA != targetSHA || !safeQualificationPath(ref.Path) || len(content) > maxQualificationSourceFileBytes {
		return false
	}
	blob, ok := gitBlobOID(content, len(ref.BlobSHA))
	if !ok || blob != ref.BlobSHA {
		return false
	}
	span, ok := lineSpan(content, ref.StartLine, ref.EndLine)
	return ok && reviewcontract.TextDigest(string(span)) == ref.ContentSHA256
}

func readRegularRepoFile(root, relative string) ([]byte, error) {
	current := root
	parts := strings.Split(filepath.FromSlash(relative), string(filepath.Separator))
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, fs.ErrNotExist
		}
		if i < len(parts)-1 && !info.IsDir() {
			return nil, fs.ErrNotExist
		}
		if i == len(parts)-1 && (!info.Mode().IsRegular() || info.Size() > maxQualificationSourceFileBytes) {
			return nil, fs.ErrInvalid
		}
	}
	return os.ReadFile(current)
}

func lineSpan(content []byte, start, end int) ([]byte, bool) {
	if start < 1 || end < start || len(content) == 0 {
		return nil, false
	}
	starts, ends := []int{0}, make([]int, 0)
	for i, b := range content {
		if b == '\n' {
			ends = append(ends, i+1)
			starts = append(starts, i+1)
		}
	}
	if starts[len(starts)-1] < len(content) {
		ends = append(ends, len(content))
	}
	if end > len(ends) {
		return nil, false
	}
	return content[starts[start-1]:ends[end-1]], true
}

func gitBlobOID(content []byte, oidLength int) (string, bool) {
	header := []byte(fmt.Sprintf("blob %d\x00", len(content)))
	if oidLength == 40 {
		//nolint:gosec // Git object identity requires SHA-1 for repositories using that object format.
		hash := sha1.New()
		_, _ = hash.Write(header)
		_, _ = hash.Write(content)
		return hex.EncodeToString(hash.Sum(nil)), true
	}
	if oidLength == 64 {
		hash := sha256.New()
		_, _ = hash.Write(header)
		_, _ = hash.Write(content)
		return hex.EncodeToString(hash.Sum(nil)), true
	}
	return "", false
}

func qualifyCoverage(in FullQualificationInput, refs map[string]reviewcontract.EvidenceReference, verified map[string]bool, receipts map[string]TrustedReceipt) []string {
	qualified := make([]string, 0, len(in.Assessment.Coverage))
	for _, unit := range in.Assessment.Coverage {
		if unit.Status != reviewcontract.CoverageChecked || len(unit.EvidenceIDs) == 0 {
			continue
		}
		digest := coverageSubjectDigest(in, unit)
		allAttested := true
		for _, id := range unit.EvidenceIDs {
			ref, refOK := refs[id]
			receipt, receiptOK := receipts[id]
			if refOK && receiptOK && verified[id] && ref.SubjectSHA256 == digest && receipt.SubjectSHA256 == digest && contains(receipt.CoverageUnitIDs, unit.ID) {
				continue
			}
			allAttested = false
			break
		}
		if allAttested {
			qualified = append(qualified, unit.ID)
		}
	}
	sort.Strings(qualified)
	return qualified
}

func declareCoverage(in FullQualificationInput, refs map[string]reviewcontract.EvidenceReference, verified map[string]bool) []string {
	declared := make([]string, 0, len(in.Assessment.Coverage))
	for _, unit := range in.Assessment.Coverage {
		if unit.Status != reviewcontract.CoverageChecked || len(unit.EvidenceIDs) == 0 {
			continue
		}
		allEvidenceVerified := true
		hasCurrentEvidence := false
		for _, id := range unit.EvidenceIDs {
			ref, ok := refs[id]
			if !ok || !verified[id] {
				allEvidenceVerified = false
				break
			}
			if ref.HeadSHA == in.Run.TargetSHA {
				hasCurrentEvidence = true
			}
		}
		if allEvidenceVerified && hasCurrentEvidence {
			declared = append(declared, unit.ID)
		}
	}
	sort.Strings(declared)
	return declared
}

func qualifyDeterministicReceiptCoverage(
	in FullQualificationInput,
	refs map[string]reviewcontract.EvidenceReference,
	verified map[string]bool,
	receipts map[string]TrustedReceipt,
) []string {
	qualified := make([]string, 0)
	units := make(map[string]reviewcontract.CoverageUnit, len(in.Assessment.Coverage))
	for _, unit := range in.Assessment.Coverage {
		units[unit.ID] = unit
	}
	for _, requirement := range in.Authority.RequiredReceiptRequirements {
		for _, unitID := range requirement.Coverage {
			unit, exists := units[unitID]
			if !exists || unit.Status != reviewcontract.CoverageChecked || len(unit.EvidenceIDs) == 0 {
				continue
			}
			digest := coverageSubjectDigest(in, unit)
			allVerified := true
			foundRequiredReceipt := false
			for _, id := range unit.EvidenceIDs {
				ref, refOK := refs[id]
				receipt, receiptOK := receipts[id]
				if !refOK || !verified[id] {
					allVerified = false
					break
				}
				if ref.Kind == reviewcontract.EvidenceReceipt && ref.ProducerID == requirement.ProducerID && receiptOK &&
					receipt.ProducerKind == requirement.ProducerKind && ref.SubjectSHA256 == digest && receipt.SubjectSHA256 == digest &&
					contains(receipt.CoverageUnitIDs, unitID) {
					foundRequiredReceipt = true
				}
			}
			if allVerified && foundRequiredReceipt {
				qualified = append(qualified, unitID)
			}
		}
	}
	sort.Strings(qualified)
	return qualified
}

func coverageSubjectDigest(in FullQualificationInput, unit reviewcontract.CoverageUnit) string {
	return CoverageSubjectDigest(in.Run.ID, in.Run.PRURL, in.Run.TargetSHA, in.Run.StrictPlanDigest, in.Assessment.Policy.Digest, unit.ID, unit.EvidenceIDs)
}

// CoverageSubjectDigest computes the canonical SHA-256 subject digest binding
// a coverage unit to its exact run, PR, target head, plan, policy, and evidence IDs.
func CoverageSubjectDigest(runID, prURL, targetSHA, planDigest, policyDigest, unitID string, evidenceIDs []string) string {
	ids := append([]string(nil), evidenceIDs...)
	sort.Strings(ids)
	data := struct {
		RunID, PRURL, TargetSHA, PlanDigest, PolicyDigest, UnitID string
		EvidenceIDs                                               []string
	}{
		runID, prURL, targetSHA, planDigest, policyDigest, unitID, ids,
	}
	return reviewcontract.TextDigest(string(mustJSON(data)))
}

func regressionsComparable(in FullQualificationInput, refs map[string]reviewcontract.EvidenceReference, receipts map[string]TrustedReceipt, verified map[string]bool) bool {
	for _, finding := range in.Assessment.Findings {
		if finding.RuleID != reviewcontract.RuleRegression {
			continue
		}
		comparison := finding.Comparison
		if comparison == nil || comparison.Kind != reviewcontract.ComparisonTrustedPair || in.Ledger.LegacyHistoryUnknown ||
			in.Ledger.CoverageRevision < 1 || in.Ledger.VerifiedCoverageHeadSHA == "" || comparison.BaselineSHA != in.Ledger.VerifiedCoverageHeadSHA ||
			comparison.TargetSHA != in.Run.TargetSHA {
			return false
		}
		digest := reviewcontract.TextDigest(string(mustJSON(comparison)))
		comparisonReceipt, found := TrustedReceipt{}, false
		for _, id := range finding.EvidenceIDs {
			if receipt, ok := receipts[id]; ok && receipt.ComparisonDigest == digest && receipt.SubjectSHA256 == digest {
				comparisonReceipt, found = receipt, true
			}
		}
		if !found {
			return false
		}
		baseline, target := false, false
		for _, id := range finding.EvidenceIDs {
			ref, ok := refs[id]
			if !ok || ref.Kind != reviewcontract.EvidenceSourceSpan || !verified[id] {
				continue
			}
			if ref.HeadSHA == comparison.BaselineSHA && hasEvidenceAttestation(comparisonReceipt, id, evidenceReferenceDigest(ref)) {
				baseline = true
			}
			if ref.HeadSHA == comparison.TargetSHA {
				target = true
			}
		}
		if !baseline || !target {
			return false
		}
	}
	return true
}

func validReceipt(receipt TrustedReceipt, query ReceiptQuery, kind, subject string) bool {
	if receipt.RunID != query.RunID || !sameCanonicalPR(receipt.PRURL, query.PRURL) || receipt.TargetSHA != query.TargetSHA ||
		receipt.PlanDigest != query.PlanDigest || receipt.PolicyDigest != query.PolicyDigest || receipt.ProducerID != query.ProducerID ||
		receipt.ProducerKind != kind || receipt.ReceiptSHA256 != query.ReceiptSHA256 || receipt.SubjectSHA256 != subject ||
		!validSHA256(receipt.ReceiptSHA256) || !validSHA256(receipt.SubjectSHA256) ||
		(receipt.FindingDigest != "" && !validSHA256(receipt.FindingDigest)) ||
		(receipt.ComparisonDigest != "" && !validSHA256(receipt.ComparisonDigest)) ||
		len(receipt.CoverageUnitIDs) > maxQualificationCoverage || len(receipt.VerifiedEvidence) > maxQualificationEvidence {
		return false
	}
	seenCoverage, seenEvidence := map[string]bool{}, map[string]bool{}
	for _, id := range receipt.CoverageUnitIDs {
		if id == "" || seenCoverage[id] {
			return false
		}
		seenCoverage[id] = true
	}
	for _, attestation := range receipt.VerifiedEvidence {
		if attestation.ID == "" || !validSHA256(attestation.Digest) || seenEvidence[attestation.ID] {
			return false
		}
		seenEvidence[attestation.ID] = true
	}
	return true
}

func receiptMatchesAssessment(receipt TrustedReceipt, refs map[string]reviewcontract.EvidenceReference, coverage []reviewcontract.CoverageUnit) bool {
	for _, attestation := range receipt.VerifiedEvidence {
		ref, ok := refs[attestation.ID]
		if !ok || evidenceReferenceDigest(ref) != attestation.Digest {
			return false
		}
	}
	knownCoverage := make(map[string]bool, len(coverage))
	for _, unit := range coverage {
		knownCoverage[unit.ID] = true
	}
	for _, unitID := range receipt.CoverageUnitIDs {
		if !knownCoverage[unitID] {
			return false
		}
	}
	return true
}

func qualifyComparisonBaselineEvidence(in FullQualificationInput, refs map[string]reviewcontract.EvidenceReference, receipts map[string]TrustedReceipt, verified map[string]bool) {
	for _, finding := range in.Assessment.Findings {
		comparison := finding.Comparison
		if finding.RuleID != reviewcontract.RuleRegression || comparison == nil || comparison.Kind != reviewcontract.ComparisonTrustedPair {
			continue
		}
		digest := reviewcontract.TextDigest(string(mustJSON(comparison)))
		for _, receiptID := range finding.EvidenceIDs {
			receipt, ok := receipts[receiptID]
			if !ok || receipt.ComparisonDigest != digest || receipt.SubjectSHA256 != digest {
				continue
			}
			for _, evidenceID := range finding.EvidenceIDs {
				ref, ok := refs[evidenceID]
				if ok && ref.Kind == reviewcontract.EvidenceSourceSpan && ref.HeadSHA == comparison.BaselineSHA &&
					hasEvidenceAttestation(receipt, evidenceID, evidenceReferenceDigest(ref)) {
					verified[evidenceID] = true
				}
			}
		}
	}
}

func hasEvidenceAttestation(receipt TrustedReceipt, id, digest string) bool {
	for _, attestation := range receipt.VerifiedEvidence {
		if attestation.ID == id && attestation.Digest == digest {
			return true
		}
	}
	return false
}

func evidenceReferenceDigest(ref reviewcontract.EvidenceReference) string {
	return reviewcontract.TextDigest(string(mustJSON(ref)))
}

func producerByID(policy reviewcontract.Policy, id string) (reviewcontract.EvidenceProducer, bool) {
	for _, producer := range policy.EvidenceProducers {
		if producer.ID == id {
			return producer, true
		}
	}
	return reviewcontract.EvidenceProducer{}, false
}

func equalAcceptance(left, right []reviewcontract.AcceptanceClause) bool {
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

func sameCanonicalPR(left, right string) bool {
	l, errL := domain.ParseChangeRequestURL(left)
	r, errR := domain.ParseChangeRequestURL(right)
	return errL == nil && errR == nil && l.Key() == r.Key()
}

func safeWorkspaceRepositoryPath(value string) bool {
	if value == "." {
		return true
	}
	return safeQualificationPath(value)
}

// SafeQualificationPath validates that value is a normalized relative repository path.
func SafeQualificationPath(value string) bool {
	return safeQualificationPath(value)
}

func safeQualificationPath(value string) bool {
	if value == "" || strings.Contains(value, "\\") || path.IsAbs(value) || path.Clean(value) != value {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func validGitObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

func validSHA256(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}

func contains(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func sortedKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > 32 {
		keys = keys[:32]
	}
	return keys
}

func mustJSON(value any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}
