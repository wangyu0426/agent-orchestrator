package review

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

const (
	qualifierPRURL = "https://github.com/test/repo/pull/41"
	qualifierRunID = "run-qualifier"
	qualifierPath  = "src/decision.go"
)

type qualifierLedgerStore struct {
	*fakeStore
	ledger reviewledger.Ledger
}

func (s *qualifierLedgerStore) GetReviewFindingLedger(context.Context, string) (reviewledger.Ledger, bool, error) {
	return s.ledger, true, nil
}

type qualifierPolicyProvider struct{ pin reviewauthority.RunPin }

func (p *qualifierPolicyProvider) RevalidateRun(context.Context, string) (reviewauthority.RunPin, error) {
	return p.pin, nil
}

type qualifierReceiptProvider struct {
	receipts map[string]reviewcore.TrustedReceipt
}

func (p qualifierReceiptProvider) ResolveTrustedReceipt(_ context.Context, query reviewcore.ReceiptQuery) (reviewcore.TrustedReceipt, bool, error) {
	receipt, ok := p.receipts[query.ReceiptSHA256]
	return receipt, ok, nil
}

type qualifierPRRefresher struct {
	store        *fakeStore
	refreshedPRs []domain.PullRequest
	err          error
	calls        []string
}

func (r *qualifierPRRefresher) RefreshPR(_ context.Context, workerID domain.SessionID, prURL string) error {
	r.calls = append(r.calls, string(workerID)+":"+prURL)
	if r.err != nil {
		return r.err
	}
	r.store.prs = append([]domain.PullRequest(nil), r.refreshedPRs...)
	return nil
}

type unavailableQualifierEvidence struct{}

func (unavailableQualifierEvidence) Capture(context.Context, reviewcore.EvidenceRequest) (domain.ReviewEvidencePlan, error) {
	return domain.ReviewEvidencePlan{}, errors.New("capture is unavailable")
}

func (unavailableQualifierEvidence) Resolve(context.Context, domain.ReviewEvidencePlan) (reviewcore.EvidenceView, error) {
	return reviewcore.EvidenceView{}, errors.New("pinned object is unavailable")
}

type gitlinkQualifierEvidence struct {
	inner    reviewcore.EvidenceStore
	gitlinks []domain.ReviewEvidenceGitlink
}

func (g gitlinkQualifierEvidence) Capture(ctx context.Context, req reviewcore.EvidenceRequest) (domain.ReviewEvidencePlan, error) {
	return g.inner.Capture(ctx, req)
}

func (g gitlinkQualifierEvidence) Resolve(ctx context.Context, plan domain.ReviewEvidencePlan) (reviewcore.EvidenceView, error) {
	view, err := g.inner.Resolve(ctx, plan)
	if err != nil {
		return view, err
	}
	view.Gitlinks = append([]domain.ReviewEvidenceGitlink(nil), g.gitlinks...)
	return view, nil
}

type fullQualifierFixture struct {
	service        *Service
	store          *qualifierLedgerStore
	evidence       *reviewcore.GitReviewEvidenceStore
	provider       *qualifierReceiptProvider
	policyProvider *qualifierPolicyProvider
	refresher      *qualifierPRRefresher
	run            domain.ReviewRun
	authority      reviewcontract.RunAuthority
	policyPin      reviewauthority.RunPin
	assessment     reviewcontract.Assessment
	currentPR      domain.PullRequest
}

func TestServiceQualifyFullAssessmentUsesPinnedInputsAndReplaysDeterministically(t *testing.T) {
	f := newFullQualifierFixture(t, false)
	// The persisted row is stale and closed; qualification must use the fresh
	// provider observation supplied by the PR refresher.
	f.store.prs[0].Closed = true
	f.store.prs[0].HeadSHA = "stale-head"
	first, err := f.qualify()
	if err != nil {
		t.Fatalf("QualifyFullAssessment: %v", err)
	}
	second, err := f.qualify()
	if err != nil {
		t.Fatalf("QualifyFullAssessment replay: %v", err)
	}
	if !reflect.DeepEqual(first.Record, second.Record) {
		t.Fatalf("qualification changed on replay:\nfirst:  %+v\nsecond: %+v", first.Record, second.Record)
	}
	if !reviewledger.ValidFullRecordDigest(first.Record) {
		t.Fatal("record has an invalid qualification digest")
	}
	if len(first.Record.HoldReasons) != 0 {
		t.Fatalf("valid fixture has hold reasons: %v", first.Record.HoldReasons)
	}
	if !reflect.DeepEqual(f.refresher.calls, []string{"worker-1:" + f.run.PRURL, "worker-1:" + f.run.PRURL}) {
		t.Fatalf("qualification did not refresh the provider PR on each run: %v", f.refresher.calls)
	}
	if !containsString(first.Record.VerifiedCoverage, "acceptance:AC-1") || !containsString(first.Record.VerifiedCoverage, "component:implementation") {
		t.Fatalf("trusted producer receipts did not qualify required coverage: %v", first.Record.VerifiedCoverage)
	}
	if !containsEvidenceQualification(first.Record.VerifiedEvidence, "static-span") {
		t.Fatalf("pinned source span was not verified: %+v", first.Record.VerifiedEvidence)
	}

	var replayed reviewledger.FullRecord
	raw, err := json.Marshal(first.Record)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &replayed); err != nil {
		t.Fatalf("decode persisted full record: %v", err)
	}
	if !reviewledger.ValidFullRecordDigest(replayed) || replayed.QualificationDigest != first.Record.QualificationDigest {
		t.Fatal("JSON restart/replay changed the qualification identity")
	}

	assessment := f.assessment
	prepared, err := reviewledger.EvaluateFull(f.store.ledger, reviewledger.CommitInput{
		Full: &replayed, Run: f.run, Authority: f.authority, Assessment: &assessment,
		ExpectedRevision: f.store.ledger.Revision, CoverageRevision: f.store.ledger.CoverageRevision + 1,
		LatestHeadSHA: f.run.TargetSHA, CurrentPolicyRevision: f.authority.Policy.Revision,
		CurrentPolicyDigest: assessment.Policy.Digest,
	}, reviewledger.Usage{RoundsLeft: 2})
	if err != nil {
		t.Fatalf("reducer rejected qualified record: %v", err)
	}
	if prepared.Verdict != string(domain.VerdictApproved) {
		t.Fatalf("complete independently qualified input verdict = %q, want approved", prepared.Verdict)
	}
}

