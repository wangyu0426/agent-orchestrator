// Package reviewledger contains the deterministic, server-side reducer for
// durable per-PR review findings. It does not schedule reviews or publish
// effects; callers persist its output with the existing review transaction.
package reviewledger

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

var (
	// ErrInvalid reports a malformed or unauthorized ledger operation.
	ErrInvalid = errors.New("review ledger: invalid submission")
	// ErrStale reports a compare-and-swap or lineage mismatch.
	ErrStale = errors.New("review ledger: stale revision or head")
	// ErrConflict reports a replay or identity conflict.
	ErrConflict = errors.New("review ledger: conflicting submission")
)

// Key identifies one canonical provider, repository, and pull request.
type Key struct {
	Provider   string
	Host       string
	Repository string
	Number     int
}

// CanonicalPR parses a supported change-request URL into its canonical key.
func CanonicalPR(raw string) (Key, error) {
	ref, err := domain.ParseChangeRequestURL(raw)
	if err != nil {
		return Key{}, fmt.Errorf("%w: canonical PR URL is required: %w", ErrInvalid, err)
	}
	return Key{Provider: ref.Provider, Host: ref.Host, Repository: ref.Repository, Number: ref.Number}, nil
}

// FindingState is the current durable lifecycle state of one finding.
type FindingState string

const (
	// StateOpen is an unresolved blocking obligation.
	StateOpen FindingState = "open"
	// StateHeld is an unresolved obligation fenced by uncertainty.
	StateHeld FindingState = "held"
	// StateResolved records an evidence-backed repair.
	StateResolved FindingState = "resolved"
	// StateAdvisory records a non-blocking observation.
	StateAdvisory FindingState = "advisory"
	// StateConfirmed records an owner-confirmed blocking obligation.
	StateConfirmed FindingState = "confirmed"
	// StateRejected records an owner-rejected finding.
	StateRejected FindingState = "rejected"
	// StateDeferred records an owner-approved, time-bounded deferral.
	StateDeferred FindingState = "deferred"
)

// Finding is the current projection of an immutable finding identity.
type Finding struct {
	ID                      string
	RuleID                  reviewcontract.RuleID
	Origin                  reviewcontract.FindingOrigin
	State                   FindingState
	Disposition             reviewcontract.ApprovalDisposition
	FindingJSON             string
	EvidenceJSON            string
	ResolutionEvidenceJSON  string
	PreviousFindingID       string
	RecurrenceCount         int
	OriginRunID             string
	OriginHeadSHA           string
	OriginPolicyOwnerID     string
	OriginPolicyRevision    string
	OriginPolicyDigest      string
	LatestRunID             string
	LatestHeadSHA           string
	LatestPolicyRevision    string
	LatestPolicyDigest      string
	DeferralPolicyID        string
	DeferralPredicate       string
	DeferralContainment     string
	DeferralExpiry          string
	DeferralAccountableRole string
	DeferralExpiresAt       string
}

// Ledger is the bounded operational view of one PR's finding history. All
// outstanding findings are retained; inactive history outside the view can be
// loaded explicitly by ID without changing durable storage.
type Ledger struct {
	Key                       Key
	QualificationProfile      reviewcontract.QualificationProfile
	Revision                  int64
	BaseSHA                   string
	TargetSHA                 string
	PolicyOwnerID             string
	PolicyRevision            string
	PolicyDigest              string
	PolicyJSON                string
	CoverageRevision          int64
	VerifiedCoverageHeadSHA   string
	PlanDigest                string
	HoldActive                bool
	HoldReason                string
	DecisionBasisJSON         string
	OwnerRequestRevision      int64
	OwnerRequestPayloadDigest string
	LegacyHistoryUnknown      bool
	FindingCount              int
	// FindingsTruncated reports inactive history outside the bounded operational view.
	// Every outstanding finding remains available for reducer validation.
	FindingsTruncated bool
	Findings          map[string]Finding
}

// MaxFindingsInPlanContext bounds inactive history loaded alongside outstanding findings.
const MaxFindingsInPlanContext = 500

// MaxTransitionPageSize bounds one read-only transition page.
const MaxTransitionPageSize = 200

