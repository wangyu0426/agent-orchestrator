// Package reviewauthority owns the daemon-side source of owner-authorized
// strict-review policy and acceptance snapshots. It does not decide findings
// or verdicts; callers resolve and pin immutable inputs before a review run.
package reviewauthority

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

var (
	// ErrMissing means the requested owner policy source or run pin is absent.
	ErrMissing = errors.New("review authority is not configured")
	// ErrInvalid means an owner policy, authorization record, or pin is malformed.
	ErrInvalid = errors.New("review authority is invalid")
	// ErrConflict means the owner policy changed during a compare-and-set update.
	ErrConflict = errors.New("review authority changed concurrently")
	// ErrRevoked means the current owner policy source is revoked.
	ErrRevoked = errors.New("review authority is revoked")
	// ErrStale means a saved digest no longer identifies the active owner policy.
	ErrStale = errors.New("review authority pin is stale")
)

const ownerCapabilityMethod = "local_review_owner_capability"

// Authorization records how an owner configuration action was authorized.
// It intentionally records no bearer credential or credential-derived value.
type Authorization struct {
	Method       string    `json:"method"`
	Actor        string    `json:"actor"`
	Reason       string    `json:"reason"`
	AuthorizedAt time.Time `json:"authorizedAt"`
}

// Revision is one validated, immutable owner configuration revision.
type Revision struct {
	ProjectID        string                   `json:"projectId"`
	SourceID         string                   `json:"sourceId"`
	Sequence         int64                    `json:"sequence"`
	Policy           reviewcontract.Policy    `json:"policy"`
	PolicyPin        reviewcontract.PolicyPin `json:"policyPin"`
	AcceptanceDigest string                   `json:"acceptanceDigest"`
	PreviousDigest   string                   `json:"previousDigest,omitempty"`
	LineageDigest    string                   `json:"lineageDigest"`
	Authorization    Authorization            `json:"authorization"`
	CreatedAt        time.Time                `json:"createdAt"`
	Active           bool                     `json:"active"`
}

// Registration is passed only after the owner capability has been checked at
// the HTTP boundary. ExpectedPreviousDigest is a compare-and-set fence; an
// empty value is valid only for the first revision of a source.
type Registration struct {
	ProjectID              string
	SourceID               string
	Policy                 reviewcontract.Policy
	ExpectedPreviousDigest string
	Authorization          Authorization
	Sequence               int64
	PreviousDigest         string
}

// RunPin binds a review run to one exact policy, acceptance snapshot, and
// authorization lineage. The snapshot is stored as canonical JSON in SQLite.
type RunPin struct {
	RunID            string    `json:"runId"`
	PRURL            string    `json:"prUrl"`
	TargetSHA        string    `json:"targetSha"`
	ProjectID        string    `json:"projectId"`
	SourceID         string    `json:"sourceId"`
	Sequence         int64     `json:"sequence"`
	PolicyDigest     string    `json:"policyDigest"`
	AcceptanceDigest string    `json:"acceptanceDigest"`
	LineageDigest    string    `json:"lineageDigest"`
	PinDigest        string    `json:"pinDigest"`
	Snapshot         Revision  `json:"snapshot"`
	PinnedAt         time.Time `json:"pinnedAt"`
}

// Repository is the durable authority boundary implemented by SQLite.
type Repository interface {
	RegisterOwnerReviewPolicy(context.Context, Registration) (Revision, error)
	GetCurrentOwnerReviewPolicy(context.Context, string, string) (Revision, error)
	RevokeOwnerReviewPolicy(context.Context, string, string, string, Authorization) (Revision, error)
	PinOwnerReviewAuthorityRun(context.Context, string, Revision) (RunPin, error)
	GetOwnerReviewAuthorityRunPin(context.Context, string) (RunPin, error)
}

// Provider resolves only daemon-persisted owner configuration. It deliberately
// accepts no checkout contents, reviewer payload, or PR-authored policy.
type Provider struct {
	repository Repository
	now        func() time.Time
}

// NewProvider constructs a daemon-side owner policy authority provider.
func NewProvider(repository Repository, now func() time.Time) *Provider {
	if now == nil {
		now = time.Now
	}
	return &Provider{repository: repository, now: now}
}

