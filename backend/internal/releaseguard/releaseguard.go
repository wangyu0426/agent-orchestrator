// Package releaseguard defines the contract that binds a release and a launch
// to current, owner-approved evidence. It is a pure decision layer: it reads
// the verdict of the existing dependencyresolver.Evaluate classifier and the
// existing workerquota assessment, and adds no graph evaluator and no
// completion policy of its own. Every unknown holds.
//
// A Binding is captured when an issue is released (assigned). Before the launch
// spawns, CheckLaunch re-validates a freshly gathered Evidence against that
// Binding, so an owner hash edit, a changed policy, a lost base commit or stale
// quota between release and launch prevents the spawn instead of being
// discovered afterwards.
//
// Assignment is reconciled separately, by a stable intent (AssignmentIntentKey),
// and is never reversed: rollback leaves assignees in place.
//
// The package ships unwired. No daemon path calls it until a consumer opts in.
package releaseguard

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/dependencyresolver"
	"github.com/aoagents/agent-orchestrator/backend/internal/workerquota"
)

// Reason is a stable machine-readable hold reason.
type Reason string

// Hold reasons. Each prevents an unsafe spawn.
const (
	ReasonNone                Reason = ""
	ReasonNoApprovedHash      Reason = "no_approved_hash"
	ReasonHashChanged         Reason = "manifest_hash_changed"
	ReasonCrossRootAmbiguity  Reason = "cross_root_ambiguity"
	ReasonNotReady            Reason = "not_ready"
	ReasonPolicyChanged       Reason = "policy_changed"
	ReasonMissingCommit       Reason = "missing_merge_commit"
	ReasonUnmergedPR          Reason = "closed_unmerged_pr"
	ReasonUnknownMerge        Reason = "unknown_merge_state"
	ReasonScheduleUncommitted Reason = "schedule_uncommitted"
	ReasonAssignmentPending   Reason = "assignment_unconfirmed"
	ReasonAssignmentConflict  Reason = "assignment_conflict"
	ReasonQuota               Reason = "quota_exhausted"
	ReasonQuotaStale          Reason = "quota_evidence_stale"
	ReasonInvalid             Reason = "invalid_binding"
)

// MergeState is what the tracker evidence says about one required prerequisite.
type MergeState string

// Merge states. Anything but MergeMerged holds; the zero value is unknown.
const (
	MergeUnknown        MergeState = ""
	MergeMerged         MergeState = "merged"
	MergeOpen           MergeState = "open"
	MergeClosedUnmerged MergeState = "closed_unmerged"
)

// BaseEvidence is the evidence for one prerequisite whose merge is required.
type BaseEvidence struct {
	Issue       int
	Merge       MergeState
	MergeCommit string // required when Merge is MergeMerged
}

// Evidence is the freshly gathered input to a release or launch check. The
// Eligibility value is the verdict of dependencyresolver.Evaluate, not a
// reimplementation of it.
type Evidence struct {
	Issue         int
	Roots         []int // every configured root that lists Issue as a member
	ManifestHash  string
	ApprovedHash  string // owner-approved hash currently configured for the owning root
	Eligibility   dependencyresolver.Eligibility
	Policy        domain.TrackerNoPRCompletionPolicy
	PolicyVersion string
	Base          []BaseEvidence
	Windows       []workerquota.Window
	RequireFresh  bool
	Now           time.Time
}

// Binding is what a release records and a launch later re-validates.
type Binding struct {
	Issue         int
	Root          int
	ApprovedHash  string
	Policy        domain.TrackerNoPRCompletionPolicy
	PolicyVersion string
	// BaseCommits maps each required prerequisite to its merge commit.
	BaseCommits map[int]string
}

// Verdict is the outcome of a check. Allowed is true only with ReasonNone.
type Verdict struct {
	Allowed bool
	Reason  Reason
	Detail  string
}

func hold(r Reason, format string, args ...any) Verdict {
	return Verdict{Reason: r, Detail: fmt.Sprintf(format, args...)}
}

// ErrInvalid reports a Binding that cannot be recorded.
var ErrInvalid = errors.New("releaseguard: invalid evidence")

