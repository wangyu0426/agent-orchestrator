package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

type projectAddOptions struct {
	path              string
	destination       string
	id                string
	name              string
	branch            string
	workerAgent       string
	orchestratorAgent string
	autoReview        bool
	noAutoReview      bool
	trackerIntake     bool
	noTrackerIntake   bool
	trackerAssignee   string
	reviewers         []string
	asWorkspace       bool
	json              bool
}

type projectListOptions struct {
	json bool
}

type projectGetOptions struct {
	json bool
}

type projectDependencyGraphOptions struct {
	json bool
}

type dependencyGraphPlanFileOptions struct {
	planFile string
	json     bool
}

type dependencyGraphApplyOptions struct {
	planFile         string
	approvedIdentity string
	approvedPlanHash string
	approvalToken    string
	idempotencyKey   string
	json             bool
}

type dependencyGraphOperationOptions struct {
	operationID    string
	idempotencyKey string
	json           bool
}

type dependencyGraphRecoverOptions struct {
	operationID     string
	planHash        string
	idempotencyKey  string
	reason          string
	confirmNoWrites bool
	quarantine      bool
	json            bool
}

type dependencyGraphPreviewResult struct {
	ProjectID        string          `json:"projectId"`
	Repository       string          `json:"repository"`
	Identity         string          `json:"identity"`
	CompletionPolicy string          `json:"completionPolicy"`
	ExpectedBase     string          `json:"expectedBase"`
	PlanHash         string          `json:"planHash"`
	IdempotencyKey   string          `json:"idempotencyKey"`
	ApprovalToken    string          `json:"approvalToken"`
	ExpiresAt        string          `json:"expiresAt"`
	SnapshotDigest   string          `json:"snapshotDigest"`
	RootIssue        int             `json:"rootIssue,omitempty"`
	Nodes            json.RawMessage `json:"nodes"`
	Mutations        json.RawMessage `json:"mutations"`
	Manifest         json.RawMessage `json:"manifest"`
}

type dependencyGraphApplyResult struct {
	OperationID    string         `json:"operationId"`
	ProjectID      string         `json:"projectId"`
	Repository     string         `json:"repository"`
	Identity       string         `json:"identity"`
	PlanHash       string         `json:"planHash"`
	IdempotencyKey string         `json:"idempotencyKey"`
	State          string         `json:"state"`
	IssueNumbers   map[string]int `json:"issueNumbers"`
	LastError      string         `json:"lastError,omitempty"`
	RepairRequired bool           `json:"repairRequired"`
	// ManifestBlock is the exact ao-dag block the operator must add to the root
	// issue body before retrying apply; AO never writes a root body.
	ManifestBlock string `json:"manifestBlock,omitempty"`
	UpdatedAt     string `json:"updatedAt"`
}

type dependencyGraphResponse struct {
	ProjectID       string                 `json:"projectId"`
	Freshness       string                 `json:"freshness"`
	Complete        bool                   `json:"complete"`
	StaleReason     string                 `json:"staleReason,omitempty"`
	ConfiguredRoots []dependencyGraphRoot  `json:"configuredRoots"`
	SnapshotRoots   []dependencyGraphRoot  `json:"snapshotRoots"`
	SnapshotID      string                 `json:"snapshotId,omitempty"`
	ObservedAt      string                 `json:"observedAt,omitempty"`
	LastAttemptAt   string                 `json:"lastAttemptAt,omitempty"`
	LastScanError   string                 `json:"lastScanError,omitempty"`
	Issues          []dependencyGraphIssue `json:"issues"`
	Edges           []dependencyGraphEdge  `json:"edges"`
	// Scheduler mirrors the live release scheduler status, when present.
	Scheduler *schedulerStatusResponse `json:"scheduler,omitempty"`
}

type dependencyGraphRoot struct {
	Issue           int    `json:"issue"`
	ReleaseAssignee string `json:"releaseAssignee"`
	Title           string `json:"title,omitempty"`
	IssueState      string `json:"issueState,omitempty"`
}

type dependencyGraphIssue struct {
	Number               int                       `json:"number"`
	Title                string                    `json:"title,omitempty"`
	IssueState           string                    `json:"issueState"`
	StateReason          string                    `json:"stateReason,omitempty"`
	Scope                string                    `json:"scope"`
	ParentIssue          int                       `json:"parentIssue,omitempty"`
	ResolverState        string                    `json:"resolverState"`
	ReleaseEligible      bool                      `json:"releaseEligible"`
	Reason               string                    `json:"reason"`
	Blockers             []string                  `json:"blockers"`
	RequiredMergeCommits []string                  `json:"requiredMergeCommits"`
	BlockedBy            []int                     `json:"blockedBy"`
	Completion           dependencyGraphCompletion `json:"completion"`
	SessionIDs           []string                  `json:"sessionIds"`
	SessionIDsTruncated  bool                      `json:"sessionIdsTruncated"`
}

type dependencyGraphCompletion struct {
	Completed      bool   `json:"completed"`
	Running        bool   `json:"running"`
	Error          string `json:"error,omitempty"`
	Reason         string `json:"reason,omitempty"`
	PRNumber       int    `json:"prNumber,omitempty"`
	MergeCommitSHA string `json:"mergeCommitSha,omitempty"`
}

type dependencyGraphEdge struct {
	FromIssue int    `json:"fromIssue"`
	ToIssue   int    `json:"toIssue"`
	Kind      string `json:"kind"`
}

type projectRemoveOptions struct {
	json bool
	yes  bool
}

// addProjectRequest mirrors the daemon's project AddInput body for
// POST /api/v1/projects. projectId and name are optional (pointers omit them).
type addProjectRequest struct {
	Path        string         `json:"path"`
	ProjectID   *string        `json:"projectId,omitempty"`
	Name        *string        `json:"name,omitempty"`
	Config      *projectConfig `json:"config,omitempty"`
	AsWorkspace bool           `json:"asWorkspace,omitempty"`
}

type projectSummary struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	SessionPrefix string `json:"sessionPrefix"`
	ResolveError  string `json:"resolveError,omitempty"`
}

type projectDetails struct {
	ID             string                 `json:"id"`
	Name           string                 `json:"name"`
	Kind           string                 `json:"kind"`
	Path           string                 `json:"path"`
	Repo           string                 `json:"repo"`
	DefaultBranch  string                 `json:"defaultBranch"`
	Agent          string                 `json:"agent,omitempty"`
	Config         *projectConfig         `json:"config,omitempty"`
	WorkspaceRepos []workspaceRepoDetails `json:"workspaceRepos,omitempty"`
	ResolveError   string                 `json:"resolveError,omitempty"`
}

type workspaceRepoDetails struct {
	Name         string `json:"name"`
	RelativePath string `json:"relativePath"`
	Repo         string `json:"repo"`
}

// agentConfig mirrors the daemon's typed domain.AgentConfig for the CLI client.
type agentConfig struct {
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Mode        string `json:"mode,omitempty"`
	Permissions string `json:"permissions,omitempty"`
	Sandbox     string `json:"sandbox,omitempty"`
}

// roleOverride mirrors domain.RoleOverride.
type roleOverride struct {
	Agent       string      `json:"agent,omitempty"`
	AgentConfig agentConfig `json:"agentConfig,omitempty"`
}

// trackerIntakeConfig mirrors domain.TrackerIntakeConfig.
type trackerIntakeConfig struct {
	Enabled              bool                    `json:"enabled,omitempty"`
	Disabled             bool                    `json:"disabled,omitempty"`
	Provider             string                  `json:"provider,omitempty"`
	Repo                 string                  `json:"repo,omitempty"`
	Assignee             string                  `json:"assignee,omitempty"`
	NoPRCompletionPolicy string                  `json:"noPRCompletionPolicy,omitempty"`
	DependencyRoots      []trackerDependencyRoot `json:"dependencyRoots,omitempty"`
}