func TestServiceQualifyFullAssessmentFailsClosedWithoutFreshOpenPR(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fullQualifierFixture)
	}{
		{
			name: "refresher unavailable",
			mutate: func(f *fullQualifierFixture) {
				f.service.prRefresher = nil
			},
		},
		{
			name: "provider refresh unavailable",
			mutate: func(f *fullQualifierFixture) {
				f.refresher.err = errors.New("provider unavailable")
			},
		},
		{
			name: "PR missing after refresh",
			mutate: func(f *fullQualifierFixture) {
				f.refresher.refreshedPRs = nil
			},
		},
		{
			name: "closed PR",
			mutate: func(f *fullQualifierFixture) {
				pr := f.currentPR
				pr.Closed = true
				f.refresher.refreshedPRs = []domain.PullRequest{pr}
			},
		},
		{
			name: "merged PR",
			mutate: func(f *fullQualifierFixture) {
				pr := f.currentPR
				pr.Merged = true
				f.refresher.refreshedPRs = []domain.PullRequest{pr}
			},
		},
		{
			name: "updated head",
			mutate: func(f *fullQualifierFixture) {
				pr := f.currentPR
				pr.HeadSHA = "new-head"
				f.refresher.refreshedPRs = []domain.PullRequest{pr}
			},
		},
		{
			name: "updated base",
			mutate: func(f *fullQualifierFixture) {
				pr := f.currentPR
				pr.BaseSHA = "new-base"
				f.refresher.refreshedPRs = []domain.PullRequest{pr}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFullQualifierFixture(t, false)
			test.mutate(f)
			if _, err := f.qualify(); err == nil {
				t.Fatal("qualification succeeded without a fresh matching open PR")
			}
		})
	}
}

func TestServiceQualifyFullAssessmentFailsClosedForUntrustedClaims(t *testing.T) {
	tests := []struct {
		name                          string
		mutate                        func(*fullQualifierFixture)
		want                          string
		assertReceiptQualifiedFinding bool
	}{
		{
			name: "forged span hash",
			mutate: func(f *fullQualifierFixture) {
				for i := range f.assessment.Evidence {
					if f.assessment.Evidence[i].ID == "static-span" {
						f.assessment.Evidence[i].ContentSHA256 = digestText("forged source span")
					}
				}
			},
			want: "pinned_span_unverified",
		},
		{
			name: "missing receipt",
			mutate: func(f *fullQualifierFixture) {
				for i := range f.assessment.Evidence {
					if f.assessment.Evidence[i].ID == "receipt-acceptance" {
						f.assessment.Evidence[i].ReceiptSHA256 = digestText("no stored receipt")
					}
				}
			},
			want: "trusted_receipt_unverified",
		},
		{
			name: "forged receipt record",
			mutate: func(f *fullQualifierFixture) {
				key := receiptDigest("acceptance:AC-1")
				receipt := f.provider.receipts[key]
				receipt.RunID = "attacker-run"
				f.provider.receipts[key] = receipt
			},
			want: "trusted_receipt_unverified",
		},
		{
			name: "false coverage claim",
			mutate: func(f *fullQualifierFixture) {
				receipt := f.provider.receipts[receiptDigest("acceptance:AC-1")]
				receipt.CoverageUnitIDs = nil
				f.provider.receipts[receiptDigest("acceptance:AC-1")] = receipt
			},
			want: "coverage_unverified",
		},
		{
			name:                          "receipt-qualified profile holds blocker without semantic receipt",
			assertReceiptQualifiedFinding: true,
			mutate: func(f *fullQualifierFixture) {
				f.assessment.Evidence = append(f.assessment.Evidence,
					reviewcontract.EvidenceReference{ID: "static-branch", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceBranch, HeadSHA: f.run.TargetSHA, Path: qualifierPath, BlobSHA: f.assessment.Evidence[0].BlobSHA, StartLine: 1, EndLine: 3, ContentSHA256: f.assessment.Evidence[0].ContentSHA256},
					reviewcontract.EvidenceReference{ID: "static-output", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceOutput, HeadSHA: f.run.TargetSHA, Path: qualifierPath, BlobSHA: f.assessment.Evidence[0].BlobSHA, StartLine: 1, EndLine: 3, ContentSHA256: f.assessment.Evidence[0].ContentSHA256},
				)
				f.assessment.Findings = []reviewcontract.Finding{{
					ID: "reviewer-claim", RuleID: reviewcontract.RuleAcceptanceViolation,
					CoverageUnitID: "acceptance:AC-1", AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginFirstPass,
					Disposition: reviewcontract.ApprovalBlocking, RepairAuthorization: reviewcontract.RepairNone,
					OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationAcceptance,
					Consequence: reviewcontract.ConsequenceS4, Reachability: reviewcontract.ReachSupported,
					EvidenceStrength: reviewcontract.EvidenceCurrentStatic, Urgency: reviewcontract.UrgencyBeforeAcceptance,
					Deferrability: reviewcontract.DeferralForbidden,
					Claim: reviewcontract.SemanticClaim{
						Title: "Reviewer asserts a blocking acceptance failure.", Trigger: "A supported caller sends an empty value.",
						Preconditions: "The caller reaches the reviewed function.", Expected: "The input is rejected.",
						Oracle: "The pinned acceptance clause requires rejection.", Actual: "The reviewer claims the input is accepted.",
						Impact: "Invalid input could be stored.", Affected: "Callers of the reviewed function.",
						ConsideredGuards: "The reviewer claims no guard exists.", WhyDeferralFails: "The pinned clause is mandatory.",
						ProposedRepair: "Add validation.", RepairBoundary: "No repair authorization requested.", Verification: "Add a regression case.",
					},
					EvidenceIDs: []string{"static-span", "static-branch", "static-output"},
				}}
			},
			want: "finding_semantics_unverified",
		},
		{
			name: "uncertain assessment",
			mutate: func(f *fullQualifierFixture) {
				f.assessment.Completion = reviewcontract.CompletionIncomplete
				f.assessment.Uncertainty = []string{"semantic reachability is uncertain"}
			},
			want: "assessment_uncertain",
		},
		{
			name: "unsupported regression",
			mutate: func(f *fullQualifierFixture) {
				f.assessment.Findings = []reviewcontract.Finding{{
					ID: "unsupported-regression", RuleID: reviewcontract.RuleRegression,
					CoverageUnitID: "component:implementation", Origin: reviewcontract.OriginFirstPass,
					Disposition: reviewcontract.ApprovalHold, RepairAuthorization: reviewcontract.RepairNone,
					OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationContract,
					Consequence: reviewcontract.ConsequenceS2, Reachability: reviewcontract.ReachUnknown,
					EvidenceStrength: reviewcontract.EvidenceIncomparable, Urgency: reviewcontract.UrgencyNone,
					Deferrability: reviewcontract.DeferralUnresolved,
					Claim:         reviewcontract.SemanticClaim{Title: "Possible regression", UncertaintyReason: "No comparable baseline witness is available."},
					EvidenceIDs:   []string{"static-span"},
				}}
			},
			want: "regression_witness_unverified",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFullQualifierFixture(t, false)
			test.mutate(f)
			f.saveAssessment(t)
			got, err := f.qualify()
			if err != nil {
				t.Fatalf("QualifyFullAssessment: %v", err)
			}
			if !containsString(got.Record.HoldReasons, test.want) {
				t.Fatalf("hold reasons %v do not include %q", got.Record.HoldReasons, test.want)
			}
			if test.assertReceiptQualifiedFinding {
				if reviewcontract.EffectiveQualificationProfile(f.authority.QualificationProfile) != reviewcontract.QualificationProfileReceiptQualified ||
					got.Record.QualificationProfile != reviewcontract.QualificationProfileReceiptQualified {
					t.Fatalf("semantic-attestation requirement was not evaluated under receipt-qualified profile: authority=%q record=%q", f.authority.QualificationProfile, got.Record.QualificationProfile)
				}
				if got.Record.Witnesses[0].Material || !got.Record.Witnesses[0].Disputed {
					t.Fatalf("reviewer claim gained semantic authority from the valid span: %+v", got.Record.Witnesses[0])
				}
			}
			if prepared, evalErr := evaluateFixture(f, got.Record); evalErr == nil && prepared.Verdict == string(domain.VerdictApproved) {
				t.Fatalf("untrusted assertion reached approval: prepared=%+v err=%v", prepared, evalErr)
			}
		})
	}
}

