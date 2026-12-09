package domain

import "time"

// TrackerDependencyGraphState is the authoritative classification produced by
// the dependency resolver for one observed issue.
type TrackerDependencyGraphState string

const (
	// TrackerDependencyGraphReady means the issue classifier found no incomplete
	// prerequisites. ReleaseEligible separately reflects the resolver's release
	// scope and ownership gates.
	TrackerDependencyGraphReady TrackerDependencyGraphState = "READY"
	// TrackerDependencyGraphBlocked means at least one prerequisite is incomplete.
	TrackerDependencyGraphBlocked TrackerDependencyGraphState = "BLOCKED"
	// TrackerDependencyGraphRunning means AO or a linked PR has active work.
	TrackerDependencyGraphRunning TrackerDependencyGraphState = "RUNNING"
	// TrackerDependencyGraphDone means the configured completion policy is satisfied.
	TrackerDependencyGraphDone TrackerDependencyGraphState = "DONE"
	// TrackerDependencyGraphError means dependency evidence is incomplete or inconsistent.
	TrackerDependencyGraphError TrackerDependencyGraphState = "ERROR"
)

// TrackerDependencyGraphFreshness describes how the last complete snapshot
// relates to the most recent scan attempt and configured roots.
type TrackerDependencyGraphFreshness string

const (
	// TrackerDependencyGraphFresh means the latest complete observation is current.
	TrackerDependencyGraphFresh TrackerDependencyGraphFreshness = "fresh"
	// TrackerDependencyGraphStale means the last complete observation may be outdated.
	TrackerDependencyGraphStale TrackerDependencyGraphFreshness = "stale"
	// TrackerDependencyGraphAbsent means no complete observation is available.
	TrackerDependencyGraphAbsent TrackerDependencyGraphFreshness = "unavailable"
)

// TrackerDependencyGraphScope says whether an issue is a configured child, a
// prerequisite observed through a blocker edge, or a configured root.
type TrackerDependencyGraphScope string

const (
	// TrackerDependencyGraphChild is an issue in a configured sub-issue tree.
	TrackerDependencyGraphChild TrackerDependencyGraphScope = "child"
	// TrackerDependencyGraphPrerequisite is an issue seen only through a blocker edge.
	TrackerDependencyGraphPrerequisite TrackerDependencyGraphScope = "prerequisite"
	// TrackerDependencyGraphRootScope is a configured discovery root in the issue graph.
	TrackerDependencyGraphRootScope TrackerDependencyGraphScope = "root"
)

// TrackerDependencyGraphEdgeKind is a native GitHub relationship observed by
// the dependency resolver.
type TrackerDependencyGraphEdgeKind string

const (
	// TrackerDependencyGraphParentEdge points from parent to child.
	TrackerDependencyGraphParentEdge TrackerDependencyGraphEdgeKind = "parent"
	// TrackerDependencyGraphBlockedByEdge points from a dependent issue to its blocker.
	TrackerDependencyGraphBlockedByEdge TrackerDependencyGraphEdgeKind = "blocked_by"
)

// TrackerDependencyGraphRoot is the root issue observation retained with a
// resolver snapshot. ReleaseAssignee is copied from AO project configuration.
type TrackerDependencyGraphRoot struct {
	Issue           int    `json:"issue" minimum:"1"`
	ReleaseAssignee string `json:"releaseAssignee"`
	Title           string `json:"title,omitempty"`
	IssueState      string `json:"issueState,omitempty"`
	// ManifestHash is the semantic revision of the root's ao-dag manifest (the
	// sole scheduling graph source), read from the root issue body.
	ManifestHash string `json:"manifestHash,omitempty"`
}

// TrackerDependencyGraphCompletion is the minimal completion evidence the
// resolver used. It deliberately excludes provider payloads and issue bodies.
type TrackerDependencyGraphCompletion struct {
	Completed      bool   `json:"completed"`
	Running        bool   `json:"running"`
	Error          string `json:"error,omitempty"`
	Reason         string `json:"reason,omitempty"`
	PRNumber       int    `json:"prNumber,omitempty" minimum:"1"`
	MergeCommitSHA string `json:"mergeCommitSha,omitempty"`
}

