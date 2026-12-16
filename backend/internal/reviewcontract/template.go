package reviewcontract

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// TemplateVersion identifies the shape of the generated submission template.
const TemplateVersion = 1

// templateItem is the legal review-submit item shape. Reviewer-owned fields are
// emitted as explicit empty strings so omission cannot be mistaken for a default.
type templateItem struct {
	RunID      string      `json:"runId"`
	Verdict    string      `json:"verdict"`
	Body       string      `json:"body"`
	Assessment *Assessment `json:"assessment"`
}

type templateEnvelope struct {
	Reviews []templateItem `json:"reviews"`
}

// SubmissionTemplate renders the exact `ao review submit --reviews -` JSON
// envelope for one strict run. Run identity, head, policy pin, acceptance,
// plan digest, required coverage ids, prior finding ids and AO-verified receipt
// references come from trusted AO state. Reviewer decisions (verdict,
// completion, consistency, each coverage status and evidence role) stay empty
// so they fail closed until set; AO never defaults them.
func SubmissionTemplate(ctx AssessmentContext, receipts []EvidenceReference) ([]byte, error) {
	if strings.TrimSpace(ctx.RunID) == "" || !validObjectID(ctx.TargetSHA) {
		return nil, errors.New("submission template requires a strict run id and exact head")
	}
	a := &Assessment{
		Version: ctx.Version, RunID: ctx.RunID, TargetSHA: ctx.TargetSHA, Policy: ctx.Policy,
		Acceptance: append([]AcceptanceClause{}, ctx.Acceptance...), AcceptanceDigest: ctx.AcceptanceDigest,
		PlanDigest: ctx.PlanDigest,
		Coverage:   []CoverageUnit{}, Evidence: []EvidenceReference{}, Prior: []PriorFinding{}, Findings: []Finding{},
	}
	for _, id := range ctx.RequiredCoverage {
		a.Coverage = append(a.Coverage, CoverageUnit{ID: id})
	}
	for _, prior := range ctx.PriorFindings {
		a.Prior = append(a.Prior, PriorFinding{ID: prior.ID})
	}
	for _, ref := range receipts {
		ref.Kind = EvidenceReceipt
		ref.HeadSHA = ctx.TargetSHA
		a.Evidence = append(a.Evidence, ref)
	}
	return json.Marshal(templateEnvelope{Reviews: []templateItem{{RunID: ctx.RunID, Assessment: a}}})
}

// ReviewerDecisionGuide lists every reviewer-owned template field with its
// legal values, so the reviewer never guesses enum spellings.
func ReviewerDecisionGuide() string {
	return strings.Join([]string{
		`verdict: "approved" (no material defect) | "changes_requested" (blocking finding or hold)`,
		`assessment.completion: "complete" (every required unit checked) | "incomplete" | "failed" | "unverifiable"`,
		`assessment.consistency: "checked" (identities and comparisons agree) | "uncertain" | "mismatch"; non-"checked" with completion "complete" needs a hold finding`,
		`assessment.coverage[].status: "checked" (needs evidenceIds at the exact head) | "gap" | "unknown" (both need reason)`,
		`assessment.evidence[].role (set on receipt entries and add source spans you cite): "entry"|"branch"|"output"|"fixture"|"guard"|"impact"|"repair"|"other"`,
		`assessment.prior[].transition: "retained"|"resolved"|"reopened"|"held"|"advisory"|"deferred"`,
	}, "\n")
}

// DecodeHint turns a raw assessment decode error into an actionable message
// naming the allowed keys. It never changes validation outcomes.
func DecodeHint(err error) string {
	msg := err.Error()
	if strings.Contains(msg, "unknown field") {
		return fmt.Sprintf("%s; allowed keys: assessment {version, runId, targetSha, policy, acceptance, acceptanceDigest, planDigest, completion, consistency, coverage, evidence, prior, findings, uncertainty}; coverage[] {id, status, evidenceIds, reason}; evidence[] {id, kind, role, headSha, path, blobSha, startLine, endLine, contentSha256, producerId, receiptSha256, subjectSha256}; prior[] {id, transition, evidenceIds, reason}. Re-run with the generated submission template", msg)
	}
	return msg
}
