package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewauthority"
	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

const (
	// StrictFullReviewEnabledEnv enables the bounded strict full-review pilot
	// selector when explicitly set to "on". Defaults to off.
	StrictFullReviewEnabledEnv = "AO_STRICT_FULL_REVIEW_ENABLED"
	// StrictFullReviewCohortEnv configures comma-separated owner-selected
	// project/PR cohort bindings (<project-id>[@<github-pr-url>]=<source-id>).
	StrictFullReviewCohortEnv = "AO_STRICT_FULL_REVIEW_COHORT"
	// StrictFullReviewQualificationProfileEnv selects the owner-configured
	// strict qualification profile. Defaults to receipt_qualified.
	StrictFullReviewQualificationProfileEnv = "AO_STRICT_FULL_REVIEW_QUALIFICATION_PROFILE"
	// StrictFullReviewIncrementalEnv opts the bounded structural-only cohort
	// into deterministic incremental review selection. Defaults to off.
	StrictFullReviewIncrementalEnv = "AO_STRICT_FULL_REVIEW_INCREMENTAL_ENABLED"
	// NativeIncrementalReviewEnv opts ordinary native (non-strict) reviews into
	// deterministic incremental scope selection. It is independent of the strict
	// full-review settings and defaults to off.
	NativeIncrementalReviewEnv = "AO_NATIVE_REVIEW_INCREMENTAL_ENABLED"
	// StrictReviewReceiptProducersEnv configures external Ed25519 receipt
	// producers (<id>:<kind>:<keyId>=ed25519:<base64-pubkey>).
	StrictReviewReceiptProducersEnv = "AO_STRICT_REVIEW_RECEIPT_PRODUCERS"
	// StrictReviewReceiptConfigEnv configures inline JSON StrictReviewReceiptConfig.
	StrictReviewReceiptConfigEnv = "AO_STRICT_REVIEW_RECEIPT_CONFIG"
	// StrictReviewReceiptConfigPathEnv configures a file path containing JSON
	// StrictReviewReceiptConfig.
	StrictReviewReceiptConfigPathEnv = "AO_STRICT_REVIEW_RECEIPT_CONFIG_PATH"

	// StrictReceiptModeExternalEd25519 verifies externally signed producer receipts.
	StrictReceiptModeExternalEd25519 = "external_ed25519"
	// StrictReceiptModeGitHubChecks attests required GitHub commit checks on TargetSHA.
	StrictReceiptModeGitHubChecks = "github_checks"
	// StrictReceiptModeSnapshotVerifier runs an owner-configured verifier over an isolated copy of the pinned snapshot.
	StrictReceiptModeSnapshotVerifier = "snapshot_verifier"
)

// StrictReviewReceiptProducerConfig configures one owner-approved trusted receipt producer.
type StrictReviewReceiptProducerConfig struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Mode           string   `json:"mode"`
	KeyID          string   `json:"keyId,omitempty"`
	PublicKey      string   `json:"publicKey,omitempty"`
	RequiredChecks []string `json:"requiredChecks,omitempty"`
	Command        []string `json:"command,omitempty"`
	CoverageUnits  []string `json:"coverageUnits,omitempty"`
}

// StrictReviewReceiptConfig configures all trusted receipt producers wired into the daemon.
type StrictReviewReceiptConfig struct {
	Producers []StrictReviewReceiptProducerConfig `json:"producers"`
}