type trackerDependencyRoot struct {
	Issue                int    `json:"issue"`
	ReleaseAssignee      string `json:"releaseAssignee"`
	ApprovedManifestHash string `json:"approvedManifestHash,omitempty"`
}

// reviewerConfig mirrors domain.ReviewerConfig.
type reviewerConfig struct {
	Harness     string       `json:"harness"`
	AgentConfig *agentConfig `json:"agentConfig,omitempty"`
}

type containerReapConfig struct {
	Disabled bool `json:"disabled,omitempty"`
}

type prCommentFeedbackConfig struct {
	Enabled        bool     `json:"enabled,omitempty"`
	TrustedAuthors []string `json:"trustedAuthors,omitempty"`
	EnabledAt      string   `json:"enabledAt,omitempty"`
}

// projectConfig mirrors the daemon's typed domain.ProjectConfig for the CLI
// client. The CLI sets common fields via flags and the whole object via
// --config-json. Every domain key must be modeled here, or set-config drops it
// (TestProjectConfigMirrorsDomainJSONKeys guards this).
type projectConfig struct {
	ContainerReap         *containerReapConfig `json:"containerReap,omitempty"`
	CanonicalRepoURL      string               `json:"canonicalRepoURL,omitempty"`
	DefaultBranch         string               `json:"defaultBranch,omitempty"`
	SessionPrefix         string               `json:"sessionPrefix,omitempty"`
	Env                   map[string]string    `json:"env,omitempty"`
	Symlinks              []string             `json:"symlinks,omitempty"`
	PostCreate            []string             `json:"postCreate,omitempty"`
	PreRemove             []string             `json:"preRemove,omitempty"`
	AgentRules            string               `json:"agentRules,omitempty"`
	AgentRulesFile        string               `json:"agentRulesFile,omitempty"`
	OrchestratorRules     string               `json:"orchestratorRules,omitempty"`
	OrchestratorRulesFile string               `json:"orchestratorRulesFile,omitempty"`
	AgentConfig           agentConfig          `json:"agentConfig,omitempty"`
	Worker                roleOverride         `json:"worker,omitempty"`
	Orchestrator          roleOverride         `json:"orchestrator,omitempty"`
	TrackerIntake         trackerIntakeConfig  `json:"trackerIntake,omitempty"`
	AutoReview            bool                 `json:"autoReview,omitempty"`
	AutoReviewRoundLimit  *int                 `json:"autoReviewRoundLimit,omitempty"`
	AutoReviewOverride    *bool                `json:"autoReviewOverride,omitempty"`
	TerminateOnPRMerge    *bool                `json:"terminateOnPrMerge,omitempty"`
	// WorkersRequestReview must round-trip through set-config so a CLI edit
	// of another field never silently turns it off.
	WorkersRequestReview bool                     `json:"workersRequestReview,omitempty"`
	PRCommentFeedback    *prCommentFeedbackConfig `json:"prCommentFeedback,omitempty"`
	Reviewers            []reviewerConfig         `json:"reviewers,omitempty"`
	// AutoMerge is shown by `project get`; set-config cannot change it.
	AutoMerge *autoMergePolicyDTO `json:"autoMerge,omitempty"`
}

// setConfigRequest mirrors the daemon's SetConfigInput body for
// PUT /api/v1/projects/{id}/config.
type setConfigRequest struct {
	Config projectConfig `json:"config"`
}

type projectSetConfigOptions struct {
	canonicalRepoURL            string
	defaultBranch               string
	sessionPrefix               string
	model                       string
	permission                  string
	workerAgent                 string
	orchestratorAgent           string
	agentRules                  string
	agentRulesFile              string
	orchestratorRules           string
	orchestratorRulesFile       string
	env                         []string
	symlink                     []string
	postCreate                  []string
	preRemove                   []string
	trackerIntake               bool
	trackerRepo                 string
	trackerAssignee             string
	reviewers                   []string
	archiveOnMergeDefault       bool
	inheritArchiveOnMerge       bool
	autoReviewRoundLimit        int
	inheritAutoReviewRoundLimit bool
	configJSON                  string
	clear                       bool
	json                        bool
}

type projectListResult struct {
	Projects []projectSummary `json:"projects"`
}

type projectGetResult struct {
	Status  string         `json:"status"`
	Project projectDetails `json:"project"`
}

type projectResult struct {
	Project projectDetails `json:"project"`
}

type bootstrapProjectRequest struct {
	RemoteURL         string         `json:"remoteUrl"`
	DestinationParent string         `json:"destinationParent,omitempty"`
	ProjectID         *string        `json:"projectId,omitempty"`
	Name              *string        `json:"name,omitempty"`
	Config            *projectConfig `json:"config,omitempty"`
}

type effectiveTrackerIntakePolicy struct {
	Enabled           bool   `json:"enabled"`
	DaemonGateEnabled bool   `json:"daemonGateEnabled"`
	Provider          string `json:"provider,omitempty"`
	Repo              string `json:"repo,omitempty"`
	Assignee          string `json:"assignee,omitempty"`
	Source            string `json:"source"`
}

type effectiveQuotaPolicy struct {
	WorkerFailover       bool `json:"workerFailover"`
	ReviewerFailover     bool `json:"reviewerFailover"`
	OrchestratorFailover bool `json:"orchestratorFailover"`
	QuotumConfigured     bool `json:"quotumConfigured"`
}

type effectiveProjectPolicy struct {
	DefaultBranch           string                       `json:"defaultBranch"`
	DefaultBranchSource     string                       `json:"defaultBranchSource"`
	WorkerAgent             string                       `json:"workerAgent,omitempty"`
	WorkerAgentSource       string                       `json:"workerAgentSource"`
	OrchestratorAgent       string                       `json:"orchestratorAgent,omitempty"`
	OrchestratorAgentSource string                       `json:"orchestratorAgentSource"`
	Reviewers               []reviewerConfig             `json:"reviewers,omitempty"`
	ReviewersSource         string                       `json:"reviewersSource"`
	AutoReview              bool                         `json:"autoReview"`
	AutoReviewSource        string                       `json:"autoReviewSource"`
	TrackerIntake           effectiveTrackerIntakePolicy `json:"trackerIntake"`
	QuotaRouting            effectiveQuotaPolicy         `json:"quotaRouting"`
}

type bootstrapReadiness struct {
	Ready     bool     `json:"ready"`
	GitOK     bool     `json:"gitOk"`
	SCMOK     bool     `json:"scmOk"`
	TrackerOK bool     `json:"trackerOk"`
	AgentOK   bool     `json:"agentOk"`
	Blockers  []string `json:"blockers,omitempty"`
}

type bootstrapProjectResult struct {
	Action    string                 `json:"action"`
	Project   projectDetails         `json:"project"`
	Effective effectiveProjectPolicy `json:"effective"`
	Readiness bootstrapReadiness     `json:"readiness"`
}

type projectRemoveResult struct {
	OK                bool   `json:"ok,omitempty"`
	ID                string `json:"id,omitempty"`
	ProjectID         string `json:"projectId,omitempty"`
	RemovedStorageDir *bool  `json:"removedStorageDir,omitempty"`
}

func newProjectCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "project",
		Short: "Manage projects",
	}
	cmd.AddCommand(newProjectListCommand(ctx))
	cmd.AddCommand(newProjectGetCommand(ctx))
	cmd.AddCommand(newProjectDependencyGraphCommand(ctx))
	cmd.AddCommand(newProjectAutoMergeCommand(ctx))
	cmd.AddCommand(newProjectAddCommand(ctx))
	cmd.AddCommand(newProjectSetConfigCommand(ctx))
	cmd.AddCommand(newProjectRemoveCommand(ctx))
	return cmd
}

func newProjectListCommand(ctx *commandContext) *cobra.Command {
	var opts projectListOptions
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List registered projects",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var res projectListResult
			if err := ctx.getJSON(cmd.Context(), "projects", &res); err != nil {
				return err
			}
			sort.Slice(res.Projects, func(i, j int) bool {
				return res.Projects[i].ID < res.Projects[j].ID
			})
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return writeProjectList(cmd, res.Projects)
		},
	}
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output projects as JSON")
	return cmd
}

func newProjectGetCommand(ctx *commandContext) *cobra.Command {
	var opts projectGetOptions
	cmd := &cobra.Command{
		Use:   "get <id>",
		Short: "Fetch one registered project",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" {
				return usageError{errors.New("usage: project id is required")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			var res projectGetResult
			if err := ctx.getJSON(cmd.Context(), "projects/"+url.PathEscape(id), &res); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return writeProjectDetails(cmd, res)
		},
	}
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output project as JSON")
	return cmd
}