func TestServiceQualifyFullAssessmentProfileSourceSpanRequirements(t *testing.T) {
	f := newFullQualifierFixture(t, false)

	semanticReceiptSHA := receiptDigest("receipt-only-advisory")
	semanticSubjectSHA := digestText("trusted semantic finding")
	semanticReceiptRef := reviewcontract.EvidenceReference{
		ID: "receipt-advisory", Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
		HeadSHA: f.run.TargetSHA, ProducerID: "coverage-producer", ReceiptSHA256: semanticReceiptSHA,
		SubjectSHA256: semanticSubjectSHA,
	}
	f.assessment.Evidence = append(f.assessment.Evidence, semanticReceiptRef)
	finding := reviewcontract.Finding{
		ID: "receipt-only-advisory", RuleID: reviewcontract.RuleCorrectness,
		CoverageUnitID: "component:implementation", Origin: reviewcontract.OriginFirstPass,
		Disposition: reviewcontract.ApprovalAdvisory, RepairAuthorization: reviewcontract.RepairNone,
		OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationOptionalGoal,
		Consequence: reviewcontract.ConsequenceS1, Reachability: reviewcontract.ReachSupported,
		EvidenceStrength: reviewcontract.EvidenceTrustedObservation, Urgency: reviewcontract.UrgencyNone,
		Deferrability: reviewcontract.DeferralForbidden,
		Claim:         reviewcontract.SemanticClaim{Title: "A trusted observation identifies an advisory issue."},
		EvidenceIDs:   []string{semanticReceiptRef.ID},
	}
	f.assessment.Findings = []reviewcontract.Finding{finding}
	f.provider.receipts[semanticReceiptSHA] = reviewcore.TrustedReceipt{
		RunID: f.run.ID, PRURL: f.run.PRURL, TargetSHA: f.run.TargetSHA,
		PlanDigest: f.run.StrictPlanDigest, PolicyDigest: f.assessment.Policy.Digest,
		ProducerID: semanticReceiptRef.ProducerID, ProducerKind: "test-observer",
		ReceiptSHA256: semanticReceiptSHA, SubjectSHA256: semanticSubjectSHA,
		FindingDigest: digestText(string(marshalQualifier(finding))),
	}
	f.saveAssessment(t)

	receiptQualified, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify receipt-backed advisory: %v", err)
	}
	if receiptQualified.Record.QualificationProfile != reviewcontract.QualificationProfileReceiptQualified ||
		len(receiptQualified.Record.HoldReasons) != 0 ||
		receiptQualified.Record.Witnesses[0].Disputed {
		t.Fatalf("valid semantic receipt did not preserve receipt-qualified advisory handling: %+v", receiptQualified.Record)
	}

	f.authority.QualificationProfile = reviewcontract.QualificationProfileStructuralOnly
	f.authority.RequiredReceiptRequirements = []reviewcontract.DeterministicReceiptRequirement{{
		ProducerID: "coverage-producer", ProducerKind: "test-observer",
		Coverage: []string{"acceptance:AC-1", "component:implementation"},
	}}
	policyPin, err := f.authority.Policy.Pin()
	if err != nil {
		t.Fatalf("pin structural-only policy: %v", err)
	}
	f.run.ReviewPlan = &domain.ReviewPlan{
		Version: 1, Mode: domain.ReviewPlanModeFull, BaseSHA: f.run.EvidencePlan.BaseSHA,
		MergeBaseSHA: f.run.EvidencePlan.MergeBaseSHA, TargetSHA: f.run.TargetSHA,
		PolicyHash: policyPin.Digest, CoverageOutcome: domain.ReviewPlanCoveragePending,
		QualificationProfile: reviewcontract.QualificationProfileStructuralOnly,
	}
	f.repinForLedger(t)
	semanticReceipt := f.provider.receipts[semanticReceiptSHA]
	semanticReceipt.PlanDigest = f.run.StrictPlanDigest
	f.provider.receipts[semanticReceiptSHA] = semanticReceipt
	f.saveAssessment(t)

	structuralOnly, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify structural-only receipt-backed advisory: %v", err)
	}
	if structuralOnly.Record.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly ||
		!containsString(structuralOnly.Record.HoldReasons, "finding_semantics_unverified") ||
		!structuralOnly.Record.Witnesses[0].Disputed {
		t.Fatalf("structural-only profile accepted a finding without verified current-head source evidence: %+v", structuralOnly.Record)
	}
}

