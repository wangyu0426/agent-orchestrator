package review

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewreceipt"
)

type holdAdjudicationStore interface {
	InspectReviewHold(context.Context, string) (reviewledger.HoldSnapshot, error)
	RecordReviewFindingDecisionRequest(context.Context, string, reviewledger.DecisionRequestInput) (reviewledger.DecisionRequest, bool, error)
	ApplyReviewFindingOwnerDisposition(context.Context, string, reviewledger.OwnerDispositionInput) (reviewledger.OwnerDisposition, bool, error)
	LookupReviewFindingOwnerDisposition(context.Context, string) (reviewledger.OwnerDispositionLookup, bool, error)
	RecoverReviewHold(context.Context, string, reviewledger.HoldRecoveryInput) (reviewledger.HoldAdjudication, bool, error)
}

type sessionReviewRunsReader interface {
	ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error)
}

type projectRecordReader interface {
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
}

type holdRoundBudgetReader interface {
	GetAutoReviewRoundBudget(context.Context, string) (domain.AutoReviewRoundBudget, bool, error)
}

// HoldInspection captures owner-facing durable hold state, findings, audit
// trail, receipts, and strict authority status for one canonical PR.
type HoldInspection struct {
	PullRequestURL      string                          `json:"pullRequestUrl"`
	CurrentHeadSHA      string                          `json:"currentHeadSha,omitempty"`
	LedgerExists        bool                            `json:"ledgerExists"`
	HoldActive          bool                            `json:"holdActive"`
	HoldReason          string                          `json:"holdReason,omitempty"`
	Revision            int64                           `json:"revision"`
	TargetSHA           string                          `json:"targetSha,omitempty"`
	CoverageRevision    int64                           `json:"coverageRevision"`
	PlanDigest          string                          `json:"planDigest,omitempty"`
	PolicyOwnerID       string                          `json:"policyOwnerId,omitempty"`
	PolicyRevision      string                          `json:"policyRevision,omitempty"`
	PolicyDigest        string                          `json:"policyDigest,omitempty"`
	FindingCount        int                             `json:"findingCount"`
	HeldFindings        int                             `json:"heldFindings"`
	OutstandingFindings int                             `json:"outstandingFindings"`
	Findings            []reviewledger.Finding          `json:"findings"`
	DecisionRequest     *reviewledger.DecisionRequest   `json:"decisionRequest,omitempty"`
	Transitions         []reviewledger.TransitionRecord `json:"transitions,omitempty"`
	Adjudications       []reviewledger.HoldAdjudication `json:"adjudications,omitempty"`
	StrictStatus        *domain.StrictReviewStatus      `json:"strictStatus,omitempty"`
	Receipts            []domain.StrictReceiptRef       `json:"receipts,omitempty"`
	RoundBudget         *domain.AutoReviewRoundBudget   `json:"roundBudget,omitempty"`
}

// DisposeHoldFindingRequest describes an owner-authorized adjudication of a
// single finding while the PR finding ledger is under a strict review hold.
type DisposeHoldFindingRequest struct {
	PRURL             string                             `json:"prUrl,omitempty"`
	DispositionID     string                             `json:"dispositionId"`
	FindingID         string                             `json:"findingId"`
	Disposition       string                             `json:"disposition"`
	ExpectedRevision  int64                              `json:"expectedRevision"`
	RequestRevision   int64                              `json:"requestRevision,omitempty"`
	TargetSHA         string                             `json:"targetSha"`
	Evidence          []reviewcontract.EvidenceReference `json:"evidence"`
	DecisionBasisJSON string                             `json:"decisionBasisJson,omitempty"`
	Reason            string                             `json:"reason"`
	Actor             string                             `json:"actor,omitempty"`
	DeferralPolicyID  string                             `json:"deferralPolicyId,omitempty"`
	DeferralPredicate string                             `json:"deferralPredicate,omitempty"`
	Containment       string                             `json:"containment,omitempty"`
	DeferralExpiry    string                             `json:"deferralExpiry,omitempty"`
	AccountableRole   string                             `json:"accountableRole,omitempty"`
	ExpiresAt         time.Time                          `json:"expiresAt,omitempty"`
}

// DisposeHoldFindingResult reports the persisted owner disposition and post-change revision.
type DisposeHoldFindingResult struct {
	PullRequestURL string                        `json:"pullRequestUrl"`
	Disposition    reviewledger.OwnerDisposition `json:"disposition"`
	Replay         bool                          `json:"replay"`
	LedgerRevision int64                         `json:"ledgerRevision"`
	HoldActive     bool                          `json:"holdActive"`
	HeldFindings   int                           `json:"heldFindings"`
}