// RegisterOwnerPolicy validates and stores a new owner-authorized revision.
func (p *Provider) RegisterOwnerPolicy(ctx context.Context, projectID, sourceID string, policy reviewcontract.Policy, expectedPreviousDigest, reason string) (Revision, error) {
	if p == nil || p.repository == nil || strings.TrimSpace(projectID) == "" || strings.TrimSpace(sourceID) == "" ||
		projectID != strings.TrimSpace(projectID) || sourceID != strings.TrimSpace(sourceID) ||
		policy.SourceKind != reviewcontract.PolicySourceOwnerConfig || policy.SourceID != sourceID ||
		strings.TrimSpace(reason) == "" || len(reason) > 4096 {
		return Revision{}, fmt.Errorf("%w: project, source, owner-config source, and authorization reason are required", ErrInvalid)
	}
	pin, err := policy.Pin()
	if err != nil {
		return Revision{}, fmt.Errorf("%w: policy pin: %w", ErrInvalid, err)
	}
	current, currentErr := p.repository.GetCurrentOwnerReviewPolicy(ctx, projectID, sourceID)
	sequence, previous := int64(1), ""
	if currentErr == nil {
		if expectedPreviousDigest == "" || expectedPreviousDigest != current.PolicyPin.Digest {
			return Revision{}, fmt.Errorf("%w: expected previous digest does not match current revision", ErrConflict)
		}
		sequence, previous = current.Sequence+1, current.PolicyPin.Digest
	} else if errors.Is(currentErr, ErrMissing) {
		if expectedPreviousDigest != "" {
			return Revision{}, fmt.Errorf("%w: source has no previous revision", ErrConflict)
		}
	} else {
		return Revision{}, currentErr
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(policy.Acceptance)
	if err != nil {
		return Revision{}, fmt.Errorf("%w: encode acceptance snapshot: %w", ErrInvalid, err)
	}
	registration := Registration{
		ProjectID: projectID, SourceID: sourceID, Policy: policy,
		ExpectedPreviousDigest: expectedPreviousDigest, Sequence: sequence, PreviousDigest: previous,
		Authorization: Authorization{Method: ownerCapabilityMethod, Actor: "owner_capability", Reason: strings.TrimSpace(reason), AuthorizedAt: p.now().UTC()},
	}
	if err := ValidateAuthorization(registration.Authorization); err != nil {
		return Revision{}, err
	}
	revision, err := p.repository.RegisterOwnerReviewPolicy(ctx, registration)
	if err != nil {
		return Revision{}, err
	}
	if revision.PolicyPin != pin || revision.AcceptanceDigest != acceptanceDigest {
		return Revision{}, fmt.Errorf("%w: stored revision does not match the authorized policy", ErrStale)
	}
	return revision, nil
}

// Resolve returns the current active owner source for a project/task source.
func (p *Provider) Resolve(ctx context.Context, projectID, sourceID string) (Revision, error) {
	if p == nil || p.repository == nil {
		return Revision{}, ErrMissing
	}
	revision, err := p.repository.GetCurrentOwnerReviewPolicy(ctx, projectID, sourceID)
	if err != nil {
		return Revision{}, err
	}
	if !revision.Active {
		return Revision{}, ErrRevoked
	}
	if err := ValidateRevision(revision); err != nil {
		return Revision{}, err
	}
	return revision, nil
}

// Inspect returns the retained current revision and status. It is intended for
// owner configuration read-back; review callers should use Resolve.
func (p *Provider) Inspect(ctx context.Context, projectID, sourceID string) (Revision, error) {
	if p == nil || p.repository == nil {
		return Revision{}, ErrMissing
	}
	revision, err := p.repository.GetCurrentOwnerReviewPolicy(ctx, projectID, sourceID)
	if err != nil {
		return Revision{}, err
	}
	if err := ValidateRevision(revision); err != nil {
		return Revision{}, err
	}
	return revision, nil
}

// Revalidate confirms a requested policy and acceptance pin still identifies
// the currently authorized source revision.
func (p *Provider) Revalidate(ctx context.Context, projectID, sourceID string, pin reviewcontract.PolicyPin, acceptanceDigest string) (Revision, error) {
	revision, err := p.Resolve(ctx, projectID, sourceID)
	if err != nil {
		return Revision{}, err
	}
	if revision.PolicyPin != pin || revision.AcceptanceDigest != acceptanceDigest {
		return Revision{}, ErrStale
	}
	return revision, nil
}

// RevokeOwnerPolicy writes an explicit owner-authorized revocation event.
func (p *Provider) RevokeOwnerPolicy(ctx context.Context, projectID, sourceID, reason string) (Revision, error) {
	if p == nil || p.repository == nil || strings.TrimSpace(reason) == "" || len(reason) > 4096 {
		return Revision{}, fmt.Errorf("%w: authorization reason is required", ErrInvalid)
	}
	current, err := p.repository.GetCurrentOwnerReviewPolicy(ctx, projectID, sourceID)
	if err != nil {
		return Revision{}, err
	}
	if !current.Active {
		return Revision{}, ErrRevoked
	}
	authorization := Authorization{Method: ownerCapabilityMethod, Actor: "owner_capability", Reason: strings.TrimSpace(reason), AuthorizedAt: p.now().UTC()}
	if err := ValidateAuthorization(authorization); err != nil {
		return Revision{}, err
	}
	return p.repository.RevokeOwnerReviewPolicy(ctx, projectID, sourceID, current.PolicyPin.Digest, authorization)
}

// PinRun captures the current authorized input before launch. A conflicting
// second pin is rejected; callers must use RevalidateRun after restart or a
// configuration change before trusting the snapshot.
func (p *Provider) PinRun(ctx context.Context, runID, projectID, sourceID string) (RunPin, error) {
	revision, err := p.Resolve(ctx, projectID, sourceID)
	if err != nil {
		return RunPin{}, err
	}
	return p.repository.PinOwnerReviewAuthorityRun(ctx, runID, revision.RunSnapshot())
}

// RevalidateRun retrieves a stored run snapshot and verifies that both its
// content hashes and the current owner authorization still match.
func (p *Provider) RevalidateRun(ctx context.Context, runID string) (RunPin, error) {
	pin, err := p.RetrieveRunSnapshot(ctx, runID)
	if err != nil {
		return RunPin{}, err
	}
	current, err := p.Resolve(ctx, pin.ProjectID, pin.SourceID)
	if err != nil {
		return RunPin{}, err
	}
	if current.Sequence != pin.Sequence || current.PolicyPin.Digest != pin.PolicyDigest ||
		current.AcceptanceDigest != pin.AcceptanceDigest || current.LineageDigest != pin.LineageDigest {
		return RunPin{}, ErrStale
	}
	return pin, nil
}

// RetrieveRunSnapshot returns the internally consistent immutable snapshot
// pinned to a run, even after its source is revised or revoked. Callers must
// use RevalidateRun before trusting it for a current review action.
func (p *Provider) RetrieveRunSnapshot(ctx context.Context, runID string) (RunPin, error) {
	if p == nil || p.repository == nil {
		return RunPin{}, ErrMissing
	}
	pin, err := p.repository.GetOwnerReviewAuthorityRunPin(ctx, runID)
	if err != nil {
		return RunPin{}, err
	}
	if err := ValidateRunPin(pin); err != nil {
		return RunPin{}, err
	}
	return pin, nil
}

// RunSnapshot derives the immutable pin payload from a stored policy revision.
func (r Revision) RunSnapshot() Revision { return r }

// ValidateRevision re-computes every digest that establishes revision identity.
func ValidateRevision(revision Revision) error {
	if revision.ProjectID == "" || revision.SourceID == "" || revision.Sequence < 1 ||
		revision.Policy.SourceKind != reviewcontract.PolicySourceOwnerConfig || revision.Policy.SourceID != revision.SourceID {
		return fmt.Errorf("%w: missing or inactive policy source", ErrInvalid)
	}
	pin, err := revision.Policy.Pin()
	if err != nil || pin != revision.PolicyPin {
		return fmt.Errorf("%w: policy digest mismatch", ErrInvalid)
	}
	acceptanceDigest, err := reviewcontract.SnapshotDigest(revision.Policy.Acceptance)
	if err != nil || acceptanceDigest != revision.AcceptanceDigest {
		return fmt.Errorf("%w: acceptance digest mismatch", ErrInvalid)
	}
	if err := ValidateAuthorization(revision.Authorization); err != nil {
		return err
	}
	if revision.LineageDigest != lineageDigest(revision.ProjectID, revision.SourceID, revision.Sequence, revision.PreviousDigest, pin.Digest, acceptanceDigest, revision.Authorization) {
		return fmt.Errorf("%w: lineage digest mismatch", ErrInvalid)
	}
	return nil
}

// ValidateRunPin checks the durable run identity and nested source snapshot.
func ValidateRunPin(pin RunPin) error {
	if pin.RunID == "" || pin.PRURL == "" || pin.TargetSHA == "" || pin.Snapshot.ProjectID != pin.ProjectID ||
		pin.Snapshot.SourceID != pin.SourceID || pin.Sequence != pin.Snapshot.Sequence || pin.PolicyDigest != pin.Snapshot.PolicyPin.Digest ||
		pin.AcceptanceDigest != pin.Snapshot.AcceptanceDigest || pin.LineageDigest != pin.Snapshot.LineageDigest {
		return fmt.Errorf("%w: run pin identity mismatch", ErrInvalid)
	}
	if err := ValidateRevision(pin.Snapshot); err != nil {
		return err
	}
	if pin.PinDigest != runPinDigest(pin.RunID, pin.PRURL, pin.TargetSHA, pin.ProjectID, pin.SourceID, pin.Sequence, pin.PolicyDigest, pin.AcceptanceDigest, pin.LineageDigest) {
		return fmt.Errorf("%w: run pin digest mismatch", ErrInvalid)
	}
	return nil
}

// NewRevisionDigest derives lineage over the revision identity and verified
// authorization record. Storage calls this after assigning a sequence.
func NewRevisionDigest(projectID, sourceID string, sequence int64, previousDigest, policyDigest, acceptanceDigest string, authorization Authorization) string {
	return lineageDigest(projectID, sourceID, sequence, previousDigest, policyDigest, acceptanceDigest, authorization)
}

// NewRunPinDigest derives the immutable run binding digest.
func NewRunPinDigest(runID, prURL, targetSHA, projectID, sourceID string, sequence int64, policyDigest, acceptanceDigest, lineage string) string {
	return runPinDigest(runID, prURL, targetSHA, projectID, sourceID, sequence, policyDigest, acceptanceDigest, lineage)
}

// ValidateAuthorization checks that a persisted provenance record was created
// by the configured owner-capability entry point.
func ValidateAuthorization(authorization Authorization) error {
	if authorization.Method != ownerCapabilityMethod || authorization.Actor != "owner_capability" ||
		strings.TrimSpace(authorization.Reason) == "" || len(authorization.Reason) > 4096 || authorization.AuthorizedAt.IsZero() {
		return fmt.Errorf("%w: missing owner authorization provenance", ErrInvalid)
	}
	return nil
}

func lineageDigest(projectID, sourceID string, sequence int64, previousDigest, policyDigest, acceptanceDigest string, authorization Authorization) string {
	return digestJSON(struct {
		ProjectID, SourceID string
		Sequence            int64
		PreviousDigest      string
		PolicyDigest        string
		AcceptanceDigest    string
		Authorization       Authorization
	}{projectID, sourceID, sequence, previousDigest, policyDigest, acceptanceDigest, authorization})
}

func runPinDigest(runID, prURL, targetSHA, projectID, sourceID string, sequence int64, policyDigest, acceptanceDigest, lineage string) string {
	return digestJSON(struct {
		RunID, PRURL, TargetSHA, ProjectID, SourceID string
		Sequence                                     int64
		PolicyDigest, AcceptanceDigest, Lineage      string
	}{runID, prURL, targetSHA, projectID, sourceID, sequence, policyDigest, acceptanceDigest, lineage})
}

func digestJSON(value any) string {
	encoded, _ := json.Marshal(value)
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:])
}