// TrackerDependencyGraphIssue is one issue from the resolver's complete
// observation. SessionIDs are exact links, not derived session lifecycle state.
type TrackerDependencyGraphIssue struct {
	Number               int                              `json:"number" minimum:"1"`
	Title                string                           `json:"title,omitempty"`
	IssueState           string                           `json:"issueState"`
	StateReason          string                           `json:"stateReason,omitempty"`
	Scope                TrackerDependencyGraphScope      `json:"scope" enum:"child,prerequisite,root"`
	ParentIssue          int                              `json:"parentIssue,omitempty" minimum:"1"`
	ResolverState        TrackerDependencyGraphState      `json:"resolverState" enum:"READY,BLOCKED,RUNNING,DONE,ERROR"`
	ReleaseEligible      bool                             `json:"releaseEligible"`
	Reason               string                           `json:"reason"`
	Blockers             []string                         `json:"blockers"`
	RequiredMergeCommits []string                         `json:"requiredMergeCommits"`
	BlockedBy            []int                            `json:"blockedBy"`
	Completion           TrackerDependencyGraphCompletion `json:"completion"`
	SessionIDs           []SessionID                      `json:"sessionIds"`
	SessionIDsTruncated  bool                             `json:"sessionIdsTruncated"`
}

// TrackerDependencyGraphEdge is one directed issue relationship. Parent
// edges run from parent to child; blocked_by edges run from issue to blocker.
type TrackerDependencyGraphEdge struct {
	FromIssue int                            `json:"fromIssue" minimum:"1"`
	ToIssue   int                            `json:"toIssue" minimum:"1"`
	Kind      TrackerDependencyGraphEdgeKind `json:"kind" enum:"parent,blocked_by"`
}

// TrackerDependencyGraphSnapshot is a complete, bounded resolver observation
// suitable for retaining as the last-good view.
type TrackerDependencyGraphSnapshot struct {
	SnapshotID     string                               `json:"snapshotId"`
	ObservedAt     time.Time                            `json:"observedAt"`
	ResolverInputs TrackerDependencyGraphResolverInputs `json:"resolverInputs"`
	Roots          []TrackerDependencyGraphRoot         `json:"roots"`
	Issues         []TrackerDependencyGraphIssue        `json:"issues"`
	Edges          []TrackerDependencyGraphEdge         `json:"edges"`
}

// TrackerDependencyGraphResolverInputs records the configuration that scoped
// and classified a snapshot. ExpectedBase is the branch resolved by the scan;
// DefaultBranch is the project setting that selected it (including "auto").
type TrackerDependencyGraphResolverInputs struct {
	Repository           string                      `json:"repository"`
	DefaultBranch        string                      `json:"defaultBranch"`
	ExpectedBase         string                      `json:"expectedBase"`
	NoPRCompletionPolicy TrackerNoPRCompletionPolicy `json:"noPRCompletionPolicy"`
}

// TrackerDependencyGraphObservation retains the latest complete snapshot and
// the status of the latest scan attempt. A failed attempt never replaces the
// last-good snapshot.
type TrackerDependencyGraphObservation struct {
	Snapshot      *TrackerDependencyGraphSnapshot
	LastAttemptAt time.Time
	LastScanError string
}

// TrackerDependencyGraphView is the project-scoped read API model. Configured
// roots come from current project settings; snapshot roots describe the roots
// used when the included issue graph was observed.
type TrackerDependencyGraphView struct {
	ProjectID       ProjectID                       `json:"projectId"`
	Freshness       TrackerDependencyGraphFreshness `json:"freshness" enum:"fresh,stale,unavailable"`
	Complete        bool                            `json:"complete"`
	StaleReason     string                          `json:"staleReason,omitempty"`
	ConfiguredRoots []TrackerDependencyRoot         `json:"configuredRoots"`
	SnapshotRoots   []TrackerDependencyGraphRoot    `json:"snapshotRoots"`
	SnapshotID      string                          `json:"snapshotId,omitempty"`
	ObservedAt      *time.Time                      `json:"observedAt,omitempty"`
	LastAttemptAt   *time.Time                      `json:"lastAttemptAt,omitempty"`
	LastScanError   string                          `json:"lastScanError,omitempty"`
	Issues          []TrackerDependencyGraphIssue   `json:"issues"`
	Edges           []TrackerDependencyGraphEdge    `json:"edges"`
	// Scheduler is the live release scheduler state for this project. It is
	// absent when tracker intake or the dependency resolver is not running.
	Scheduler *TrackerDependencySchedulerStatus `json:"scheduler,omitempty"`
}