// checkGraph applies the shared graph, hash, policy and base gates.
func checkGraph(e Evidence) Verdict {
	if e.ApprovedHash == "" {
		return hold(ReasonNoApprovedHash, "root has no owner-approved manifest hash")
	}
	if e.ManifestHash != e.ApprovedHash {
		return hold(ReasonHashChanged, "manifest hash %s is not the approved %s", e.ManifestHash, e.ApprovedHash)
	}
	if len(e.Roots) != 1 {
		return hold(ReasonCrossRootAmbiguity, "issue #%d is claimed by %d roots", e.Issue, len(e.Roots))
	}
	if e.Eligibility.State != dependencyresolver.StateReady {
		return hold(ReasonNotReady, "resolver state %s: %s", e.Eligibility.State, e.Eligibility.Reason)
	}
	for _, b := range sortedBase(e.Base) {
		switch b.Merge {
		case MergeMerged:
			if strings.TrimSpace(b.MergeCommit) == "" {
				return hold(ReasonMissingCommit, "prerequisite #%d is merged with no merge commit", b.Issue)
			}
		case MergeClosedUnmerged:
			return hold(ReasonUnmergedPR, "prerequisite #%d closed without merging", b.Issue)
		default:
			return hold(ReasonUnknownMerge, "prerequisite #%d merge state is %q", b.Issue, b.Merge)
		}
	}
	return Verdict{}
}

func sortedBase(in []BaseEvidence) []BaseEvidence {
	out := append([]BaseEvidence(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i].Issue < out[j].Issue })
	return out
}

func checkQuota(e Evidence) Verdict {
	switch workerquota.Assess(e.Windows, e.Now, e.RequireFresh).Decision {
	case workerquota.DecisionQuotaExhausted, workerquota.DecisionQuotaReserved:
		return hold(ReasonQuota, "route quota is exhausted or reserved")
	case workerquota.DecisionEvidenceUnknown:
		return hold(ReasonQuotaStale, "quota evidence is stale or missing")
	}
	return Verdict{}
}

// CheckRelease validates fresh evidence for a release and returns the Binding
// to record. A hold returns no Binding.
func CheckRelease(e Evidence) (Binding, Verdict) {
	if e.Issue <= 0 || strings.TrimSpace(e.PolicyVersion) == "" {
		return Binding{}, hold(ReasonInvalid, "issue and policy version are required")
	}
	if v := checkGraph(e); !v.Allowed && v.Reason != ReasonNone {
		return Binding{}, v
	}
	b := Binding{
		Issue: e.Issue, Root: e.Roots[0], ApprovedHash: e.ApprovedHash,
		Policy: e.Policy, PolicyVersion: e.PolicyVersion, BaseCommits: map[int]string{},
	}
	for _, base := range e.Base {
		b.BaseCommits[base.Issue] = base.MergeCommit
	}
	return b, Verdict{Allowed: true}
}

// Assignment is the reconciled state of the release assignment.
type Assignment struct {
	Confirmed bool
	// Conflict means another assignee owns the issue.
	Conflict bool
}

// ScheduleState is the durable state of a scheduled intake row at launch time.
type ScheduleState struct {
	// Scheduled is true when the launch comes from a scheduled intake.
	Scheduled bool
	// Committed is the committed-request bit. A seed with no committed request
	// is ambiguous and holds.
	Committed bool
}