// TransitionRecord is one immutable row from the per-PR transition history.
type TransitionRecord struct {
	ID                        string
	LedgerRevision            int64
	Ordinal                   int
	FindingID                 string
	Kind                      string
	PreviousFindingID         string
	RunID                     string
	Actor                     string
	BaseSHA                   string
	HeadSHA                   string
	PolicyOwnerID             string
	PolicyRevision            string
	PolicyDigest              string
	CoverageRevision          int64
	VerifiedCoverageHeadSHA   string
	PlanDigest                string
	FromState                 string
	ToState                   string
	EvidenceJSON              string
	Reason                    string
	DecisionBasisJSON         string
	OwnerRequestRevision      int64
	OwnerRequestPayloadDigest string
	PayloadJSON               string
	CreatedAt                 string
}

// TransitionCursor identifies the exclusive position before which to read older transitions.
type TransitionCursor struct {
	LedgerRevision int64
	Ordinal        int
}

// TransitionPage contains a bounded newest-first history page.
type TransitionPage struct {
	Items      []TransitionRecord
	HasMore    bool
	NextCursor *TransitionCursor
}

// Transition is a reducer-produced lifecycle change awaiting persistence.
type Transition struct {
	ID                string
	FindingID         string
	Kind              string
	PreviousFindingID string
	FromState         FindingState
	ToState           FindingState
	EvidenceJSON      string
	Reason            string
	PayloadJSON       string
}

// CommitInput joins a strict review result with the server-authoritative run context.
type CommitInput struct {
	Full                     *FullRecord
	Run                      domain.ReviewRun
	Authority                reviewcontract.RunAuthority
	Assessment               *reviewcontract.Assessment
	ExpectedRevision         int64
	CoverageRevision         int64
	RequestDigest            string
	Verdict                  string
	DecisionBasisJSON        string
	LatestHeadSHA            string
	CurrentPolicyRevision    string
	CurrentPolicyDigest      string
	Body                     string
	GithubReviewID           string
	GithubReviewState        string
	GithubReviewAuthor       string
	GithubReviewCommitSHA    string
	GithubReviewError        string
	GithubRequestFingerprint string
	AutoInjectReview         bool
}

// Prepared contains the validated ledger/result rows to write in one transaction.
type Prepared struct {
	Decision                 FullDecision
	Key                      Key
	RunID                    string
	Actor                    string
	BaseSHA                  string
	TargetSHA                string
	PolicyOwnerID            string
	PolicyRevision           string
	PolicyDigest             string
	PolicyJSON               string
	CoverageRevision         int64
	VerifiedCoverageRevision int64
	VerifiedCoverageHeadSHA  string
	PlanDigest               string
	ExpectedRevision         int64
	NextRevision             int64
	RequestDigest            string
	Status                   string
	Verdict                  string
	HoldActive               bool
	HoldReason               string
	DecisionBasisJSON        string
	LegacyHistoryUnknown     bool
	AssessmentJSON           string
	ReceiptJSON              string
	Findings                 []Finding
	Transitions              []Transition
	AssignedIDs              map[int]string
}