func newProjectDependencyGraphCommand(ctx *commandContext) *cobra.Command {
	var opts projectDependencyGraphOptions
	cmd := &cobra.Command{
		Use:   "dependency-graph <id>",
		Short: "Read a project's last dependency resolver graph snapshot",
		Long: "Read the last dependency resolver graph snapshot and scheduler status, including each root's manifest revision and parse errors.\n\n" +
			"The scheduling graph is the `ao-dag/v1` YAML manifest in each configured root issue body; native GitHub sub-issues, blocked-by links and issue prose are not scheduling inputs. " +
			"Do not edit a configured root's manifest, or apply a plan, without the owner's approval. Format, bounds, workflow and fail-closed behavior: the using-ao skill, commands/dependency-dag.md.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" {
				return usageError{errors.New("usage: project id is required")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			var response dependencyGraphResponse
			path := "projects/" + url.PathEscape(id) + "/dependency-graph"
			if err := ctx.getJSON(cmd.Context(), path, &response); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			return writeDependencyGraph(cmd, response)
		},
	}
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output dependency graph as JSON")
	cmd.AddCommand(newProjectDependencyGraphPreviewCommand(ctx))
	cmd.AddCommand(newProjectDependencyGraphApplyCommand(ctx))
	cmd.AddCommand(newProjectDependencyGraphApproveManifestCommand(ctx))
	cmd.AddCommand(newProjectDependencyGraphRemoveRootCommand(ctx))
	cmd.AddCommand(newProjectDependencyGraphOperationCommand(ctx))
	cmd.AddCommand(newProjectDependencyGraphRecoverCommand(ctx))
	return cmd
}

func newProjectDependencyGraphPreviewCommand(ctx *commandContext) *cobra.Command {
	var opts dependencyGraphPlanFileOptions
	cmd := &cobra.Command{
		Use:   "preview <id>",
		Short: "Validate a declarative dependency DAG without changing GitHub",
		Long: "Validate a plan and show the manifest it would publish (members, edges, root body hash). Writes nothing. " +
			"Supports a new pipeline or a root with no manifest yet; appending to a published manifest is not supported (#173). See the using-ao skill, commands/dependency-dag.md.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" || strings.TrimSpace(opts.planFile) == "" {
				return usageError{errors.New("usage: project dependency-graph preview <id> --plan-file <path>")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := readDependencyGraphPlan(opts.planFile)
			if err != nil {
				return usageError{err}
			}
			id := strings.TrimSpace(args[0])
			var response dependencyGraphPreviewResult
			path := "projects/" + url.PathEscape(id) + "/dependency-graph/preview"
			if err := ctx.postJSON(cmd.Context(), path, plan, &response); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Project: %s\nRepository: %s\nPlanner: %s\nPlan hash: %s\nIdempotency key: %s\nApproval token: %s\nExpires: %s\n", response.ProjectID, response.Repository, response.Identity, response.PlanHash, response.IdempotencyKey, response.ApprovalToken, response.ExpiresAt); err != nil {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.planFile, "plan-file", "", "Path to a declarative DAG JSON file")
	cmd.Flags().BoolVar(&opts.json, "json", true, "Output preview as JSON")
	return cmd
}

func newProjectDependencyGraphApplyCommand(ctx *commandContext) *cobra.Command {
	var opts dependencyGraphApplyOptions
	cmd := &cobra.Command{
		Use:   "apply <id>",
		Short: "Apply an explicitly approved dependency DAG and resume the same operation safely",
		Long: "Apply a previewed plan only with the owner's explicit approval. AO creates the child issues unassigned and returns a manifestBlock; AO never writes a root issue body. " +
			"Add that exact block to the root issue body, then rerun apply with the same idempotency key to verify it and register the root. Owner-only: set AO_OPERATOR_TOKEN in a trusted shell; the write goes through the operator gateway. See the using-ao skill, commands/dependency-dag.md.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" || strings.TrimSpace(opts.planFile) == "" || strings.TrimSpace(opts.approvedIdentity) == "" || strings.TrimSpace(opts.approvedPlanHash) == "" || strings.TrimSpace(opts.idempotencyKey) == "" {
				return usageError{errors.New("usage: project dependency-graph apply <id> --plan-file <path> --approved-identity <login> --approved-plan-hash <hash> [--approval-token <token>] --idempotency-key <key>")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := readDependencyGraphPlan(opts.planFile)
			if err != nil {
				return usageError{err}
			}
			id := strings.TrimSpace(args[0])
			body := struct {
				Plan              json.RawMessage `json:"plan"`
				ApprovedProjectID string          `json:"approvedProjectId"`
				ApprovedIdentity  string          `json:"approvedIdentity"`
				ApprovedPlanHash  string          `json:"approvedPlanHash"`
				ApprovalToken     string          `json:"approvalToken"`
				IdempotencyKey    string          `json:"idempotencyKey"`
			}{plan, id, strings.TrimSpace(opts.approvedIdentity), strings.TrimSpace(opts.approvedPlanHash), strings.TrimSpace(opts.approvalToken), strings.TrimSpace(opts.idempotencyKey)}
			var response dependencyGraphApplyResult
			path := "projects/" + url.PathEscape(id) + "/dependency-graph/apply"
			if err := ctx.ownerGatewayJSON(cmd.Context(), http.MethodPost, path, body, &response); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Operation: %s\nState: %s\n", response.OperationID, response.State); err != nil {
				return err
			}
			for key, issue := range response.IssueNumbers {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s -> #%d\n", key, issue); err != nil {
					return err
				}
			}
			if response.LastError != "" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Status: %s\nRepair required: %t\n", response.LastError, response.RepairRequired); err != nil {
					return err
				}
			}
			if response.ManifestBlock != "" {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Add this block to the root issue body, then retry apply with the same idempotency key:\n%s\n", response.ManifestBlock)
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.planFile, "plan-file", "", "Path to the same declarative DAG JSON file used for preview")
	cmd.Flags().StringVar(&opts.approvedIdentity, "approved-identity", "", "GitHub identity that approved the preview")
	cmd.Flags().StringVar(&opts.approvedPlanHash, "approved-plan-hash", "", "Exact planHash returned by preview")
	cmd.Flags().StringVar(&opts.approvalToken, "approval-token", "", "Short-lived approvalToken returned by preview (required for a new operation; omit when resuming)")
	cmd.Flags().StringVar(&opts.idempotencyKey, "idempotency-key", "", "Exact idempotencyKey returned by preview, reused for every retry")
	cmd.Flags().BoolVar(&opts.json, "json", true, "Output operation result as JSON")
	return cmd
}

type dependencyManifestApprovalOptions struct {
	root             int
	manifestHash     string
	previousHash     string
	approvedIdentity string
	approvalToken    string
	json             bool
}

func newProjectDependencyGraphApproveManifestCommand(ctx *commandContext) *cobra.Command {
	var opts dependencyManifestApprovalOptions
	cmd := &cobra.Command{
		Use:   "approve-manifest <id>",
		Short: "Preview, then approve, the exact manifest revision a dependency root may schedule",
		Long: "The root issue body can be edited by anyone with write access, so a valid manifest schedules nothing until its revision (hash) is the owner-approved one. " +
			"Without --manifest-hash this reads the root's current manifest and prints its hash, the currently approved hash and a short-lived approval token (read-only). " +
			"With --manifest-hash, --previous-hash (empty for the first approval), --approved-identity and --approval-token it records the approval in AO configuration; " +
			"it fails if the root body or the approved revision changed since the preview. AO never writes the root issue. Approving is owner-only: set AO_OPERATOR_TOKEN in a trusted shell; the write goes through the operator gateway. The preview needs no token. " +
			"See the using-ao skill, commands/dependency-dag.md.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" || opts.root <= 0 {
				return usageError{errors.New("usage: project dependency-graph approve-manifest <id> --root <issue> [--manifest-hash <hash> [--previous-hash <hash>] --approved-identity <login> --approval-token <token>]")}
			}
			if strings.TrimSpace(opts.manifestHash) != "" && (strings.TrimSpace(opts.approvedIdentity) == "" || strings.TrimSpace(opts.approvalToken) == "") {
				return usageError{errors.New("approving requires --approved-identity and --approval-token from the preview")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			body := struct {
				Root             int    `json:"root"`
				ManifestHash     string `json:"manifestHash,omitempty"`
				PreviousHash     string `json:"previousHash,omitempty"`
				ApprovedIdentity string `json:"approvedIdentity,omitempty"`
				ApprovalToken    string `json:"approvalToken,omitempty"`
			}{opts.root, strings.TrimSpace(opts.manifestHash), strings.TrimSpace(opts.previousHash), strings.TrimSpace(opts.approvedIdentity), strings.TrimSpace(opts.approvalToken)}
			path := "projects/" + url.PathEscape(id) + "/dependency-graph/manifest-approval"
			// The preview is read-only and stays on the daemon. Approving is an owner write.
			send := func(out any) error {
				return ctx.ownerGatewayJSON(cmd.Context(), http.MethodPost, path, body, out)
			}
			if body.ManifestHash == "" {
				send = func(out any) error { return ctx.postJSON(cmd.Context(), path+"/preview", body, out) }
			}
			var response struct {
				ProjectID     string `json:"projectId"`
				Repository    string `json:"repository"`
				Root          int    `json:"root"`
				Identity      string `json:"identity"`
				ManifestHash  string `json:"manifestHash"`
				PreviousHash  string `json:"previousHash"`
				Nodes         int    `json:"nodes"`
				Edges         int    `json:"edges"`
				ManifestBlock string `json:"manifestBlock"`
				Approved      bool   `json:"approved"`
				ApprovalToken string `json:"approvalToken"`
				ExpiresAt     string `json:"expiresAt"`
			}
			if err := send(&response); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			out := cmd.OutOrStdout()
			if body.ManifestHash != "" {
				_, err := fmt.Fprintf(out, "Approved manifest revision %s for root #%d (previously %q).\n", response.ManifestHash, response.Root, response.PreviousHash)
				return err
			}
			_, err := fmt.Fprintf(out, "Root #%d (%s): %d members, %d edges\nManifest hash: %s\nCurrently approved: %q\nApproved: %t\nPlanner: %s\nApproval token: %s\nExpires: %s\n\nReview this exact manifest before approving:\n%s\n",
				response.Root, response.Repository, response.Nodes, response.Edges, response.ManifestHash, response.PreviousHash, response.Approved, response.Identity, response.ApprovalToken, response.ExpiresAt, response.ManifestBlock)
			return err
		},
	}
	cmd.Flags().IntVar(&opts.root, "root", 0, "Configured dependency root issue number")
	cmd.Flags().StringVar(&opts.manifestHash, "manifest-hash", "", "Exact manifestHash returned by the preview, to approve it")
	cmd.Flags().StringVar(&opts.previousHash, "previous-hash", "", "The currently approved hash from the preview (empty for the first approval)")
	cmd.Flags().StringVar(&opts.approvedIdentity, "approved-identity", "", "GitHub identity that approved the revision")
	cmd.Flags().StringVar(&opts.approvalToken, "approval-token", "", "Short-lived approvalToken returned by the preview")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output as JSON")
	return cmd
}

type dependencyRootRemoveOptions struct {
	root int
	json bool
}

func newProjectDependencyGraphRemoveRootCommand(ctx *commandContext) *cobra.Command {
	var opts dependencyRootRemoveOptions
	cmd := &cobra.Command{
		Use:   "remove-root <id>",
		Short: "Remove a configured dependency root and clear its approval record",
		Long: "Removes one configured dependency root and its approvedManifestHash from AO project configuration and triggers a non-blocking resolver rescan. " +
			"It never dispatches or releases issues, never writes to GitHub, and leaves any in-flight member sessions running untouched. Owner-only: set AO_OPERATOR_TOKEN in a trusted shell; the write goes through the operator gateway.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" || opts.root <= 0 {
				return usageError{errors.New("usage: project dependency-graph remove-root <id> --root <issue> [--json]")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			path := "projects/" + url.PathEscape(id) + "/dependency-graph/roots/" + strconv.Itoa(opts.root)
			var response struct {
				ProjectID                    string  `json:"projectId"`
				Root                         int     `json:"root"`
				Removed                      bool    `json:"removed"`
				PreviousApprovedManifestHash *string `json:"previousApprovedManifestHash,omitempty"`
				RemainingRoots               int     `json:"remainingRoots"`
				RescanTriggered              bool    `json:"rescanTriggered"`
			}
			if err := ctx.ownerGatewayJSON(cmd.Context(), http.MethodDelete, path, nil, &response); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			if !response.Removed {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Dependency root #%d is not configured on %s; nothing removed (configured roots: %d).\n",
					response.Root, response.ProjectID, response.RemainingRoots)
				return err
			}
			prev := ""
			if response.PreviousApprovedManifestHash != nil {
				prev = *response.PreviousApprovedManifestHash
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Removed dependency root #%d from %s (previously approved: %q, remaining roots: %d, rescan triggered: %t).\n",
				response.Root, response.ProjectID, prev, response.RemainingRoots, response.RescanTriggered)
			return err
		},
	}
	cmd.Flags().IntVar(&opts.root, "root", 0, "Configured dependency root issue number to remove")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output as JSON")
	return cmd
}

func readDependencyGraphPlan(path string) (json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read plan file: %w", err)
	}
	if len(data) == 0 || len(data) > 512<<10 || !json.Valid(data) {
		return nil, errors.New("plan file must be valid JSON no larger than 512 KiB")
	}
	return json.RawMessage(data), nil
}

func newProjectDependencyGraphOperationCommand(ctx *commandContext) *cobra.Command {
	var opts dependencyGraphOperationOptions
	cmd := &cobra.Command{
		Use:   "operation <id>",
		Short: "Inspect a durable dependency graph operation by exact ID or preview key",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" || (strings.TrimSpace(opts.operationID) == "") == (strings.TrimSpace(opts.idempotencyKey) == "") {
				return usageError{errors.New("usage: project dependency-graph operation <id> (--operation-id <operation> | --idempotency-key <key>)")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			path := "projects/" + url.PathEscape(id) + "/dependency-graph/operations/"
			if operationID := strings.TrimSpace(opts.operationID); operationID != "" {
				path += url.PathEscape(operationID)
			} else {
				path += "by-key/" + url.PathEscape(strings.TrimSpace(opts.idempotencyKey))
			}
			var response json.RawMessage
			if err := ctx.getJSON(cmd.Context(), path, &response); err != nil {
				return err
			}
			return writeDependencyGraphOperationRecord(cmd, response, opts.json)
		},
	}
	cmd.Flags().StringVar(&opts.operationID, "operation-id", "", "Exact operationId returned by apply")
	cmd.Flags().StringVar(&opts.idempotencyKey, "idempotency-key", "", "Exact idempotencyKey returned by preview")
	cmd.Flags().BoolVar(&opts.json, "json", true, "Output the durable operation as JSON")
	return cmd
}

func newProjectDependencyGraphRecoverCommand(ctx *commandContext) *cobra.Command {
	var opts dependencyGraphRecoverOptions
	cmd := &cobra.Command{
		Use:   "recover <id>",
		Short: "Cancel a confirmed no-write operation or quarantine its affected issues",
		Long:  "End a stranded dependency graph operation without retrying provider writes. Owner-only: set AO_OPERATOR_TOKEN in a trusted shell; the write goes through the operator gateway.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" || strings.TrimSpace(opts.operationID) == "" || strings.TrimSpace(opts.planHash) == "" || strings.TrimSpace(opts.idempotencyKey) == "" || strings.TrimSpace(opts.reason) == "" {
				return usageError{errors.New("usage: project dependency-graph recover <id> --operation-id <id> --plan-hash <hash> --idempotency-key <key> --reason <text> (--confirm-no-writes | --quarantine)")}
			}
			if opts.confirmNoWrites == opts.quarantine {
				return usageError{errors.New("choose exactly one of --confirm-no-writes or --quarantine")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			action := "quarantine"
			if opts.confirmNoWrites {
				action = "confirm_no_writes"
			}
			body := struct {
				Action           string `json:"action"`
				ConfirmNoWrites  bool   `json:"confirmNoWrites,omitempty"`
				ExpectedPlanHash string `json:"expectedPlanHash"`
				IdempotencyKey   string `json:"idempotencyKey"`
				Reason           string `json:"reason"`
			}{action, opts.confirmNoWrites, strings.TrimSpace(opts.planHash), strings.TrimSpace(opts.idempotencyKey), strings.TrimSpace(opts.reason)}
			path := "projects/" + url.PathEscape(id) + "/dependency-graph/operations/" + url.PathEscape(strings.TrimSpace(opts.operationID)) + "/recover"
			var response json.RawMessage
			if err := ctx.ownerGatewayJSON(cmd.Context(), http.MethodPost, path, body, &response); err != nil {
				return err
			}
			return writeDependencyGraphOperationRecord(cmd, response, opts.json)
		},
	}
	cmd.Flags().StringVar(&opts.operationID, "operation-id", "", "Exact operationId from apply or operation inspection")
	cmd.Flags().StringVar(&opts.planHash, "plan-hash", "", "Exact planHash from the operation record")
	cmd.Flags().StringVar(&opts.idempotencyKey, "idempotency-key", "", "Exact idempotencyKey from preview and the operation record")
	cmd.Flags().StringVar(&opts.reason, "reason", "", "Required audit reason for this operator recovery")
	cmd.Flags().BoolVar(&opts.confirmNoWrites, "confirm-no-writes", false, "Attest that no issue or edge was written to GitHub")
	cmd.Flags().BoolVar(&opts.quarantine, "quarantine", false, "Keep affected issues and unresolved create markers fenced")
	cmd.Flags().BoolVar(&opts.json, "json", true, "Output the durable recovery record as JSON")
	return cmd
}

func writeDependencyGraphOperationRecord(cmd *cobra.Command, raw json.RawMessage, jsonOutput bool) error {
	if jsonOutput {
		return writeJSON(cmd.OutOrStdout(), raw)
	}
	var operation struct {
		ID                          string          `json:"id"`
		State                       string          `json:"state"`
		Repository                  string          `json:"repository"`
		PlanHash                    string          `json:"planHash"`
		IdempotencyKey              string          `json:"idempotencyKey"`
		IssueNumbers                map[string]int  `json:"issueNumbers"`
		IssueCreateAttempted        map[string]bool `json:"issueCreateAttempted"`
		EdgeMutationAttempted       []string        `json:"edgeMutationAttempted"`
		EdgeMutationHistoryComplete bool            `json:"edgeMutationHistoryComplete"`
		QuarantinedIssueNumbers     []int           `json:"quarantinedIssueNumbers"`
		LastError                   string          `json:"lastError,omitempty"`
	}
	if err := json.Unmarshal(raw, &operation); err != nil {
		return fmt.Errorf("decode dependency graph operation: %w", err)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Operation: %s\nState: %s\nRepository: %s\nPlan hash: %s\nIdempotency key: %s\nIssue numbers: %v\nCreate attempts: %v\nEdge attempts: %v\nEdge history complete: %t\nQuarantined issues: %v\n", operation.ID, operation.State, operation.Repository, operation.PlanHash, operation.IdempotencyKey, operation.IssueNumbers, operation.IssueCreateAttempted, operation.EdgeMutationAttempted, operation.EdgeMutationHistoryComplete, operation.QuarantinedIssueNumbers); err != nil {
		return err
	}
	if operation.LastError != "" {
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "Last error: %s\n", operation.LastError)
		return err
	}
	return nil
}

func writeDependencyGraph(cmd *cobra.Command, response dependencyGraphResponse) error {
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "Project: %s\nFreshness: %s\nComplete: %t\n", response.ProjectID, response.Freshness, response.Complete); err != nil {
		return err
	}
	if response.SnapshotID != "" {
		if _, err := fmt.Fprintf(out, "Snapshot: %s\nObserved: %s\n", response.SnapshotID, response.ObservedAt); err != nil {
			return err
		}
	}
	if response.StaleReason != "" {
		if _, err := fmt.Fprintf(out, "Stale reason: %s\n", response.StaleReason); err != nil {
			return err
		}
	}
	if response.LastScanError != "" {
		if _, err := fmt.Fprintf(out, "Last scan error: %s\n", response.LastScanError); err != nil {
			return err
		}
	}
	if err := writeSchedulerDetail(out, response.Scheduler, time.Now()); err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "Configured roots:"); err != nil {
		return err
	}
	for _, root := range response.ConfiguredRoots {
		if _, err := fmt.Fprintf(w, "  #%d\t%s\n", root.Issue, root.ReleaseAssignee); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(w, "Issues by number (not a release order):"); err != nil {
		return err
	}
	for _, issue := range response.Issues {
		if _, err := fmt.Fprintf(w, "  #%d\t%s\t%t\t%s\n", issue.Number, issue.ResolverState, issue.ReleaseEligible, issue.Title); err != nil {
			return err
		}
		if len(issue.Blockers) > 0 {
			if _, err := fmt.Fprintf(w, "    blockers:\t%s\n", strings.Join(issue.Blockers, ", ")); err != nil {
				return err
			}
		}
	}
	return w.Flush()
}

func newProjectAddCommand(ctx *commandContext) *cobra.Command {
	var opts projectAddOptions
	cmd := &cobra.Command{
		Use:   "add [repo-url]",
		Short: "Register a local git repo or bootstrap a remote repository URL",
		Long: "Register a local git repo (`ao project add --path /abs/path`) or bootstrap a remote repository URL (`ao project add <repo-url>`).\n\n" +
			"With a repository URL, the daemon clones into AO_PROJECTS_ROOT (or --destination), " +
			"reuses a clean matching checkout on retry, inherits daemon-wide defaults, and prints " +
			"the effective policy and readiness preflight.\n\n" +
			"With --path, the path must be an existing git repository on disk. With --as-workspace, " +
			"the path may be a parent folder containing direct child git repositories; " +
			"Orchestrator initializes/adopts the parent as the root repo and gitignores children.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return usageError{fmt.Errorf("accepts at most 1 arg(s), received %d", len(args))}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			remoteURL := ""
			if len(args) == 1 {
				remoteURL = strings.TrimSpace(args[0])
			}
			if remoteURL != "" && opts.path != "" {
				return usageError{errors.New("cannot specify both <repo-url> and --path")}
			}
			if remoteURL == "" && opts.path == "" {
				return usageError{fmt.Errorf("--path is required (or pass <repo-url>)")}
			}
			if opts.autoReview && opts.noAutoReview {
				return usageError{errors.New("cannot specify both --auto-review and --no-auto-review")}
			}
			if opts.trackerIntake && opts.noTrackerIntake {
				return usageError{errors.New("cannot specify both --tracker-intake and --no-tracker-intake")}
			}

			var cfg *projectConfig
			ensureCfg := func() *projectConfig {
				if cfg == nil {
					cfg = &projectConfig{}
				}
				return cfg
			}
			if opts.branch != "" {
				ensureCfg().DefaultBranch = opts.branch
			}
			if opts.workerAgent != "" {
				ensureCfg().Worker.Agent = opts.workerAgent
			}
			if opts.orchestratorAgent != "" {
				ensureCfg().Orchestrator.Agent = opts.orchestratorAgent
			}
			if opts.autoReview {
				v := true
				ensureCfg().AutoReview = true
				ensureCfg().AutoReviewOverride = &v
			} else if opts.noAutoReview {
				v := false
				ensureCfg().AutoReviewOverride = &v
			}
			if opts.trackerIntake {
				ensureCfg().TrackerIntake.Enabled = true
			} else if opts.noTrackerIntake {
				ensureCfg().TrackerIntake.Disabled = true
			}
			if opts.trackerAssignee != "" {
				ensureCfg().TrackerIntake.Assignee = opts.trackerAssignee
			}
			if len(opts.reviewers) > 0 {
				revs := make([]reviewerConfig, 0, len(opts.reviewers))
				for _, r := range opts.reviewers {
					r = strings.TrimSpace(r)
					if r != "" {
						revs = append(revs, reviewerConfig{Harness: r})
					}
				}
				if len(revs) > 0 {
					ensureCfg().Reviewers = revs
				}
			}

			if remoteURL != "" {
				if opts.asWorkspace {
					return usageError{errors.New("--as-workspace is only supported with --path")}
				}
				req := bootstrapProjectRequest{
					RemoteURL:         remoteURL,
					DestinationParent: opts.destination,
					Config:            cfg,
				}
				if opts.id != "" {
					req.ProjectID = &opts.id
				}
				if opts.name != "" {
					req.Name = &opts.name
				}
				var res bootstrapProjectResult
				if err := ctx.postJSON(cmd.Context(), "projects/bootstrap", req, &res); err != nil {
					return err
				}
				if opts.json {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				return writeBootstrapResult(cmd, res)
			}

			req := addProjectRequest{Path: opts.path, AsWorkspace: opts.asWorkspace, Config: cfg}
			if opts.id != "" {
				req.ProjectID = &opts.id
			}
			if opts.name != "" {
				req.Name = &opts.name
			}
			var res projectResult
			if err := ctx.postJSON(cmd.Context(), "projects", req, &res); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "registered project %s at %s\n", res.Project.ID, res.Project.Path)
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.path, "path", "", "Absolute path to an existing local git repo")
	f.StringVar(&opts.destination, "destination", "", "Parent directory for cloning <repo-url> (default: daemon AO_PROJECTS_ROOT)")
	f.StringVar(&opts.id, "id", "", "Project id (default: derived by the daemon)")
	f.StringVar(&opts.name, "name", "", "Display name")
	f.StringVar(&opts.branch, "branch", "", "Default base branch override (default: inferred from Git remote)")
	f.StringVar(&opts.workerAgent, "worker-agent", "", "Default worker session agent override")
	f.StringVar(&opts.orchestratorAgent, "orchestrator-agent", "", "Default orchestrator session agent override")
	f.BoolVar(&opts.autoReview, "auto-review", false, "Explicitly enable automatic PR review for this project")
	f.BoolVar(&opts.noAutoReview, "no-auto-review", false, "Explicitly disable automatic PR review for this project")
	f.BoolVar(&opts.trackerIntake, "tracker-intake", false, "Explicitly enable tracker intake for this project")
	f.BoolVar(&opts.noTrackerIntake, "no-tracker-intake", false, "Explicitly disable tracker intake for this project")
	f.StringVar(&opts.trackerAssignee, "tracker-assignee", "", "Tracker intake assignee rule override")
	f.StringSliceVar(&opts.reviewers, "reviewer", nil, "Reviewer harness override (repeatable)")
	f.BoolVar(&opts.asWorkspace, "as-workspace", false, "Register a parent folder as a workspace project (root-as-repo plus direct child repos)")
	f.BoolVar(&opts.json, "json", false, "Output result as JSON")
	return cmd
}

func writeBootstrapResult(cmd *cobra.Command, res bootstrapProjectResult) error {
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "bootstrapped project %s (%s)\n", res.Project.ID, res.Action); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  path:          %s\n", res.Project.Path); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  repo:          %s\n", res.Project.Repo); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  branch:        %s (%s)\n", res.Effective.DefaultBranch, res.Effective.DefaultBranchSource); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  worker:        %s (%s)\n", res.Effective.WorkerAgent, res.Effective.WorkerAgentSource); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  auto-review:   %v (%s)\n", res.Effective.AutoReview, res.Effective.AutoReviewSource); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  tracker:       enabled=%v daemon-gate=%v provider=%s assignee=%s (%s)\n",
		res.Effective.TrackerIntake.Enabled,
		res.Effective.TrackerIntake.DaemonGateEnabled,
		res.Effective.TrackerIntake.Provider,
		res.Effective.TrackerIntake.Assignee,
		res.Effective.TrackerIntake.Source,
	); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  quota-routing: worker=%v reviewer=%v orchestrator=%v quotum=%v\n",
		res.Effective.QuotaRouting.WorkerFailover,
		res.Effective.QuotaRouting.ReviewerFailover,
		res.Effective.QuotaRouting.OrchestratorFailover,
		res.Effective.QuotaRouting.QuotumConfigured,
	); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "  readiness:     ready=%v (git=%v scm=%v tracker=%v agent=%v)\n",
		res.Readiness.Ready, res.Readiness.GitOK, res.Readiness.SCMOK, res.Readiness.TrackerOK, res.Readiness.AgentOK,
	); err != nil {
		return err
	}
	for _, b := range res.Readiness.Blockers {
		if _, err := fmt.Fprintf(out, "  blocker:       %s\n", b); err != nil {
			return err
		}
	}
	return nil
}

