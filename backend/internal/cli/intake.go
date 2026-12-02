package cli

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type scheduledIntakeDTO struct {
	ID              string `json:"id"`
	ProjectID       string `json:"projectId"`
	IssueID         string `json:"issueId"`
	NotBefore       string `json:"notBefore"`
	Harness         string `json:"harness,omitempty"`
	Model           string `json:"model,omitempty"`
	Effort          string `json:"effort,omitempty"`
	AllowFallback   bool   `json:"allowFallback"`
	Status          string `json:"status"`
	StatusReason    string `json:"statusReason,omitempty"`
	SessionID       string `json:"sessionId,omitempty"`
	CreatedAt       string `json:"createdAt"`
	UpdatedAt       string `json:"updatedAt"`
	LastEvaluatedAt string `json:"lastEvaluatedAt,omitempty"`
	DispatchedAt    string `json:"dispatchedAt,omitempty"`
	CancelledAt     string `json:"cancelledAt,omitempty"`

	AssignmentAssignee  string `json:"assignmentAssignee,omitempty"`
	AssignmentConfirmed bool   `json:"assignmentConfirmed,omitempty"`
}

type scheduledIntakeListDTO struct {
	Items []scheduledIntakeDTO `json:"items"`
}

type createScheduledIntakeDTO struct {
	Issue         string `json:"issue"`
	NotBefore     string `json:"notBefore"`
	Harness       string `json:"harness,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	AllowFallback bool   `json:"allowFallback,omitempty"`
	TimeZone      string `json:"timeZone,omitempty"`
	Assign        bool   `json:"assign,omitempty"`
}

type cancelScheduledIntakeDTO struct {
	Reason             string `json:"reason,omitempty"`
	ReconcileSessionID string `json:"reconcileSessionId,omitempty"`
}

func newIntakeCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "intake",
		Short: "Manage one-shot scheduled tracker intakes",
		Long:  "Schedule, list, and cancel one-shot tracker intake entries with an explicit not-before admission instant.",
	}
	cmd.AddCommand(
		newIntakeScheduleCommand(ctx),
		newIntakeListCommand(ctx),
		newIntakeCancelCommand(ctx),
	)
	return cmd
}

func newIntakeScheduleCommand(ctx *commandContext) *cobra.Command {
	var project, issue, notBefore, timeZone, harness, model, effort string
	var allowFallback, assign, jsonOutput bool
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Schedule a one-shot tracker intake with an explicit not-before time",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(issue) == "" {
				return usageError{errors.New("--issue is required")}
			}
			if strings.TrimSpace(notBefore) == "" {
				return usageError{errors.New("--not-before is required (RFC3339 or local time with --timezone)")}
			}
			if _, err := domain.ParseScheduledIntakeNotBefore(notBefore, timeZone); err != nil {
				return usageError{fmt.Errorf("--not-before: %w", err)}
			}
			resolved, err := ctx.resolveSpawnProject(cmd.Context(), project)
			if err != nil {
				return err
			}
			body := createScheduledIntakeDTO{
				Issue:         strings.TrimSpace(issue),
				NotBefore:     strings.TrimSpace(notBefore),
				Harness:       strings.TrimSpace(harness),
				Model:         strings.TrimSpace(model),
				Effort:        strings.TrimSpace(effort),
				AllowFallback: allowFallback,
				TimeZone:      strings.TrimSpace(timeZone),
				Assign:        assign,
			}
			var response scheduledIntakeDTO
			if err := postScheduledIntake(ctx, cmd, "projects/"+url.PathEscape(resolved.ID)+"/scheduled-intakes", body, &response); err != nil {
				return err
			}
			if jsonOutput {
				err = writeJSON(cmd.OutOrStdout(), response)
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "scheduled %s for %s in project %s (not-before %s, route %s, status %s)\n",
					response.ID, response.IssueID, response.ProjectID, formatScheduledTime(response.NotBefore, notBefore, body.TimeZone),
					formatScheduledRoute(response), response.Status)
				if err == nil && response.AssignmentConfirmed {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "assigned to %s\n", response.AssignmentAssignee)
				}
			}
			if err != nil {
				return err
			}
			if assign && response.AssignmentAssignee == "" {
				return fmt.Errorf("schedule %s: daemon did not acknowledge assignment; check the daemon version and inspect the hold with ao intake list", response.ID)
			}
			if response.Status != "cancelled" && response.Status != "dispatched" &&
				response.AssignmentAssignee != "" && !response.AssignmentConfirmed {
				return fmt.Errorf("schedule %s: %s", response.ID, response.StatusReason)
			}
			if !jsonOutput && response.StatusReason != "" {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), response.StatusReason)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Project id (default: AO_PROJECT_ID or current registered repo)")
	cmd.Flags().StringVar(&issue, "issue", "", "Issue reference (e.g. 115, owner/repo#115, or github:owner/repo#115)")
	cmd.Flags().StringVar(&notBefore, "not-before", "", "Earliest admission instant in RFC3339 or local time with --timezone")
	cmd.Flags().StringVar(&timeZone, "timezone", "", "IANA time zone for a local time (e.g. Australia/Sydney)")
	cmd.Flags().BoolVar(&assign, "assign", false, "Assign the GitHub issue to the configured intake assignee after saving the hold")
	cmd.Flags().StringVar(&harness, "harness", "", "Worker harness (defaults to Codex with --timezone or --assign)")
	cmd.Flags().StringVar(&model, "model", "", "Optional worker model override")
	cmd.Flags().StringVar(&effort, "effort", "", "Optional worker effort override")
	cmd.Flags().BoolVar(&allowFallback, "allow-fallback", false, "Allow configured worker quota fallbacks when the primary route is unavailable")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print JSON")
	return cmd
}

func newIntakeListCommand(ctx *commandContext) *cobra.Command {
	var project string
	var all, jsonOutput bool
	cmd := &cobra.Command{
		Use:     "list [schedule-id]",
		Aliases: []string{"ls"},
		Short:   "List scheduled tracker intakes",
		Args:    usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "scheduled-intakes"
			query := url.Values{}
			if len(args) > 0 {
				scheduleID := strings.TrimSpace(args[0])
				if scheduleID == "" {
					return usageError{errors.New("schedule id is required")}
				}
				query.Set("scheduleId", scheduleID)
			}
			if strings.TrimSpace(project) != "" {
				path = "projects/" + url.PathEscape(strings.TrimSpace(project)) + "/scheduled-intakes"
			}
			if all {
				query.Set("all", "true")
			}
			if encoded := query.Encode(); encoded != "" {
				path += "?" + encoded
			}
			var response scheduledIntakeListDTO
			if err := ctx.getJSON(cmd.Context(), path, &response); err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			if len(response.Items) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "no scheduled intakes")
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			if _, err := fmt.Fprintln(tw, "ID\tPROJECT\tISSUE\tNOT_BEFORE\tROUTE\tSTATUS\tREASON"); err != nil {
				return err
			}
			for _, item := range response.Items {
				route := formatScheduledRoute(item)
				reason := item.StatusReason
				if item.SessionID != "" && reason == "" {
					reason = "session=" + item.SessionID
				}
				if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					item.ID, item.ProjectID, item.IssueID, item.NotBefore, route, item.Status, reason); err != nil {
					return err
				}
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Filter by project id")
	cmd.Flags().BoolVar(&all, "all", false, "Include dispatched and cancelled entries")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print JSON")
	return cmd
}

func newIntakeCancelCommand(ctx *commandContext) *cobra.Command {
	var project, reason, reconcileSessionID string
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "cancel <schedule-id>",
		Short: "Cancel a scheduled tracker intake",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			scheduleID := strings.TrimSpace(args[0])
			if scheduleID == "" {
				return usageError{errors.New("schedule id is required")}
			}
			body := cancelScheduledIntakeDTO{Reason: strings.TrimSpace(reason), ReconcileSessionID: strings.TrimSpace(reconcileSessionID)}
			if cmd.Flags().Changed("reconcile-session") && body.ReconcileSessionID == "" {
				return usageError{errors.New("--reconcile-session requires a session id")}
			}
			projectID := strings.TrimSpace(project)
			if projectID == "" {
				var schedules scheduledIntakeListDTO
				if err := ctx.getJSON(cmd.Context(), "scheduled-intakes?scheduleId="+url.QueryEscape(scheduleID), &schedules); err != nil {
					return err
				}
				if len(schedules.Items) != 1 || schedules.Items[0].ID != scheduleID {
					return fmt.Errorf("could not resolve project for schedule %s; supply --project", scheduleID)
				}
				projectID = schedules.Items[0].ProjectID
			}
			var response scheduledIntakeDTO
			path := "projects/" + url.PathEscape(projectID) + "/scheduled-intakes/" + url.PathEscape(scheduleID) + "/cancel"
			if err := postScheduledIntake(ctx, cmd, path, body, &response); err != nil {
				return err
			}
			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), response)
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "cancelled %s for %s (status %s)\n", response.ID, response.IssueID, response.Status)
			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Project id (default: look up by schedule ID)")
	cmd.Flags().StringVar(&reason, "reason", "", "Optional cancellation reason")
	cmd.Flags().StringVar(&reconcileSessionID, "reconcile-session", "", "Acknowledge the ambiguous session ID and close the schedule without retrying")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print JSON")
	return cmd
}

func formatScheduledRoute(item scheduledIntakeDTO) string {
	parts := make([]string, 0, 3)
	if item.Harness != "" {
		parts = append(parts, item.Harness)
	}
	if item.Model != "" {
		parts = append(parts, item.Model)
	}
	if item.Effort != "" {
		parts = append(parts, item.Effort)
	}
	route := "default"
	if len(parts) > 0 {
		route = strings.Join(parts, "/")
	}
	if item.AllowFallback {
		return route + " (fallback allowed)"
	}
	return route + " (no-fallback)"
}

func formatScheduledTime(raw, requested, timeZone string) string {
	utc, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return raw
	}
	var loc *time.Location
	if timeZone != "" {
		loc, _ = time.LoadLocation(timeZone)
	} else if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(requested)); err == nil {
		_, offset := parsed.Zone()
		loc = time.FixedZone("", offset)
	}
	if loc == nil {
		loc = time.UTC
	}
	local := utc.In(loc).Format(time.RFC3339Nano)
	if timeZone != "" {
		local += " " + timeZone
	}
	return local + " / " + utc.UTC().Format(time.RFC3339Nano) + " UTC"
}

func postScheduledIntake(ctx *commandContext, cmd *cobra.Command, path string, body, out any) error {
	if callerSession() != "" {
		return usageError{errors.New("run scheduled intake mutations from a trusted local operator shell")}
	}
	_, dataDir, _, err := config.ResolvePaths()
	if err != nil {
		return err
	}
	token, err := config.ScheduledIntakeOwnerToken(dataDir)
	if err != nil {
		return err
	}
	if token == "" {
		return usageError{errors.New("configure the local scheduled-intake-owner-token file or AO_SCHEDULED_INTAKE_OWNER_TOKEN")}
	}
	return ctx.doJSONPathWithHeadersAndTimeout(cmd.Context(), http.MethodPost, "/api/v1/"+path, body, out,
		map[string]string{"Authorization": "Bearer " + token}, commandTimeout, true)
}