// RecoverHoldRequest authorizes clearing hold_active exclusively for a fresh
// strict full re-review once all contract conditions are satisfied.
type RecoverHoldRequest struct {
	PRURL                     string                             `json:"prUrl,omitempty"`
	AdjudicationID            string                             `json:"adjudicationId"`
	ExpectedRevision          int64                              `json:"expectedRevision"`
	ExpectedHoldReason        string                             `json:"expectedHoldReason,omitempty"`
	TargetSHA                 string                             `json:"targetSha"`
	CurrentHeadSHA            string                             `json:"currentHeadSha"`
	Evidence                  []reviewcontract.EvidenceReference `json:"evidence"`
	DecisionBasisJSON         string                             `json:"decisionBasisJson,omitempty"`
	Reason                    string                             `json:"reason"`
	Actor                     string                             `json:"actor,omitempty"`
	AcknowledgeActiveExposure bool                               `json:"acknowledgeActiveExposure,omitempty"`
}

// RecoverHoldResult reports the immutable hold adjudication audit row and replay flag.
type RecoverHoldResult struct {
	PullRequestURL string                        `json:"pullRequestUrl"`
	Adjudication   reviewledger.HoldAdjudication `json:"adjudication"`
	Replay         bool                          `json:"replay"`
	HoldActive     bool                          `json:"holdActive"`
}

// RecordRunReceipt authenticates and stores an external signed Ed25519 producer
// receipt bound to runID.
func (s *Service) RecordRunReceipt(ctx context.Context, runID string, signed reviewreceipt.SignedReceipt) (domain.StrictReceiptRef, bool, error) {
	if s.strictReceiptMgr == nil {
		return domain.StrictReceiptRef{}, false, fmt.Errorf("%w: trusted receipt manager is not configured", ErrInvalid)
	}
	ref, replay, err := s.strictReceiptMgr.RecordSignedReceipt(ctx, runID, signed)
	if err != nil {
		return domain.StrictReceiptRef{}, false, mapReceiptServiceErr(err)
	}
	return ref, replay, nil
}

// ListRunReceipts lists verified trusted receipt coordinates persisted for runID
// owned by workerID.
func (s *Service) ListRunReceipts(ctx context.Context, workerID domain.SessionID, runID string) ([]domain.StrictReceiptRef, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, fmt.Errorf("%w: run id is required", ErrInvalid)
	}
	if _, ok, err := s.store.GetSession(ctx, workerID); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("%w: session %q not found", ErrNotFound, workerID)
	}
	run, ok, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !ok || run.SessionID != workerID {
		return nil, fmt.Errorf("%w: review run %q not found on session %q", ErrNotFound, runID, workerID)
	}
	if s.strictReceiptMgr == nil {
		return []domain.StrictReceiptRef{}, nil
	}
	refs, err := s.strictReceiptMgr.ListRunReceiptRefs(ctx, runID)
	if err != nil {
		return nil, mapReceiptServiceErr(err)
	}
	if refs == nil {
		return []domain.StrictReceiptRef{}, nil
	}
	return refs, nil
}