func TestServiceQualifyFullAssessmentRevalidatesRepositoryPolicyAndObligations(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fullQualifierFixture)
	}{
		{name: "wrong repository", mutate: func(f *fullQualifierFixture) { f.refresher.refreshedPRs[0].Repo = "someone/else" }},
		{name: "wrong child repository", mutate: func(f *fullQualifierFixture) { f.refresher.refreshedPRs[0].HeadRepo = "attacker/other" }},
		{name: "stale head", mutate: func(f *fullQualifierFixture) { f.refresher.refreshedPRs[0].HeadSHA = strings.Repeat("b", 40) }},
		{name: "changed base", mutate: func(f *fullQualifierFixture) { f.refresher.refreshedPRs[0].BaseSHA = strings.Repeat("c", 40) }},
		{name: "malicious policy snapshot", mutate: func(f *fullQualifierFixture) { f.policyProvider.pin.Snapshot.Policy.Revision = "attacker-policy" }},
		{name: "missing authoritative obligation", mutate: func(f *fullQualifierFixture) {
			f.store.ledger.Findings["prior-open"] = reviewledger.Finding{
				ID: "prior-open", RuleID: reviewcontract.RuleCorrectness, State: reviewledger.StateOpen,
				Disposition: reviewcontract.ApprovalBlocking,
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newFullQualifierFixture(t, false)
			test.mutate(f)
			if _, err := f.qualify(); err == nil {
				t.Fatal("qualifier accepted stale or incomplete server authority")
			}
		})
	}
}

func TestServiceQualifyFullAssessmentAcceptsPinnedChildRepository(t *testing.T) {
	f := newFullQualifierFixture(t, true)
	if f.run.EvidencePlan.WorkspaceRepositoryPath != "modules/widget" || f.run.EvidencePlan.HeadRepository != "fork/widget" {
		t.Fatalf("fixture did not pin the child repository: %+v", f.run.EvidencePlan)
	}
	got, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify child repository: %v", err)
	}
	if len(got.Record.HoldReasons) != 0 || !containsEvidenceQualification(got.Record.VerifiedEvidence, "static-span") {
		t.Fatalf("child repository evidence was not qualified: %+v", got.Record)
	}
}