// CheckLaunch re-validates fresh evidence against the recorded Binding right
// before spawn. Any drift, ambiguity or unknown holds.
func CheckLaunch(b Binding, e Evidence, a Assignment, s ScheduleState) Verdict {
	if b.Issue <= 0 || b.ApprovedHash == "" || e.Issue != b.Issue {
		return hold(ReasonInvalid, "binding does not match the launch")
	}
	// The approved hash is what the binding recorded; a mid-release edit or
	// re-approval to something else holds.
	if e.ApprovedHash != b.ApprovedHash || e.ManifestHash != b.ApprovedHash {
		return hold(ReasonHashChanged, "manifest or approval changed since release")
	}
	if e.Policy != b.Policy || e.PolicyVersion != b.PolicyVersion {
		return hold(ReasonPolicyChanged, "completion or quota policy changed since release")
	}
	if v := checkGraph(e); !v.Allowed && v.Reason != ReasonNone {
		return v
	}
	if e.Roots[0] != b.Root {
		return hold(ReasonCrossRootAmbiguity, "issue moved from root #%d to #%d", b.Root, e.Roots[0])
	}
	for _, base := range e.Base {
		if want, ok := b.BaseCommits[base.Issue]; !ok || want != base.MergeCommit {
			return hold(ReasonMissingCommit, "prerequisite #%d base commit differs from release", base.Issue)
		}
	}
	present := make(map[int]bool, len(e.Base))
	for _, base := range e.Base {
		present[base.Issue] = true
	}
	for issue := range b.BaseCommits {
		if !present[issue] {
			return hold(ReasonMissingCommit, "bound prerequisite #%d is absent from current evidence", issue)
		}
	}
	if a.Conflict {
		return hold(ReasonAssignmentConflict, "another assignee owns the issue")
	}
	if !a.Confirmed {
		return hold(ReasonAssignmentPending, "assignment is not confirmed")
	}
	if s.Scheduled && !s.Committed {
		return hold(ReasonScheduleUncommitted, "scheduled request has no committed bit")
	}
	if v := checkQuota(e); v.Reason != ReasonNone {
		return v
	}
	return Verdict{Allowed: true}
}

// Lane is one independent candidate; Check is its launch decision.
type Lane struct {
	Issue   int
	Verdict Verdict
}

// Admit returns the allowed issues in ascending order. A held lane never
// blocks another: each verdict is independent.
func Admit(lanes []Lane) []int {
	var out []int
	for _, l := range lanes {
		if l.Verdict.Allowed {
			out = append(out, l.Issue)
		}
	}
	sort.Ints(out)
	return out
}

// AssignmentIntentKey is the stable identity of one release assignment. It
// depends only on project, issue, root and approved hash, so retries and
// restarts reconcile the same intent instead of creating another.
func AssignmentIntentKey(project domain.ProjectID, issue, root int, approvedHash string) string {
	return fmt.Sprintf("release-assign|%s|%d|%d|%s", project, issue, root, approvedHash)
}

// ReconcileAssignment decides from the observed assignees whether the
// release assignment is confirmed. It never asks for an unassign: a timeout
// with the release login absent stays pending (retry), and another assignee is
// a conflict that is reported, not overwritten.
func ReconcileAssignment(observed []string, releaseLogin string) Assignment {
	var other bool
	for _, login := range observed {
		if strings.EqualFold(login, releaseLogin) {
			return Assignment{Confirmed: true}
		}
		other = true
	}
	return Assignment{Conflict: other}
}

// LegacyRow is a pre-guard assigned or deferred row as stored today.
type LegacyRow struct {
	Issue         int
	Status        domain.TrackerScheduledIntakeStatus
	Assigned      bool
	ApprovedHash  string // empty when the row predates hash binding
	PolicyVersion string
	Commits       map[int]string
}

// LegacyDisposition is how migration treats one legacy row.
type LegacyDisposition string

// Dispositions.
const (
	// LegacyAdopt: the row carries complete evidence and gets a Binding.
	LegacyAdopt LegacyDisposition = "adopt"
	// LegacyQuarantine: evidence is incomplete. The row is held, its
	// approved hash retained, and nothing is unassigned.
	LegacyQuarantine LegacyDisposition = "quarantine"
)

// ClassifyLegacy recognizes legacy assigned and deferred rows. It never
// returns an unassign action; rollback only stops consulting the guard.
func ClassifyLegacy(r LegacyRow) LegacyDisposition {
	if r.ApprovedHash == "" || r.PolicyVersion == "" {
		return LegacyQuarantine
	}
	for _, c := range r.Commits {
		if strings.TrimSpace(c) == "" {
			return LegacyQuarantine
		}
	}
	return LegacyAdopt
}