// SubmissionDigest fingerprints the reviewer result and the existing review
// result fields that are committed atomically with it. It deliberately omits
// mutable current-head/policy observations and the caller's idempotency value:
// those are checked for a new commit, while a replay of an accepted packet
// must return its original receipt after later repository changes.
func SubmissionDigest(in CommitInput) (string, error) {
	if in.Full != nil {
		// Only recorded authority and assessment inputs participate in strict replay.
		raw, err := json.Marshal(struct {
			Plan       string
			Assessment *reviewcontract.Assessment
			Record     *FullRecord
			Inject     bool
		}{FullPlanDigest(in), in.Assessment, in.Full, in.AutoInjectReview})
		if err != nil {
			return "", fmt.Errorf("encode full review identity: %w", err)
		}
		return DigestPayload(raw), nil
	}
	identity := struct {
		RunID             string
		ReviewID          string
		SessionID         string
		PRURL             string
		TargetSHA         string
		TriggerSource     domain.ReviewTriggerSource
		EvidencePlan      *domain.ReviewEvidencePlan
		Authority         reviewcontract.RunAuthority
		Assessment        *reviewcontract.Assessment
		CoverageRevision  int64
		Verdict           string
		DecisionBasis     string
		Body              string
		GithubReviewID    string
		GithubState       string
		GithubAuthor      string
		GithubCommitSHA   string
		GithubError       string
		GithubFingerprint string
		AutoInject        bool
	}{
		RunID: in.Run.ID, ReviewID: in.Run.ReviewID, SessionID: string(in.Run.SessionID),
		PRURL: in.Run.PRURL, TargetSHA: in.Run.TargetSHA, TriggerSource: in.Run.TriggerSource,
		EvidencePlan: in.Run.EvidencePlan, Authority: in.Authority, Assessment: in.Assessment,
		CoverageRevision: in.CoverageRevision, Verdict: in.Verdict, DecisionBasis: normalizeJSON(in.DecisionBasisJSON),
		Body: in.Body, GithubReviewID: in.GithubReviewID, GithubState: in.GithubReviewState,
		GithubAuthor: in.GithubReviewAuthor, GithubCommitSHA: in.GithubReviewCommitSHA,
		GithubError: in.GithubReviewError, GithubFingerprint: in.GithubRequestFingerprint,
		AutoInject: in.AutoInjectReview,
	}
	b, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode review submission identity: %w", err)
	}
	digest := sha256.Sum256(b)
	return hex.EncodeToString(digest[:]), nil
}

// Prepare validates the typed result against server authority and reduces it
// against the current durable state. New IDs and origin are assigned here,
// never by the reviewer. The returned payload can be committed atomically with
// the existing review-run result.
func Prepare(current Ledger, in CommitInput) (Prepared, error) {
	if in.Full != nil || in.Run.StrictPlanDigest != "" {
		return Prepared{}, ErrInvalid
	}
	return prepare(current, in, Usage{})
}

// EvaluateFull is also the offline shadow entry point. It has no effect dependencies.
func EvaluateFull(current Ledger, in CommitInput, usage Usage) (Prepared, error) {
	if err := checkRecord(current, in, usage); err != nil {
		return Prepared{}, err
	}
	in.Verdict = ""
	var err error
	in.RequestDigest, err = SubmissionDigest(in)
	if err != nil {
		return Prepared{}, err
	}
	return prepare(current, in, usage)
}