func newProjectSetConfigCommand(ctx *commandContext) *cobra.Command {
	var opts projectSetConfigOptions
	cmd := &cobra.Command{
		Use:   "set-config <id>",
		Short: "Set the per-project config",
		Long: "Update a project's per-project config (branch, session prefix, env, " +
			"symlinks, post-create, pre-remove, rules, agent model/permissions, role overrides, tracker intake, reviewers, auto-review round limit). The config " +
			"is resolved when a session spawns.\n\n" +
			"Field flags change only the fields they name and keep the rest of the saved config; " +
			"a repeatable flag replaces that whole list or map. Field flags refuse a degraded " +
			"project, whose config cannot be read; use --config-json to replace its config. " +
			"--config-json replaces the whole config with the given object, and --clear removes all config.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" {
				return usageError{errors.New("usage: project id is required")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			current := func() (projectConfig, error) {
				return ctx.currentProjectConfig(cmd.Context(), id)
			}
			config, err := buildProjectConfig(opts, cmd.Flags().Changed, current)
			if err != nil {
				return err
			}
			req := setConfigRequest{Config: config}
			var res projectResult
			if err := ctx.putJSON(cmd.Context(), "projects/"+url.PathEscape(id)+"/config", req, &res); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "updated config for project %s\n", res.Project.ID)
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.defaultBranch, "default-branch", "", "Base branch for new worktrees; auto infers each repository's Git default")
	f.StringVar(&opts.canonicalRepoURL, "canonical-repo-url", "", "Explicit upstream HTTPS repository URL for PR claims (same provider, host, and port as origin)")
	f.StringVar(&opts.sessionPrefix, "session-prefix", "", "Displayed session-id prefix")
	f.StringVar(&opts.model, "model", "", "Agent model override (e.g. claude-opus-4-5)")
	f.StringVar(&opts.permission, "permission", "", "Permission mode: default, accept-edits, auto, bypass-permissions")
	f.StringVar(&opts.workerAgent, "worker-agent", "", "Harness override for worker sessions")
	f.StringVar(&opts.orchestratorAgent, "orchestrator-agent", "", "Harness override for orchestrator sessions")
	f.StringVar(&opts.agentRules, "agent-rules", "", "Project-specific standing instructions for worker sessions")
	f.StringVar(&opts.agentRulesFile, "agent-rules-file", "", "Repo-relative file containing worker standing instructions")
	f.StringVar(&opts.orchestratorRules, "orchestrator-rules", "", "Project-specific standing instructions for orchestrator sessions")
	f.StringVar(&opts.orchestratorRulesFile, "orchestrator-rules-file", "", "Repo-relative file containing orchestrator standing instructions")
	f.StringArrayVar(&opts.env, "env", nil, "Env var KEY=VALUE forwarded into sessions (repeatable)")
	f.StringArrayVar(&opts.symlink, "symlink", nil, "Repo-relative path to symlink into workspaces (repeatable)")
	f.StringArrayVar(&opts.postCreate, "post-create", nil, "Command to run after workspace creation (repeatable)")
	f.StringArrayVar(&opts.preRemove, "pre-remove", nil, "Command to run before workspace removal (repeatable)")
	f.BoolVar(&opts.trackerIntake, "tracker-intake", false, "Opt this project into issue intake (GitHub or GitLab; provider inferred from git origin). Inert unless the daemon also has AO_TRACKER_INTAKE=on")
	f.StringVar(&opts.trackerRepo, "tracker-repo", "", "Provider-native repo for issue intake (owner/repo or group/subgroup/repo; default: derive from git origin)")
	f.StringVar(&opts.trackerAssignee, "tracker-assignee", "", "Issue assignee required for intake eligibility")
	f.StringArrayVar(&opts.reviewers, "reviewer", nil, "Reviewer harness that reviews worker PRs (repeatable; e.g. claude-code)")
	f.BoolVar(&opts.archiveOnMergeDefault, "archive-on-merge-default", false, "Default new worker sessions to archive after all tracked PRs close with at least one merged; pass =false to opt out")
	f.BoolVar(&opts.inheritArchiveOnMerge, "inherit-archive-on-merge-default", false, "Remove this project's archive-on-merge default and follow the user default")
	f.IntVar(&opts.autoReviewRoundLimit, "auto-review-round-limit", 0, "Positive automatic review verdict-round cap for each PR; overrides the daemon default")
	f.BoolVar(&opts.inheritAutoReviewRoundLimit, "inherit-auto-review-round-limit", false, "Remove this project's automatic review round cap and inherit the daemon default")
	f.StringVar(&opts.configJSON, "config-json", "", "Full config as a JSON object (overrides field flags)")
	f.BoolVar(&opts.clear, "clear", false, "Clear all config")
	f.BoolVar(&opts.json, "json", false, "Output the updated project as JSON")
	return cmd
}

// projectConfigFlags are the set-config flags that edit one config field.
var projectConfigFlags = []string{
	"canonical-repo-url", "default-branch", "session-prefix", "model", "permission",
	"worker-agent", "orchestrator-agent", "agent-rules", "agent-rules-file",
	"orchestrator-rules", "orchestrator-rules-file", "env", "symlink", "post-create",
	"pre-remove", "tracker-intake", "tracker-repo", "tracker-assignee", "reviewer",
	"archive-on-merge-default", "inherit-archive-on-merge-default",
	"auto-review-round-limit", "inherit-auto-review-round-limit",
}

// buildProjectConfig turns the set-config flags into the typed config sent to
// the daemon. --clear empties the config; --config-json supplies the whole
// object; otherwise each changed field flag overwrites its field in the current
// config, so fields the CLI has no flag for (effort, ...) survive.
// The daemon validates the values.
func buildProjectConfig(opts projectSetConfigOptions, changed func(name string) bool, current func() (projectConfig, error)) (projectConfig, error) {
	if changed("archive-on-merge-default") && changed("inherit-archive-on-merge-default") {
		return projectConfig{}, usageError{errors.New("--archive-on-merge-default and --inherit-archive-on-merge-default cannot be used together")}
	}
	if changed("auto-review-round-limit") && changed("inherit-auto-review-round-limit") {
		return projectConfig{}, usageError{errors.New("--auto-review-round-limit and --inherit-auto-review-round-limit cannot be used together")}
	}
	if changed("auto-review-round-limit") && opts.autoReviewRoundLimit < 1 {
		return projectConfig{}, usageError{errors.New("--auto-review-round-limit must be a positive integer")}
	}
	if opts.clear {
		return projectConfig{}, nil
	}
	if opts.configJSON != "" {
		var supplied map[string]json.RawMessage
		if err := json.Unmarshal([]byte(opts.configJSON), &supplied); err != nil {
			return projectConfig{}, usageError{fmt.Errorf("--config-json is not a valid JSON object: %w", err)}
		}
		if _, found := supplied["workerWorkflowWrite"]; found {
			return projectConfig{}, usageError{errors.New("workerWorkflowWrite is daemon-controlled; set AO_GITHUB_APP_WORKER_WORKFLOW_WRITE_BINDINGS=project-id=owner/repo before starting the daemon")}
		}
		var cfg projectConfig
		if err := json.Unmarshal([]byte(opts.configJSON), &cfg); err != nil {
			return projectConfig{}, usageError{fmt.Errorf("--config-json is not a valid JSON object: %w", err)}
		}
		return cfg, nil
	}

	if !slices.ContainsFunc(projectConfigFlags, changed) {
		return projectConfig{}, usageError{errors.New("usage: provide at least one config flag, --config-json, or --clear")}
	}
	env, err := parseEnvPairs(opts.env)
	if err != nil {
		return projectConfig{}, err
	}
	cfg, err := current()
	if err != nil {
		return projectConfig{}, err
	}
	setIfChanged := func(name string, field *string, value string) {
		if changed(name) {
			*field = value
		}
	}
	setIfChanged("canonical-repo-url", &cfg.CanonicalRepoURL, opts.canonicalRepoURL)
	setIfChanged("default-branch", &cfg.DefaultBranch, opts.defaultBranch)
	setIfChanged("session-prefix", &cfg.SessionPrefix, opts.sessionPrefix)
	setIfChanged("model", &cfg.AgentConfig.Model, opts.model)
	setIfChanged("permission", &cfg.AgentConfig.Permissions, opts.permission)
	setIfChanged("worker-agent", &cfg.Worker.Agent, opts.workerAgent)
	setIfChanged("orchestrator-agent", &cfg.Orchestrator.Agent, opts.orchestratorAgent)
	setIfChanged("agent-rules", &cfg.AgentRules, opts.agentRules)
	setIfChanged("agent-rules-file", &cfg.AgentRulesFile, opts.agentRulesFile)
	setIfChanged("orchestrator-rules", &cfg.OrchestratorRules, opts.orchestratorRules)
	setIfChanged("orchestrator-rules-file", &cfg.OrchestratorRulesFile, opts.orchestratorRulesFile)
	setIfChanged("tracker-repo", &cfg.TrackerIntake.Repo, opts.trackerRepo)
	setIfChanged("tracker-assignee", &cfg.TrackerIntake.Assignee, opts.trackerAssignee)
	if changed("tracker-intake") {
		cfg.TrackerIntake.Enabled = opts.trackerIntake
	}
	if changed("env") {
		cfg.Env = env
	}
	if changed("symlink") {
		cfg.Symlinks = opts.symlink
	}
	if changed("post-create") {
		cfg.PostCreate = opts.postCreate
	}
	if changed("pre-remove") {
		cfg.PreRemove = opts.preRemove
	}
	if changed("reviewer") {
		cfg.Reviewers = reviewersForFlags(opts.reviewers)
	}
	if changed("archive-on-merge-default") {
		value := opts.archiveOnMergeDefault
		cfg.TerminateOnPRMerge = &value
	}
	if changed("inherit-archive-on-merge-default") {
		cfg.TerminateOnPRMerge = nil
	}
	if changed("auto-review-round-limit") {
		value := opts.autoReviewRoundLimit
		cfg.AutoReviewRoundLimit = &value
	}
	if changed("inherit-auto-review-round-limit") {
		cfg.AutoReviewRoundLimit = nil
	}
	return cfg, nil
}

// currentProjectConfig reads the project's saved config so set-config flags can
// edit it in place. A degraded project reports no config, and merging into
// nothing would wipe it, so it is refused.
func (c *commandContext) currentProjectConfig(ctx context.Context, id string) (projectConfig, error) {
	var res projectGetResult
	if err := c.getJSON(ctx, "projects/"+url.PathEscape(id), &res); err != nil {
		return projectConfig{}, err
	}
	if res.Status == "degraded" {
		return projectConfig{}, fmt.Errorf("project %s is degraded (%s); its config cannot be read, so use --config-json to replace it", id, res.Project.ResolveError)
	}
	if res.Project.Config == nil {
		return projectConfig{}, nil
	}
	return *res.Project.Config, nil
}

// reviewersForFlags turns repeated --reviewer harness values into the config
// shape. The daemon validates the harness vocabulary.
func reviewersForFlags(harnesses []string) []reviewerConfig {
	if len(harnesses) == 0 {
		return nil
	}
	reviewers := make([]reviewerConfig, 0, len(harnesses))
	for _, harness := range harnesses {
		harness = strings.TrimSpace(harness)
		if harness == "" {
			continue
		}
		reviewers = append(reviewers, reviewerConfig{Harness: harness})
	}
	if len(reviewers) == 0 {
		return nil
	}
	return reviewers
}

// parseEnvPairs turns repeated KEY=VALUE flags into a map.
func parseEnvPairs(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	env := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, usageError{fmt.Errorf("invalid --env %q: expected KEY=VALUE", pair)}
		}
		env[key] = value
	}
	return env, nil
}

