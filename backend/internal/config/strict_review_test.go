package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/reviewcontract"
)

func TestStrictFullReviewPilotConfigDefaultsOff(t *testing.T) {
	t.Setenv("AO_DATA_DIR", t.TempDir())
	t.Setenv(StrictFullReviewEnabledEnv, "")
	t.Setenv(StrictFullReviewCohortEnv, "")
	t.Setenv(StrictFullReviewQualificationProfileEnv, "")
	t.Setenv(StrictFullReviewIncrementalEnv, "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.StrictFullReview.Enabled {
		t.Fatal("StrictFullReview.Enabled = true, want default off")
	}
	if len(cfg.StrictFullReview.Cohort) != 0 {
		t.Fatalf("StrictFullReview.Cohort = %+v, want empty", cfg.StrictFullReview.Cohort)
	}
	if cfg.StrictFullReview.QualificationProfile != reviewcontract.QualificationProfileReceiptQualified {
		t.Fatalf("StrictFullReview.QualificationProfile = %q, want default receipt_qualified", cfg.StrictFullReview.QualificationProfile)
	}
	if cfg.StrictFullReview.IncrementalEnabled {
		t.Fatal("StrictFullReview.IncrementalEnabled = true, want default off")
	}
}

func TestStrictFullReviewQualificationProfileIsExplicitAndClosed(t *testing.T) {
	t.Setenv("AO_DATA_DIR", t.TempDir())
	t.Setenv(StrictFullReviewEnabledEnv, "on")
	t.Setenv(StrictFullReviewCohortEnv, "proj-1=owner-v1")
	t.Setenv(StrictFullReviewQualificationProfileEnv, "structural_only")
	t.Setenv(StrictFullReviewIncrementalEnv, "on")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() with structural_only profile: %v", err)
	}
	if cfg.StrictFullReview.QualificationProfile != reviewcontract.QualificationProfileStructuralOnly {
		t.Fatalf("qualification profile = %q, want structural_only", cfg.StrictFullReview.QualificationProfile)
	}
	if !cfg.StrictFullReview.IncrementalEnabled {
		t.Fatal("incremental selection = false, want explicit opt-in")
	}
	t.Setenv(StrictFullReviewQualificationProfileEnv, "unknown")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an unknown qualification profile")
	}
	t.Setenv(StrictFullReviewQualificationProfileEnv, "structural_only")
	t.Setenv(StrictFullReviewIncrementalEnv, "maybe")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an invalid incremental toggle")
	}
}

func TestStrictFullReviewPilotConfigLoadsValidCohortAndRejectsInvalid(t *testing.T) {
	t.Setenv("AO_DATA_DIR", t.TempDir())
	t.Setenv(StrictFullReviewEnabledEnv, "on")
	t.Setenv(StrictFullReviewCohortEnv, "proj-1@https://github.com/acme/app/pull/42=owner-v1, proj-2=shared-policy")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.StrictFullReview.Enabled {
		t.Fatal("StrictFullReview.Enabled = false, want true")
	}
	if len(cfg.StrictFullReview.Cohort) != 2 {
		t.Fatalf("len(Cohort) = %d, want 2", len(cfg.StrictFullReview.Cohort))
	}
	if cfg.StrictFullReview.Cohort[0].ProjectID != "proj-1" || cfg.StrictFullReview.Cohort[0].PRURL != "https://github.com/acme/app/pull/42" || cfg.StrictFullReview.Cohort[0].SourceID != "owner-v1" {
		t.Fatalf("first cohort entry = %+v", cfg.StrictFullReview.Cohort[0])
	}
	if cfg.StrictFullReview.Cohort[1].ProjectID != "proj-2" || cfg.StrictFullReview.Cohort[1].PRURL != "" || cfg.StrictFullReview.Cohort[1].SourceID != "shared-policy" {
		t.Fatalf("second cohort entry = %+v", cfg.StrictFullReview.Cohort[1])
	}

	for _, invalid := range []struct {
		name    string
		enabled string
		cohort  string
	}{
		{name: "invalid toggle", enabled: "maybe", cohort: ""},
		{name: "wildcard project", enabled: "on", cohort: "*=owner-v1"},
		{name: "wildcard source", enabled: "on", cohort: "proj-1=owner-*"},
		{name: "non github pr", enabled: "on", cohort: "proj-1@https://gitlab.com/acme/app/-/merge_requests/1=owner-v1"},
		{name: "duplicate scope", enabled: "on", cohort: "proj-1=a,proj-1=b"},
		{name: "empty item", enabled: "on", cohort: "proj-1=a,"},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			t.Setenv(StrictFullReviewEnabledEnv, invalid.enabled)
			t.Setenv(StrictFullReviewCohortEnv, invalid.cohort)
			if _, err := Load(); err == nil {
				t.Fatalf("Load() succeeded for invalid config %+v", invalid)
			}
		})
	}
}

