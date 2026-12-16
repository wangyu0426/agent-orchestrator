package reviewreceipt

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewledger"
)

const defaultVerifierTimeout = 60 * time.Second

// Store persists and reads cryptographically verified producer receipts.
type Store interface {
	GetReviewRun(context.Context, string) (domain.ReviewRun, bool, error)
	RecordTrustedReviewReceipt(context.Context, RecordedReceipt) (replay bool, err error)
	RecordTrustedReviewReceipts(context.Context, []RecordedReceipt) error
	GetTrustedReviewReceipt(ctx context.Context, runID, producerID, receiptSHA256 string) (RecordedReceipt, bool, error)
	ListTrustedReviewReceiptsByRun(ctx context.Context, runID string) ([]RecordedReceipt, error)
}

// CheckObserver observes live PR check runs and commit statuses from SCM.
type CheckObserver interface {
	FetchPullRequests(context.Context, []ports.SCMPRRef) ([]ports.SCMObservation, error)
}

// Deps configures a real daemon-owned receipt Service.
type Deps struct {
	Config         Config
	DataDir        string
	Store          Store
	Evidence       reviewcore.EvidenceStore
	CheckObserver  CheckObserver
	Now            func() time.Time
	CommandTimeout time.Duration
	Logger         *slog.Logger
}

type configuredProducer struct {
	cfg       ProducerConfig
	status    domain.StrictReceiptProducerStatus
	pubKey    ed25519.PublicKey
	keyID     string
	source    string
	allowedCu map[string]bool
}

// Service verifies, produces, stores, and resolves authenticated TrustedReceipts.
type Service struct {
	cfg            Config
	store          Store
	evidence       reviewcore.EvidenceStore
	checkObserver  CheckObserver
	now            func() time.Time
	commandTimeout time.Duration
	log            *slog.Logger
	daemonPriv     ed25519.PrivateKey
	daemonPub      ed25519.PublicKey
	producers      map[string]configuredProducer
	statuses       []domain.StrictReceiptProducerStatus
	ready          bool
	readinessErr   string
}

var (
	_ reviewcore.TrustedReceiptProvider = (*Service)(nil)
	_ reviewcore.StrictReceiptProducer  = (*Service)(nil)
)

