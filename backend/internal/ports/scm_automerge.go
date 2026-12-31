package ports

import (
	"context"
	"time"
)

// SCMAutoMergeFacts is one complete, uncached read of everything the auto-merge
// gates take from the provider. A reader returns an error rather than a
// truncated list: a hold or unresolved thread it did not see must not pass.
type SCMAutoMergeFacts struct {
	HeadSHA         string
	Open            bool
	Draft           bool
	CrossRepository bool
	SourceBranch    string
	BaseBranch      string
	DefaultBranch   string
	Body            string
	// ChangesRequested is true when the provider's review decision, or any
	// writer's latest opinionated review, requests changes.
	ChangesRequested bool
	// Mergeable and MergeState are the provider's own verdicts (GitHub's
	// MERGEABLE/CONFLICTING/UNKNOWN and CLEAN/BLOCKED/BEHIND/...).
	Mergeable  string
	MergeState string
	// Labels are the PR's and those of the issues it closes.
	Labels []string
	// ClosingIssues are the issues merging will close, as lowercase
	// "owner/repo#n".
	ClosingIssues     []string
	Comments          []SCMAutoMergeComment
	UnresolvedThreads int
	// Checks are the latest run of each check on HeadSHA.
	Checks []SCMCheckObservation
}

// SCMAutoMergeComment is one PR conversation comment.
type SCMAutoMergeComment struct {
	// Trusted is true for the repository's owner, members and collaborators.
	Trusted   bool
	Body      string
	CreatedAt time.Time
}

// SCMAutoMergeReader reads the auto-merge facts of one PR.
type SCMAutoMergeReader interface {
	AutoMergeFacts(ctx context.Context, ref SCMPRRef) (SCMAutoMergeFacts, error)
}
