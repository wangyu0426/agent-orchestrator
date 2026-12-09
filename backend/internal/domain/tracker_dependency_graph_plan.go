package domain

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"
)

const (
	// MaxTrackerDependencyPlanNodes bounds provider reads and graph publication
	// work per approved operation.
	MaxTrackerDependencyPlanNodes = 200
	// MaxTrackerDependencyPlanEdges bounds explicit parent and prerequisite
	// relationships in one plan.
	MaxTrackerDependencyPlanEdges = 1000
	// MaxTrackerDependencySubIssuesPerParent matches GitHub's native issue
	// relationship limit.
	MaxTrackerDependencySubIssuesPerParent = 100
	// MaxTrackerDependencyPlanBytes bounds persisted plans and request bodies.
	MaxTrackerDependencyPlanBytes = 512 << 10
	// MaxTrackerDependencyIssueBodyBytes bounds a new issue's caller-provided body.
	MaxTrackerDependencyIssueBodyBytes = 64 << 10
)

// TrackerDependencyGraphIssueCreationMarker ties a newly created GitHub issue
// body to the durable operation and stable plan node that attempted its
// creation. Intake uses this marker to keep an ambiguous provider create
// fenced until the operation reconciles or publishes.
func TrackerDependencyGraphIssueCreationMarker(operationID, nodeKey string) string {
	return "<!-- ao-dependency-graph:v1:" + operationID + ":" + base64.RawURLEncoding.EncodeToString([]byte(nodeKey)) + " -->"
}

// TrackerDependencyGraphPlanRequest is a declarative, project-scoped graph.
// Issue references accept #N, owner/repo#N, or a github.com issue URL; the
// service resolves and constrains every reference to the project's repo.
type TrackerDependencyGraphPlanRequest struct {
	TargetRepository string                           `json:"targetRepository,omitempty" maxLength:"255"`
	RootKey          string                           `json:"rootKey" minLength:"1" maxLength:"64"`
	ReleaseAssignee  string                           `json:"releaseAssignee" minLength:"1" maxLength:"39"`
	CompletionPolicy TrackerNoPRCompletionPolicy      `json:"completionPolicy,omitempty" enum:"closed_completed,never"`
	Nodes            []TrackerDependencyGraphPlanNode `json:"nodes" minItems:"1" maxItems:"200"`
}

// TrackerDependencyGraphPlanNode is either an existing issue or a new issue
// specification. ParentKey is set for children in the sub-issue tree; nodes
// without a parent can serve as prerequisite-only issues.
type TrackerDependencyGraphPlanNode struct {
	Key              string                          `json:"key" minLength:"1" maxLength:"64"`
	Issue            string                          `json:"issue,omitempty" maxLength:"512"`
	NewIssue         *TrackerDependencyGraphNewIssue `json:"newIssue,omitempty"`
	ParentKey        string                          `json:"parentKey,omitempty" maxLength:"64"`
	PrerequisiteKeys []string                        `json:"prerequisiteKeys,omitempty" maxItems:"200"`
}

// TrackerDependencyGraphNewIssue contains only the fields AO is authorized to
// create. New issues are always created without assignees or labels.
type TrackerDependencyGraphNewIssue struct {
	Title string `json:"title" minLength:"1" maxLength:"200"`
	Body  string `json:"body,omitempty" maxLength:"65536"`
}