// NewService builds the production receipt provider and verifier from explicit
// configuration. When no producers are configured, it returns (nil, nil).
// When producers are configured, missing dependencies are recorded truthfully
// in ReadinessError() so enrollment and launch fail closed.
func NewService(deps Deps) (*Service, error) {
	if len(deps.Config.Producers) == 0 {
		return nil, nil
	}
	if err := ValidateConfig(deps.Config); err != nil {
		return nil, err
	}
	now := deps.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	timeout := deps.CommandTimeout
	if timeout <= 0 {
		timeout = defaultVerifierTimeout
	}
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}

	svc := &Service{
		cfg:            deps.Config,
		store:          deps.Store,
		evidence:       deps.Evidence,
		checkObserver:  deps.CheckObserver,
		now:            now,
		commandTimeout: timeout,
		log:            log,
		producers:      make(map[string]configuredProducer, len(deps.Config.Producers)),
	}

	needsDaemonKey := false
	for _, p := range deps.Config.Producers {
		if p.Mode == ModeGitHubChecks || p.Mode == ModeSnapshotVerifier {
			needsDaemonKey = true
			break
		}
	}
	var daemonKeyErr error
	if needsDaemonKey {
		priv, keyErr := ensureDaemonSigningKey(deps.DataDir)
		if keyErr != nil {
			daemonKeyErr = keyErr
		} else {
			pub, ok := priv.Public().(ed25519.PublicKey)
			if !ok {
				daemonKeyErr = errors.New("daemon signing key has unexpected public key type")
			} else {
				svc.daemonPriv = priv
				svc.daemonPub = pub
			}
		}
	}

	var readinessErrors []string
	if svc.store == nil {
		readinessErrors = append(readinessErrors, "trusted receipt store is unavailable")
	}
	if svc.evidence == nil {
		readinessErrors = append(readinessErrors, "immutable review evidence store is unavailable")
	}

	for _, p := range deps.Config.Producers {
		st := domain.StrictReceiptProducerStatus{
			ID:             p.ID,
			Kind:           p.Kind,
			Mode:           p.Mode,
			CoverageUnits:  append([]string(nil), p.CoverageUnits...),
			RequiredChecks: append([]string(nil), p.RequiredChecks...),
		}
		cp := configuredProducer{
			cfg:       p,
			allowedCu: make(map[string]bool, len(p.CoverageUnits)),
		}
		for _, u := range p.CoverageUnits {
			cp.allowedCu[u] = true
		}

		var errMsg string
		if svc.store == nil {
			errMsg = "trusted receipt store is unavailable"
		} else if svc.evidence == nil {
			errMsg = "immutable review evidence store is unavailable"
		} else {
			switch p.Mode {
			case ModeExternalEd25519:
				pub, err := ParsePublicKey(p.PublicKey)
				if err != nil {
					errMsg = err.Error()
				} else {
					cp.pubKey = pub
					cp.keyID = p.KeyID
					cp.source = SourceExternalSigned
				}
			case ModeGitHubChecks:
				if daemonKeyErr != nil {
					errMsg = fmt.Sprintf("daemon receipt signing key unavailable: %v", daemonKeyErr)
				} else if svc.checkObserver == nil {
					errMsg = "GitHub SCM check observer is unavailable"
				} else {
					cp.pubKey = svc.daemonPub
					cp.keyID = DaemonKeyID
					cp.source = SourceGitHubChecks
				}
			case ModeSnapshotVerifier:
				if daemonKeyErr != nil {
					errMsg = fmt.Sprintf("daemon receipt signing key unavailable: %v", daemonKeyErr)
				} else if _, err := exec.LookPath(p.Command[0]); err != nil {
					errMsg = fmt.Sprintf("snapshot verifier executable %q is unavailable: %v", p.Command[0], err)
				} else {
					cp.pubKey = svc.daemonPub
					cp.keyID = DaemonKeyID
					cp.source = SourceSnapshotVerifier
				}
			}
		}

		if errMsg == "" {
			st.Ready = true
		} else {
			st.Error = errMsg
			readinessErrors = append(readinessErrors, fmt.Sprintf("%s: %s", p.ID, errMsg))
		}
		cp.status = st
		svc.producers[p.ID] = cp
		svc.statuses = append(svc.statuses, st)
	}

	if len(readinessErrors) == 0 {
		svc.ready = true
	} else {
		svc.readinessErr = strings.Join(readinessErrors, "; ")
	}
	return svc, nil
}

// Ready reports whether all configured receipt producers and dependencies are ready.
func (s *Service) Ready() bool {
	return s != nil && s.ready
}

// ReadinessError returns the explicit dependency error when configured producers are unready.
func (s *Service) ReadinessError() string {
	if s == nil {
		return ""
	}
	return s.readinessErr
}

// ProducerStatuses returns the read-only readiness status of each configured producer.
func (s *Service) ProducerStatuses() []domain.StrictReceiptProducerStatus {
	if s == nil {
		return nil
	}
	out := make([]domain.StrictReceiptProducerStatus, len(s.statuses))
	for i, st := range s.statuses {
		copySt := st
		copySt.CoverageUnits = append([]string(nil), st.CoverageUnits...)
		copySt.RequiredChecks = append([]string(nil), st.RequiredChecks...)
		out[i] = copySt
	}
	return out
}

// RecordSignedReceipt validates, authenticates, binds, and persists an externally
// signed Ed25519 producer receipt for runID.
func (s *Service) RecordSignedReceipt(ctx context.Context, runID string, signed SignedReceipt) (domain.StrictReceiptRef, bool, error) {
	if !s.Ready() {
		return domain.StrictReceiptRef{}, false, fmt.Errorf("%w: %s", ErrUnavailable, nonEmptyOrDefault(s.ReadinessError(), "trusted receipt service is not ready"))
	}
	if strings.TrimSpace(runID) == "" {
		return domain.StrictReceiptRef{}, false, fmt.Errorf("%w: run id is required", ErrInvalid)
	}
	cp, ok := s.producers[signed.Payload.ProducerID]
	if !ok || cp.cfg.Mode != ModeExternalEd25519 {
		return domain.StrictReceiptRef{}, false, fmt.Errorf("%w: producer %q is not an authorized external Ed25519 receipt producer", ErrInvalid, signed.Payload.ProducerID)
	}
	if signed.Payload.ProducerKind != cp.cfg.Kind {
		return domain.StrictReceiptRef{}, false, fmt.Errorf("%w: producer %q kind mismatch", ErrInvalid, signed.Payload.ProducerID)
	}
	receiptSHA256, canonical, err := VerifySignedReceipt(signed, cp.keyID, cp.pubKey)
	if err != nil {
		return domain.StrictReceiptRef{}, false, err
	}
	run, found, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return domain.StrictReceiptRef{}, false, err
	}
	if !found {
		return domain.StrictReceiptRef{}, false, fmt.Errorf("%w: review run %q", ErrNotFound, runID)
	}
	if err := validateReceiptRunBinding(run, signed.Payload); err != nil {
		return domain.StrictReceiptRef{}, false, err
	}
	if err := s.verifyPayloadSpans(ctx, run, signed.Payload); err != nil {
		return domain.StrictReceiptRef{}, false, err
	}
	rec, err := buildRecordedReceipt(run, signed, receiptSHA256, canonical, SourceExternalSigned)
	if err != nil {
		return domain.StrictReceiptRef{}, false, err
	}
	replay, err := s.store.RecordTrustedReviewReceipt(ctx, rec)
	if err != nil {
		return domain.StrictReceiptRef{}, false, translateStoreErr(err)
	}
	return summaryFromRecorded(rec), replay, nil
}