func TestServiceQualifyFullAssessmentVerifiesTrustedComparableRegression(t *testing.T) {
	f := newFullQualifierFixture(t, false)
	f.store.ledger.CoverageRevision = 1
	f.store.ledger.TargetSHA = f.run.EvidencePlan.BaseSHA
	f.store.ledger.VerifiedCoverageHeadSHA = f.run.EvidencePlan.BaseSHA
	f.repinForLedger(t)

	baseline := []byte("package decision\n")
	view, err := f.evidence.Resolve(context.Background(), *f.run.EvidencePlan)
	if err != nil {
		t.Fatalf("resolve pinned target source: %v", err)
	}
	target, err := os.ReadFile(filepath.Join(view.WorkspacePath, qualifierPath))
	if err != nil {
		t.Fatalf("read pinned target source: %v", err)
	}
	comparison := &reviewcontract.ComparisonEvidence{
		Kind: reviewcontract.ComparisonTrustedPair, BaselineSHA: f.run.EvidencePlan.BaseSHA, TargetSHA: f.run.TargetSHA,
		InputSHA256: digestText("input"), OracleSHA256: digestText("oracle"), FixtureSHA256: digestText("fixture"),
		EnvironmentSHA256: digestText("environment"), ProducerID: "coverage-producer", ReceiptSHA256: receiptDigest("regression"),
	}
	comparisonDigest := digestText(string(marshalQualifier(comparison)))
	baselineRef := reviewcontract.EvidenceReference{
		ID: "baseline-span", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceBranch,
		HeadSHA: comparison.BaselineSHA, Path: qualifierPath, BlobSHA: gitBlobDigest(baseline), StartLine: 1, EndLine: 1,
		ContentSHA256: digestText(string(baseline)),
	}
	targetRefs := []reviewcontract.EvidenceReference{
		{ID: "regression-entry", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceEntry, HeadSHA: comparison.TargetSHA, Path: qualifierPath, BlobSHA: gitBlobDigest(target), StartLine: 1, EndLine: 3, ContentSHA256: digestText(string(target))},
		{ID: "regression-branch", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceBranch, HeadSHA: comparison.TargetSHA, Path: qualifierPath, BlobSHA: gitBlobDigest(target), StartLine: 1, EndLine: 3, ContentSHA256: digestText(string(target))},
		{ID: "regression-output", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceOutput, HeadSHA: comparison.TargetSHA, Path: qualifierPath, BlobSHA: gitBlobDigest(target), StartLine: 1, EndLine: 3, ContentSHA256: digestText(string(target))},
	}
	comparisonRef := reviewcontract.EvidenceReference{
		ID: "receipt-regression", Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceOther,
		HeadSHA: comparison.TargetSHA, ProducerID: comparison.ProducerID, ReceiptSHA256: comparison.ReceiptSHA256,
		SubjectSHA256: comparisonDigest,
	}
	f.assessment.Evidence = append(f.assessment.Evidence, baselineRef)
	f.assessment.Evidence = append(f.assessment.Evidence, targetRefs...)
	f.assessment.Evidence = append(f.assessment.Evidence, comparisonRef)
	finding := reviewcontract.Finding{
		ID: "comparable-regression", RuleID: reviewcontract.RuleRegression, CoverageUnitID: "component:implementation",
		Origin: reviewcontract.OriginFirstPass, Disposition: reviewcontract.ApprovalAdvisory,
		RepairAuthorization: reviewcontract.RepairNone, OwnerAttention: reviewcontract.AttentionNone,
		Obligation: reviewcontract.ObligationOptionalGoal, Consequence: reviewcontract.ConsequenceS2,
		Reachability: reviewcontract.ReachSupported, EvidenceStrength: reviewcontract.EvidencePairedRegression,
		Urgency: reviewcontract.UrgencyNone, Deferrability: reviewcontract.DeferralForbidden,
		Claim:       reviewcontract.SemanticClaim{Title: "A trusted paired observation differs."},
		EvidenceIDs: []string{"baseline-span", "regression-entry", "regression-branch", "regression-output", "receipt-regression"},
		Comparison:  comparison,
	}
	f.assessment.Findings = []reviewcontract.Finding{finding}
	findingDigest := digestText(string(marshalQualifier(finding)))
	f.provider.receipts[comparison.ReceiptSHA256] = reviewcore.TrustedReceipt{
		RunID: f.run.ID, PRURL: f.run.PRURL, TargetSHA: f.run.TargetSHA,
		PlanDigest: f.run.StrictPlanDigest, PolicyDigest: f.assessment.Policy.Digest,
		ProducerID: comparison.ProducerID, ProducerKind: "test-observer",
		ReceiptSHA256: comparison.ReceiptSHA256, SubjectSHA256: comparisonDigest,
		FindingDigest: findingDigest, ComparisonDigest: comparisonDigest,
		VerifiedEvidence: []reviewcore.EvidenceAttestation{{ID: baselineRef.ID, Digest: evidenceReferenceTestDigest(baselineRef)}},
	}
	f.saveAssessment(t)
	got, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify comparable regression: %v", err)
	}
	if containsString(got.Record.HoldReasons, "regression_witness_unverified") || got.Record.Witnesses[0].Disputed {
		t.Fatalf("trusted comparable regression was not qualified: %+v", got.Record)
	}
	if !containsEvidenceQualification(got.Record.VerifiedEvidence, "baseline-span") {
		t.Fatalf("trusted receipt did not qualify exact baseline span: %+v", got.Record.VerifiedEvidence)
	}
	forgedReceipt := f.provider.receipts[comparison.ReceiptSHA256]
	forgedReceipt.VerifiedEvidence[0].Digest = digestText("different baseline coordinates")
	f.provider.receipts[comparison.ReceiptSHA256] = forgedReceipt
	forged, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify forged baseline attestation: %v", err)
	}
	if !containsString(forged.Record.HoldReasons, "regression_witness_unverified") || containsEvidenceQualification(forged.Record.VerifiedEvidence, "baseline-span") {
		t.Fatalf("forged baseline attestation gained qualification: %+v", forged.Record)
	}

	// Restore valid receipt and move TargetSHA to a later held/uncovered head while
	// keeping VerifiedCoverageHeadSHA at BaseSHA: comparing against BaseSHA still
	// succeeds, whereas comparing against uncovered TargetSHA fails closed.
	f.provider.receipts[comparison.ReceiptSHA256] = reviewcore.TrustedReceipt{
		RunID: f.run.ID, PRURL: f.run.PRURL, TargetSHA: f.run.TargetSHA,
		PlanDigest: f.run.StrictPlanDigest, PolicyDigest: f.assessment.Policy.Digest,
		ProducerID: comparison.ProducerID, ProducerKind: "test-observer",
		ReceiptSHA256: comparison.ReceiptSHA256, SubjectSHA256: comparisonDigest,
		FindingDigest: findingDigest, ComparisonDigest: comparisonDigest,
		VerifiedEvidence: []reviewcore.EvidenceAttestation{{ID: baselineRef.ID, Digest: evidenceReferenceTestDigest(baselineRef)}},
	}
	uncoveredHead := strings.Repeat("d", 40)
	f.store.ledger.TargetSHA = uncoveredHead
	stillVerified, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify with uncovered TargetSHA and verified baseline: %v", err)
	}
	if containsString(stillVerified.Record.HoldReasons, "regression_witness_unverified") || stillVerified.Record.Witnesses[0].Disputed {
		t.Fatalf("valid verified baseline rejected when TargetSHA moved to held head: %+v", stillVerified.Record)
	}

	// Unknown VerifiedCoverageHeadSHA fails closed even if TargetSHA matches BaselineSHA.
	f.store.ledger.TargetSHA = f.run.EvidencePlan.BaseSHA
	f.store.ledger.VerifiedCoverageHeadSHA = ""
	unknownCov, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify with unknown coverage head: %v", err)
	}
	if !containsString(unknownCov.Record.HoldReasons, "regression_witness_unverified") {
		t.Fatalf("unknown coverage head gained regression qualification: %+v", unknownCov.Record)
	}

	// Comparing against uncovered head fails closed even when TargetSHA matches it.
	f.store.ledger.TargetSHA = uncoveredHead
	f.store.ledger.VerifiedCoverageHeadSHA = f.run.EvidencePlan.BaseSHA
	comparison.BaselineSHA = uncoveredHead
	comparisonDigest = digestText(string(marshalQualifier(comparison)))
	baselineRef.HeadSHA = uncoveredHead
	f.assessment.Evidence[len(f.assessment.Evidence)-5] = baselineRef
	f.assessment.Evidence[len(f.assessment.Evidence)-1].SubjectSHA256 = comparisonDigest
	finding.Comparison = comparison
	f.assessment.Findings[0] = finding
	findingDigest = digestText(string(marshalQualifier(finding)))
	f.provider.receipts[comparison.ReceiptSHA256] = reviewcore.TrustedReceipt{
		RunID: f.run.ID, PRURL: f.run.PRURL, TargetSHA: f.run.TargetSHA,
		PlanDigest: f.run.StrictPlanDigest, PolicyDigest: f.assessment.Policy.Digest,
		ProducerID: comparison.ProducerID, ProducerKind: "test-observer",
		ReceiptSHA256: comparison.ReceiptSHA256, SubjectSHA256: comparisonDigest,
		FindingDigest: findingDigest, ComparisonDigest: comparisonDigest,
		VerifiedEvidence: []reviewcore.EvidenceAttestation{{ID: baselineRef.ID, Digest: evidenceReferenceTestDigest(baselineRef)}},
	}
	f.saveAssessment(t)
	uncoveredAttempt, err := f.qualify()
	if err != nil {
		t.Fatalf("qualify regression against uncovered head: %v", err)
	}
	if !containsString(uncoveredAttempt.Record.HoldReasons, "regression_witness_unverified") {
		t.Fatalf("uncovered head gained regression qualification: %+v", uncoveredAttempt.Record)
	}
}

func TestCoreQualifierReturnsExplicitHoldWhenPinnedSnapshotIsUnavailable(t *testing.T) {
	f := newFullQualifierFixture(t, false)
	assessment := f.assessment
	got, err := reviewcore.QualifyFullAssessment(context.Background(), reviewcore.FullQualificationInput{
		Run: f.run, Authority: f.authority, Assessment: assessment, PolicyPin: f.policyPin,
		Ledger: f.store.ledger, CurrentPR: f.currentPR, Evidence: unavailableQualifierEvidence{}, Receipts: f.provider,
	})
	if err != nil {
		t.Fatalf("qualify missing snapshot: %v", err)
	}
	if !containsString(got.Record.HoldReasons, "pinned_evidence_unavailable") || len(got.Record.VerifiedEvidence) != 0 || len(got.Record.VerifiedCoverage) != 0 {
		t.Fatalf("missing immutable object did not remain explicitly unqualified: %+v", got.Record)
	}
}