// ValidateShape performs provider-independent bounds and reference checks.
func (p TrackerDependencyGraphPlanRequest) ValidateShape() error {
	if len(p.Nodes) == 0 || len(p.Nodes) > MaxTrackerDependencyPlanNodes {
		return fmt.Errorf("nodes must contain between 1 and %d entries", MaxTrackerDependencyPlanNodes)
	}
	if p.RootKey == "" || len(p.RootKey) > 64 || !validDependencyNodeKey(p.RootKey) {
		return fmt.Errorf("rootKey must be a stable 1-64 character node key")
	}
	if !validDependencyGraphGitHubLogin(p.ReleaseAssignee) {
		return fmt.Errorf("releaseAssignee must be a valid GitHub login with at most 39 characters")
	}
	if p.CompletionPolicy != "" && p.CompletionPolicy != TrackerNoPRCompletionClosedCompleted && p.CompletionPolicy != TrackerNoPRCompletionNever {
		return fmt.Errorf("completionPolicy is unsupported")
	}
	byKey := make(map[string]TrackerDependencyGraphPlanNode, len(p.Nodes))
	edges := 0
	for i, node := range p.Nodes {
		if node.Key == "" || len(node.Key) > 64 || !validDependencyNodeKey(node.Key) {
			return fmt.Errorf("nodes[%d].key must be a stable 1-64 character node key", i)
		}
		if _, exists := byKey[node.Key]; exists {
			return fmt.Errorf("duplicate node key %q", node.Key)
		}
		if (node.Issue == "") == (node.NewIssue == nil) {
			return fmt.Errorf("node %q must specify exactly one of issue or newIssue", node.Key)
		}
		if len(node.Issue) > 512 {
			return fmt.Errorf("node %q issue reference is too long", node.Key)
		}
		if node.NewIssue != nil {
			if strings.TrimSpace(node.NewIssue.Title) == "" || len(node.NewIssue.Title) > 200 {
				return fmt.Errorf("node %q newIssue.title must contain 1-200 characters", node.Key)
			}
			if len(node.NewIssue.Body) > MaxTrackerDependencyIssueBodyBytes {
				return fmt.Errorf("node %q newIssue.body exceeds %d bytes", node.Key, MaxTrackerDependencyIssueBodyBytes)
			}
		}
		if node.ParentKey != "" {
			edges++
			if node.ParentKey == node.Key || len(node.ParentKey) > 64 || !validDependencyNodeKey(node.ParentKey) {
				return fmt.Errorf("node %q has an invalid parentKey", node.Key)
			}
		}
		seenPrerequisites := make(map[string]bool, len(node.PrerequisiteKeys))
		for _, prerequisite := range node.PrerequisiteKeys {
			edges++
			if prerequisite == node.Key || len(prerequisite) > 64 || !validDependencyNodeKey(prerequisite) {
				return fmt.Errorf("node %q has an invalid prerequisite key", node.Key)
			}
			if seenPrerequisites[prerequisite] {
				return fmt.Errorf("node %q repeats prerequisite %q", node.Key, prerequisite)
			}
			seenPrerequisites[prerequisite] = true
		}
		byKey[node.Key] = node
	}
	if edges > MaxTrackerDependencyPlanEdges {
		return fmt.Errorf("plan exceeds %d edges", MaxTrackerDependencyPlanEdges)
	}
	root, exists := byKey[p.RootKey]
	if !exists {
		return fmt.Errorf("rootKey %q does not identify a plan node", p.RootKey)
	}
	if root.ParentKey != "" {
		return fmt.Errorf("root node %q must not have a parent", p.RootKey)
	}
	for _, node := range p.Nodes {
		if node.ParentKey != "" {
			if _, exists := byKey[node.ParentKey]; !exists {
				return fmt.Errorf("node %q references unknown parent %q", node.Key, node.ParentKey)
			}
		}
		for _, prerequisite := range node.PrerequisiteKeys {
			if _, exists := byKey[prerequisite]; !exists {
				return fmt.Errorf("node %q references unknown prerequisite %q", node.Key, prerequisite)
			}
		}
	}
	return nil
}

func validDependencyNodeKey(value string) bool {
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return value != ""
}