// InspectHold returns durable strict hold state, findings, transitions,
// adjudications, trusted receipts, and strict status for one PR tracked by workerID.
func (s *Service) InspectHold(ctx context.Context, workerID domain.SessionID, prURL string) (HoldInspection, error) {
	holdStore, ok := s.store.(holdAdjudicationStore)
	if !ok {
		return HoldInspection{}, fmt.Errorf("%w: review hold adjudication store is unavailable", ErrInvalid)
	}
	sess, pr, err := s.resolveHoldSessionPR(ctx, workerID, prURL, false)
	if err != nil {
		return HoldInspection{}, err
	}
	canonicalURL := firstNonEmpty(pr.URL, pr.HTMLURL)
	snap, err := holdStore.InspectReviewHold(ctx, canonicalURL)
	if err != nil {
		return HoldInspection{}, mapHoldLedgerErr(err)
	}
	findings := make([]reviewledger.Finding, 0, len(snap.Ledger.Findings))
	heldCount := 0
	outstandingCount := 0
	for _, f := range snap.Ledger.Findings {
		findings = append(findings, f)
		if f.State == reviewledger.StateHeld {
			heldCount++
		}
		if f.State == reviewledger.StateOpen || f.State == reviewledger.StateHeld ||
			f.State == reviewledger.StateConfirmed || f.State == reviewledger.StateDeferred {
			outstandingCount++
		}
	}
	sort.Slice(findings, func(i, j int) bool { return findings[i].ID < findings[j].ID })

	out := HoldInspection{
		PullRequestURL:      canonicalURL,
		CurrentHeadSHA:      firstNonEmpty(snap.CurrentHeadSHA, pr.HeadSHA),
		LedgerExists:        snap.LedgerExists,
		HoldActive:          snap.Ledger.HoldActive,
		HoldReason:          snap.Ledger.HoldReason,
		Revision:            snap.Ledger.Revision,
		TargetSHA:           snap.Ledger.TargetSHA,
		CoverageRevision:    snap.Ledger.CoverageRevision,
		PlanDigest:          snap.Ledger.PlanDigest,
		PolicyOwnerID:       snap.Ledger.PolicyOwnerID,
		PolicyRevision:      snap.Ledger.PolicyRevision,
		PolicyDigest:        snap.Ledger.PolicyDigest,
		FindingCount:        snap.Ledger.FindingCount,
		HeldFindings:        heldCount,
		OutstandingFindings: outstandingCount,
		Findings:            findings,
		DecisionRequest:     snap.DecisionRequest,
		Transitions:         snap.Transitions,
		Adjudications:       snap.Adjudications,
	}
	if s.strictPilot != nil {
		hasContinuity := snap.LedgerExists && (snap.Ledger.HoldActive || snap.Ledger.FindingCount > 0 || snap.Ledger.CoverageRevision > 0)
		st := s.strictPilot.InspectPR(ctx, string(sess.ProjectID), canonicalURL, snap.Ledger.HoldActive, snap.Ledger.HoldReason, hasContinuity, nil)
		out.StrictStatus = &st
	}
	if runsReader, ok := s.store.(sessionReviewRunsReader); ok && s.strictReceiptMgr != nil {
		if runs, listErr := runsReader.ListReviewRunsBySession(ctx, workerID); listErr == nil {
			for i := len(runs) - 1; i >= 0; i-- {
				if runs[i].StrictPlanDigest == "" || !sameCanonicalHoldPR(runs[i].PRURL, canonicalURL) {
					continue
				}
				if refs, refErr := s.strictReceiptMgr.ListRunReceiptRefs(ctx, runs[i].ID); refErr == nil {
					out.Receipts = refs
				}
				break
			}
		}
	}
	if budgetReader, ok := s.store.(holdRoundBudgetReader); ok {
		if budget, found, budgetErr := budgetReader.GetAutoReviewRoundBudget(ctx, canonicalURL); budgetErr == nil && found {
			out.RoundBudget = &budget
		}
	}
	return out, nil
}

