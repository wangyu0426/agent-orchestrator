// Package reviewreceipt implements daemon-owned, cryptographically verified
// TrustedReceipt production, ingestion, and resolution for Strict Full Review.
package reviewreceipt

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

const (
	// Version is the supported signed receipt payload contract version.
	Version = 1
	// SignatureAlgEd25519 identifies Ed25519 signatures over canonical receipt digests.
	SignatureAlgEd25519 = "ed25519"
	// DaemonKeyID identifies receipts signed by the daemon's own attestation key.
	DaemonKeyID = "ao-daemon-ed25519-v1"

	// ModeExternalEd25519 verifies externally signed producer receipts.
	ModeExternalEd25519 = config.StrictReceiptModeExternalEd25519
	// ModeGitHubChecks attests required GitHub commit check runs/statuses on TargetSHA.
	ModeGitHubChecks = config.StrictReceiptModeGitHubChecks
	// ModeSnapshotVerifier runs an owner-configured verifier over an isolated copy of the pinned snapshot.
	ModeSnapshotVerifier = config.StrictReceiptModeSnapshotVerifier

	// SourceExternalSigned marks receipts submitted by an external Ed25519 producer.
	SourceExternalSigned = "external_signed"
	// SourceGitHubChecks marks receipts produced from GitHub check observations.
	SourceGitHubChecks = "github_checks"
	// SourceSnapshotVerifier marks receipts produced by executing a pinned-snapshot verifier.
	SourceSnapshotVerifier = "snapshot_verifier"

	receiptSignatureDomain = "ao-strict-review-receipt-v1\n"
)

var (
	// ErrInvalid reports a malformed, unsupported, or unverified receipt or config.
	ErrInvalid = errors.New("review receipt: invalid")
	// ErrConflict reports a receipt identity conflict.
	ErrConflict = errors.New("review receipt: conflict")
	// ErrNotFound reports a missing target run or receipt.
	ErrNotFound = errors.New("review receipt: not found")
	// ErrUnavailable reports an unready or unconfigured receipt producer.
	ErrUnavailable = errors.New("review receipt: unavailable")
)

// ProducerConfig configures one owner-approved trusted receipt producer.
type ProducerConfig = config.StrictReviewReceiptProducerConfig

// Config configures all trusted receipt producers wired into the daemon.
type Config = config.StrictReviewReceiptConfig

