package reviewcontract

import (
	"encoding/json"
	"strings"
	"testing"
)

func decodeTemplate(t *testing.T, raw []byte) (item map[string]any, assessment *Assessment) {
	t.Helper()
	var env struct {
		Reviews []json.RawMessage `json:"reviews"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Reviews) != 1 {
		t.Fatalf("template is not a reviews envelope: %v %s", err, raw)
	}
	if err := json.Unmarshal(env.Reviews[0], &item); err != nil {
		t.Fatal(err)
	}
	var typed struct {
		Assessment *Assessment `json:"assessment"`
	}
	if err := json.Unmarshal(env.Reviews[0], &typed); err != nil {
		t.Fatalf("template assessment must decode under the strict closed schema: %v", err)
	}
	return item, typed.Assessment
}

func TestSubmissionTemplateIsRunBoundAndLeavesDecisionsUnset(t *testing.T) {
	authority := testAuthority()
	ctx, err := authority.ReviewerContext()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := SubmissionTemplate(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	item, a := decodeTemplate(t, raw)
	if item["runId"] != authority.RunID || item["verdict"] != "" {
		t.Fatalf("run id must be bound and verdict unset: %v", item)
	}
	if a.TargetSHA != authority.TargetSHA || a.PlanDigest != authority.PlanDigest || a.Policy.Digest == "" || a.AcceptanceDigest == "" {
		t.Fatalf("trusted bindings missing: %+v", a)
	}
	if a.Completion != "" || a.Consistency != "" {
		t.Fatalf("reviewer decisions must stay unset: %q %q", a.Completion, a.Consistency)
	}
	if len(a.Coverage) != len(authority.RequiredCoverage) {
		t.Fatalf("coverage ids not prepopulated: %+v", a.Coverage)
	}
	for _, unit := range a.Coverage {
		if unit.Status != "" {
			t.Fatalf("coverage status must stay unset: %+v", unit)
		}
	}

	// Unset decisions fail closed with actionable, field-scoped errors.
	err = ValidateAssessment(authority, a)
	if err == nil || !strings.Contains(err.Error(), "assessment.completion") || !strings.Contains(err.Error(), "complete, incomplete, failed, unverifiable") {
		t.Fatalf("unset completion error not actionable: %v", err)
	}
	a.Completion = CompletionComplete
	err = ValidateAssessment(authority, a)
	if err == nil || !strings.Contains(err.Error(), "assessment.consistency") || !strings.Contains(err.Error(), "checked, uncertain, mismatch") {
		t.Fatalf("unset consistency error not actionable: %v", err)
	}
}

func TestSubmissionTemplateWithExplicitDecisionsValidatesFirstAttempt(t *testing.T) {
	authority := testAuthority()
	ctx, err := authority.ReviewerContext()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := SubmissionTemplate(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, a := decodeTemplate(t, raw)
	filled := testAssessment(t, authority)
	a.Completion, a.Consistency = CompletionComplete, ConsistencyChecked
	a.Evidence = filled.Evidence
	for i := range a.Coverage {
		for _, want := range filled.Coverage {
			if want.ID == a.Coverage[i].ID {
				a.Coverage[i] = want
			}
		}
	}
	if err := ValidateAssessment(authority, a); err != nil {
		t.Fatalf("template plus explicit decisions must validate first try: %v", err)
	}
}

func TestSubmissionTemplateReceiptsAreAttachedNotInvented(t *testing.T) {
	authority := testAuthority()
	ctx, _ := authority.ReviewerContext()
	receipt := EvidenceReference{ID: "ci-ok", ProducerID: "ci", ReceiptSHA256: TextDigest("r"), SubjectSHA256: TextDigest("s")}
	raw, err := SubmissionTemplate(ctx, []EvidenceReference{receipt})
	if err != nil {
		t.Fatal(err)
	}
	_, a := decodeTemplate(t, raw)
	if len(a.Evidence) != 1 || a.Evidence[0].Kind != EvidenceReceipt || a.Evidence[0].HeadSHA != authority.TargetSHA || a.Evidence[0].Role != "" {
		t.Fatalf("receipt must bind exact head with reviewer-owned role: %+v", a.Evidence)
	}
}

func TestAssessmentUnknownKeyErrorListsAllowedKeys(t *testing.T) {
	var a Assessment
	err := json.Unmarshal([]byte(`{"coverage":[{"unitId":"x"}]}`), &a)
	if err == nil || !strings.Contains(err.Error(), "coverage[] {id, status, evidenceIds, reason}") {
		t.Fatalf("error must list allowed coverage keys: %v", err)
	}
}