// DisposeHoldFinding records an evidence-verified owner finding disposition while
// a strict review hold is active. It never silently clears the global hold or
// weakens unresolved obligations.
func (s *Service) DisposeHoldFinding(ctx context.Context, workerID domain.SessionID, req DisposeHoldFindingRequest) (DisposeHoldFindingResult, error) {
	holdStore, ok := s.store.(holdAdjudicationStore)
	if !ok {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: review hold adjudication store is unavailable", ErrInvalid)
	}
	if strings.TrimSpace(req.DispositionID) == "" || strings.TrimSpace(req.FindingID) == "" || strings.TrimSpace(req.Reason) == "" || len(req.Evidence) == 0 {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: dispositionId, findingId, reason, and evidence are required", ErrInvalid)
	}
	if strings.TrimSpace(req.TargetSHA) == "" {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: targetSha is required", ErrInvalid)
	}
	if req.ExpectedRevision <= 0 {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: expectedRevision must be positive", ErrInvalid)
	}
	basisJSON := strings.TrimSpace(req.DecisionBasisJSON)
	if basisJSON == "" {
		basisJSON = "{}"
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "owner_capability"
	}

	sess, pr, err := s.resolveHoldSessionPR(ctx, workerID, req.PRURL, true)
	if err != nil {
		return DisposeHoldFindingResult{}, err
	}
	if pr.Closed || pr.Merged {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: cannot adjudicate hold on closed or merged PR %s", ErrConflict, pr.URL)
	}
	canonicalURL := firstNonEmpty(pr.URL, pr.HTMLURL)
	reqKey, err := reviewledger.CanonicalPR(canonicalURL)
	if err != nil {
		return DisposeHoldFindingResult{}, mapHoldLedgerErr(err)
	}

	// Idempotent replay check prior to mutating state or creating a new grouped request.
	if lookup, found, lookupErr := holdStore.LookupReviewFindingOwnerDisposition(ctx, req.DispositionID); lookupErr != nil {
		return DisposeHoldFindingResult{}, mapHoldLedgerErr(lookupErr)
	} else if found {
		existing := lookup.Disposition
		if lookup.Key != reqKey {
			return DisposeHoldFindingResult{}, fmt.Errorf("%w: disposition ID was reused for another canonical PR", ErrConflict)
		}
		candidateInput := reviewledger.OwnerDispositionInput{
			DispositionID:     req.DispositionID,
			FindingID:         req.FindingID,
			RequestRevision:   existing.RequestRevision,
			ExpectedRevision:  existing.ExpectedRevision,
			TargetSHA:         req.TargetSHA,
			PolicyOwnerID:     existing.PolicyOwnerID,
			PolicyRevision:    existing.PolicyRevision,
			PolicyDigest:      existing.PolicyDigest,
			CoverageRevision:  existing.CoverageRevision,
			PlanDigest:        existing.PlanDigest,
			Disposition:       req.Disposition,
			Evidence:          req.Evidence,
			DecisionBasisJSON: basisJSON,
			RequestDigest:     lookup.RequestPayloadDigest,
			Reason:            req.Reason,
			Actor:             actor,
			DeferralPolicyID:  req.DeferralPolicyID,
			DeferralPredicate: req.DeferralPredicate,
			Containment:       req.Containment,
			DeferralExpiry:    req.DeferralExpiry,
			AccountableRole:   req.AccountableRole,
			ExpiresAt:         req.ExpiresAt,
		}
		digest, digestErr := reviewledger.OwnerDispositionDigest(candidateInput)
		expectedMatch := req.ExpectedRevision == existing.ExpectedRevision || (lookup.RequestExpectedRevision > 0 && req.ExpectedRevision == lookup.RequestExpectedRevision)
		reqRevMatch := req.RequestRevision == 0 || req.RequestRevision == existing.RequestRevision
		if digestErr != nil || !expectedMatch || !reqRevMatch || digest != existing.RequestDigest {
			return DisposeHoldFindingResult{}, fmt.Errorf("%w: disposition ID was reused with different content", ErrConflict)
		}
		snap, err := holdStore.InspectReviewHold(ctx, canonicalURL)
		if err != nil {
			return DisposeHoldFindingResult{}, mapHoldLedgerErr(err)
		}
		return DisposeHoldFindingResult{
			PullRequestURL: canonicalURL,
			Disposition:    existing,
			Replay:         true,
			LedgerRevision: snap.Ledger.Revision,
			HoldActive:     snap.Ledger.HoldActive,
			HeldFindings:   countHeldFindings(snap.Ledger),
		}, nil
	}

	snap, err := holdStore.InspectReviewHold(ctx, canonicalURL)
	if err != nil {
		return DisposeHoldFindingResult{}, mapHoldLedgerErr(err)
	}
	if !snap.LedgerExists {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: no strict finding ledger exists for %s", ErrInvalid, canonicalURL)
	}
	if !snap.Ledger.HoldActive {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: PR %s does not have an active review hold", ErrConflict, canonicalURL)
	}
	if req.ExpectedRevision != snap.Ledger.Revision {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: expected ledger revision %d, current is %d", ErrConflict, req.ExpectedRevision, snap.Ledger.Revision)
	}
	if req.TargetSHA != snap.Ledger.TargetSHA || (pr.HeadSHA != "" && !strings.EqualFold(req.TargetSHA, pr.HeadSHA)) {
		return DisposeHoldFindingResult{}, fmt.Errorf("%w: targetSha %q does not match held commit %q / PR head %q", ErrConflict, req.TargetSHA, snap.Ledger.TargetSHA, pr.HeadSHA)
	}
	if err := s.verifyHoldEvidence(ctx, sess, canonicalURL, req.TargetSHA, snap.Ledger.PolicyDigest, req.Evidence); err != nil {
		return DisposeHoldFindingResult{}, err
	}

	var reqRevision int64
	var reqDigest string
	effectiveExpectedRevision := req.ExpectedRevision
	if req.RequestRevision > 0 {
		if snap.DecisionRequest == nil || snap.DecisionRequest.Revision != req.RequestRevision {
			return DisposeHoldFindingResult{}, fmt.Errorf("%w: grouped decision request revision %d is not active", ErrConflict, req.RequestRevision)
		}
		reqRevision = snap.DecisionRequest.Revision
		reqDigest = snap.DecisionRequest.PayloadDigest
	} else if snap.DecisionRequest != nil &&
		snap.DecisionRequest.TargetSHA == req.TargetSHA &&
		snap.DecisionRequest.PolicyDigest == snap.Ledger.PolicyDigest &&
		snap.DecisionRequest.PlanDigest == snap.Ledger.PlanDigest &&
		containsHoldString(snap.DecisionRequest.FindingIDs, req.FindingID) {
		reqRevision = snap.DecisionRequest.Revision
		reqDigest = snap.DecisionRequest.PayloadDigest
	} else {
		ids := outstandingFindingIDs(snap.Ledger)
		if !containsHoldString(ids, req.FindingID) {
			return DisposeHoldFindingResult{}, fmt.Errorf("%w: finding %q is not outstanding in the active held ledger", ErrInvalid, req.FindingID)
		}
		payloadBytes, err := json.Marshal(struct {
			FindingIDs []string `json:"findingIds"`
		}{FindingIDs: ids})
		if err != nil {
			return DisposeHoldFindingResult{}, err
		}
		decReq, _, err := holdStore.RecordReviewFindingDecisionRequest(ctx, canonicalURL, reviewledger.DecisionRequestInput{
			ExpectedRevision:  snap.Ledger.Revision,
			TargetSHA:         snap.Ledger.TargetSHA,
			PolicyOwnerID:     snap.Ledger.PolicyOwnerID,
			PolicyRevision:    snap.Ledger.PolicyRevision,
			PolicyDigest:      snap.Ledger.PolicyDigest,
			CoverageRevision:  snap.Ledger.CoverageRevision,
			PlanDigest:        snap.Ledger.PlanDigest,
			Payload:           payloadBytes,
			DecisionBasisJSON: basisJSON,
		})
		if err != nil {
			return DisposeHoldFindingResult{}, mapHoldLedgerErr(err)
		}
		reqRevision = decReq.Revision
		reqDigest = decReq.PayloadDigest
		effectiveExpectedRevision = decReq.LedgerRevision
	}

	disposition, replay, err := holdStore.ApplyReviewFindingOwnerDisposition(ctx, canonicalURL, reviewledger.OwnerDispositionInput{
		DispositionID:     req.DispositionID,
		FindingID:         req.FindingID,
		RequestRevision:   reqRevision,
		ExpectedRevision:  effectiveExpectedRevision,
		TargetSHA:         req.TargetSHA,
		CurrentHeadSHA:    pr.HeadSHA,
		PolicyOwnerID:     snap.Ledger.PolicyOwnerID,
		PolicyRevision:    snap.Ledger.PolicyRevision,
		PolicyDigest:      snap.Ledger.PolicyDigest,
		CoverageRevision:  snap.Ledger.CoverageRevision,
		PlanDigest:        snap.Ledger.PlanDigest,
		Disposition:       req.Disposition,
		Evidence:          req.Evidence,
		DecisionBasisJSON: basisJSON,
		RequestDigest:     reqDigest,
		Reason:            req.Reason,
		Actor:             actor,
		DeferralPolicyID:  req.DeferralPolicyID,
		DeferralPredicate: req.DeferralPredicate,
		Containment:       req.Containment,
		DeferralExpiry:    req.DeferralExpiry,
		AccountableRole:   req.AccountableRole,
		ExpiresAt:         req.ExpiresAt,
		Now:               s.clock(),
	})
	if err != nil {
		return DisposeHoldFindingResult{}, mapHoldLedgerErr(err)
	}
	updated, err := holdStore.InspectReviewHold(ctx, canonicalURL)
	if err != nil {
		return DisposeHoldFindingResult{}, mapHoldLedgerErr(err)
	}
	return DisposeHoldFindingResult{
		PullRequestURL: canonicalURL,
		Disposition:    disposition,
		Replay:         replay,
		LedgerRevision: updated.Ledger.Revision,
		HoldActive:     updated.Ledger.HoldActive,
		HeldFindings:   countHeldFindings(updated.Ledger),
	}, nil
}