func TestStrictReviewReceiptsConfigParsesAndRejectsInvalid(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubSpec := "ed25519:" + base64.StdEncoding.EncodeToString(pub)

	cfgPath := filepath.Join(t.TempDir(), "receipts.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "producers": [
    {"id": "gh-checks", "kind": "github-checks", "mode": "github_checks", "requiredChecks": ["ci/test"], "coverageUnits": ["cu-unit"]},
    {"id": "snap-check", "kind": "verifier", "mode": "snapshot_verifier", "command": ["/bin/true"], "coverageUnits": ["cu-snap"]}
  ]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AO_DATA_DIR", t.TempDir())
	t.Setenv(StrictReviewReceiptConfigPathEnv, cfgPath)
	t.Setenv(StrictReviewReceiptConfigEnv, "")
	t.Setenv(StrictReviewReceiptProducersEnv, "ext-1:attestor:key-1="+pubSpec)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.StrictReviewReceipts.Producers) != 3 {
		t.Fatalf("len(Producers) = %d, want 3", len(cfg.StrictReviewReceipts.Producers))
	}

	for _, bad := range []struct {
		name string
		json string
		env  string
	}{
		{name: "unknown field", json: `{"producers":[],"extra":true}`},
		{name: "wildcard check", json: `{"producers":[{"id":"p","kind":"k","mode":"github_checks","requiredChecks":["*"],"coverageUnits":["cu"]}]}`},
		{name: "duplicate id", json: `{"producers":[{"id":"dup","kind":"k","mode":"external_ed25519","keyId":"k1","publicKey":"` + pubSpec + `"},{"id":"dup","kind":"k","mode":"external_ed25519","keyId":"k2","publicKey":"` + pubSpec + `"}]}`},
		{name: "bad mode", json: `{"producers":[{"id":"p","kind":"k","mode":"fake_pass"}]}`},
		{name: "bad pubkey env", env: "ext:attestor:k1=ed25519:not-valid"},
		{name: "empty verifier cmd", json: `{"producers":[{"id":"v","kind":"k","mode":"snapshot_verifier","command":[""],"coverageUnits":["cu"]}]}`},
	} {
		t.Run(bad.name, func(t *testing.T) {
			t.Setenv("AO_DATA_DIR", t.TempDir())
			t.Setenv(StrictReviewReceiptConfigPathEnv, "")
			t.Setenv(StrictReviewReceiptConfigEnv, bad.json)
			t.Setenv(StrictReviewReceiptProducersEnv, bad.env)
			if _, err := Load(); err == nil {
				t.Fatalf("Load() unexpectedly succeeded for invalid receipt config %s", bad.name)
			}
		})
	}
}

func TestNativeIncrementalReviewConfigIsIndependentAndDefaultsOff(t *testing.T) {
	t.Setenv("AO_DATA_DIR", t.TempDir())
	t.Setenv(NativeIncrementalReviewEnv, "")
	t.Setenv(StrictFullReviewEnabledEnv, "")
	t.Setenv(StrictFullReviewCohortEnv, "")
	t.Setenv(StrictFullReviewQualificationProfileEnv, "")
	t.Setenv(StrictFullReviewIncrementalEnv, "")
	t.Setenv(StrictReviewReceiptConfigPathEnv, "")
	cfg, err := Load()
	if err != nil || cfg.NativeIncrementalReview {
		t.Fatalf("default = (%v, %v), want off", cfg.NativeIncrementalReview, err)
	}
	t.Setenv(NativeIncrementalReviewEnv, "on")
	cfg, err = Load()
	if err != nil || !cfg.NativeIncrementalReview || cfg.StrictFullReview.Enabled || cfg.StrictFullReview.IncrementalEnabled {
		t.Fatalf("on = (%+v, %v), want native on and strict untouched", cfg.NativeIncrementalReview, err)
	}
	t.Setenv(NativeIncrementalReviewEnv, "maybe")
	if _, err := Load(); err == nil {
		t.Fatal("invalid toggle was accepted")
	}
}