func TestCoreQualifierHoldsSourceSpanTargetingUnchangedGitlink(t *testing.T) {
	f := newFullQualifierFixture(t, false)
	assessment := f.assessment
	span := reviewcontract.EvidenceReference{
		ID:            "gitlink-span",
		Kind:          reviewcontract.EvidenceSourceSpan,
		Role:          f.assessment.Evidence[0].Role,
		HeadSHA:       f.run.TargetSHA,
		Path:          "private/ao-cloud/service.go",
		BlobSHA:       strings.Repeat("c", 40),
		StartLine:     1,
		EndLine:       5,
		ContentSHA256: reviewcontract.TextDigest("claimed submodule content"),
		SubjectSHA256: f.assessment.Evidence[0].SubjectSHA256,
	}
	assessment.Evidence = append(assessment.Evidence, span)
	got, err := reviewcore.QualifyFullAssessment(context.Background(), reviewcore.FullQualificationInput{
		Run: f.run, Authority: f.authority, Assessment: assessment, PolicyPin: f.policyPin,
		Ledger: f.store.ledger, CurrentPR: f.currentPR,
		Evidence: gitlinkQualifierEvidence{
			inner: f.evidence,
			gitlinks: []domain.ReviewEvidenceGitlink{{
				Path: "private/ao-cloud", Mode: "160000", ObjectType: "commit",
				OID: strings.Repeat("1", 40), ContentCaptured: false,
				Disclosure: "opaque unchanged gitlink; nested submodule contents unavailable",
			}},
		},
		Receipts: f.provider,
	})
	if err != nil {
		t.Fatalf("qualify gitlink source span: %v", err)
	}
	if !containsString(got.Record.HoldReasons, "gitlink_nested_content_unavailable") || containsEvidenceQualification(got.Record.VerifiedEvidence, "gitlink-span") {
		t.Fatalf("gitlink source span was not held with gitlink_nested_content_unavailable: %+v", got.Record)
	}
}

func TestServiceQualifyFullAssessmentEnforcesPacketSizeBound(t *testing.T) {
	f := newFullQualifierFixture(t, false)
	f.assessment.Completion = reviewcontract.CompletionIncomplete
	f.assessment.Uncertainty = []string{strings.Repeat("x", (1<<20)+1)}
	if _, err := f.service.ValidateAssessmentIngress(context.Background(), f.run.SessionID, f.run.ID, &f.assessment); !errors.Is(err, reviewcore.ErrQualificationBounds) {
		t.Fatalf("oversized ingress error = %v, want ErrQualificationBounds", err)
	}
	f.saveAssessment(t)
	if _, err := f.qualify(); !errors.Is(err, reviewcore.ErrQualificationBounds) {
		t.Fatalf("oversized assessment error = %v, want ErrQualificationBounds", err)
	}
}

func TestServiceQualifyFullAssessmentRejectsUnpinnedRepairAuthorization(t *testing.T) {
	f := newFullQualifierFixture(t, false)
	entry := f.assessment.Evidence[0]
	branch := entry
	branch.ID, branch.Role = "repair-branch", reviewcontract.EvidenceBranch
	output := entry
	output.ID, output.Role = "repair-output", reviewcontract.EvidenceOutput
	f.assessment.Evidence = append(f.assessment.Evidence, branch, output)
	f.assessment.Findings = []reviewcontract.Finding{{
		ID: "unauthorized-repair", RuleID: reviewcontract.RuleAcceptanceViolation,
		CoverageUnitID: "acceptance:AC-1", AcceptanceClauseID: "AC-1", Origin: reviewcontract.OriginFirstPass,
		Disposition: reviewcontract.ApprovalBlocking, RepairAuthorization: reviewcontract.RepairBounded,
		RepairBoundaryID: "reviewer-created-boundary", RepairScope: &reviewcontract.RepairScope{Files: []string{qualifierPath}, ChangedLines: 1},
		OwnerAttention: reviewcontract.AttentionNone, Obligation: reviewcontract.ObligationAcceptance,
		Consequence: reviewcontract.ConsequenceS4, Reachability: reviewcontract.ReachSupported,
		EvidenceStrength: reviewcontract.EvidenceCurrentStatic, Urgency: reviewcontract.UrgencyBeforeAcceptance,
		Deferrability: reviewcontract.DeferralForbidden,
		Claim: reviewcontract.SemanticClaim{
			Title: "Reviewer proposes an unauthorized repair.", Trigger: "A supported caller sends an empty value.",
			Preconditions: "The caller reaches the reviewed function.", Expected: "The input is rejected.",
			Oracle: "The pinned acceptance clause requires rejection.", Actual: "The reviewer claims the input is accepted.",
			Impact: "Invalid input could be stored.", Affected: "Callers of the reviewed function.",
			ConsideredGuards: "The reviewer claims no guard exists.", WhyDeferralFails: "The pinned clause is mandatory.",
			ProposedRepair: "Add validation.", RepairBoundary: "Reviewer-created boundary.", Verification: "Add a regression case.",
		},
		EvidenceIDs: []string{"static-span", "repair-branch", "repair-output"},
	}}
	f.saveAssessment(t)
	if _, err := f.qualify(); err == nil {
		t.Fatal("qualifier accepted a repair boundary absent from owner policy")
	}
}

func (f *fullQualifierFixture) qualify() (reviewcore.FullQualification, error) {
	return f.service.QualifyFullAssessment(context.Background(), f.run.SessionID, f.run.ID)
}

func (f *fullQualifierFixture) saveAssessment(t *testing.T) {
	t.Helper()
	raw, err := json.Marshal(f.assessment)
	if err != nil {
		t.Fatal(err)
	}
	f.store.assessmentJSON[f.run.ID] = raw
}

func (f *fullQualifierFixture) repinForLedger(t *testing.T) {
	t.Helper()
	authority := f.authority
	authority.PlanDigest = ""
	digest := reviewledger.FullPlanDigest(reviewledger.CommitInput{
		Run: f.run, Authority: authority, ExpectedRevision: f.store.ledger.Revision,
		CoverageRevision: f.store.ledger.CoverageRevision + 1,
	})
	authority.PlanDigest = digest
	f.authority = authority
	f.run.StrictPlanDigest = digest
	f.run.AssessmentAuthority = &f.authority
	f.assessment.PlanDigest = digest
	f.store.run = f.run
	for i := range f.assessment.Coverage {
		unit := f.assessment.Coverage[i]
		unitDigest := coverageQualifierDigest(f.run, f.authority, f.assessment.Policy.Digest, unit)
		for j := range f.assessment.Evidence {
			ref := &f.assessment.Evidence[j]
			if ref.Kind != reviewcontract.EvidenceReceipt || !containsString(unit.EvidenceIDs, ref.ID) {
				continue
			}
			ref.SubjectSHA256 = unitDigest
			receipt := f.provider.receipts[ref.ReceiptSHA256]
			receipt.PlanDigest = digest
			receipt.SubjectSHA256 = unitDigest
			f.provider.receipts[ref.ReceiptSHA256] = receipt
		}
	}
}