// ValidateConfig checks the complete producer config.
func ValidateConfig(c Config) error {
	if err := c.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

// ParseConfigJSON decodes a strict JSON Config document.
func ParseConfigJSON(raw []byte) (Config, error) {
	cfg, err := config.ParseStrictReviewReceiptConfigJSON(raw)
	if err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return cfg, nil
}

// ParseExternalProducersEnv parses comma-separated specs of the form
// "<producer-id>:<producer-kind>:<key-id>=ed25519:<base64-pubkey>".
func ParseExternalProducersEnv(raw string) ([]ProducerConfig, error) {
	out, err := config.ParseStrictReviewReceiptProducersEnv(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return out, nil
}

// ParsePublicKey decodes an "ed25519:<base64>" public key specification.
func ParsePublicKey(spec string) (ed25519.PublicKey, error) {
	return config.ParseReceiptPublicKey(spec)
}

// FormatPublicKey formats an Ed25519 public key as "ed25519:<base64>".
func FormatPublicKey(pub ed25519.PublicKey) string {
	return "ed25519:" + base64.StdEncoding.EncodeToString(pub)
}

// ReceiptPayload is the canonical, signed attestation payload produced by a
// trusted producer for a single strict review run.
type ReceiptPayload struct {
	Version          int                                `json:"version"`
	ProducerID       string                             `json:"producerId"`
	ProducerKind     string                             `json:"producerKind"`
	RunID            string                             `json:"runId"`
	PRURL            string                             `json:"prUrl"`
	BaseSHA          string                             `json:"baseSha"`
	TargetSHA        string                             `json:"targetSha"`
	PlanDigest       string                             `json:"planDigest"`
	PolicyDigest     string                             `json:"policyDigest"`
	EvidencePlanID   string                             `json:"evidencePlanId"`
	SubjectSHA256    string                             `json:"subjectSha256"`
	FindingDigest    string                             `json:"findingDigest,omitempty"`
	ComparisonDigest string                             `json:"comparisonDigest,omitempty"`
	CoverageUnitIDs  []string                           `json:"coverageUnitIds,omitempty"`
	EvidenceIDs      []string                           `json:"evidenceIds,omitempty"`
	VerifiedEvidence []reviewcore.EvidenceAttestation   `json:"verifiedEvidence,omitempty"`
	VerifiedSpans    []reviewcontract.EvidenceReference `json:"verifiedSpans,omitempty"`
	ActiveExposure   bool                               `json:"activeExposure,omitempty"`
	Contained        bool                               `json:"contained,omitempty"`
	IssuedAt         time.Time                          `json:"issuedAt"`
}

// UnmarshalJSON enforces closed-schema decoding on ReceiptPayload.
func (p *ReceiptPayload) UnmarshalJSON(data []byte) error {
	type payloadJSON ReceiptPayload
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var decoded payloadJSON
	if err := dec.Decode(&decoded); err != nil {
		return fmt.Errorf("decode receipt payload: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("decode receipt payload: trailing data")
	}
	*p = ReceiptPayload(decoded)
	return nil
}

// Validate checks structural and cryptographic format invariants of p.
func (p ReceiptPayload) Validate() error {
	if p.Version != Version {
		return fmt.Errorf("%w: unsupported receipt version %d", ErrInvalid, p.Version)
	}
	if strings.TrimSpace(p.ProducerID) == "" || strings.TrimSpace(p.ProducerKind) == "" ||
		strings.TrimSpace(p.RunID) == "" || strings.TrimSpace(p.EvidencePlanID) == "" {
		return fmt.Errorf("%w: producerId, producerKind, runId, and evidencePlanId are required", ErrInvalid)
	}
	if _, err := domain.ParseChangeRequestURL(p.PRURL); err != nil {
		return fmt.Errorf("%w: invalid PR URL: %w", ErrInvalid, err)
	}
	if !validHexOID(p.BaseSHA) || !validHexOID(p.TargetSHA) {
		return fmt.Errorf("%w: baseSha and targetSha must be full Git object IDs", ErrInvalid)
	}
	if !validSHA256(p.PlanDigest) || !validSHA256(p.PolicyDigest) || !validSHA256(p.SubjectSHA256) {
		return fmt.Errorf("%w: planDigest, policyDigest, and subjectSha256 must be sha256 digests", ErrInvalid)
	}
	if p.FindingDigest != "" && !validSHA256(p.FindingDigest) {
		return fmt.Errorf("%w: findingDigest must be a sha256 digest", ErrInvalid)
	}
	if p.ComparisonDigest != "" && !validSHA256(p.ComparisonDigest) {
		return fmt.Errorf("%w: comparisonDigest must be a sha256 digest", ErrInvalid)
	}
	if p.IssuedAt.IsZero() {
		return fmt.Errorf("%w: issuedAt is required", ErrInvalid)
	}
	for _, id := range p.CoverageUnitIDs {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%w: coverageUnitIds must not contain empty values", ErrInvalid)
		}
	}
	for _, ev := range p.VerifiedEvidence {
		if strings.TrimSpace(ev.ID) == "" || !validSHA256(ev.Digest) {
			return fmt.Errorf("%w: verifiedEvidence requires id and sha256 digest", ErrInvalid)
		}
	}
	for _, span := range p.VerifiedSpans {
		if span.Kind != reviewcontract.EvidenceSourceSpan {
			return fmt.Errorf("%w: verifiedSpans may contain only pinned_source_span", ErrInvalid)
		}
	}
	return nil
}

// SignedReceipt wraps a canonical ReceiptPayload with its Ed25519 signature.
type SignedReceipt struct {
	Payload         ReceiptPayload `json:"payload"`
	KeyID           string         `json:"keyId"`
	SignatureAlg    string         `json:"signatureAlg"`
	SignatureBase64 string         `json:"signature"`
}

// UnmarshalJSON enforces closed-schema decoding on SignedReceipt.
func (s *SignedReceipt) UnmarshalJSON(data []byte) error {
	type signedJSON SignedReceipt
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var decoded signedJSON
	if err := dec.Decode(&decoded); err != nil {
		return fmt.Errorf("decode signed receipt: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("decode signed receipt: trailing data")
	}
	*s = SignedReceipt(decoded)
	return nil
}

// RecordedReceipt aliases the persisted SQLite representation of one verified receipt.
type RecordedReceipt = domain.TrustedReviewReceiptRecord

// CanonicalPayloadBytes returns the deterministic JSON encoding for payload.
func CanonicalPayloadBytes(payload ReceiptPayload) ([]byte, error) {
	payload.IssuedAt = payload.IssuedAt.UTC()
	if err := payload.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(payload)
}

// CanonicalPayloadDigest computes the sha256:<hex> receipt digest of canonical payload bytes.
func CanonicalPayloadDigest(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func signingMessage(receiptSHA256 string) []byte {
	return []byte(receiptSignatureDomain + receiptSHA256)
}

// SignReceipt canonicalizes payload, signs its SHA-256 digest with priv, and
// returns the SignedReceipt plus the canonical receiptSHA256.
func SignReceipt(payload ReceiptPayload, keyID string, priv ed25519.PrivateKey) (SignedReceipt, string, error) {
	if strings.TrimSpace(keyID) == "" || len(priv) != ed25519.PrivateKeySize {
		return SignedReceipt{}, "", fmt.Errorf("%w: signing key and keyId are required", ErrInvalid)
	}
	payload.IssuedAt = payload.IssuedAt.UTC()
	canonical, err := CanonicalPayloadBytes(payload)
	if err != nil {
		return SignedReceipt{}, "", err
	}
	receiptSHA256 := CanonicalPayloadDigest(canonical)
	sig := ed25519.Sign(priv, signingMessage(receiptSHA256))
	return SignedReceipt{
		Payload:         payload,
		KeyID:           keyID,
		SignatureAlg:    SignatureAlgEd25519,
		SignatureBase64: base64.StdEncoding.EncodeToString(sig),
	}, receiptSHA256, nil
}

// VerifySignedReceipt checks the signature and canonical digest of signed
// against expectedKeyID and pub, returning the verified receiptSHA256 and canonical bytes.
func VerifySignedReceipt(signed SignedReceipt, expectedKeyID string, pub ed25519.PublicKey) (receiptSHA256 string, canonical []byte, err error) {
	if signed.SignatureAlg != SignatureAlgEd25519 || signed.KeyID == "" || signed.KeyID != expectedKeyID {
		return "", nil, fmt.Errorf("%w: unexpected signature algorithm or keyId", ErrInvalid)
	}
	if len(pub) != ed25519.PublicKeySize {
		return "", nil, fmt.Errorf("%w: trusted producer public key is missing", ErrUnavailable)
	}
	sig, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(signed.SignatureBase64))
	if decErr != nil || len(sig) != ed25519.SignatureSize {
		return "", nil, fmt.Errorf("%w: malformed ed25519 signature", ErrInvalid)
	}
	canonical, err = CanonicalPayloadBytes(signed.Payload)
	if err != nil {
		return "", nil, err
	}
	receiptSHA256 = CanonicalPayloadDigest(canonical)
	if !ed25519.Verify(pub, signingMessage(receiptSHA256), sig) {
		return "", nil, fmt.Errorf("%w: ed25519 receipt signature verification failed", ErrInvalid)
	}
	return receiptSHA256, canonical, nil
}

// CanonicalCoverageEvidenceID returns the deterministic assessment evidence ID
// used by daemon-owned producers when attesting unitID for producerID.
func CanonicalCoverageEvidenceID(producerID, unitID string) string {
	sum := sha256.Sum256([]byte(producerID + "\x00" + unitID))
	return "rcpt-" + hex.EncodeToString(sum[:8])
}

// CoverageSubjectDigest computes the exact coverage subject digest verified by
// review.QualifyFullAssessment.
func CoverageSubjectDigest(runID, prURL, targetSHA, planDigest, policyDigest, unitID string, evidenceIDs []string) string {
	ids := append([]string(nil), evidenceIDs...)
	sort.Strings(ids)
	return reviewcore.CoverageSubjectDigest(runID, prURL, targetSHA, planDigest, policyDigest, unitID, ids)
}

func validHexOID(value string) bool {
	if (len(value) != 40 && len(value) != 64) || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validSHA256(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}