func prepare(current Ledger, in CommitInput, usage Usage) (Prepared, error) {
	if in.Run.ID == "" || in.Run.TargetSHA == "" || !validDigest(in.RequestDigest) || in.CoverageRevision < 1 {
		return Prepared{}, fmt.Errorf("%w: run, target, request digest and coverage revision are required", ErrInvalid)
	}
	key, err := CanonicalPR(in.Run.PRURL)
	if err != nil {
		return Prepared{}, err
	}
	if current.Key != (Key{}) && current.Key != key {
		return Prepared{}, fmt.Errorf("%w: ledger belongs to another canonical PR", ErrInvalid)
	}
	if current.Revision != in.ExpectedRevision {
		return Prepared{}, fmt.Errorf("%w: expected revision %d, current revision %d", ErrStale, in.ExpectedRevision, current.Revision)
	}
	if in.LatestHeadSHA == "" || in.LatestHeadSHA != in.Run.TargetSHA {
		return Prepared{}, fmt.Errorf("%w: review head %q is no longer current (%q)", ErrStale, in.Run.TargetSHA, in.LatestHeadSHA)
	}
	if in.CurrentPolicyRevision == "" || in.CurrentPolicyRevision != in.Authority.Policy.Revision ||
		in.CurrentPolicyDigest == "" || in.CurrentPolicyDigest != assessmentPolicyDigest(in.Assessment) {
		return Prepared{}, fmt.Errorf("%w: pinned policy is no longer current", ErrStale)
	}
	if in.Authority.Mode != reviewcontract.RunModeStrict || in.Authority.RunID != in.Run.ID || in.Authority.TargetSHA != in.Run.TargetSHA {
		return Prepared{}, fmt.Errorf("%w: strict run authority does not match the stored run", ErrInvalid)
	}
	if in.Run.EvidencePlan == nil || !in.Run.EvidencePlan.MatchesRun(in.Run) ||
		in.Run.EvidencePlan.Provider != key.Provider || in.Run.EvidencePlan.Host != key.Host ||
		in.Run.EvidencePlan.Repository != key.Repository || in.Run.EvidencePlan.PRNumber != key.Number {
		return Prepared{}, fmt.Errorf("%w: exact immutable run evidence does not match the canonical PR", ErrInvalid)
	}
	if in.Assessment == nil {
		return Prepared{}, fmt.Errorf("%w: strict review requires a typed assessment", ErrInvalid)
	}
	if current.Findings == nil {
		current.Findings = map[string]Finding{}
	}
	if err := matchPriorAuthority(current, in.Authority.PriorFindings); err != nil {
		return Prepared{}, err
	}

	assessment, err := cloneAssessment(in.Assessment)
	if err != nil {
		return Prepared{}, fmt.Errorf("%w: copy assessment: %w", ErrInvalid, err)
	}
	assigned := make(map[int]string)
	priorIDs := make(map[string]reviewcontract.PriorFinding, len(assessment.Prior))
	for _, prior := range assessment.Prior {
		priorIDs[prior.ID] = prior
	}
	for i := range assessment.Findings {
		finding := &assessment.Findings[i]
		if finding.PriorID != "" {
			previous, exists := current.Findings[finding.PriorID]
			if !exists {
				return Prepared{}, fmt.Errorf("%w: unknown prior finding id %q", ErrInvalid, finding.PriorID)
			}
			if finding.ID != "" && finding.ID != finding.PriorID {
				return Prepared{}, fmt.Errorf("%w: finding alias %q conflicts with prior id %q", ErrConflict, finding.ID, finding.PriorID)
			}
			if _, listed := priorIDs[finding.PriorID]; !listed {
				return Prepared{}, fmt.Errorf("%w: finding references a prior id omitted from the transition set", ErrInvalid)
			}
			transition := priorIDs[finding.PriorID].Transition
			if transition != reviewcontract.PriorRetained && transition != reviewcontract.PriorReopened && transition != reviewcontract.PriorHeld {
				return Prepared{}, fmt.Errorf("%w: transition %q cannot carry a replacement finding payload", ErrInvalid, transition)
			}
			finding.ID = finding.PriorID
			finding.Origin = previous.Origin
			if finding.RuleID != previous.RuleID {
				return Prepared{}, fmt.Errorf("%w: rule for stable finding %q cannot be remapped", ErrConflict, finding.ID)
			}
			continue
		}
		if finding.ID != "" {
			if in.Full != nil {
				// Typed full assessments require an ID for packet-local references,
				// but that reviewer-authored label is not a durable ledger identity.
				// Replace it below with the deterministic ID issued by the daemon.
				finding.ID = ""
			} else {
				if _, exists := current.Findings[finding.ID]; exists {
					return Prepared{}, fmt.Errorf("%w: existing finding %q requires an explicit prior reference", ErrConflict, finding.ID)
				}
				return Prepared{}, fmt.Errorf("%w: reviewer supplied an ID that was not issued by the daemon", ErrInvalid)
			}
		}
		var id string
		if in.Full != nil {
			id = "finding-" + DigestPayload([]byte(fmt.Sprintf("%s/%d", in.Run.ID, i)))[:32]
		} else {
			id, err = newFindingID()
		}
		if err != nil {
			return Prepared{}, fmt.Errorf("issue finding id: %w", err)
		}
		finding.ID = id
		if current.LegacyHistoryUnknown {
			finding.Origin = reviewcontract.OriginUnknown
		} else if current.Revision == 0 {
			finding.Origin = reviewcontract.OriginFirstPass
		} else {
			finding.Origin = reviewcontract.OriginLateDiscovery
		}
		assigned[i] = id
	}
	validate := reviewcontract.ValidateAssessment
	if in.Full != nil {
		validate = reviewcontract.ValidateFullAssessment
	}
	if err := validate(in.Authority, assessment); err != nil {
		return Prepared{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if in.Full == nil && !hasHold(assessment) {
		sub := reviewcontract.Submission{RunID: in.Run.ID, Verdict: in.Verdict, Assessment: assessment}
		if err := sub.Validate(map[string]reviewcontract.RunAuthority{in.Run.ID: in.Authority}); err != nil {
			return Prepared{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	} else if strings.TrimSpace(in.Verdict) != "" {
		return Prepared{}, fmt.Errorf("%w: a held assessment cannot carry a verdict", ErrInvalid)
	}
	policyJSON, err := json.Marshal(in.Authority.Policy)
	if err != nil {
		return Prepared{}, fmt.Errorf("%w: encode pinned owner policy: %w", ErrInvalid, err)
	}

	prepared := Prepared{
		Key: key, RunID: in.Run.ID, Actor: "reviewer:" + string(in.Run.Harness),
		BaseSHA: in.Run.EvidencePlan.BaseSHA, TargetSHA: in.Run.TargetSHA,
		PolicyOwnerID: in.Authority.Policy.OwnerID, PolicyRevision: in.Authority.Policy.Revision,
		PolicyDigest: assessment.Policy.Digest, PolicyJSON: string(policyJSON), CoverageRevision: in.CoverageRevision,
		VerifiedCoverageRevision: current.CoverageRevision, VerifiedCoverageHeadSHA: current.VerifiedCoverageHeadSHA,
		PlanDigest: in.Authority.PlanDigest, ExpectedRevision: in.ExpectedRevision,
		NextRevision: current.Revision + 1, RequestDigest: in.RequestDigest,
		Status: "accepted", Verdict: in.Verdict, DecisionBasisJSON: normalizeJSON(in.DecisionBasisJSON),
		LegacyHistoryUnknown: current.LegacyHistoryUnknown, AssignedIDs: assigned,
	}
	prepared.HoldActive, prepared.HoldReason = hasHold(assessment), holdReason(assessment)
	sort.Slice(prepared.Findings, func(i, j int) bool { return prepared.Findings[i].ID < prepared.Findings[j].ID })
	if current.HoldActive {
		prepared.HoldActive = true
		prepared.HoldReason = current.HoldReason
	}
	assessmentJSON, err := json.Marshal(assessment)
	if err != nil {
		return Prepared{}, fmt.Errorf("%w: encode assessment: %w", ErrInvalid, err)
	}
	prepared.AssessmentJSON = string(assessmentJSON)

	findings := make(map[string]Finding, len(current.Findings)+len(assessment.Findings))
	for id, finding := range current.Findings {
		findings[id] = finding
	}
	for i := range assessment.Findings {
		f := assessment.Findings[i]
		findingJSON, _ := json.Marshal(f)
		evidenceJSON, _ := evidenceJSON(assessment.Evidence, f.EvidenceIDs)
		if f.PriorID == "" {
			state := stateForDisposition(f.Disposition)
			var expiry string
			if in.Full != nil && f.Disposition == reviewcontract.ApprovalAdvisory && f.Deferrability == reviewcontract.DeferralAllowed {
				state = StateDeferred
				expiry = in.Full.Witnesses[i].ExpiresAt.UTC().Format(time.RFC3339Nano)
			}
			findings[f.ID] = Finding{
				ID: f.ID, RuleID: f.RuleID, Origin: f.Origin, State: state, Disposition: f.Disposition,
				FindingJSON: string(findingJSON), EvidenceJSON: evidenceJSON, PreviousFindingID: "",
				OriginRunID: in.Run.ID, OriginHeadSHA: in.Run.TargetSHA,
				OriginPolicyOwnerID: in.Authority.Policy.OwnerID, OriginPolicyRevision: in.Authority.Policy.Revision,
				OriginPolicyDigest: assessment.Policy.Digest, LatestRunID: in.Run.ID, LatestHeadSHA: in.Run.TargetSHA,
				LatestPolicyRevision: in.Authority.Policy.Revision, LatestPolicyDigest: assessment.Policy.Digest,
				DeferralPolicyID: f.DeferralPolicyID, DeferralPredicate: f.DeferralPredicate,
				DeferralContainment: f.Containment, DeferralExpiry: f.DeferralExpiry,
				DeferralAccountableRole: f.AccountableRole, DeferralExpiresAt: expiry,
			}
			prepared.Transitions = append(prepared.Transitions, Transition{Kind: "new", FindingID: f.ID, ToState: state, EvidenceJSON: evidenceJSON, PayloadJSON: string(findingJSON)})
			continue
		}
	}
	for _, prior := range assessment.Prior {
		old, exists := findings[prior.ID]
		if !exists {
			return Prepared{}, fmt.Errorf("%w: prior finding %q disappeared", ErrStale, prior.ID)
		}
		to := old.State
		switch prior.Transition {
		case reviewcontract.PriorRetained:
		case reviewcontract.PriorResolved:
			to = StateResolved
		case reviewcontract.PriorReopened:
			if old.State != StateResolved && old.State != StateRejected {
				return Prepared{}, fmt.Errorf("%w: finding %q can reopen only after resolution or rejection", ErrInvalid, prior.ID)
			}
			to = StateOpen
			for _, updated := range assessment.Findings {
				if updated.PriorID == prior.ID {
					to = stateForDisposition(updated.Disposition)
					break
				}
			}
			old.RecurrenceCount++
		case reviewcontract.PriorHeld:
			to = StateHeld
		case reviewcontract.PriorAdvisory:
			if old.State != StateAdvisory {
				return Prepared{}, fmt.Errorf("%w: blocker or hold %q cannot be reclassified as advisory", ErrInvalid, prior.ID)
			}
			to = StateAdvisory
		case reviewcontract.PriorDeferred:
			to = StateDeferred
			old.DeferralPolicyID, old.DeferralPredicate = prior.DeferralPolicyID, prior.DeferralPredicate
			old.DeferralContainment, old.DeferralExpiry = prior.Containment, prior.DeferralExpiry
			old.DeferralAccountableRole = prior.AccountableRole
		default:
			return Prepared{}, fmt.Errorf("%w: unsupported prior transition %q", ErrInvalid, prior.Transition)
		}
		prev := old.State
		old.State = to
		old.LatestRunID, old.LatestHeadSHA = in.Run.ID, in.Run.TargetSHA
		old.LatestPolicyRevision, old.LatestPolicyDigest = in.Authority.Policy.Revision, assessment.Policy.Digest
		if prior.Transition == reviewcontract.PriorResolved || prior.Transition == reviewcontract.PriorReopened {
			old.ResolutionEvidenceJSON, _ = evidenceJSON(assessment.Evidence, prior.EvidenceIDs)
		}
		findings[prior.ID] = old
		transitionEvidence, _ := evidenceJSON(assessment.Evidence, prior.EvidenceIDs)
		prepared.Transitions = append(prepared.Transitions, Transition{
			FindingID: prior.ID, Kind: string(prior.Transition), PreviousFindingID: prior.ID,
			FromState: prev, ToState: to, EvidenceJSON: transitionEvidence,
			Reason: prior.Reason, PayloadJSON: marshalString(prior),
		})
	}
	for _, f := range assessment.Findings {
		if f.PriorID == "" {
			continue
		}
		old := findings[f.ID]
		findingJSON, _ := json.Marshal(f)
		old.FindingJSON, old.RuleID = string(findingJSON), f.RuleID
		old.Disposition = f.Disposition
		old.EvidenceJSON, _ = evidenceJSON(assessment.Evidence, f.EvidenceIDs)
		old.LatestRunID, old.LatestHeadSHA = in.Run.ID, in.Run.TargetSHA
		old.LatestPolicyRevision, old.LatestPolicyDigest = in.Authority.Policy.Revision, assessment.Policy.Digest
		findings[f.ID] = old
	}
	for _, finding := range findings {
		prepared.Findings = append(prepared.Findings, finding)
		if finding.State == StateHeld {
			prepared.HoldActive = true
			if prepared.HoldReason == "" {
				prepared.HoldReason = "an unresolved finding remains held"
			}
		}
	}
	sort.Slice(prepared.Findings, func(i, j int) bool { return prepared.Findings[i].ID < prepared.Findings[j].ID })
	if current.HoldActive {
		resolvedHeld, hadHeld := previouslyHeldFindingsResolved(current, assessment)
		if !hasHold(assessment) && (!hadHeld || resolvedHeld) {
			prepared.HoldActive, prepared.HoldReason = false, ""
		} else {
			prepared.HoldActive, prepared.HoldReason = true, current.HoldReason
		}
	}
	if in.Full != nil {
		d := decide(current, in, assessment, prepared, usage)
		prepared.Decision = d
		prepared.DecisionBasisJSON = marshalString(struct {
			Authority  reviewcontract.RunAuthority
			Submitted  *reviewcontract.Assessment
			AutoInject bool
			Record     *FullRecord
			Decision   FullDecision
			Usage      Usage
		}{in.Authority, in.Assessment, in.AutoInjectReview, in.Full, d, usage})
		prepared.Verdict = string(d.Verdict)
		prepared.HoldActive = d.Verdict == ""
		prepared.HoldReason = d.Reason
	}
	if prepared.HoldActive {
		prepared.Status, prepared.Verdict = "held", ""
	} else if in.Full != nil && reviewcontract.EffectiveQualificationProfile(in.Authority.QualificationProfile) == reviewcontract.QualificationProfileReceiptQualified {
		prepared.VerifiedCoverageRevision = in.CoverageRevision
		prepared.VerifiedCoverageHeadSHA = in.Run.TargetSHA
	}
	for i := range prepared.Transitions {
		if in.Full != nil {
			prepared.Transitions[i].ID = fmt.Sprintf("full-%s-%d", in.Run.ID, i)
			continue
		}
		prepared.Transitions[i].ID, err = newTransitionID()
		if err != nil {
			return Prepared{}, fmt.Errorf("issue finding transition id: %w", err)
		}
	}
	receipt := struct {
		RunID          string         `json:"runId"`
		LedgerRevision int64          `json:"ledgerRevision"`
		RequestDigest  string         `json:"requestDigest"`
		Status         string         `json:"status"`
		Verdict        string         `json:"verdict"`
		HoldActive     bool           `json:"holdActive"`
		AssignedIDs    map[int]string `json:"assignedIds,omitempty"`
	}{in.Run.ID, prepared.NextRevision, in.RequestDigest, prepared.Status, prepared.Verdict, prepared.HoldActive, assigned}
	encodedReceipt, err := json.Marshal(receipt)
	if err != nil {
		return Prepared{}, fmt.Errorf("encode finding receipt: %w", err)
	}
	prepared.ReceiptJSON = string(encodedReceipt)
	return prepared, nil
}

// ValidatePriorAuthority checks that a run's prior obligations are complete
// and still match the authoritative per-PR ledger.
func ValidatePriorAuthority(current Ledger, prior []reviewcontract.PriorFindingAuthority) error {
	active := map[string]reviewcontract.PriorFindingAuthority{}
	for _, finding := range current.Findings {
		switch finding.State {
		case StateOpen, StateHeld, StateConfirmed, StateDeferred:
			active[finding.ID] = reviewcontract.PriorFindingAuthority{ID: finding.ID, Disposition: finding.Disposition, RuleID: finding.RuleID}
		}
	}
	provided := make(map[string]reviewcontract.PriorFindingAuthority, len(prior))
	for _, item := range prior {
		if _, duplicate := provided[item.ID]; duplicate || item.ID == "" {
			return fmt.Errorf("%w: duplicate or empty server prior finding id", ErrInvalid)
		}
		provided[item.ID] = item
	}
	if len(provided) < len(active) {
		return fmt.Errorf("%w: server plan omitted outstanding finding IDs", ErrStale)
	}
	for id, currentItem := range active {
		providedItem, ok := provided[id]
		if !ok || providedItem.Disposition != currentItem.Disposition || providedItem.RuleID != currentItem.RuleID {
			return fmt.Errorf("%w: prior finding authority differs for %q", ErrStale, id)
		}
	}
	for id, item := range provided {
		if _, ok := active[id]; ok {
			continue
		}
		stored, ok := current.Findings[id]
		if !ok || (stored.State != StateResolved && stored.State != StateRejected && stored.State != StateAdvisory) ||
			stored.RuleID != item.RuleID || stored.Disposition != item.Disposition {
			return fmt.Errorf("%w: prior finding authority is not a known resolved/advisory ID: %q", ErrStale, id)
		}
	}
	return nil
}

// PriorAuthority returns every currently outstanding finding in stable order.
// The result is suitable for a server-issued full plan; reviewers must still
// return an explicit transition for every ID.
func PriorAuthority(current Ledger) []reviewcontract.PriorFindingAuthority {
	prior := make([]reviewcontract.PriorFindingAuthority, 0, len(current.Findings))
	for _, finding := range current.Findings {
		switch finding.State {
		case StateOpen, StateHeld, StateConfirmed, StateDeferred:
			prior = append(prior, reviewcontract.PriorFindingAuthority{
				ID: finding.ID, Disposition: finding.Disposition, RuleID: finding.RuleID,
			})
		}
	}
	sort.Slice(prior, func(i, j int) bool { return prior[i].ID < prior[j].ID })
	return prior
}

func matchPriorAuthority(current Ledger, prior []reviewcontract.PriorFindingAuthority) error {
	return ValidatePriorAuthority(current, prior)
}

func assessmentPolicyDigest(a *reviewcontract.Assessment) string {
	if a == nil {
		return ""
	}
	return a.Policy.Digest
}

func validDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && strings.ToLower(value) == value
}

func previouslyHeldFindingsResolved(current Ledger, a *reviewcontract.Assessment) (allResolved, anyHeld bool) {
	allResolved = true
	for id, finding := range current.Findings {
		if finding.State != StateHeld {
			continue
		}
		anyHeld = true
		resolved := false
		for _, prior := range a.Prior {
			if prior.ID == id && (prior.Transition == reviewcontract.PriorResolved || prior.Transition == reviewcontract.PriorAdvisory || prior.Transition == reviewcontract.PriorDeferred) {
				resolved = true
				break
			}
		}
		if !resolved {
			allResolved = false
		}
	}
	return allResolved, anyHeld
}

func cloneAssessment(in *reviewcontract.Assessment) (*reviewcontract.Assessment, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out reviewcontract.Assessment
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func stateForDisposition(d reviewcontract.ApprovalDisposition) FindingState {
	switch d {
	case reviewcontract.ApprovalAdvisory:
		return StateAdvisory
	case reviewcontract.ApprovalHold:
		return StateHeld
	default:
		return StateOpen
	}
}

func hasHold(a *reviewcontract.Assessment) bool {
	if a.Completion != reviewcontract.CompletionComplete || a.Consistency != reviewcontract.ConsistencyChecked || len(a.Uncertainty) != 0 {
		return true
	}
	for _, f := range a.Findings {
		if f.Disposition == reviewcontract.ApprovalHold {
			return true
		}
	}
	for _, p := range a.Prior {
		if p.Transition == reviewcontract.PriorHeld {
			return true
		}
	}
	return false
}

func holdReason(a *reviewcontract.Assessment) string {
	for _, f := range a.Findings {
		if f.Disposition == reviewcontract.ApprovalHold && f.Claim.UncertaintyReason != "" {
			return f.Claim.UncertaintyReason
		}
	}
	if len(a.Uncertainty) != 0 {
		return strings.Join(a.Uncertainty, "; ")
	}
	if a.Completion != reviewcontract.CompletionComplete {
		return "review assessment is not complete"
	}
	if a.Consistency != reviewcontract.ConsistencyChecked {
		return "review assessment consistency is uncertain"
	}
	return "review assessment requires a non-verdict hold"
}

func evidenceJSON(all []reviewcontract.EvidenceReference, ids []string) (string, error) {
	byID := make(map[string]reviewcontract.EvidenceReference, len(all))
	for _, item := range all {
		byID[item.ID] = item
	}
	selected := make([]reviewcontract.EvidenceReference, 0, len(ids))
	for _, id := range ids {
		item, ok := byID[id]
		if !ok {
			return "", fmt.Errorf("unknown evidence id %q", id)
		}
		selected = append(selected, item)
	}
	b, err := json.Marshal(selected)
	return string(b), err
}

func normalizeJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "{}"
	}
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return "{}"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func marshalString(v any) string { b, _ := json.Marshal(v); return string(b) }

func newFindingID() (string, error)    { return randomID("finding-") }
func newTransitionID() (string, error) { return randomID("transition-") }
func randomID(prefix string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}
