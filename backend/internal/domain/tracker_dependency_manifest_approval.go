package domain

import (
	"errors"
	"time"
)

// ErrManifestApprovalStale is returned when a root's approved manifest revision
// is no longer the one an approval was made from.
var ErrManifestApprovalStale = errors.New("the root's approved manifest revision changed since this approval was previewed")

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
