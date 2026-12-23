package domain

import (
	"strconv"
	"strings"
	"time"
)

// TaskOriginKind says which durable identity a task is keyed on.
type TaskOriginKind string

// Task origin kinds.
const (
	TaskOriginIssue         TaskOriginKind = "issue"
	TaskOriginAutomationRun TaskOriginKind = "automation_run"
	TaskOriginClientRequest TaskOriginKind = "client_request"
	TaskOriginSession       TaskOriginKind = "session"
)

// TaskResourceKind is a resource only one attempt may hold for writing.
type TaskResourceKind string

// Task resource kinds.
const (
	TaskResourceTask      TaskResourceKind = "task"
	TaskResourceWorkspace TaskResourceKind = "workspace"
	TaskResourcePR        TaskResourceKind = "pr"
)

// TaskQuarantineReason is a stable code for a session the ledger holds instead
// of guessing its identity.
type TaskQuarantineReason string

// Task quarantine reasons.
const (
	// TaskQuarantineUnrecognizedIssue means the issue reference is not a
	// canonical tracker identity, so it corroborates no task.
	TaskQuarantineUnrecognizedIssue TaskQuarantineReason = "unrecognized_issue"
	// TaskQuarantineAmbiguousOrigin means the session names both an issue and an
	// automation run.
	TaskQuarantineAmbiguousOrigin TaskQuarantineReason = "ambiguous_origin"
	// TaskQuarantineRepositoryAlias means recorded renames form a cycle, or one
	// issue already has tasks under several repository names.
	TaskQuarantineRepositoryAlias TaskQuarantineReason = "repository_alias_conflict"
	// TaskQuarantineAutomationRun means the run belongs to another session.
	TaskQuarantineAutomationRun TaskQuarantineReason = "automation_run_conflict"
	// TaskQuarantineActiveIssue means several live sessions name the issue.
	TaskQuarantineActiveIssue TaskQuarantineReason = "active_issue_conflict"
	// TaskQuarantineActiveWorkspace means several live sessions use a workspace.
	TaskQuarantineActiveWorkspace TaskQuarantineReason = "active_workspace_conflict"
)

// TaskAttempt is one execution responsibility for a task.
type TaskAttempt struct {
	ID      string
	TaskID  string
	Ordinal int
	// PredecessorID is empty when no earlier attempt is proven to have ended first.
	PredecessorID string
	SessionID     SessionID
	Reason        string
	Evidence      string
	CreatedAt     time.Time
}

// TaskClaimRequest asks for exclusive write authority for a session's task,
// workspaces and PRs. The resources come from the stored session, worktree and
// PR rows, never from the caller.
type TaskClaimRequest struct {
	SessionID SessionID
	// Reason and Evidence are recorded when the claim needs a successor attempt.
	Reason   string
	Evidence string
}

// TaskQuarantine is one held session.
type TaskQuarantine struct {
	SessionID  SessionID
	Reason     TaskQuarantineReason
	Detail     string
	ObservedAt time.Time
}

// TaskLedgerBatch reports one bounded backfill step.
type TaskLedgerBatch struct {
	SessionsBound       int
	SessionsQuarantined int
	WorktreesBound      int
	PRsBound            int
	// Done is true when no eligible row was left after this step.
	Done bool
}

// TaskLedgerReferences counts references from one existing table.
type TaskLedgerReferences struct {
	Total   int
	Bound   int
	Pending int
	// Mismatched rows point at an attempt other than their session's.
	Mismatched int
}

// TaskLedgerParity compares the ledger with the authoritative rows it maps.
type TaskLedgerParity struct {
	Sessions     TaskLedgerReferences
	Worktrees    TaskLedgerReferences
	PRs          TaskLedgerReferences
	Preparations int
	Quarantined  map[TaskQuarantineReason]int
	// IdentityMismatches lists sessions whose stored origin now resolves to a
	// different task than the one they are bound to.
	IdentityMismatches []SessionID
	Tasks              int
	Attempts           int
	ActiveClaims       int
	// StaleClaims are active claims with no live session, or no PR row. They
	// stay held until released with evidence.
	StaleClaims int
}

// Complete reports whether every eligible row is bound or quarantined.
func (p TaskLedgerParity) Complete() bool {
	return p.Sessions.Pending == 0 && p.Worktrees.Pending == 0 && p.PRs.Pending == 0
}

// Consistent reports whether every binding agrees with the authoritative rows.
func (p TaskLedgerParity) Consistent() bool {
	return p.Sessions.Mismatched == 0 && p.Worktrees.Mismatched == 0 && p.PRs.Mismatched == 0 &&
		len(p.IdentityMismatches) == 0 && p.StaleClaims == 0
}

// TaskIssueRef is a tracker issue split so its repository can follow renames.
// Host and Repo are lowercase: both providers treat them case-insensitively.
type TaskIssueRef struct {
	Provider TrackerProvider
	Host     string
	Repo     string
	Number   int
}

// ParseTaskIssueRef accepts only the canonical "provider:namespace/repo#number"
// form with an optional "@host". Anything else identifies no task.
func ParseTaskIssueRef(id IssueID) (TaskIssueRef, bool) {
	provider, rest, ok := strings.Cut(strings.TrimSpace(string(id)), ":")
	if !ok {
		return TaskIssueRef{}, false
	}
	ref := TaskIssueRef{Provider: TrackerProvider(provider)}
	switch ref.Provider {
	case TrackerProviderGitHub:
		ref.Host = "github.com"
	case TrackerProviderGitLab:
		ref.Host = "gitlab.com"
	default:
		return TaskIssueRef{}, false
	}
	native, host, hasHost := strings.Cut(rest, "@")
	if hasHost {
		ref.Host = strings.ToLower(host)
	}
	repo, number, ok := strings.Cut(native, "#")
	if !ok {
		return TaskIssueRef{}, false
	}
	identity, err := ParseRepositoryIdentity("https://" + ref.Host + "/" + repo)
	if err != nil || !strings.EqualFold(identity.Namespace+"/"+identity.Name, repo) {
		return TaskIssueRef{}, false
	}
	ref.Repo = strings.ToLower(repo)
	ref.Number, err = strconv.Atoi(number)
	if err != nil || ref.Number <= 0 || strconv.Itoa(ref.Number) != number {
		return TaskIssueRef{}, false
	}
	return ref, true
}

// WithRepo returns the same issue under another repository name.
func (r TaskIssueRef) WithRepo(repo string) TaskIssueRef {
	r.Repo = strings.ToLower(repo)
	return r
}

// Key is the ledger's origin key for the issue.
func (r TaskIssueRef) Key() string {
	return string(r.Provider) + ":" + r.Host + "/" + r.Repo + "#" + strconv.Itoa(r.Number)
}