// ProduceForRun invokes configured daemon-owned producers (github_checks,
// snapshot_verifier) for a pinned strict run and signs/persists receipts for
// checks that independently succeed. Failures or pending checks produce no
// passing receipt so qualification fails closed.
func (s *Service) ProduceForRun(ctx context.Context, run domain.ReviewRun) error {
	if !s.Ready() {
		return fmt.Errorf("%w: %s", ErrUnavailable, nonEmptyOrDefault(s.ReadinessError(), "trusted receipt service is not ready"))
	}
	if run.StrictPlanDigest == "" || run.AssessmentAuthority == nil || run.EvidencePlan == nil {
		return fmt.Errorf("%w: strict run authority and evidence plan are required", ErrInvalid)
	}
	policyPin, err := run.AssessmentAuthority.Policy.Pin()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	for _, st := range s.statuses {
		cp := s.producers[st.ID]
		if cp.cfg.Mode == ModeExternalEd25519 {
			continue
		}
		if !policyAllowsProducer(run.AssessmentAuthority.Policy, cp.cfg.ID, cp.cfg.Kind) {
			continue
		}
		switch cp.cfg.Mode {
		case ModeGitHubChecks:
			if err := s.produceGitHubChecks(ctx, run, policyPin.Digest, cp); err != nil {
				s.log.WarnContext(ctx, "strict receipt github_checks producer withheld receipt", "run", run.ID, "producer", cp.cfg.ID, "err", err)
			}
		case ModeSnapshotVerifier:
			if err := s.produceSnapshotVerifier(ctx, run, policyPin.Digest, cp); err != nil {
				s.log.WarnContext(ctx, "strict receipt snapshot_verifier producer withheld receipt", "run", run.ID, "producer", cp.cfg.ID, "err", err)
			}
		}
	}
	return nil
}

// ListRunReceiptRefs returns read-only verified receipt reference coordinates
// persisted for runID.
func (s *Service) ListRunReceiptRefs(ctx context.Context, runID string) ([]domain.StrictReceiptRef, error) {
	if s == nil || s.store == nil {
		return nil, nil
	}
	if strings.TrimSpace(runID) == "" {
		return nil, fmt.Errorf("%w: run id is required", ErrInvalid)
	}
	rows, err := s.store.ListTrustedReviewReceiptsByRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	run, found, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: review run %q", ErrNotFound, runID)
	}
	out := make([]domain.StrictReceiptRef, 0, len(rows))
	for _, row := range rows {
		if _, ok := s.verifyStoredRow(ctx, run, row); !ok {
			continue
		}
		out = append(out, summaryFromRecorded(row))
	}
	return out, nil
}