// RecoverHold adjudicates and clears hold_active solely for a fresh strict full
// re-review, requiring active daemon strict readiness, open PR head alignment,
// cryptographically verified evidence, and no remaining same-commit held findings.
func (s *Service) RecoverHold(ctx context.Context, workerID domain.SessionID, req RecoverHoldRequest) (RecoverHoldResult, error) {
	holdStore, ok := s.store.(holdAdjudicationStore)
	if !ok {
		return RecoverHoldResult{}, fmt.Errorf("%w: review hold adjudication store is unavailable", ErrInvalid)
	}
	if strings.TrimSpace(req.AdjudicationID) == "" || strings.TrimSpace(req.Reason) == "" || len(req.Evidence) == 0 {
		return RecoverHoldResult{}, fmt.Errorf("%w: adjudicationId, reason, and verified evidence are required", ErrInvalid)
	}
	if req.ExpectedRevision <= 0 || strings.TrimSpace(req.TargetSHA) == "" || strings.TrimSpace(req.CurrentHeadSHA) == "" {
		return RecoverHoldResult{}, fmt.Errorf("%w: expectedRevision, targetSha, and currentHeadSha are required", ErrInvalid)
	}
	if s.strictPilot == nil || !s.strictPilot.NativeTransportReady ||
		(!s.strictPilot.TrustedReceiptReady &&
			reviewcontract.EffectiveQualificationProfile(s.strictPilot.Config.QualificationProfile) != reviewcontract.QualificationProfileStructuralOnly) {
		return RecoverHoldResult{}, fmt.Errorf("%w: strict review runtime is not ready for hold recovery", ErrInvalid)
	}
	if err := s.strictPilot.ValidateLaunchReadiness(); err != nil {
		return RecoverHoldResult{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	sess, pr, err := s.resolveHoldSessionPR(ctx, workerID, req.PRURL, true)
	if err != nil {
		return RecoverHoldResult{}, err
	}
	if pr.Closed || pr.Merged {
		return RecoverHoldResult{}, fmt.Errorf("%w: cannot recover hold on closed or merged PR %s", ErrConflict, pr.URL)
	}
	canonicalURL := firstNonEmpty(pr.URL, pr.HTMLURL)
	if !strings.EqualFold(req.CurrentHeadSHA, pr.HeadSHA) {
		return RecoverHoldResult{}, fmt.Errorf("%w: requested currentHeadSha %q does not match current PR head %q", ErrConflict, req.CurrentHeadSHA, pr.HeadSHA)
	}
	if entry, matched, matchErr := s.strictPilot.Config.Match(string(sess.ProjectID), canonicalURL); matchErr != nil {
		return RecoverHoldResult{}, fmt.Errorf("%w: %w", ErrInvalid, matchErr)
	} else if matched {
		if s.strictPilot.Owner == nil {
			return RecoverHoldResult{}, fmt.Errorf("%w: strict owner policy provider is unavailable", ErrInvalid)
		}
		if _, resolveErr := s.strictPilot.Owner.Resolve(ctx, string(sess.ProjectID), entry.SourceID); resolveErr != nil {
			return RecoverHoldResult{}, fmt.Errorf("%w: owner policy for recovery is invalid or revoked: %w", ErrInvalid, resolveErr)
		}
	}

	snap, err := holdStore.InspectReviewHold(ctx, canonicalURL)
	if err != nil {
		return RecoverHoldResult{}, mapHoldLedgerErr(err)
	}
	if err := s.verifyHoldEvidence(ctx, sess, canonicalURL, req.CurrentHeadSHA, snap.Ledger.PolicyDigest, req.Evidence); err != nil {
		return RecoverHoldResult{}, err
	}
	basisJSON := strings.TrimSpace(req.DecisionBasisJSON)
	if basisJSON == "" {
		basisJSON = "{}"
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "owner_capability"
	}
	adj, replay, err := holdStore.RecoverReviewHold(ctx, canonicalURL, reviewledger.HoldRecoveryInput{
		AdjudicationID:            req.AdjudicationID,
		ExpectedRevision:          req.ExpectedRevision,
		TargetSHA:                 req.TargetSHA,
		CurrentHeadSHA:            req.CurrentHeadSHA,
		ExpectedHoldReason:        req.ExpectedHoldReason,
		PolicyOwnerID:             snap.Ledger.PolicyOwnerID,
		PolicyRevision:            snap.Ledger.PolicyRevision,
		PolicyDigest:              snap.Ledger.PolicyDigest,
		CoverageRevision:          snap.Ledger.CoverageRevision,
		PlanDigest:                snap.Ledger.PlanDigest,
		Evidence:                  req.Evidence,
		DecisionBasisJSON:         basisJSON,
		Reason:                    req.Reason,
		Actor:                     actor,
		AcknowledgeActiveExposure: req.AcknowledgeActiveExposure,
	})
	if err != nil {
		return RecoverHoldResult{}, mapHoldLedgerErr(err)
	}
	return RecoverHoldResult{
		PullRequestURL: canonicalURL,
		Adjudication:   adj,
		Replay:         replay,
		HoldActive:     false,
	}, nil
}

func (s *Service) resolveHoldSessionPR(ctx context.Context, workerID domain.SessionID, requestedPR string, refresh bool) (domain.SessionRecord, domain.PullRequest, error) {
	sess, ok, err := s.store.GetSession(ctx, workerID)
	if err != nil {
		return domain.SessionRecord{}, domain.PullRequest{}, err
	}
	if !ok {
		return domain.SessionRecord{}, domain.PullRequest{}, fmt.Errorf("%w: session %q not found", ErrNotFound, workerID)
	}
	if refresh && s.prRefresher != nil {
		if strings.TrimSpace(requestedPR) != "" {
			if refreshErr := s.prRefresher.RefreshPR(ctx, workerID, requestedPR); refreshErr != nil {
				return domain.SessionRecord{}, domain.PullRequest{}, fmt.Errorf("%w: refresh PR %s before hold adjudication: %w", ErrInvalid, requestedPR, refreshErr)
			}
		} else {
			prs, listErr := s.store.ListPRsBySession(ctx, workerID)
			if listErr != nil {
				return domain.SessionRecord{}, domain.PullRequest{}, listErr
			}
			for _, pr := range prs {
				if pr.Merged || pr.Closed {
					continue
				}
				if refreshErr := s.prRefresher.RefreshPR(ctx, workerID, firstNonEmpty(pr.HTMLURL, pr.URL)); refreshErr != nil {
					return domain.SessionRecord{}, domain.PullRequest{}, fmt.Errorf("%w: refresh PR %s before hold adjudication: %w", ErrInvalid, pr.URL, refreshErr)
				}
			}
		}
	}
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return domain.SessionRecord{}, domain.PullRequest{}, err
	}
	if len(prs) == 0 {
		return domain.SessionRecord{}, domain.PullRequest{}, fmt.Errorf("%w: session %q has no tracked pull requests", ErrNotFound, workerID)
	}
	if strings.TrimSpace(requestedPR) == "" {
		if len(prs) > 1 {
			return domain.SessionRecord{}, domain.PullRequest{}, fmt.Errorf("%w: session %q tracks %d pull requests; prUrl is required", ErrInvalid, workerID, len(prs))
		}
		return sess, prs[0], nil
	}
	for _, pr := range prs {
		if sameCanonicalHoldPR(pr.URL, requestedPR) || sameCanonicalHoldPR(pr.HTMLURL, requestedPR) {
			return sess, pr, nil
		}
	}
	return domain.SessionRecord{}, domain.PullRequest{}, fmt.Errorf("%w: PR %q is not tracked by session %q", ErrNotFound, requestedPR, workerID)
}

func (s *Service) verifyHoldEvidence(ctx context.Context, sess domain.SessionRecord, prURL, headSHA, policyDigest string, refs []reviewcontract.EvidenceReference) error {
	if len(refs) == 0 {
		return fmt.Errorf("%w: at least one verified evidence reference is required", ErrInvalid)
	}
	var runs []domain.ReviewRun
	if reader, ok := s.store.(sessionReviewRunsReader); ok {
		var err error
		runs, err = reader.ListReviewRunsBySession(ctx, sess.ID)
		if err != nil {
			return err
		}
	}
	var repoRoots []string
	if sess.Metadata.WorkspacePath != "" {
		repoRoots = append(repoRoots, sess.Metadata.WorkspacePath)
	}
	if projReader, ok := s.store.(projectRecordReader); ok && sess.ProjectID != "" {
		if proj, found, projErr := projReader.GetProject(ctx, string(sess.ProjectID)); projErr == nil && found && proj.Path != "" {
			repoRoots = append(repoRoots, proj.Path)
		}
	}

	for _, ref := range refs {
		switch ref.Kind {
		case reviewcontract.EvidenceSourceSpan:
			if ref.HeadSHA != headSHA || !reviewcore.SafeQualificationPath(ref.Path) {
				return fmt.Errorf("%w: source span %q must bind to head %q and safe path", ErrInvalid, ref.ID, headSHA)
			}
			verified := false
			if s.evidence != nil {
				for _, run := range runs {
					if run.EvidencePlan == nil || !sameCanonicalHoldPR(run.PRURL, prURL) || run.TargetSHA != headSHA {
						continue
					}
					view, resolveErr := s.evidence.Resolve(ctx, *run.EvidencePlan)
					if resolveErr == nil && reviewcore.VerifyPinnedSpan(view.WorkspacePath, headSHA, ref) {
						verified = true
						break
					}
				}
			}
			if !verified && validGitHexOID(headSHA) {
				for _, root := range repoRoots {
					blob, readErr := readImmutableGitBlob(ctx, root, headSHA, ref.Path)
					if readErr == nil && reviewcore.VerifySourceSpanContent(blob, headSHA, ref) {
						verified = true
						break
					}
				}
			}
			if !verified {
				return fmt.Errorf("%w: source span %q could not be verified at commit %s", ErrInvalid, ref.ID, headSHA)
			}

		case reviewcontract.EvidenceReceipt:
			if s.receiptProvider == nil {
				return fmt.Errorf("%w: trusted receipt provider is unavailable to verify evidence %q", ErrInvalid, ref.ID)
			}
			verified := false
			for _, run := range runs {
				if !sameCanonicalHoldPR(run.PRURL, prURL) || run.TargetSHA != headSHA || run.StrictPlanDigest == "" {
					continue
				}
				polDigest := policyDigest
				if run.AssessmentAuthority != nil {
					if pin, err := run.AssessmentAuthority.Policy.Pin(); err == nil {
						polDigest = pin.Digest
					}
				}
				tr, found, resolveErr := s.receiptProvider.ResolveTrustedReceipt(ctx, reviewcore.ReceiptQuery{
					RunID:         run.ID,
					PRURL:         run.PRURL,
					TargetSHA:     headSHA,
					PlanDigest:    run.StrictPlanDigest,
					PolicyDigest:  polDigest,
					ProducerID:    ref.ProducerID,
					ReceiptSHA256: ref.ReceiptSHA256,
				})
				if resolveErr != nil || !found {
					continue
				}
				if ref.SubjectSHA256 != "" && tr.SubjectSHA256 != ref.SubjectSHA256 {
					continue
				}
				verified = true
				break
			}
			if !verified {
				return fmt.Errorf("%w: trusted receipt evidence %q (%s / %s) could not be verified for commit %s", ErrInvalid, ref.ID, ref.ProducerID, ref.ReceiptSHA256, headSHA)
			}

		default:
			return fmt.Errorf("%w: unsupported hold evidence kind %q", ErrInvalid, ref.Kind)
		}
	}
	return nil
}

func readImmutableGitBlob(ctx context.Context, repoRoot, commitSHA, relPath string) ([]byte, error) {
	if strings.TrimSpace(repoRoot) == "" || !validGitHexOID(commitSHA) || !reviewcore.SafeQualificationPath(relPath) {
		return nil, errors.New("invalid git object coordinate")
	}
	cmd := process.CommandContext(ctx, "git", "-C", repoRoot, "cat-file", "-p", commitSHA+":"+relPath) // #nosec G204 -- Fixed binary, validated SHA and safe path.
	return cmd.Output()
}

func validGitHexOID(value string) bool {
	if (len(value) != 40 && len(value) != 64) || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func sameCanonicalHoldPR(left, right string) bool {
	l, errL := domain.ParseChangeRequestURL(left)
	r, errR := domain.ParseChangeRequestURL(right)
	return errL == nil && errR == nil && l.Key() == r.Key()
}

func countHeldFindings(l reviewledger.Ledger) int {
	n := 0
	for _, f := range l.Findings {
		if f.State == reviewledger.StateHeld {
			n++
		}
	}
	return n
}

func outstandingFindingIDs(l reviewledger.Ledger) []string {
	var ids []string
	for _, f := range l.Findings {
		if f.State == reviewledger.StateHeld || f.State == reviewledger.StateOpen ||
			f.State == reviewledger.StateConfirmed || f.State == reviewledger.StateDeferred {
			ids = append(ids, f.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

func containsHoldString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func mapHoldLedgerErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, reviewledger.ErrConflict), errors.Is(err, reviewledger.ErrStale), errors.Is(err, reviewauthority.ErrConflict):
		return fmt.Errorf("%w: %w", ErrConflict, err)
	case errors.Is(err, reviewledger.ErrInvalid), errors.Is(err, reviewauthority.ErrMissing):
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	default:
		return err
	}
}

func mapReceiptServiceErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, reviewreceipt.ErrNotFound):
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case errors.Is(err, reviewreceipt.ErrConflict):
		return fmt.Errorf("%w: %w", ErrConflict, err)
	case errors.Is(err, reviewreceipt.ErrInvalid), errors.Is(err, reviewreceipt.ErrUnavailable):
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	default:
		return err
	}
}