func newFullQualifierFixture(t *testing.T, child bool) *fullQualifierFixture {
	t.Helper()
	const runID = qualifierRunID
	workspace := t.TempDir()
	repositoryPath, workspaceRoot, repository, headRepository := workspace, workspace, "test/repo", "test/repo"
	repositories := []reviewcore.EvidenceRepository{{OriginURL: "https://github.com/test/repo.git"}}
	if child {
		workspaceRoot = filepath.Join(workspace, "workspace")
		repositoryPath = filepath.Join(workspaceRoot, "modules", "widget")
		initQualifierRepo(t, workspaceRoot, "https://github.com/test/monorepo.git", "README.md")
		initQualifierRepo(t, repositoryPath, "https://github.com/test/widget.git", qualifierPath)
		repository, headRepository = "test/widget", "fork/widget"
		repositories = []reviewcore.EvidenceRepository{
			{OriginURL: "https://github.com/test/monorepo.git"},
			{RelativePath: "modules/widget", OriginURL: "https://github.com/test/widget.git"},
		}
	} else {
		initQualifierRepo(t, repositoryPath, "https://github.com/test/repo.git", qualifierPath)
	}
	baseSHA := gitQualifier(t, repositoryPath, "rev-parse", "main")
	gitQualifier(t, repositoryPath, "switch", "-c", "feature")
	writeQualifierFile(t, repositoryPath, qualifierPath, "func decide(input string) bool {\n\treturn input != \"\"\n}\n")
	gitQualifier(t, repositoryPath, "add", "-A")
	gitQualifier(t, repositoryPath, "commit", "-m", "target review change")
	targetSHA := gitQualifier(t, repositoryPath, "rev-parse", "HEAD")
	prURL := qualifierPRURL
	if child {
		prURL = "https://github.com/test/widget/pull/41"
	}
	request := reviewcore.EvidenceRequest{
		RunID: runID, RunPRURL: prURL, PRURL: prURL, WorkspaceRoot: workspaceRoot,
		Provider: "github", Host: "github.com", Repository: repository, HeadRepository: headRepository,
		PRNumber: 41, BaseSHA: baseSHA, TargetSHA: targetSHA, Repositories: repositories,
	}
	evidence := newQualifierEvidenceStore(t)
	plan, err := evidence.Capture(context.Background(), request)
	if err != nil {
		t.Fatalf("capture real Git evidence: %v", err)
	}

	createdAt := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	authority := strictAssessmentAuthority(runID)
	authority.TargetSHA = targetSHA
	authority.PlanDigest = ""
	authority.Policy.EvidenceProducers = []reviewcontract.EvidenceProducer{{
		ID: "coverage-producer", Kind: "test-observer", Description: "trusted test fixture producer",
	}}
	run := domain.ReviewRun{
		ID: runID, SessionID: "worker-1", PRURL: prURL, TargetSHA: targetSHA,
		TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunRunning,
		Verdict: domain.VerdictNone, EvidencePlan: &plan, CreatedAt: createdAt,
	}
	ledgerKey, err := reviewledger.CanonicalPR(prURL)
	if err != nil {
		t.Fatal(err)
	}
	ledger := reviewledger.Ledger{Key: ledgerKey, Findings: map[string]reviewledger.Finding{}}
	digest := reviewledger.FullPlanDigest(reviewledger.CommitInput{
		Run: run, Authority: authority, ExpectedRevision: ledger.Revision, CoverageRevision: ledger.CoverageRevision + 1,
	})
	authority.PlanDigest = digest
	run.StrictPlanDigest = digest
	run.AssessmentAuthority = &authority

	policyPin, err := authority.Policy.Pin()
	if err != nil {
		t.Fatal(err)
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(authority.Acceptance)
	if err != nil {
		t.Fatal(err)
	}
	authorization := reviewauthority.Authorization{
		Method: "local_review_owner_capability", Actor: "owner_capability", Reason: "test owner authorization", AuthorizedAt: createdAt,
	}
	lineageDigest := reviewauthority.NewRevisionDigest("project-test", authority.Policy.SourceID, 1, "", policyPin.Digest, acceptanceDigest, authorization)
	revision := reviewauthority.Revision{
		ProjectID: "project-test", SourceID: authority.Policy.SourceID, Sequence: 1, Policy: authority.Policy,
		PolicyPin: policyPin, AcceptanceDigest: acceptanceDigest, LineageDigest: lineageDigest,
		Authorization: authorization, CreatedAt: createdAt, Active: true,
	}
	ownerPin := reviewauthority.RunPin{
		RunID: runID, PRURL: prURL, TargetSHA: targetSHA, ProjectID: revision.ProjectID, SourceID: revision.SourceID,
		Sequence: revision.Sequence, PolicyDigest: policyPin.Digest, AcceptanceDigest: acceptanceDigest,
		LineageDigest: lineageDigest, Snapshot: revision, PinnedAt: createdAt,
	}
	ownerPin.PinDigest = reviewauthority.NewRunPinDigest(runID, prURL, targetSHA, revision.ProjectID, revision.SourceID, revision.Sequence, policyPin.Digest, acceptanceDigest, lineageDigest)

	staticBytes, err := os.ReadFile(filepath.Join(repositoryPath, qualifierPath))
	if err != nil {
		t.Fatal(err)
	}
	staticRef := reviewcontract.EvidenceReference{
		ID: "static-span", Kind: reviewcontract.EvidenceSourceSpan, Role: reviewcontract.EvidenceEntry,
		HeadSHA: targetSHA, Path: qualifierPath, BlobSHA: gitBlobDigest(staticBytes), StartLine: 1, EndLine: 3,
		ContentSHA256: digestText(string(staticBytes)),
	}
	assessment := reviewcontract.Assessment{
		Version: reviewcontract.Version, RunID: runID, TargetSHA: targetSHA, Policy: policyPin,
		Acceptance: append([]reviewcontract.AcceptanceClause{}, authority.Acceptance...), AcceptanceDigest: acceptanceDigest,
		PlanDigest: digest, Completion: reviewcontract.CompletionComplete, Consistency: reviewcontract.ConsistencyChecked,
		Coverage: []reviewcontract.CoverageUnit{
			{ID: "acceptance:AC-1", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"receipt-acceptance"}},
			{ID: "component:implementation", Status: reviewcontract.CoverageChecked, EvidenceIDs: []string{"receipt-component"}},
		},
		Evidence: []reviewcontract.EvidenceReference{staticRef}, Prior: []reviewcontract.PriorFinding{}, Findings: []reviewcontract.Finding{},
	}
	provider := &qualifierReceiptProvider{receipts: map[string]reviewcore.TrustedReceipt{}}
	for _, unit := range assessment.Coverage {
		id := "receipt-acceptance"
		if unit.ID == "component:implementation" {
			id = "receipt-component"
		}
		unitDigest := coverageQualifierDigest(run, authority, assessment.Policy.Digest, unit)
		receiptDigest := receiptDigest(unit.ID)
		assessment.Evidence = append(assessment.Evidence, reviewcontract.EvidenceReference{
			ID: id, Kind: reviewcontract.EvidenceReceipt, Role: reviewcontract.EvidenceFixture,
			HeadSHA: targetSHA, ProducerID: "coverage-producer", ReceiptSHA256: receiptDigest, SubjectSHA256: unitDigest,
		})
		provider.receipts[receiptDigest] = reviewcore.TrustedReceipt{
			RunID: runID, PRURL: prURL, TargetSHA: targetSHA, PlanDigest: digest, PolicyDigest: assessment.Policy.Digest,
			ProducerID: "coverage-producer", ProducerKind: "test-observer", ReceiptSHA256: receiptDigest,
			SubjectSHA256: unitDigest, CoverageUnitIDs: []string{unit.ID},
		}
	}
	if err := reviewcontract.ValidateAssessment(authority, &assessment); err != nil {
		t.Fatalf("constructed qualifier assessment is invalid: %v", err)
	}
	currentPR := domain.PullRequest{
		URL: prURL, Number: 41, Provider: "github", Host: "github.com", Repo: repository, HeadRepo: headRepository,
		HeadSHA: targetSHA, BaseSHA: baseSHA, Author: "worker[bot]",
	}
	baseStore := &fakeStore{
		ok: true, run: run, prs: []domain.PullRequest{currentPR},
		assessmentJSON: map[string][]byte{},
	}
	store := &qualifierLedgerStore{fakeStore: baseStore, ledger: ledger}
	encodedAssessment, err := json.Marshal(assessment)
	if err != nil {
		t.Fatal(err)
	}
	store.assessmentJSON[runID] = encodedAssessment
	policyProvider := &qualifierPolicyProvider{pin: ownerPin}
	refresher := &qualifierPRRefresher{store: baseStore, refreshedPRs: []domain.PullRequest{currentPR}}
	svc := New(nil, store,
		WithReviewEvidenceStore(evidence), WithReviewPolicyRunProvider(policyProvider),
		WithTrustedReviewReceiptProvider(provider), WithPRRefresher(refresher),
	)
	return &fullQualifierFixture{
		service: svc, store: store, evidence: evidence, provider: provider, policyProvider: policyProvider, refresher: refresher, run: run,
		authority: authority, policyPin: ownerPin, assessment: assessment, currentPR: currentPR,
	}
}

