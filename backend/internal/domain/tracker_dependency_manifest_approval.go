package domain

import (
	"errors"
	"time"
)

// ErrManifestApprovalStale is returned when a root's approved manifest revision
// is no longer the one an approval was made from.
var ErrManifestApprovalStale = errors.New("the root's approved manifest revision changed since this approval was previewed")

// Sentinel errors returned when registering a dependency root cannot proceed
// cleanly without operator configuration changes.
var (
	ErrDependencyRootAssigneeAmbiguous   = errors.New("project has multiple configured release assignees; configure the root manually")
	ErrDependencyRootAssigneeMissing     = errors.New("cannot infer a concrete release assignee from project configuration")
	ErrDependencyRootLimitReached        = errors.New("project already has the maximum number of dependency roots")
	ErrDependencyRootDuplicate           = errors.New("project has duplicate configuration entries for this dependency root")
	ErrDependencyRootIntakeDisabled      = errors.New("project tracker intake must be explicitly enabled before registering dependency roots")
	ErrDependencyRootProviderUnsupported = errors.New("dependency root registration is supported only for GitHub")
)

// TrackerDependencyManifestApprovalRequest selects one configured root for a
// manifest approval preview, or carries the owner's approval of an exact
// revision. A root issue body can be edited by anyone with write access, so its
// manifest schedules nothing until its hash is the root's approved revision.
type TrackerDependencyManifestApprovalRequest struct {
	Root int `json:"root" minimum:"1"`
	// ManifestHash is the revision being approved. It must be the hash the
	// preview returned and must still be the revision in the root body.
	ManifestHash string `json:"manifestHash,omitempty"`
	// PreviousHash is the revision currently approved ("" for an initial
	// approval). The approval is a compare-and-set from PreviousHash to
	// ManifestHash, so a stale approval cannot overwrite a newer one.
	PreviousHash     string `json:"previousHash,omitempty"`
	ApprovedIdentity string `json:"approvedIdentity,omitempty"`
	ApprovalToken    string `json:"approvalToken,omitempty"`
}

// TrackerDependencyManifestApproval is a manifest approval preview (read-only)
// or the result of an approval.
type TrackerDependencyManifestApproval struct {
	ProjectID  ProjectID `json:"projectId"`
	Repository string    `json:"repository"`
	Root       int       `json:"root"`
	Identity   string    `json:"identity"`
	// ManifestHash is the revision currently in the root issue body.
	ManifestHash string `json:"manifestHash"`
	// PreviousHash is the revision currently approved for the root.
	PreviousHash string `json:"previousHash,omitempty"`
	Nodes        int    `json:"nodes"`
	Edges        int    `json:"edges"`
	// ManifestBlock is the full canonical manifest the owner is approving.
	ManifestBlock string `json:"manifestBlock"`
	// Approved is true once the approval has been recorded.
	Approved      bool       `json:"approved"`
	ApprovalToken string     `json:"approvalToken,omitempty"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
}

// TrackerDependencyRootRegisterRequest registers a new dependency root or
// updates an existing root's approved ao-dag manifest revision using the
// manifest freshly fetched from the root issue body. The caller never
// supplies manifest content, release assignee overrides, or dispatch flags.
type TrackerDependencyRootRegisterRequest struct {
	// ExpectedManifestHash is the 64-lowercase-hex SHA-256 of the canonical
	// manifest the caller read back from the root issue body.
	ExpectedManifestHash string `json:"expectedManifestHash"`
	// ExpectedPreviousApprovedManifestHash is required for updating an already-
	// approved root (compare-and-swap against concurrent registration). For a
	// first registration (or an unapproved root), it must be null or omitted.
	ExpectedPreviousApprovedManifestHash *string `json:"expectedPreviousApprovedManifestHash,omitempty"`
	// DryRun validates the root and manifest and reports what would change
	// without writing project config or triggering a rescan.
	DryRun bool `json:"dryRun,omitempty"`
}

// TrackerDependencyRootRegisterResult reports the outcome of validating or
// registering a root issue's ao-dag manifest.
type TrackerDependencyRootRegisterResult struct {
	ProjectID                    ProjectID `json:"projectId"`
	Repository                   string    `json:"repository"`
	Root                         int       `json:"root"`
	PreviousApprovedManifestHash *string   `json:"previousApprovedManifestHash"`
	ApprovedManifestHash         string    `json:"approvedManifestHash"`
	Changed                      bool      `json:"changed"`
	DryRun                       bool      `json:"dryRun"`
	Nodes                        int       `json:"nodes"`
	Edges                        int       `json:"edges"`
	RescanTriggered              bool      `json:"rescanTriggered"`
}

// TrackerDependencyRootRemoveResult reports the outcome of removing a
// configured dependency root and clearing its approved manifest revision.
// Removing a root never dispatches, releases, or terminates member sessions.
type TrackerDependencyRootRemoveResult struct {
	ProjectID                    ProjectID `json:"projectId"`
	Root                         int       `json:"root"`
	Removed                      bool      `json:"removed"`
	PreviousApprovedManifestHash *string   `json:"previousApprovedManifestHash,omitempty"`
	RemainingRoots               int       `json:"remainingRoots"`
	RescanTriggered              bool      `json:"rescanTriggered"`
}
