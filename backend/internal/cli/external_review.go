package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

type externalPRAdmissionDTO struct {
	ID                 string     `json:"id"`
	ProjectID          string     `json:"projectId"`
	Repo               string     `json:"repo"`
	PRNumber           int        `json:"prNumber"`
	PRURL              string     `json:"prUrl"`
	ExpectedBaseSHA    string     `json:"expectedBaseSha"`
	ExpectedHeadSHA    string     `json:"expectedHeadSha"`
	LinkedIssue        string     `json:"linkedIssue"`
	AllowedActor       string     `json:"allowedActor"`
	AdmittedBy         string     `json:"admittedBy"`
	AdmittedAt         time.Time  `json:"admittedAt"`
	PRState            string     `json:"prState"`
	IsDraft            bool       `json:"isDraft"`
	LiveHeadSHA        string     `json:"liveHeadSha"`
	LiveBaseSHA        string     `json:"liveBaseSha"`
	LiveAuthor         string     `json:"liveAuthor"`
	PRTitle            string     `json:"prTitle,omitempty"`
	ReviewCheckoutPath string     `json:"reviewCheckoutPath,omitempty"`
	ObservedAt         *time.Time `json:"observedAt,omitempty"`
}

type externalPRFindingDTO struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

type externalPRReviewRunDTO struct {
	ID                    string                 `json:"id"`
	AdmissionID           string                 `json:"admissionId"`
	PRURL                 string                 `json:"prUrl"`
	TargetHeadSHA         string                 `json:"targetHeadSha"`
	Harness               string                 `json:"harness"`
	Model                 string                 `json:"model,omitempty"`
	Effort                string                 `json:"effort,omitempty"`
	TriggerSource         string                 `json:"triggerSource"`
	ReviewIntent          string                 `json:"reviewIntent"`
	RereviewReason        string                 `json:"rereviewReason,omitempty"`
	Status                string                 `json:"status"`
	Verdict               string                 `json:"verdict,omitempty"`
	Body                  string                 `json:"body,omitempty"`
	Findings              []externalPRFindingDTO `json:"findings"`
	DeferralReason        string                 `json:"deferralReason,omitempty"`
	DeferralRetryAt       *time.Time             `json:"deferralRetryAt,omitempty"`
	GithubReviewID        string                 `json:"githubReviewId,omitempty"`
	GithubReviewState     string                 `json:"githubReviewState,omitempty"`
	GithubReviewAuthor    string                 `json:"githubReviewAuthor,omitempty"`
	GithubReviewCommitSHA string                 `json:"githubReviewCommitSha,omitempty"`
	GithubReviewError     string                 `json:"githubReviewError,omitempty"`
	HandoffStatus         string                 `json:"handoffStatus,omitempty"`
	CreatedAt             time.Time              `json:"createdAt"`
}

type externalPlannedRouteDTO struct {
	Harness         string     `json:"harness,omitempty"`
	Model           string     `json:"model,omitempty"`
	Effort          string     `json:"effort,omitempty"`
	QuotaAvailable  bool       `json:"quotaAvailable"`
	DeferralReason  string     `json:"deferralReason,omitempty"`
	DeferralRetryAt *time.Time `json:"deferralRetryAt,omitempty"`
}

type externalAdmissionStatusDTO struct {
	Admission      externalPRAdmissionDTO   `json:"admission"`
	HeadStale      bool                     `json:"headStale"`
	BaseStale      bool                     `json:"baseStale"`
	ApprovalStale  bool                     `json:"approvalStale"`
	ReadyForReview bool                     `json:"readyForReview"`
	EffectiveState string                   `json:"effectiveState"`
	LatestRun      *externalPRReviewRunDTO  `json:"latestRun,omitempty"`
	Runs           []externalPRReviewRunDTO `json:"runs"`
}