func validDependencyGraphGitHubLogin(value string) bool {
	if value == "" || len(value) > 39 || strings.TrimSpace(value) != value || strings.HasPrefix(value, "-") || strings.HasSuffix(value, "-") || strings.Contains(value, "--") {
		return false
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// TrackerDependencyGraphPreview is a read-only, identity- and freshness-bound
// preview. ApprovalToken is opaque and expires quickly; PlanHash names the
// normalized request and all provider facts used during validation.
type TrackerDependencyGraphPreview struct {
	ProjectID        ProjectID                               `json:"projectId"`
	Repository       string                                  `json:"repository"`
	Identity         string                                  `json:"identity"`
	CompletionPolicy TrackerNoPRCompletionPolicy             `json:"completionPolicy"`
	ExpectedBase     string                                  `json:"expectedBase"`
	PlanHash         string                                  `json:"planHash"`
	IdempotencyKey   string                                  `json:"idempotencyKey" minLength:"16" maxLength:"128"`
	ApprovalToken    string                                  `json:"approvalToken"`
	ExpiresAt        time.Time                               `json:"expiresAt"`
	SnapshotDigest   string                                  `json:"snapshotDigest"`
	RootIssue        int                                     `json:"rootIssue,omitempty" minimum:"1"`
	CreationOrder    []string                                `json:"creationOrder"`
	Nodes            []TrackerDependencyGraphPlanPreviewNode `json:"nodes"`
	Mutations        []TrackerDependencyGraphPlannedMutation `json:"mutations"`
	// Manifest is the semantic summary of the single ao-dag root-body update.
	Manifest TrackerDependencyGraphManifestPreview `json:"manifest"`
}

// TrackerDependencyGraphManifestPreview summarizes the manifest this plan
// publishes. It is a semantic diff against a root with no manifest: every
// member and prerequisite edge is an addition. Issue numbers of new nodes are
// assigned at apply, so edges are shown by plan key in the preview nodes.
type TrackerDependencyGraphManifestPreview struct {
	Schema string `json:"schema"`
	// RootBodySha256 identifies the root body the approval was computed
	// against. Apply fails closed with a stale approval if it changed.
	RootBodySha256 string `json:"rootBodySha256,omitempty"`
	Members        int    `json:"members"`
	Edges          int    `json:"edges"`
}

// TrackerDependencyGraphNodePrecondition is the bounded provider state seen
// during preview. Body content is represented by a digest; the issue body is
// not copied into operation audit data.
type TrackerDependencyGraphNodePrecondition struct {
	Number      int      `json:"number"`
	DatabaseID  int64    `json:"databaseId"`
	Title       string   `json:"title"`
	BodySHA256  string   `json:"bodySha256"`
	State       string   `json:"state"`
	StateReason string   `json:"stateReason,omitempty"`
	Assignees   []string `json:"assignees"`
	ParentIssue int      `json:"parentIssue,omitempty"`
	BlockedBy   []int    `json:"blockedBy"`
	Children    []int    `json:"children"`
}

// TrackerDependencyGraphPlanPreviewNode describes the exact issue facts and
// intended relationships used to compute the approval hash.
type TrackerDependencyGraphPlanPreviewNode struct {
	Key               string   `json:"key"`
	IssueNumber       int      `json:"issueNumber,omitempty" minimum:"1"`
	Title             string   `json:"title"`
	State             string   `json:"state"`
	Assignees         []string `json:"assignees"`
	ExistingParent    int      `json:"existingParent,omitempty" minimum:"1"`
	PlannedParentKey  string   `json:"plannedParentKey,omitempty"`
	ExistingBlockedBy []int    `json:"existingBlockedBy"`
	PlannedBlockedBy  []string `json:"plannedBlockedBy"`
	WillCreate        bool     `json:"willCreate"`
}

// TrackerDependencyGraphPlannedMutation names one additive provider change.
type TrackerDependencyGraphPlannedMutation struct {
	Kind           string `json:"kind" enum:"create_issue,publish_manifest,register_root"`
	NodeKey        string `json:"nodeKey"`
	RelatedNodeKey string `json:"relatedNodeKey,omitempty"`
}

// TrackerDependencyGraphApplyRequest carries explicit approval fields and a
// stable key for retrying the exact same operation.
type TrackerDependencyGraphApplyRequest struct {
	Plan              TrackerDependencyGraphPlanRequest `json:"plan"`
	ApprovedProjectID ProjectID                         `json:"approvedProjectId"`
	ApprovedIdentity  string                            `json:"approvedIdentity"`
	ApprovedPlanHash  string                            `json:"approvedPlanHash"`
	ApprovalToken     string                            `json:"approvalToken"`
	IdempotencyKey    string                            `json:"idempotencyKey" minLength:"16" maxLength:"128"`
}

// TrackerDependencyGraphRecoveryAction is the explicit operator decision used
// to end a stranded publication without retrying provider writes.
type TrackerDependencyGraphRecoveryAction string

const (
	// TrackerDependencyGraphRecoveryConfirmNoWrites records an operator's explicit attestation that the operation made no provider writes.
	TrackerDependencyGraphRecoveryConfirmNoWrites TrackerDependencyGraphRecoveryAction = "confirm_no_writes"
	// TrackerDependencyGraphRecoveryQuarantine fences every issue affected by an incomplete provider publication.
	TrackerDependencyGraphRecoveryQuarantine TrackerDependencyGraphRecoveryAction = "quarantine"
)

// TrackerDependencyGraphRecoveryRequest binds an operator decision to the
// exact durable operation. ConfirmNoWrites is required for the no-write path;
// quarantine keeps every affected issue and unresolved create marker fenced.
type TrackerDependencyGraphRecoveryRequest struct {
	Action           TrackerDependencyGraphRecoveryAction `json:"action" enum:"confirm_no_writes,quarantine"`
	ConfirmNoWrites  bool                                 `json:"confirmNoWrites,omitempty"`
	ExpectedPlanHash string                               `json:"expectedPlanHash" minLength:"1" maxLength:"128"`
	IdempotencyKey   string                               `json:"idempotencyKey" minLength:"16" maxLength:"128"`
	Reason           string                               `json:"reason" minLength:"1" maxLength:"1000"`
}

// TrackerDependencyGraphRecoveryAudit is immutable operator evidence retained
// with a terminal operation. It records the attempted writes and resulting
// issue quarantine so recovery remains reviewable after restart.
type TrackerDependencyGraphRecoveryAudit struct {
	Action                    TrackerDependencyGraphRecoveryAction `json:"action" enum:"confirm_no_writes,quarantine"`
	Operator                  string                               `json:"operator"`
	Reason                    string                               `json:"reason"`
	ConfirmedNoWrites         bool                                 `json:"confirmedNoWrites"`
	AttemptedIssueCreateKeys  []string                             `json:"attemptedIssueCreateKeys"`
	AttemptedEdgeMutationKeys []string                             `json:"attemptedEdgeMutationKeys"`
	AffectedIssueNumbers      []int                                `json:"affectedIssueNumbers"`
	UnresolvedCreateKeys      []string                             `json:"unresolvedCreateKeys"`
	At                        time.Time                            `json:"at"`
}

// TrackerDependencyGraphOperation is the bounded durable recovery and audit
// record for one approved apply. Plan stores no credentials; IssueNumbers
// reconciles new-issue creation by stable node key.
type TrackerDependencyGraphOperation struct {
	ID                          string                                            `json:"id"`
	ProjectID                   ProjectID                                         `json:"projectId"`
	Repository                  string                                            `json:"repository"`
	Identity                    string                                            `json:"identity"`
	PlanHash                    string                                            `json:"planHash"`
	IdempotencyKey              string                                            `json:"idempotencyKey"`
	State                       string                                            `json:"state" enum:"applying,needs_repair,published,cancelled,quarantined"`
	Plan                        TrackerDependencyGraphPlanRequest                 `json:"plan"`
	DefaultBranchSetting        string                                            `json:"defaultBranchSetting"`
	ExpectedBase                string                                            `json:"expectedBase"`
	Preconditions               map[string]TrackerDependencyGraphNodePrecondition `json:"preconditions"`
	BlockerGraph                map[int][]int                                     `json:"blockerGraph"`
	IssueNumbers                map[string]int                                    `json:"issueNumbers"`
	IssueCreateAttempted        map[string]bool                                   `json:"issueCreateAttempted"`
	EdgeMutationAttempted       []string                                          `json:"edgeMutationAttempted"`
	EdgeMutationHistoryComplete bool                                              `json:"edgeMutationHistoryComplete"`
	VerifiedMutations           []string                                          `json:"verifiedMutations"`
	QuarantinedIssueNumbers     []int                                             `json:"quarantinedIssueNumbers,omitempty"`
	Recovery                    *TrackerDependencyGraphRecoveryAudit              `json:"recovery,omitempty"`
	GraphVerified               bool                                              `json:"graphVerified"`
	// ManifestHash is the hash of the manifest the owner-approved plan
	// produced and that was verified in the root body. Publication registers it
	// as the root's approved manifest revision.
	ManifestHash   string    `json:"manifestHash,omitempty"`
	LastError      string    `json:"lastError,omitempty"`
	RepairRequired bool      `json:"repairRequired"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// TrackerDependencyGraphOperationResult is returned by apply and its retry.
type TrackerDependencyGraphOperationResult struct {
	OperationID    string         `json:"operationId"`
	ProjectID      ProjectID      `json:"projectId"`
	Repository     string         `json:"repository"`
	Identity       string         `json:"identity"`
	PlanHash       string         `json:"planHash"`
	IdempotencyKey string         `json:"idempotencyKey"`
	State          string         `json:"state" enum:"applying,needs_repair,published,cancelled,quarantined"`
	IssueNumbers   map[string]int `json:"issueNumbers"`
	LastError      string         `json:"lastError,omitempty"`
	RepairRequired bool           `json:"repairRequired"`
	// ManifestBlock is the exact manifest block an operator must add to the root
	// issue body before retrying apply. AO never writes a root body (GitHub has
	// no conditional issue edit, so a write could discard a concurrent edit),
	// whether the root pre-existed or was created by this operation. It is set
	// while the operation is applying and every planned issue has a number.
	ManifestBlock string    `json:"manifestBlock,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}