// ResolveTrustedReceipt implements review.TrustedReceiptProvider. It reads
// daemon-owned storage, re-verifies the Ed25519 signature, canonical digest,
// run/PR/head/base/plan/policy identity, and any verified source spans before
// returning a TrustedReceipt.
func (s *Service) ResolveTrustedReceipt(ctx context.Context, query reviewcore.ReceiptQuery) (reviewcore.TrustedReceipt, bool, error) {
	if !s.Ready() {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	if strings.TrimSpace(query.RunID) == "" || strings.TrimSpace(query.ProducerID) == "" || !validSHA256(query.ReceiptSHA256) {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	if _, ok := s.producers[query.ProducerID]; !ok {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	row, found, err := s.store.GetTrustedReviewReceipt(ctx, query.RunID, query.ProducerID, query.ReceiptSHA256)
	if err != nil {
		return reviewcore.TrustedReceipt{}, false, err
	}
	if !found {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	run, runFound, err := s.store.GetReviewRun(ctx, query.RunID)
	if err != nil {
		return reviewcore.TrustedReceipt{}, false, err
	}
	if !runFound {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	payload, ok := s.verifyStoredRow(ctx, run, row)
	if !ok {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	if !sameCanonicalPR(payload.PRURL, query.PRURL) ||
		payload.TargetSHA != query.TargetSHA ||
		payload.PlanDigest != query.PlanDigest ||
		payload.PolicyDigest != query.PolicyDigest ||
		payload.ProducerID != query.ProducerID {
		return reviewcore.TrustedReceipt{}, false, nil
	}
	return reviewcore.TrustedReceipt{
		RunID:            payload.RunID,
		PRURL:            payload.PRURL,
		TargetSHA:        payload.TargetSHA,
		PlanDigest:       payload.PlanDigest,
		PolicyDigest:     payload.PolicyDigest,
		ProducerID:       payload.ProducerID,
		ProducerKind:     payload.ProducerKind,
		ReceiptSHA256:    row.ReceiptSHA256,
		SubjectSHA256:    payload.SubjectSHA256,
		FindingDigest:    payload.FindingDigest,
		ComparisonDigest: payload.ComparisonDigest,
		CoverageUnitIDs:  append([]string(nil), payload.CoverageUnitIDs...),
		VerifiedEvidence: append([]reviewcore.EvidenceAttestation(nil), payload.VerifiedEvidence...),
		ActiveExposure:   payload.ActiveExposure,
		Contained:        payload.Contained,
	}, true, nil
}

func (s *Service) verifyStoredRow(ctx context.Context, run domain.ReviewRun, row RecordedReceipt) (ReceiptPayload, bool) {
	cp, ok := s.producers[row.ProducerID]
	if !ok || row.ProducerKind != cp.cfg.Kind || row.SourceKind != cp.source {
		return ReceiptPayload{}, false
	}
	var payload ReceiptPayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &payload); err != nil {
		return ReceiptPayload{}, false
	}
	signed := SignedReceipt{
		Payload:         payload,
		KeyID:           row.KeyID,
		SignatureAlg:    row.SignatureAlg,
		SignatureBase64: row.SignatureBase64,
	}
	receiptSHA256, _, err := VerifySignedReceipt(signed, cp.keyID, cp.pubKey)
	if err != nil || receiptSHA256 != row.ReceiptSHA256 {
		return ReceiptPayload{}, false
	}
	if err := validateReceiptRunBinding(run, payload); err != nil {
		return ReceiptPayload{}, false
	}
	if err := s.verifyPayloadSpans(ctx, run, payload); err != nil {
		return ReceiptPayload{}, false
	}
	return payload, true
}

func validateReceiptRunBinding(run domain.ReviewRun, payload ReceiptPayload) error {
	if run.StrictPlanDigest == "" || run.AssessmentAuthority == nil || run.EvidencePlan == nil {
		return fmt.Errorf("%w: run %q has no pinned strict authority or evidence plan", ErrInvalid, run.ID)
	}
	pin, err := run.AssessmentAuthority.Policy.Pin()
	if err != nil {
		return fmt.Errorf("%w: invalid run policy pin: %w", ErrInvalid, err)
	}
	if payload.RunID != run.ID ||
		!sameCanonicalPR(payload.PRURL, run.PRURL) ||
		payload.BaseSHA != run.EvidencePlan.BaseSHA ||
		payload.TargetSHA != run.TargetSHA ||
		payload.PlanDigest != run.StrictPlanDigest ||
		payload.PolicyDigest != pin.Digest ||
		payload.EvidencePlanID != run.EvidencePlan.EvidenceID {
		return fmt.Errorf("%w: receipt payload does not match pinned run identity", ErrInvalid)
	}
	if !policyAllowsProducer(run.AssessmentAuthority.Policy, payload.ProducerID, payload.ProducerKind) {
		return fmt.Errorf("%w: producer %q (%s) is not authorized by run policy", ErrInvalid, payload.ProducerID, payload.ProducerKind)
	}
	return nil
}

func (s *Service) verifyPayloadSpans(ctx context.Context, run domain.ReviewRun, payload ReceiptPayload) error {
	if len(payload.VerifiedSpans) == 0 {
		return nil
	}
	view, err := s.evidence.Resolve(ctx, *run.EvidencePlan)
	if err != nil {
		return fmt.Errorf("%w: resolve immutable evidence for receipt spans: %w", ErrInvalid, err)
	}
	for _, span := range payload.VerifiedSpans {
		if !reviewcore.VerifyPinnedSpan(view.WorkspacePath, run.TargetSHA, span) {
			return fmt.Errorf("%w: receipt verified span %q failed snapshot verification", ErrInvalid, span.ID)
		}
	}
	return nil
}

func (s *Service) produceGitHubChecks(ctx context.Context, run domain.ReviewRun, policyDigest string, cp configuredProducer) error {
	ref, err := scmPRRefFromPlan(*run.EvidencePlan)
	if err != nil {
		return err
	}
	obsList, err := s.checkObserver.FetchPullRequests(ctx, []ports.SCMPRRef{ref})
	if err != nil {
		return fmt.Errorf("observe GitHub checks: %w", err)
	}
	if len(obsList) != 1 {
		return fmt.Errorf("observe GitHub checks: expected 1 PR observation, got %d", len(obsList))
	}
	obs := obsList[0]
	if !obs.Fetched || obs.Error != nil {
		if obs.Error != nil {
			return fmt.Errorf("observe GitHub checks: %w", obs.Error)
		}
		return errors.New("observe GitHub checks: provider observation is incomplete")
	}
	if obs.PR.Closed || obs.PR.Merged {
		return errors.New("PR is closed or merged")
	}
	if obs.PR.HeadSHA == "" || obs.PR.BaseSHA == "" ||
		!strings.EqualFold(obs.PR.HeadSHA, run.TargetSHA) ||
		!strings.EqualFold(obs.PR.BaseSHA, run.EvidencePlan.BaseSHA) {
		return fmt.Errorf("PR head/base (%s/%s) does not match pinned run (%s/%s)", obs.PR.HeadSHA, obs.PR.BaseSHA, run.TargetSHA, run.EvidencePlan.BaseSHA)
	}
	if obs.CI.Partial {
		return errors.New("GitHub check listing is partial; cannot attest complete required checks")
	}
	if obs.CI.HeadSHA == "" || !strings.EqualFold(obs.CI.HeadSHA, run.TargetSHA) {
		return fmt.Errorf("GitHub checks head %q does not match target head %q", obs.CI.HeadSHA, run.TargetSHA)
	}
	passed := make(map[string]bool, len(obs.CI.Checks))
	for _, check := range obs.CI.Checks {
		if check.Status == string(domain.PRCheckPassed) {
			passed[check.Name] = true
		}
	}
	for _, required := range cp.cfg.RequiredChecks {
		if !passed[required] {
			return fmt.Errorf("required GitHub check %q is missing or not passed on %s", required, run.TargetSHA)
		}
	}
	recs, err := s.buildCoverageReceipts(run, policyDigest, cp, run.AssessmentAuthority.RequiredCoverage, true, SourceGitHubChecks)
	if err != nil {
		return err
	}
	return translateStoreErr(s.store.RecordTrustedReviewReceipts(ctx, recs))
}

type verifierOutput struct {
	CoverageUnitIDs []string                 `json:"coverageUnitIds"`
	Findings        []verifierFindingPayload `json:"findings,omitempty"`
}

type verifierFindingPayload struct {
	Finding reviewcontract.Finding             `json:"finding"`
	Spans   []reviewcontract.EvidenceReference `json:"spans,omitempty"`
}

func (s *Service) produceSnapshotVerifier(ctx context.Context, run domain.ReviewRun, policyDigest string, cp configuredProducer) error {
	view, err := s.evidence.Resolve(ctx, *run.EvidencePlan)
	if err != nil {
		return fmt.Errorf("resolve pinned evidence: %w", err)
	}
	tmpRoot, err := os.MkdirTemp("", "ao-strict-verifier-*")
	if err != nil {
		return fmt.Errorf("create verifier temp workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	snapshotCopy := filepath.Join(tmpRoot, "snapshot")
	if err := copyDirWritable(view.WorkspacePath, snapshotCopy); err != nil {
		return fmt.Errorf("copy pinned snapshot for verifier: %w", err)
	}
	cmdCtx, cancel := context.WithTimeout(ctx, s.commandTimeout)
	defer cancel()
	cmd := process.CommandContext(cmdCtx, cp.cfg.Command[0], cp.cfg.Command[1:]...) // #nosec G204 -- Command comes exclusively from owner daemon config, never repo or reviewer input.
	cmd.Dir = snapshotCopy
	cmd.Env = append(os.Environ(),
		"AO_REVIEW_RUN_ID="+run.ID,
		"AO_REVIEW_PR_URL="+run.PRURL,
		"AO_REVIEW_BASE_SHA="+run.EvidencePlan.BaseSHA,
		"AO_REVIEW_TARGET_SHA="+run.TargetSHA,
		"AO_REVIEW_PLAN_DIGEST="+run.StrictPlanDigest,
		"AO_REVIEW_POLICY_DIGEST="+policyDigest,
		"AO_REVIEW_EVIDENCE_ID="+run.EvidencePlan.EvidenceID,
		"AO_REVIEW_SNAPSHOT_DIR="+snapshotCopy,
		"AO_REVIEW_PATCH_PATH="+view.PatchPath,
		"AO_REVIEW_REQUIRED_COVERAGE="+strings.Join(run.AssessmentAuthority.RequiredCoverage, ","),
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("snapshot verifier command failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}

	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 {
		return errors.New("snapshot verifier produced empty output")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var out verifierOutput
	if err := dec.Decode(&out); err != nil {
		return fmt.Errorf("decode snapshot verifier output: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("decode snapshot verifier output: trailing data")
	}
	if len(out.CoverageUnitIDs) == 0 {
		return errors.New("snapshot verifier output omitted coverageUnitIds")
	}

	recs, err := s.buildCoverageReceipts(run, policyDigest, cp, out.CoverageUnitIDs, false, SourceSnapshotVerifier)
	if err != nil {
		return err
	}
	for i, item := range out.Findings {
		if len(item.Spans) == 0 {
			return fmt.Errorf("verifier finding[%d] requires at least one pinned source span", i)
		}
		for _, span := range item.Spans {
			if span.Kind != reviewcontract.EvidenceSourceSpan || !reviewcore.VerifyPinnedSpan(view.WorkspacePath, run.TargetSHA, span) {
				return fmt.Errorf("verifier finding span %q failed snapshot verification", span.ID)
			}
		}
		encodedFinding, err := json.Marshal(item.Finding)
		if err != nil {
			return err
		}
		findingDigest := reviewcontract.TextDigest(string(encodedFinding))
		payload := ReceiptPayload{
			Version:        Version,
			ProducerID:     cp.cfg.ID,
			ProducerKind:   cp.cfg.Kind,
			RunID:          run.ID,
			PRURL:          run.PRURL,
			BaseSHA:        run.EvidencePlan.BaseSHA,
			TargetSHA:      run.TargetSHA,
			PlanDigest:     run.StrictPlanDigest,
			PolicyDigest:   policyDigest,
			EvidencePlanID: run.EvidencePlan.EvidenceID,
			SubjectSHA256:  findingDigest,
			FindingDigest:  findingDigest,
			VerifiedSpans:  item.Spans,
			IssuedAt:       s.now().UTC(),
		}
		rec, err := s.signDaemonReceipt(run, payload, SourceSnapshotVerifier)
		if err != nil {
			return err
		}
		recs = append(recs, rec)
	}
	return translateStoreErr(s.store.RecordTrustedReviewReceipts(ctx, recs))
}

func (s *Service) buildCoverageReceipts(run domain.ReviewRun, policyDigest string, cp configuredProducer, candidateUnits []string, filterToAllowed bool, sourceKind string) ([]RecordedReceipt, error) {
	requiredSet := make(map[string]bool, len(run.AssessmentAuthority.RequiredCoverage))
	for _, id := range run.AssessmentAuthority.RequiredCoverage {
		requiredSet[id] = true
	}
	seen := make(map[string]bool, len(candidateUnits))
	records := make([]RecordedReceipt, 0, len(candidateUnits))
	for _, unitID := range candidateUnits {
		trimmed := strings.TrimSpace(unitID)
		if trimmed == "" || trimmed != unitID {
			return nil, fmt.Errorf("%w: coverage unit id %q must be non-empty without surrounding whitespace", ErrInvalid, unitID)
		}
		if filterToAllowed {
			if !requiredSet[unitID] || !cp.allowedCu[unitID] || seen[unitID] {
				continue
			}
		} else {
			if seen[unitID] {
				return nil, fmt.Errorf("%w: duplicate coverage unit id %q in verifier output", ErrInvalid, unitID)
			}
			if !cp.allowedCu[unitID] {
				return nil, fmt.Errorf("%w: verifier claimed unauthorized coverage unit %q", ErrInvalid, unitID)
			}
			if !requiredSet[unitID] {
				return nil, fmt.Errorf("%w: verifier claimed coverage unit %q outside required run coverage", ErrInvalid, unitID)
			}
		}
		seen[unitID] = true
		evidenceID := CanonicalCoverageEvidenceID(cp.cfg.ID, unitID)
		subjSHA := CoverageSubjectDigest(run.ID, run.PRURL, run.TargetSHA, run.StrictPlanDigest, policyDigest, unitID, []string{evidenceID})
		payload := ReceiptPayload{
			Version:         Version,
			ProducerID:      cp.cfg.ID,
			ProducerKind:    cp.cfg.Kind,
			RunID:           run.ID,
			PRURL:           run.PRURL,
			BaseSHA:         run.EvidencePlan.BaseSHA,
			TargetSHA:       run.TargetSHA,
			PlanDigest:      run.StrictPlanDigest,
			PolicyDigest:    policyDigest,
			EvidencePlanID:  run.EvidencePlan.EvidenceID,
			SubjectSHA256:   subjSHA,
			CoverageUnitIDs: []string{unitID},
			EvidenceIDs:     []string{evidenceID},
			IssuedAt:        s.now().UTC(),
		}
		rec, err := s.signDaemonReceipt(run, payload, sourceKind)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return records, nil
}

func (s *Service) signDaemonReceipt(run domain.ReviewRun, payload ReceiptPayload, sourceKind string) (RecordedReceipt, error) {
	signed, receiptSHA256, err := SignReceipt(payload, DaemonKeyID, s.daemonPriv)
	if err != nil {
		return RecordedReceipt{}, err
	}
	canonical, err := CanonicalPayloadBytes(signed.Payload)
	if err != nil {
		return RecordedReceipt{}, err
	}
	return buildRecordedReceipt(run, signed, receiptSHA256, canonical, sourceKind)
}

func buildRecordedReceipt(run domain.ReviewRun, signed SignedReceipt, receiptSHA256 string, canonical []byte, sourceKind string) (RecordedReceipt, error) {
	covJSON, err := json.Marshal(nonNilSlice(signed.Payload.CoverageUnitIDs))
	if err != nil {
		return RecordedReceipt{}, err
	}
	evAttJSON, err := json.Marshal(nonNilAttestations(signed.Payload.VerifiedEvidence))
	if err != nil {
		return RecordedReceipt{}, err
	}
	evIDsJSON, err := json.Marshal(nonNilSlice(signed.Payload.EvidenceIDs))
	if err != nil {
		return RecordedReceipt{}, err
	}
	return RecordedReceipt{
		RunID:                run.ID,
		Provider:             run.EvidencePlan.Provider,
		Host:                 run.EvidencePlan.Host,
		Repository:           run.EvidencePlan.Repository,
		PRNumber:             run.EvidencePlan.PRNumber,
		PRURL:                run.PRURL,
		BaseSHA:              run.EvidencePlan.BaseSHA,
		TargetSHA:            run.TargetSHA,
		PlanDigest:           run.StrictPlanDigest,
		PolicyDigest:         signed.Payload.PolicyDigest,
		EvidencePlanID:       run.EvidencePlan.EvidenceID,
		ProducerID:           signed.Payload.ProducerID,
		ProducerKind:         signed.Payload.ProducerKind,
		KeyID:                signed.KeyID,
		ReceiptSHA256:        receiptSHA256,
		SubjectSHA256:        signed.Payload.SubjectSHA256,
		FindingDigest:        signed.Payload.FindingDigest,
		ComparisonDigest:     signed.Payload.ComparisonDigest,
		CoverageUnitIDsJSON:  string(covJSON),
		VerifiedEvidenceJSON: string(evAttJSON),
		EvidenceIDsJSON:      string(evIDsJSON),
		ActiveExposure:       signed.Payload.ActiveExposure,
		Contained:            signed.Payload.Contained,
		SignatureAlg:         signed.SignatureAlg,
		SignatureBase64:      signed.SignatureBase64,
		PayloadJSON:          string(canonical),
		SourceKind:           sourceKind,
	}, nil
}

func summaryFromRecorded(rec RecordedReceipt) domain.StrictReceiptRef {
	var covIDs []string
	_ = json.Unmarshal([]byte(rec.CoverageUnitIDsJSON), &covIDs)
	var evIDs []string
	_ = json.Unmarshal([]byte(rec.EvidenceIDsJSON), &evIDs)
	evidenceID := ""
	if len(evIDs) == 1 {
		evidenceID = evIDs[0]
	} else if len(covIDs) == 1 && len(evIDs) == 0 {
		evidenceID = CanonicalCoverageEvidenceID(rec.ProducerID, covIDs[0])
	}
	return domain.StrictReceiptRef{
		EvidenceID:       evidenceID,
		EvidenceIDs:      evIDs,
		ProducerID:       rec.ProducerID,
		ProducerKind:     rec.ProducerKind,
		ReceiptSHA256:    rec.ReceiptSHA256,
		SubjectSHA256:    rec.SubjectSHA256,
		FindingDigest:    rec.FindingDigest,
		ComparisonDigest: rec.ComparisonDigest,
		CoverageUnitIDs:  covIDs,
		SourceKind:       rec.SourceKind,
		CreatedAt:        rec.CreatedAt,
	}
}

var daemonKeyMu sync.Mutex

func ensureDaemonSigningKey(dataDir string) (ed25519.PrivateKey, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("dataDir is required for daemon receipt signing key")
	}
	daemonKeyMu.Lock()
	defer daemonKeyMu.Unlock()
	keyPath := filepath.Join(dataDir, "review-receipt-signing.key")
	seed, err := os.ReadFile(keyPath)
	switch {
	case err == nil && len(seed) == ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(seed), nil
	case err == nil:
		return nil, fmt.Errorf("daemon receipt signing key %q has invalid length %d", keyPath, len(seed))
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(keyPath), ".review-receipt-key-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(priv.Seed()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if err := os.Rename(tmpPath, keyPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	return priv, nil
}

func policyAllowsProducer(policy reviewcontract.Policy, id, kind string) bool {
	for _, p := range policy.EvidenceProducers {
		if p.ID == id && p.Kind == kind {
			return true
		}
	}
	return false
}

func scmPRRefFromPlan(plan domain.ReviewEvidencePlan) (ports.SCMPRRef, error) {
	owner, name, ok := strings.Cut(plan.Repository, "/")
	if !ok || owner == "" || name == "" || plan.PRNumber <= 0 {
		return ports.SCMPRRef{}, fmt.Errorf("invalid evidence plan PR identity %q #%d", plan.Repository, plan.PRNumber)
	}
	return ports.SCMPRRef{
		Repo: ports.SCMRepo{
			Provider: plan.Provider,
			Host:     plan.Host,
			Owner:    owner,
			Name:     name,
			Repo:     plan.Repository,
		},
		Number: plan.PRNumber,
		URL:    plan.PRURL,
	}, nil
}

func sameCanonicalPR(left, right string) bool {
	l, errL := domain.ParseChangeRequestURL(left)
	r, errR := domain.ParseChangeRequestURL(right)
	return errL == nil && errR == nil && l.Key() == r.Key()
}

func copyDirWritable(src, dst string) error {
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}
	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	srcFS := srcRoot.FS()
	return fs.WalkDir(srcFS, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return dstRoot.MkdirAll(rel, 0o750)
		}
		in, err := srcRoot.Open(rel)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		if parent := filepath.Dir(rel); parent != "." {
			if err := dstRoot.MkdirAll(parent, 0o750); err != nil {
				return err
			}
		}
		out, err := dstRoot.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nonNilAttestations(in []reviewcore.EvidenceAttestation) []reviewcore.EvidenceAttestation {
	if in == nil {
		return []reviewcore.EvidenceAttestation{}
	}
	return in
}

func nonEmptyOrDefault(val, fallback string) string {
	if strings.TrimSpace(val) != "" {
		return val
	}
	return fallback
}

func translateStoreErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, reviewledger.ErrConflict):
		return fmt.Errorf("%w: %w", ErrConflict, err)
	case errors.Is(err, reviewledger.ErrInvalid):
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	default:
		return err
	}
}