type admitExternalPRRequestDTO struct {
	ProjectID       string `json:"projectId"`
	Repo            string `json:"repo"`
	PRNumber        int    `json:"prNumber"`
	ExpectedBaseSHA string `json:"expectedBaseSha"`
	ExpectedHeadSHA string `json:"expectedHeadSha"`
	LinkedIssue     string `json:"linkedIssue"`
	AllowedActor    string `json:"allowedActor"`
	AdmittedBy      string `json:"admittedBy,omitempty"`
	DryRun          bool   `json:"dryRun,omitempty"`
	Trigger         bool   `json:"trigger,omitempty"`
	Harness         string `json:"harness,omitempty"`
	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
}

type admitExternalPRResponseDTO struct {
	DryRun    bool                       `json:"dryRun"`
	Created   bool                       `json:"created"`
	Admission externalPRAdmissionDTO     `json:"admission"`
	Status    externalAdmissionStatusDTO `json:"status"`
	Route     externalPlannedRouteDTO    `json:"route"`
	Run       *externalPRReviewRunDTO    `json:"run,omitempty"`
}

type listExternalReviewsResponseDTO struct {
	Admissions []externalAdmissionStatusDTO `json:"admissions"`
}

type externalReviewStatusResponseDTO struct {
	Status externalAdmissionStatusDTO `json:"status"`
}

type triggerExternalReviewRequestDTO struct {
	Rereview     bool   `json:"rereview,omitempty"`
	Reason       string `json:"reason,omitempty"`
	ReviewIntent string `json:"reviewIntent,omitempty"`
	RequestedBy  string `json:"requestedBy,omitempty"`
	Harness      string `json:"harness,omitempty"`
	Model        string `json:"model,omitempty"`
	Effort       string `json:"effort,omitempty"`
}

type triggerExternalReviewResponseDTO struct {
	Created   bool                    `json:"created"`
	Deduped   bool                    `json:"deduped"`
	Deferred  bool                    `json:"deferred"`
	Admission externalPRAdmissionDTO  `json:"admission"`
	Run       externalPRReviewRunDTO  `json:"run"`
	Route     externalPlannedRouteDTO `json:"route"`
}

type submitExternalReviewRequestDTO struct {
	RunID    string                 `json:"runId"`
	Verdict  string                 `json:"verdict"`
	Event    string                 `json:"event,omitempty"`
	Body     string                 `json:"body,omitempty"`
	Comments []externalPRFindingDTO `json:"comments,omitempty"`
}

type externalReviewRunResponseDTO struct {
	Run externalPRReviewRunDTO `json:"run"`
}

func newReviewExternalCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "external",
		Short: "Admit and review explicitly authorized external PRs without a native worker session",
	}
	cmd.AddCommand(newReviewExternalAdmitCommand(ctx))
	cmd.AddCommand(newReviewExternalListCommand(ctx))
	cmd.AddCommand(newReviewExternalStatusCommand(ctx))
	cmd.AddCommand(newReviewExternalTriggerCommand(ctx))
	cmd.AddCommand(newReviewExternalSubmitCommand(ctx))
	cmd.AddCommand(newReviewExternalReplayCommand(ctx))
	cmd.AddCommand(newReviewExternalAckCommand(ctx))
	return cmd
}

