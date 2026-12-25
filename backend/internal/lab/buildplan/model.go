package buildplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/aoagents/agent-orchestrator/backend/internal/lab/compatwire"
)

// SchemaVersion is the only plan and release-set format this package reads.
const SchemaVersion = 1

// Unit names a separately versioned release unit.
type Unit string

// The release units. Executor is declared by a later card and has no inputs yet.
const (
	UnitDaemon  Unit = "daemon"
	UnitHost    Unit = "host"
	UnitPoller  Unit = "poller"
	UnitGateway Unit = "gateway"
	UnitDesktop Unit = "desktop"
	UnitCLI     Unit = "cli"
)

// Range is an inclusive integer version range.
type Range struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// Artifact is one immutable release-set entry.
type Artifact struct {
	Unit           Unit     `json:"unit"`
	Platform       string   `json:"platform"`
	SourceSHA      string   `json:"sourceSha"`
	BuildID        string   `json:"buildId"`
	Digest         string   `json:"digest"`
	CI             string   `json:"ci"`
	Provenance     string   `json:"provenance"`
	MinLauncher    int      `json:"minLauncher"`
	Provides       []string `json:"provides"`
	Requires       []string `json:"requires"`
	HostProtocols  []string `json:"hostProtocols"`
	Capabilities   []string `json:"capabilities"`
	SchemaRead     Range    `json:"schemaRead"`
	SchemaWrite    Range    `json:"schemaWrite"`
	PendingRecords []int    `json:"pendingRecords"`
	RecoveryTools  []string `json:"recoveryTools"`
}

// ScopeDecl declares the supervisor scope a tree runs in and which units a stop
// of that scope must leave alone.
type ScopeDecl struct {
	Tree        string `json:"tree"`
	Unit        Unit   `json:"unit"`
	Scope       string `json:"scope"`
	StopExclude []Unit `json:"stopExclude"`
}

// Shim is a retained compatibility shim a live older cohort still needs.
type Shim struct {
	Name   string `json:"name"`
	Unit   Unit   `json:"unit"`
	Digest string `json:"digest"`
}

// HostSelector names the host build used for NEW sessions on a platform. Live
// hosts keep the code they started with; Retained lists the digests that must
// stay installed until no session references them.
type HostSelector struct {
	Platform    string   `json:"platform"`
	NewSessions string   `json:"newSessions"`
	Retained    []string `json:"retained"`
}

// Inventory is the read-only description of the installed legacy set.
type Inventory struct {
	Entries         []Artifact  `json:"entries"`
	Scopes          []ScopeDecl `json:"scopes"`
	Shims           []Shim      `json:"shims"`
	LiveHostDigests []string    `json:"liveHostDigests"`
}

// Evidence is trusted CI evidence for exactly one commit.
type Evidence struct {
	SHA        string `json:"sha"`
	Green      bool   `json:"green"`
	CI         string `json:"ci"`
	Provenance string `json:"provenance"`
}

// Severity ranks a finding.
type Severity string

// Severities. A blocker holds the switch; it is never advisory.
const (
	SeverityBlocker Severity = "blocker"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// Finding is one line of the compatibility and blocker report.
type Finding struct {
	Severity Severity `json:"severity"`
	Code     string   `json:"code"`
	Unit     Unit     `json:"unit,omitempty"`
	Detail   string   `json:"detail"`
}

// Report is the compatibility and blocker report.
type Report struct {
	Findings []Finding `json:"findings"`
}

// Blocked reports whether any finding is a blocker.
func (r Report) Blocked() bool {
	for _, f := range r.Findings {
		if f.Severity == SeverityBlocker {
			return true
		}
	}
	return false
}

func (r *Report) add(sev Severity, code string, unit Unit, format string, args ...any) {
	r.Findings = append(r.Findings, Finding{Severity: sev, Code: code, Unit: unit, Detail: fmt.Sprintf(format, args...)})
}

// Action is what the plan does with a unit.
type Action string

// Actions.
const (
	ActionRebuild Action = "rebuild"
	ActionReuse   Action = "reuse"
)

// UnitPlan records the decision for one unit.
type UnitPlan struct {
	Unit    Unit     `json:"unit"`
	BaseSHA string   `json:"baseSha"`
	Action  Action   `json:"action"`
	Reasons []string `json:"reasons"`
}

// Plan is the read-only plan. Changing it changes Digest.
type Plan struct {
	Schema    int         `json:"schema"`
	TargetSHA string      `json:"targetSha"`
	Platforms []string    `json:"platforms"`
	Units     []UnitPlan  `json:"units"`
	Scopes    []ScopeDecl `json:"scopes"`
	Shims     []Shim      `json:"shims"`
	Report    Report      `json:"report"`
	Digest    string      `json:"digest"`
}

// ReleaseSet is the immutable pinned set. Digest covers every other field.
type ReleaseSet struct {
	Schema          int            `json:"schema"`
	TargetSHA       string         `json:"targetSha"`
	PlanDigest      string         `json:"planDigest"`
	Evidence        Evidence       `json:"evidence"`
	Entries         []Artifact     `json:"entries"`
	Retained        []Artifact     `json:"retained"`
	Reused          []Unit         `json:"reused"`
	HostSelectors   []HostSelector `json:"hostSelectors"`
	Scopes          []ScopeDecl    `json:"scopes"`
	Shims           []Shim         `json:"shims"`
	Report          Report         `json:"report"`
	RollbackAllowed bool           `json:"rollbackAllowed"`
	Digest          string         `json:"digest"`
}

var (
	shaPattern    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// canonicalDigest hashes the canonical JSON of v with its Digest field empty.
func canonicalDigest(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	canon, err := compatwire.Canonicalize(raw)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func (p Plan) computeDigest() (string, error) {
	p.Digest = ""
	return canonicalDigest(p)
}

func (s ReleaseSet) computeDigest() (string, error) {
	s.Digest = ""
	return canonicalDigest(s)
}

// Code is a stable hard-rejection reason.
type Code string

// Hard rejection codes.
const (
	CodeBadTarget          Code = "bad_target"
	CodeNoEvidence         Code = "no_evidence"
	CodeSubstitutedHead    Code = "substituted_head"
	CodeMissingProvenance  Code = "missing_provenance"
	CodeUnsupportedVersion Code = "unsupported_version"
	CodeTampered           Code = "tampered"
	CodeBlocked            Code = "blocked"
	CodeBadBuild           Code = "bad_build"
	CodeSource             Code = "source"
)

// Error is a hard rejection. Detail is for local logs.
type Error struct {
	Code   Code
	Detail string
}

func (e *Error) Error() string { return fmt.Sprintf("buildplan: %s: %s", e.Code, e.Detail) }

func reject(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}