// Validate checks a single StrictReviewReceiptProducerConfig for completeness and forbidden wildcards.
func (p StrictReviewReceiptProducerConfig) Validate() error {
	if strings.TrimSpace(p.ID) == "" || strings.ContainsAny(p.ID, " \t\r\n*") {
		return errors.New("producer id is required without whitespace or wildcards")
	}
	if strings.TrimSpace(p.Kind) == "" || strings.ContainsAny(p.Kind, " \t\r\n*") {
		return fmt.Errorf("producer %q kind is required without whitespace or wildcards", p.ID)
	}
	switch p.Mode {
	case StrictReceiptModeExternalEd25519:
		if strings.TrimSpace(p.KeyID) == "" || strings.ContainsAny(p.KeyID, " \t\r\n") {
			return fmt.Errorf("producer %q external_ed25519 requires keyId", p.ID)
		}
		if _, err := ParseReceiptPublicKey(p.PublicKey); err != nil {
			return fmt.Errorf("producer %q publicKey: %w", p.ID, err)
		}
		if len(p.RequiredChecks) != 0 || len(p.Command) != 0 {
			return fmt.Errorf("producer %q external_ed25519 cannot set requiredChecks or command", p.ID)
		}
	case StrictReceiptModeGitHubChecks:
		if p.PublicKey != "" || p.KeyID != "" || len(p.Command) != 0 {
			return fmt.Errorf("producer %q github_checks cannot set keyId, publicKey, or command", p.ID)
		}
		if err := validateStrictReceiptNames("requiredChecks", p.RequiredChecks); err != nil {
			return fmt.Errorf("producer %q %w", p.ID, err)
		}
		if err := validateStrictReceiptNames("coverageUnits", p.CoverageUnits); err != nil {
			return fmt.Errorf("producer %q %w", p.ID, err)
		}
	case StrictReceiptModeSnapshotVerifier:
		if p.PublicKey != "" || p.KeyID != "" || len(p.RequiredChecks) != 0 {
			return fmt.Errorf("producer %q snapshot_verifier cannot set keyId, publicKey, or requiredChecks", p.ID)
		}
		if len(p.Command) == 0 || strings.TrimSpace(p.Command[0]) == "" {
			return fmt.Errorf("producer %q snapshot_verifier requires a command executable", p.ID)
		}
		if err := validateStrictReceiptNames("coverageUnits", p.CoverageUnits); err != nil {
			return fmt.Errorf("producer %q %w", p.ID, err)
		}
	default:
		return fmt.Errorf("producer %q has unsupported mode %q", p.ID, p.Mode)
	}
	return nil
}

func validateStrictReceiptNames(field string, values []string) error {
	if len(values) == 0 {
		return fmt.Errorf("%s must not be empty", field)
	}
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) == "" || strings.Contains(v, "*") {
			return fmt.Errorf("%s entries must be non-empty without wildcards", field)
		}
		if _, dup := seen[v]; dup {
			return fmt.Errorf("%s contains duplicate entry %q", field, v)
		}
		seen[v] = struct{}{}
	}
	return nil
}

// Validate checks the complete producer config.
func (c StrictReviewReceiptConfig) Validate() error {
	seen := make(map[string]struct{}, len(c.Producers))
	for _, p := range c.Producers {
		if err := p.Validate(); err != nil {
			return err
		}
		if _, dup := seen[p.ID]; dup {
			return fmt.Errorf("duplicate producer id %q", p.ID)
		}
		seen[p.ID] = struct{}{}
	}
	return nil
}

// ParseStrictReviewReceiptConfigJSON decodes a strict JSON StrictReviewReceiptConfig document.
func ParseStrictReviewReceiptConfigJSON(raw []byte) (StrictReviewReceiptConfig, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var cfg StrictReviewReceiptConfig
	if err := dec.Decode(&cfg); err != nil {
		return StrictReviewReceiptConfig{}, fmt.Errorf("decode receipt producer config: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return StrictReviewReceiptConfig{}, errors.New("receipt producer config contains trailing data")
	}
	if err := cfg.Validate(); err != nil {
		return StrictReviewReceiptConfig{}, err
	}
	return cfg, nil
}

// ParseStrictReviewReceiptProducersEnv parses comma-separated specs of the form
// "<producer-id>:<producer-kind>:<key-id>=ed25519:<base64-pubkey>".
func ParseStrictReviewReceiptProducersEnv(raw string) ([]StrictReviewReceiptProducerConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]StrictReviewReceiptProducerConfig, 0, len(parts))
	for i, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			return nil, fmt.Errorf("external receipt producer entry %d must not be empty", i+1)
		}
		left, pubKey, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("external receipt producer entry %d must be <id>:<kind>:<keyId>=ed25519:<base64>", i+1)
		}
		meta := strings.Split(strings.TrimSpace(left), ":")
		if len(meta) != 3 {
			return nil, fmt.Errorf("external receipt producer entry %d must be <id>:<kind>:<keyId>=ed25519:<base64>", i+1)
		}
		cfg := StrictReviewReceiptProducerConfig{
			ID:        strings.TrimSpace(meta[0]),
			Kind:      strings.TrimSpace(meta[1]),
			Mode:      StrictReceiptModeExternalEd25519,
			KeyID:     strings.TrimSpace(meta[2]),
			PublicKey: strings.TrimSpace(pubKey),
		}
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		out = append(out, cfg)
	}
	return out, nil
}