func newReviewExternalAdmitCommand(ctx *commandContext) *cobra.Command {
	var (
		projectID string
		repo      string
		prNumber  int
		baseSHA   string
		headSHA   string
		issue     string
		actor     string
		admitted  string
		dryRun    bool
		trigger   bool
		harness   string
		model     string
		effort    string
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "admit",
		Short: "Explicitly admit an external PR for review (or validate with --dry-run)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(projectID) == "" || strings.TrimSpace(repo) == "" || prNumber <= 0 ||
				strings.TrimSpace(baseSHA) == "" || strings.TrimSpace(headSHA) == "" ||
				strings.TrimSpace(issue) == "" || strings.TrimSpace(actor) == "" {
				return usageError{errors.New("usage: --project, --repo, --pr, --base-sha, --head-sha, --issue, and --actor are all required")}
			}
			var res admitExternalPRResponseDTO
			if err := ctx.doJSONPath(cmd.Context(), http.MethodPost, "/internal/external-reviews/admit", admitExternalPRRequestDTO{
				ProjectID:       strings.TrimSpace(projectID),
				Repo:            strings.TrimSpace(repo),
				PRNumber:        prNumber,
				ExpectedBaseSHA: strings.TrimSpace(baseSHA),
				ExpectedHeadSHA: strings.TrimSpace(headSHA),
				LinkedIssue:     strings.TrimSpace(issue),
				AllowedActor:    strings.TrimSpace(actor),
				AdmittedBy:      strings.TrimSpace(admitted),
				DryRun:          dryRun,
				Trigger:         trigger,
				Harness:         strings.TrimSpace(harness),
				Model:           strings.TrimSpace(model),
				Effort:          strings.TrimSpace(effort),
			}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			out := cmd.OutOrStdout()
			if res.DryRun {
				_, err := fmt.Fprintf(out, "DRY-RUN OK: %s #%d (state=%s, ready=%v, actor=%s, route=%s, quotaAvailable=%v)\n",
					res.Admission.Repo, res.Admission.PRNumber, res.Status.EffectiveState, res.Status.ReadyForReview,
					res.Admission.LiveAuthor, res.Route.Harness, res.Route.QuotaAvailable)
				return err
			}
			verb := "Admitted"
			if !res.Created {
				verb = "Reused admission"
			}
			if _, err := fmt.Fprintf(out, "%s %s: %s (state=%s, head=%s)\n", verb, res.Admission.ID, res.Admission.PRURL, res.Status.EffectiveState, shortSHA(res.Admission.ExpectedHeadSHA)); err != nil {
				return err
			}
			if res.Run != nil {
				_, err := fmt.Fprintf(out, "Triggered review run %s (harness=%s, status=%s)\n", res.Run.ID, res.Run.Harness, res.Run.Status)
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&projectID, "project", "", "Registered AO project ID (required)")
	cmd.Flags().StringVar(&repo, "repo", "", "Canonical GitHub owner/repo (required)")
	cmd.Flags().IntVar(&prNumber, "pr", 0, "Pull request number (required)")
	cmd.Flags().StringVar(&baseSHA, "base-sha", "", "Full expected base commit SHA (required)")
	cmd.Flags().StringVar(&headSHA, "head-sha", "", "Full expected head commit SHA (required)")
	cmd.Flags().StringVar(&issue, "issue", "", "Linked issue reference, e.g. #10 (required)")
	cmd.Flags().StringVar(&actor, "actor", "", "Explicitly admitted external GitHub actor login (required)")
	cmd.Flags().StringVar(&admitted, "admitted-by", "", "Operator provenance label (default: owner)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Validate live PR facts and route readiness without persisting or triggering")
	cmd.Flags().BoolVar(&trigger, "trigger", false, "Trigger review immediately if the PR is ready")
	cmd.Flags().StringVar(&harness, "harness", "", "Optional reviewer harness override")
	cmd.Flags().StringVar(&model, "model", "", "Optional reviewer model override")
	cmd.Flags().StringVar(&effort, "effort", "", "Optional reviewer effort override")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newReviewExternalListCommand(ctx *commandContext) *cobra.Command {
	var (
		projectID string
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List admitted external PRs and their current review status",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := "/internal/external-reviews"
			if strings.TrimSpace(projectID) != "" {
				path += "?projectId=" + url.QueryEscape(strings.TrimSpace(projectID))
			}
			var res listExternalReviewsResponseDTO
			if err := ctx.doJSONPath(cmd.Context(), http.MethodGet, path, nil, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Admissions) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No external PR admissions.")
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tPR\tSTATE\tHEAD\tVERDICT\tPUBLICATION\tHANDOFF")
			for _, item := range res.Admissions {
				verdict, pub, handoff := "-", "-", "-"
				if item.LatestRun != nil {
					if item.LatestRun.Verdict != "" {
						verdict = item.LatestRun.Verdict
					} else {
						verdict = item.LatestRun.Status
					}
					if item.LatestRun.GithubReviewState != "" {
						pub = item.LatestRun.GithubReviewState
					}
					if item.LatestRun.HandoffStatus != "" {
						handoff = item.LatestRun.HandoffStatus
					}
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s#%d\t%s\t%s\t%s\t%s\t%s\n",
					item.Admission.ID, item.Admission.Repo, item.Admission.PRNumber,
					item.EffectiveState, shortSHA(item.Admission.ExpectedHeadSHA), verdict, pub, handoff)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&projectID, "project", "", "Filter by project ID")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newReviewExternalStatusCommand(ctx *commandContext) *cobra.Command {
	var (
		refresh bool
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "status <admission-id>",
		Short: "Show detailed status, staleness, findings, and publication state for an admitted external PR",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "/internal/external-reviews/" + url.PathEscape(strings.TrimSpace(args[0]))
			if refresh {
				path += "?refresh=true"
			}
			var res externalReviewStatusResponseDTO
			if err := ctx.doJSONPath(cmd.Context(), http.MethodGet, path, nil, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			st := res.Status
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Admission: %s (%s)\nState: %s (draft=%v, ready=%v, headStale=%v, approvalStale=%v)\nActor: %s (live=%s) | Issue: %s\n",
				st.Admission.ID, st.Admission.PRURL, st.EffectiveState, st.Admission.IsDraft, st.ReadyForReview, st.HeadStale, st.ApprovalStale,
				st.Admission.AllowedActor, st.Admission.LiveAuthor, st.Admission.LinkedIssue)
			if st.LatestRun != nil {
				r := st.LatestRun
				_, _ = fmt.Fprintf(out, "Latest Run: %s (status=%s, verdict=%s, github=%s, handoff=%s, findings=%d)\n",
					r.ID, r.Status, r.Verdict, r.GithubReviewState, r.HandoffStatus, len(r.Findings))
				if r.GithubReviewError != "" {
					_, _ = fmt.Fprintf(out, "Publication Error: %s\n", r.GithubReviewError)
				}
				if r.DeferralReason != "" {
					_, _ = fmt.Fprintf(out, "Deferral: %s\n", r.DeferralReason)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&refresh, "refresh", false, "Refresh live PR facts from GitHub before showing status")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newReviewExternalTriggerCommand(ctx *commandContext) *cobra.Command {
	var (
		rereview    bool
		reason      string
		intent      string
		requestedBy string
		harness     string
		model       string
		effort      string
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "trigger <admission-id>",
		Short: "Trigger review (or explicit bounded manual re-review) for an admitted external PR",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rereview && strings.TrimSpace(reason) == "" {
				return usageError{errors.New("usage: --reason is required when --rereview is set")}
			}
			var res triggerExternalReviewResponseDTO
			path := "/internal/external-reviews/" + url.PathEscape(strings.TrimSpace(args[0])) + "/trigger"
			if err := ctx.doJSONPath(cmd.Context(), http.MethodPost, path, triggerExternalReviewRequestDTO{
				Rereview:     rereview,
				Reason:       strings.TrimSpace(reason),
				ReviewIntent: strings.TrimSpace(intent),
				RequestedBy:  strings.TrimSpace(requestedBy),
				Harness:      strings.TrimSpace(harness),
				Model:        strings.TrimSpace(model),
				Effort:       strings.TrimSpace(effort),
			}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			out := cmd.OutOrStdout()
			if res.Deduped {
				_, err := fmt.Fprintf(out, "Deduped existing run %s (status=%s, intent=%s)\n", res.Run.ID, res.Run.Status, res.Run.ReviewIntent)
				return err
			}
			_, err := fmt.Fprintf(out, "Started review run %s (harness=%s, head=%s, intent=%s)\n",
				res.Run.ID, res.Run.Harness, shortSHA(res.Run.TargetHeadSHA), res.Run.ReviewIntent)
			return err
		},
	}
	cmd.Flags().BoolVar(&rereview, "rereview", false, "Explicitly request a bounded manual re-review on the same head")
	cmd.Flags().StringVar(&reason, "reason", "", "Audit reason for manual re-review (required with --rereview)")
	cmd.Flags().StringVar(&intent, "intent", "", "Optional explicit dedupe review intent")
	cmd.Flags().StringVar(&requestedBy, "requested-by", "", "Operator provenance identifier")
	cmd.Flags().StringVar(&harness, "harness", "", "Optional reviewer harness override")
	cmd.Flags().StringVar(&model, "model", "", "Optional reviewer model override")
	cmd.Flags().StringVar(&effort, "effort", "", "Optional reviewer effort override")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newReviewExternalSubmitCommand(ctx *commandContext) *cobra.Command {
	var (
		admissionID string
		runID       string
		verdict     string
		event       string
		body        string
		reviewsPath string
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "submit",
		Short: "Submit structured review verdict and findings for an external PR review run",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(admissionID) == "" {
				return usageError{errors.New("usage: --admission is required")}
			}
			var req submitExternalReviewRequestDTO
			if strings.TrimSpace(reviewsPath) != "" {
				raw, err := readInputFileOrStdin(cmd, strings.TrimSpace(reviewsPath))
				if err != nil {
					return err
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					return usageError{fmt.Errorf("invalid review JSON payload: %w", err)}
				}
			} else {
				if strings.TrimSpace(runID) == "" || strings.TrimSpace(verdict) == "" {
					return usageError{errors.New("usage: --run and --verdict are required (or pass --reviews)")}
				}
				req = submitExternalReviewRequestDTO{
					RunID:   strings.TrimSpace(runID),
					Verdict: strings.TrimSpace(verdict),
					Event:   strings.TrimSpace(event),
					Body:    body,
				}
			}
			var res externalReviewRunResponseDTO
			path := "/internal/external-reviews/" + url.PathEscape(strings.TrimSpace(admissionID)) + "/submit"
			if err := ctx.doJSONPath(cmd.Context(), http.MethodPost, path, req, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Recorded external review %s (verdict=%s, github=%s, handoff=%s)\n",
				res.Run.ID, res.Run.Verdict, res.Run.GithubReviewState, res.Run.HandoffStatus)
			return err
		},
	}
	cmd.Flags().StringVar(&admissionID, "admission", "", "External PR admission ID (required)")
	cmd.Flags().StringVar(&runID, "run", "", "External review run ID")
	cmd.Flags().StringVar(&verdict, "verdict", "", "Review verdict: approved or changes_requested")
	cmd.Flags().StringVar(&event, "event", "", "GitHub review event: APPROVE, REQUEST_CHANGES, or COMMENT")
	cmd.Flags().StringVar(&body, "body", "", "Review summary body")
	cmd.Flags().StringVar(&reviewsPath, "reviews", "", "JSON review payload file path or - for stdin")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newReviewExternalReplayCommand(ctx *commandContext) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "replay <run-id>",
		Short: "Replay a degraded or pending GitHub publication without rerunning the reviewer",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var res externalReviewRunResponseDTO
			path := "/internal/external-reviews/runs/" + url.PathEscape(strings.TrimSpace(args[0])) + "/replay"
			if err := ctx.doJSONPath(cmd.Context(), http.MethodPost, path, map[string]any{}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Replayed publication for %s (github=%s, reviewId=%s)\n",
				res.Run.ID, res.Run.GithubReviewState, res.Run.GithubReviewID)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func newReviewExternalAckCommand(ctx *commandContext) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ack <run-id>",
		Short: "Acknowledge operator-pending findings for an external PR review run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var res externalReviewRunResponseDTO
			path := "/internal/external-reviews/runs/" + url.PathEscape(strings.TrimSpace(args[0])) + "/acknowledge"
			if err := ctx.doJSONPath(cmd.Context(), http.MethodPost, path, map[string]any{}, &res); err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Acknowledged handoff for %s (handoff=%s)\n", res.Run.ID, res.Run.HandoffStatus)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func readInputFileOrStdin(cmd *cobra.Command, path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(cmd.InOrStdin())
	}
	return os.ReadFile(path)
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
