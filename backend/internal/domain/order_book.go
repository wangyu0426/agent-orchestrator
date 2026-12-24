package domain

import "time"

// OrderBookWaitingKind is the single primary reason an open tracker issue has
// not finished. It is derived in the daemon; clients render it verbatim.
type OrderBookWaitingKind string

const (
	// OrderBookWaitingRunning means a live worker session is working the issue.
	OrderBookWaitingRunning OrderBookWaitingKind = "running"
	// OrderBookWaitingInput means a session is paused on a human instruction or decision.
	OrderBookWaitingInput OrderBookWaitingKind = "waiting_input"
	// OrderBookWaitingPR means an open pull request is in the review pipeline.
	OrderBookWaitingPR OrderBookWaitingKind = "pr_review"
	// OrderBookWaitingScheduled means an active scheduled intake governs the issue.
	OrderBookWaitingScheduled OrderBookWaitingKind = "scheduled"
	// OrderBookWaitingBlocked means at least one dependency is unmet.
	OrderBookWaitingBlocked OrderBookWaitingKind = "blocked"
	// OrderBookWaitingReady means the dependency resolver reports the issue ready
	// to release and nothing has started it.
	OrderBookWaitingReady OrderBookWaitingKind = "ready"
	// OrderBookWaitingUnknown is the explicit bucket for open issues with no
	// session, schedule, blocker or resolver readiness. No reason is guessed.
	OrderBookWaitingUnknown OrderBookWaitingKind = "unknown"
)

// OrderBookSourceStatus is the health of one input to the order book.
type OrderBookSourceStatus string

const (
	// OrderBookSourceOK means the source was read successfully and is current.
	OrderBookSourceOK OrderBookSourceStatus = "ok"
	// OrderBookSourceStale means the source was read but may be outdated.
	OrderBookSourceStale OrderBookSourceStatus = "stale"
	// OrderBookSourceUnavailable means the source has no data.
	OrderBookSourceUnavailable OrderBookSourceStatus = "unavailable"
	// OrderBookSourceFailed means reading the source failed.
	OrderBookSourceFailed OrderBookSourceStatus = "failed"
)

// OrderBookSource reports freshness of one input.
type OrderBookSource struct {
	Status     OrderBookSourceStatus `json:"status" enum:"ok,stale,unavailable,failed"`
	ObservedAt *time.Time            `json:"observedAt,omitempty"`
	Reason     string                `json:"reason,omitempty"`
}

// OrderBookSources groups per-source freshness.
type OrderBookSources struct {
	Tracker  OrderBookSource `json:"tracker"`
	Graph    OrderBookSource `json:"graph"`
	Sessions OrderBookSource `json:"sessions"`
	Intakes  OrderBookSource `json:"intakes"`
}

// OrderBookResolver carries the dependency resolver's verdict for a node.
type OrderBookResolver struct {
	State    TrackerDependencyGraphState `json:"state" enum:"READY,BLOCKED,RUNNING,DONE,ERROR"`
	Reason   string                      `json:"reason,omitempty"`
	Blockers []string                    `json:"blockers"`
	// ReleaseEligible is the resolver's release-scope and ownership verdict;
	// READY alone only means no incomplete prerequisites.
	ReleaseEligible bool `json:"releaseEligible"`
}

// OrderBookPR is the review-pipeline fact set for a node's open pull request.
type OrderBookPR struct {
	URL      string         `json:"url"`
	Draft    bool           `json:"draft"`
	CI       CIState        `json:"ci"`
	Review   ReviewDecision `json:"review"`
	HeadSHA  string         `json:"headSha,omitempty"`
	Substate string         `json:"substate" enum:"draft,ci_pending,ci_failing,changes_requested,awaiting_review,ready_to_merge"`
}

// OrderBookWaitingOn is the derived, single primary wait reason for a node.
type OrderBookWaitingOn struct {
	Kind OrderBookWaitingKind `json:"kind" enum:"running,waiting_input,pr_review,scheduled,blocked,ready,unknown"`
	// SessionID is set for running and waiting_input.
	SessionID SessionID `json:"sessionId,omitempty"`
	// PR is set for pr_review.
	PR *OrderBookPR `json:"pr,omitempty"`
	// Reason is the machine-readable cause for scheduled and blocked.
	Reason string `json:"reason,omitempty"`
	// ScheduleID, NotBefore and Detail are set for scheduled.
	ScheduleID string     `json:"scheduleId,omitempty"`
	NotBefore  *time.Time `json:"notBefore,omitempty"`
	Detail     string     `json:"detail,omitempty"`
	// Unmet lists open dependencies for blocked.
	Unmet []TrackerID `json:"unmet,omitempty"`
}

// OrderBookNode is one open tracker issue.
type OrderBookNode struct {
	ID        TrackerID            `json:"id"`
	URL       string               `json:"url"`
	Title     string               `json:"title"`
	State     NormalizedIssueState `json:"state"`
	Labels    []string             `json:"labels"`
	Assignees []string             `json:"assignees"`
	// ParentID is the primary open parent, or nil. A node reachable from
	// several parents still appears once; the others are in OtherParentIDs.
	ParentID       *TrackerID  `json:"parentId"`
	OtherParentIDs []TrackerID `json:"otherParentIds"`
	ChildIDs       []TrackerID `json:"childIds"`
	BlockedBy      []TrackerID `json:"blockedBy"`
	// Orphan marks an issue the dependency graph does not reference at all
	// (outside every manifest). It is false when the graph is unavailable.
	Orphan    bool               `json:"orphan"`
	Resolver  *OrderBookResolver `json:"resolver,omitempty"`
	WaitingOn OrderBookWaitingOn `json:"waitingOn"`
}

// OrderBook is the project-wide join of tracker, graph, sessions and intakes.
type OrderBook struct {
	ProjectID ProjectID        `json:"projectId"`
	FetchedAt time.Time        `json:"fetchedAt"`
	Sources   OrderBookSources `json:"sources"`
	// Complete is true only when every source is ok.
	Complete bool `json:"complete"`
	// Nodes holds every open tracker issue exactly once, ordered by id.
	Nodes []OrderBookNode `json:"nodes"`
	// RootIDs are nodes with no open parent: manifest roots and orphans.
	RootIDs []TrackerID `json:"rootIds"`
	// Counts is the node count per waitingOn kind.
	Counts map[OrderBookWaitingKind]int `json:"counts"`
	// UnknownIDs lists the unknown bucket.
	UnknownIDs []TrackerID `json:"unknownIds"`
}