func newQualifierEvidenceStore(t *testing.T) *reviewcore.GitReviewEvidenceStore {
	t.Helper()
	dataDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dataDir, func(name string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				_ = os.Chmod(name, 0o700)
			} else if info, statErr := os.Lstat(name); statErr == nil && info.Mode()&os.ModeSymlink == 0 {
				_ = os.Chmod(name, 0o600)
			}
			return nil
		})
	})
	return reviewcore.NewGitReviewEvidenceStore(dataDir)
}

func initQualifierRepo(t *testing.T, root, origin, source string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	gitQualifier(t, root, "init", "-b", "main")
	gitQualifier(t, root, "config", "user.name", "Qualifier Test")
	gitQualifier(t, root, "config", "user.email", "qualifier@example.invalid")
	gitQualifier(t, root, "remote", "add", "origin", origin)
	writeQualifierFile(t, root, source, "package decision\n")
	gitQualifier(t, root, "add", "-A")
	gitQualifier(t, root, "commit", "-m", "base review tree")
}

func writeQualifierFile(t *testing.T, root, relative, content string) {
	t.Helper()
	file := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func gitQualifier(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func gitBlobDigest(content []byte) string {
	data := []byte(fmt.Sprintf("blob %d\x00", len(content)))
	hash := sha1.Sum(append(data, content...))
	return hex.EncodeToString(hash[:])
}

func digestText(value string) string {
	return reviewcontract.TextDigest(value)
}

func evidenceReferenceTestDigest(ref reviewcontract.EvidenceReference) string {
	return digestText(string(marshalQualifier(ref)))
}

func marshalQualifier(value any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}

func receiptDigest(value string) string { return digestText("trusted receipt/" + value) }

func coverageQualifierDigest(run domain.ReviewRun, authority reviewcontract.RunAuthority, policyDigest string, unit reviewcontract.CoverageUnit) string {
	type coverageSubject struct {
		RunID, PRURL, TargetSHA, PlanDigest, PolicyDigest, UnitID string
		EvidenceIDs                                               []string
	}
	encoded, _ := json.Marshal(coverageSubject{
		RunID: run.ID, PRURL: run.PRURL, TargetSHA: run.TargetSHA, PlanDigest: authority.PlanDigest,
		PolicyDigest: policyDigest, UnitID: unit.ID, EvidenceIDs: append([]string(nil), unit.EvidenceIDs...),
	})
	return reviewcontract.TextDigest(string(encoded))
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func containsEvidenceQualification(values []reviewledger.EvidenceQualification, expected string) bool {
	for _, value := range values {
		if value.ID == expected {
			return true
		}
	}
	return false
}

func evaluateFixture(f *fullQualifierFixture, record reviewledger.FullRecord) (reviewledger.Prepared, error) {
	assessment := f.assessment
	return reviewledger.EvaluateFull(f.store.ledger, reviewledger.CommitInput{
		Full: &record, Run: f.run, Authority: f.authority, Assessment: &assessment,
		ExpectedRevision: f.store.ledger.Revision, CoverageRevision: f.store.ledger.CoverageRevision + 1,
		LatestHeadSHA: f.run.TargetSHA, CurrentPolicyRevision: f.authority.Policy.Revision,
		CurrentPolicyDigest: assessment.Policy.Digest,
	}, reviewledger.Usage{RoundsLeft: 2})
}