// ParseReceiptPublicKey decodes an "ed25519:<base64>" public key specification.
func ParseReceiptPublicKey(spec string) (ed25519.PublicKey, error) {
	encoded, ok := strings.CutPrefix(strings.TrimSpace(spec), "ed25519:")
	if !ok || encoded == "" {
		return nil, errors.New("public key must use ed25519:<base64> format")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, fmt.Errorf("decode ed25519 public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("ed25519 public key must be %d bytes, got %d", ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

func loadStrictFullReviewPilot() (reviewauthority.StrictPilotConfig, error) {
	cfg := reviewauthority.StrictPilotConfig{QualificationProfile: reviewcontract.QualificationProfileReceiptQualified}
	if raw := os.Getenv(StrictFullReviewEnabledEnv); raw != "" {
		enabled, err := parseToggleEnv(StrictFullReviewEnabledEnv, raw)
		if err != nil {
			return reviewauthority.StrictPilotConfig{}, err
		}
		cfg.Enabled = enabled
	}
	if raw := os.Getenv(StrictFullReviewCohortEnv); raw != "" {
		cohort, err := reviewauthority.ParseStrictCohort(raw)
		if err != nil {
			return reviewauthority.StrictPilotConfig{}, err
		}
		cfg.Cohort = cohort
	}
	if raw := strings.TrimSpace(os.Getenv(StrictFullReviewQualificationProfileEnv)); raw != "" {
		profile := reviewcontract.QualificationProfile(raw)
		if !reviewcontract.ValidQualificationProfile(profile) {
			return reviewauthority.StrictPilotConfig{}, fmt.Errorf("%s must be %q or %q", StrictFullReviewQualificationProfileEnv,
				reviewcontract.QualificationProfileReceiptQualified, reviewcontract.QualificationProfileStructuralOnly)
		}
		cfg.QualificationProfile = profile
	}
	if raw := os.Getenv(StrictFullReviewIncrementalEnv); raw != "" {
		enabled, err := parseToggleEnv(StrictFullReviewIncrementalEnv, raw)
		if err != nil {
			return reviewauthority.StrictPilotConfig{}, err
		}
		cfg.IncrementalEnabled = enabled
	}
	return cfg, nil
}

func loadStrictReviewReceipts() (StrictReviewReceiptConfig, error) {
	var merged StrictReviewReceiptConfig
	if path := strings.TrimSpace(os.Getenv(StrictReviewReceiptConfigPathEnv)); path != "" {
		raw, err := os.ReadFile(path) // #nosec G304 -- Operator-configured daemon config path.
		if err != nil {
			return StrictReviewReceiptConfig{}, fmt.Errorf("%s: %w", StrictReviewReceiptConfigPathEnv, err)
		}
		parsed, err := ParseStrictReviewReceiptConfigJSON(raw)
		if err != nil {
			return StrictReviewReceiptConfig{}, fmt.Errorf("%s: %w", StrictReviewReceiptConfigPathEnv, err)
		}
		merged.Producers = append(merged.Producers, parsed.Producers...)
	}
	if raw := strings.TrimSpace(os.Getenv(StrictReviewReceiptConfigEnv)); raw != "" {
		parsed, err := ParseStrictReviewReceiptConfigJSON([]byte(raw))
		if err != nil {
			return StrictReviewReceiptConfig{}, fmt.Errorf("%s: %w", StrictReviewReceiptConfigEnv, err)
		}
		merged.Producers = append(merged.Producers, parsed.Producers...)
	}
	if raw := strings.TrimSpace(os.Getenv(StrictReviewReceiptProducersEnv)); raw != "" {
		producers, err := ParseStrictReviewReceiptProducersEnv(raw)
		if err != nil {
			return StrictReviewReceiptConfig{}, fmt.Errorf("%s: %w", StrictReviewReceiptProducersEnv, err)
		}
		merged.Producers = append(merged.Producers, producers...)
	}
	if err := merged.Validate(); err != nil {
		return StrictReviewReceiptConfig{}, err
	}
	return merged, nil
}