func newProjectRemoveCommand(ctx *commandContext) *cobra.Command {
	var opts projectRemoveOptions
	cmd := &cobra.Command{
		Use:     "rm <id>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove a registered project",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(1)(cmd, args); err != nil {
				return usageError{err}
			}
			if strings.TrimSpace(args[0]) == "" {
				return usageError{errors.New("usage: project id is required")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			if !opts.yes {
				confirmed, err := confirmProjectRemoval(cmd, id)
				if err != nil {
					return err
				}
				if !confirmed {
					_, err := fmt.Fprintln(cmd.OutOrStdout(), "aborted")
					return err
				}
			}
			var res projectRemoveResult
			if err := ctx.deleteJSON(cmd.Context(), "projects/"+url.PathEscape(id), &res); err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			removedID := res.ProjectID
			if removedID == "" {
				removedID = res.ID
			}
			if removedID == "" {
				removedID = id
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "removed project %s\n", removedID)
			return err
		},
	}
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "Skip confirmation prompt")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output removal result as JSON")
	return cmd
}

func writeProjectList(cmd *cobra.Command, projects []projectSummary) error {
	out := cmd.OutOrStdout()
	if len(projects) == 0 {
		if _, err := fmt.Fprintln(out, "No projects registered."); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Run `ao project add --path <path>` to register one.")
		return err
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "ID\tNAME\tKIND\tSESSION PREFIX\tSTATUS"); err != nil {
		return err
	}
	for _, p := range projects {
		status := "ok"
		if p.ResolveError != "" {
			status = "degraded: " + p.ResolveError
		}
		kind := p.Kind
		if kind == "" {
			kind = "single_repo"
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.ID, p.Name, kind, p.SessionPrefix, status); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeProjectDetails(cmd *cobra.Command, res projectGetResult) error {
	out := cmd.OutOrStdout()
	p := res.Project
	if _, err := fmt.Fprintf(out, "Project %s (%s)\n", p.ID, res.Status); err != nil {
		return err
	}
	fields := []struct {
		label string
		value string
	}{
		{label: "name", value: p.Name},
		{label: "kind", value: p.Kind},
		{label: "path", value: p.Path},
		{label: "repo", value: p.Repo},
		{label: "default branch", value: p.DefaultBranch},
		{label: "agent", value: p.Agent},
		{label: "config", value: formatProjectConfig(p.Config)},
		{label: "resolve error", value: p.ResolveError},
	}
	for _, f := range fields {
		if f.value == "" {
			continue
		}
		if _, err := fmt.Fprintf(out, "  %s: %s\n", f.label, f.value); err != nil {
			return err
		}
	}
	if len(p.WorkspaceRepos) > 0 {
		if _, err := fmt.Fprintln(out, "  workspace repos:"); err != nil {
			return err
		}
		for _, repo := range p.WorkspaceRepos {
			desc := repo.RelativePath
			if repo.Repo != "" {
				desc += " (" + repo.Repo + ")"
			}
			if _, err := fmt.Fprintf(out, "    %s: %s\n", repo.Name, desc); err != nil {
				return err
			}
		}
	}
	return nil
}

// formatProjectConfig renders the per-project config as compact JSON for the
// `project get` text view. A nil config returns "" so the row is skipped.
func formatProjectConfig(config *projectConfig) string {
	if config == nil {
		return ""
	}
	data, err := json.Marshal(config)
	if err != nil {
		return ""
	}
	return string(data)
}

func confirmProjectRemoval(cmd *cobra.Command, id string) (bool, error) {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Remove project %q? Type the project id to confirm: ", id); err != nil {
		return false, err
	}
	reader := bufio.NewReader(cmd.InOrStdin())
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return false, err
	}
	return strings.TrimSpace(line) == id, nil
}
